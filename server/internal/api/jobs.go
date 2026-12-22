package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"mineru/server/internal/mineru"
	"mineru/server/internal/pipeline"
	"mineru/server/internal/result"
)

// jobInputFile is an input already resolved at submission time (source file view, internal blob, URL, or local path).
type jobInputFile struct {
	FileID       *string
	Name         string
	PageRange    string
	SourceFileID string
	BlobSHA      string
	URL          string
	LocalPath    string
}

type jobFileState struct {
	FileID      *string
	Name        string
	PageRange   string
	Status      string
	Parse       *fileParseInfo
	OutputFiles *outputFiles
	Error       *ErrorDetail

	sourceFileID string
	blobSHA      string
	url          string
	localPath    string
	pages        int
}

type jobRecord struct {
	ID            string
	Status        string
	CreatedAt     time.Time
	StartedAt     *time.Time
	FinishedAt    *time.Time
	Tier          string
	OutputFormats []string
	Files         []*jobFileState

	ctx    context.Context
	cancel context.CancelFunc
	// execCtx starts when the job acquires a run slot; job_timeout applies to
	// this context only, so queue wait is not charged as execution time.
	execCtx    context.Context
	execCancel context.CancelFunc
	// dedupeKey identifies identical submissions (content + options) so a
	// client retry reuses the existing job instead of parsing the same bytes
	// again. Empty when the inputs are not content-addressed.
	dedupeKey    string
	done         chan struct{}
	completed    int
	failed       int
	usageCounted bool
	// jobErr is a job-level error (such as an overall timeout); file-level errors are still recorded in Files[].Error.
	jobErr *ErrorDetail
}

// jobSnapshot is a concurrency-safe copy of job state.
type jobSnapshot struct {
	ID         string
	Fields     jobStatusFields
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

type jobStore struct {
	mu      sync.Mutex
	jobs    map[string]*jobRecord
	started time.Time

	sem     chan struct{}
	closing bool
	wg      sync.WaitGroup

	filesProcessed int64
	pagesProcessed int64
	jobsCreated    int64

	retention       time.Duration
	maxFileBytes    int64
	maxFilesPerJob  int
	maxPagesPerFile int
	maxQueuedJobs   int
	jobTimeout      time.Duration
	queueTimeout    time.Duration
	// dedupe maps a content/options key to the job that already handles it.
	// Entries live as long as their job (including completed jobs until
	// retention expires), so a client retry can pick up the finished result.
	dedupe          map[string]string
	defaultJobLimit int
	maxJobLimit     int
	urlFetchTimeout time.Duration

	store *Store
	svc   Parser
	log   *slog.Logger

	httpClient *http.Client
	lastURL    string
}

func newJobStore(store *Store, svc Parser, log *slog.Logger, concurrency, maxQueued int,
	jobTimeout, queueTimeout, retention time.Duration, maxFileBytes int64, maxFilesPerJob, maxPagesPerFile int,
	listDefault, listMax int, urlFetchTimeout time.Duration) *jobStore {
	if concurrency < 1 {
		concurrency = 1
	}
	if maxQueued < 1 {
		maxQueued = 100
	}
	if jobTimeout <= 0 {
		jobTimeout = 60 * time.Minute
	}
	if queueTimeout <= 0 {
		queueTimeout = 2 * time.Hour
	}
	if listDefault <= 0 {
		listDefault = defaultJobLimit
	}
	if listMax <= 0 {
		listMax = maxJobLimit
	}
	if urlFetchTimeout <= 0 {
		urlFetchTimeout = defaultURLFetchTimeout
	}
	return &jobStore{
		jobs:            make(map[string]*jobRecord),
		started:         time.Now().UTC(),
		sem:             make(chan struct{}, concurrency),
		retention:       retention,
		maxFileBytes:    maxFileBytes,
		maxFilesPerJob:  maxFilesPerJob,
		maxPagesPerFile: maxPagesPerFile,
		maxQueuedJobs:   maxQueued,
		jobTimeout:      jobTimeout,
		queueTimeout:    queueTimeout,
		dedupe:          make(map[string]string),
		defaultJobLimit: listDefault,
		maxJobLimit:     listMax,
		urlFetchTimeout: urlFetchTimeout,
		store:           store,
		svc:             svc,
		log:             log,
		httpClient:      &http.Client{},
	}
}

func (js *jobStore) submit(files []jobInputFile, tier string, formats []string) (jobSnapshot, error) {
	now := time.Now().UTC()
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if js.queueTimeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), js.queueTimeout)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	dedupeKey := jobDedupeKey(files, tier, formats)
	rec := &jobRecord{
		ID:            randomID("job_"),
		Status:        jobQueued,
		CreatedAt:     now,
		Tier:          tier,
		OutputFormats: append([]string(nil), formats...),
		ctx:           ctx,
		cancel:        cancel,
		dedupeKey:     dedupeKey,
		done:          make(chan struct{}),
	}
	for _, f := range files {
		rec.Files = append(rec.Files, &jobFileState{
			FileID:       f.FileID,
			Name:         f.Name,
			PageRange:    f.PageRange,
			Status:       fileQueued,
			sourceFileID: f.SourceFileID,
			blobSHA:      f.BlobSHA,
			url:          f.URL,
			localPath:    f.LocalPath,
		})
	}

	js.mu.Lock()
	if js.closing {
		js.mu.Unlock()
		cancel()
		return jobSnapshot{}, newAPIError(503, "engine_error", "server_shutting_down", "Server is shutting down", "")
	}
	// Identical content + options already has a job (queued, running, or
	// finished but still retained). Return it instead of parsing twice: client
	// retries after a timeout are the normal way duplicates appeared.
	if dedupeKey != "" {
		if existing, ok := js.jobs[js.dedupe[dedupeKey]]; ok {
			switch existing.Status {
			case jobFailed, jobCanceled:
				delete(js.dedupe, dedupeKey)
			default:
				snap := js.snapshotLocked(existing)
				js.mu.Unlock()
				cancel()
				js.log.Info("parse job deduplicated", "job_id", existing.ID, "files", len(files))
				return snap, nil
			}
		} else {
			delete(js.dedupe, dedupeKey)
		}
	}
	if js.maxQueuedJobs > 0 {
		active := 0
		for _, r := range js.jobs {
			if !isTerminal(r.Status) {
				active++
			}
		}
		if active >= js.maxQueuedJobs {
			js.mu.Unlock()
			cancel()
			return jobSnapshot{}, newAPIError(http.StatusTooManyRequests, "rate_limit_error", "queue_full",
				fmt.Sprintf("Too many pending jobs (limit %d); retry later", js.maxQueuedJobs), "")
		}
	}
	js.jobs[rec.ID] = rec
	if dedupeKey != "" {
		js.dedupe[dedupeKey] = rec.ID
	}
	js.jobsCreated++
	snap := js.snapshotLocked(rec)
	js.mu.Unlock()

	js.log.Info("parse job created", "job_id", rec.ID, "files", len(files),
		"tier", tier, "output_formats", formats)
	js.wg.Add(1)
	go js.run(rec)
	return snap, nil
}

func (js *jobStore) run(rec *jobRecord) {
	defer js.wg.Done()
	defer close(rec.done)

	acquired := false
	select {
	case js.sem <- struct{}{}:
		acquired = true
	case <-rec.ctx.Done():
	}
	if acquired {
		defer func() { <-js.sem }()
	}

	// The execution budget starts here, not at submission: time spent waiting
	// for a run slot must not count against the document's parse timeout.
	execCtx, execCancel := context.WithTimeout(rec.ctx, js.jobTimeout)
	defer execCancel()

	js.mu.Lock()
	if rec.ctx.Err() != nil || rec.Status == jobCanceled {
		rec.Status = jobCanceled
		js.finishLocked(rec)
		js.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	rec.Status = jobRunning
	rec.StartedAt = &now
	rec.execCtx = execCtx
	rec.execCancel = execCancel
	queueWait := now.Sub(rec.CreatedAt)
	js.mu.Unlock()
	js.log.Info("parse job started", "job_id", rec.ID, "files", len(rec.Files),
		"queue_wait_ms", queueWait.Milliseconds())

	parseCtx := jobContext(rec)
	for _, f := range rec.Files {
		if parseCtx.Err() != nil {
			break
		}
		js.setFileRunning(rec, f)
		js.log.Info("parse file started", "job_id", rec.ID, "file", f.Name,
			"page_range", f.PageRange)
		started := time.Now()
		doc, err := js.parseFile(rec, f)
		if err != nil {
			if parseCtx.Err() != nil {
				break
			}
			js.failFile(rec, f, err)
			continue
		}
		outs, err := js.writeOutputs(rec.ID, f.Name, doc, rec.OutputFormats)
		if err != nil {
			js.failFile(rec, f, fmt.Errorf("write outputs: %w", err))
			continue
		}
		duration := time.Since(started).Milliseconds()
		js.mu.Lock()
		f.Status = fileCompleted
		f.OutputFiles = outs
		f.Parse = &fileParseInfo{DurationMS: int64Ptr(duration), ParserVersion: strPtr(Version)}
		f.PageRange = resultPageRange(doc)
		f.pages = len(doc.Pages)
		rec.completed++
		js.mu.Unlock()
		js.log.Info("parse file finished", "job_id", rec.ID, "file", f.Name,
			"duration_ms", duration, "pages", len(doc.Pages),
			"markdown_chars", len(doc.FullMarkdown))
	}

	js.mu.Lock()
	js.finishLocked(rec)
	js.mu.Unlock()
}

// finishLocked computes the terminal state and records usage (the caller holds js.mu).
func (js *jobStore) finishLocked(rec *jobRecord) {
	now := time.Now().UTC()
	rec.FinishedAt = &now
	switch {
	case rec.execCtx != nil && errors.Is(rec.execCtx.Err(), context.DeadlineExceeded):
		// Execution timeout: distinguish it from a job that never got a slot.
		rec.Status = jobFailed
		if rec.jobErr == nil {
			rec.jobErr = &ErrorDetail{
				Type:    "engine_error",
				Code:    strPtr("job_timeout"),
				Message: fmt.Sprintf("Job exceeded the %s execution limit", js.jobTimeout),
			}
		}
	case errors.Is(rec.ctx.Err(), context.DeadlineExceeded):
		// Queue timeout: the job waited too long for a run slot.
		rec.Status = jobFailed
		if rec.jobErr == nil {
			rec.jobErr = &ErrorDetail{
				Type:    "engine_error",
				Code:    strPtr("queue_timeout"),
				Message: fmt.Sprintf("Job exceeded the %s queue limit before it could start", js.queueTimeout),
			}
		}
	case rec.ctx.Err() != nil || rec.Status == jobCanceled:
		rec.Status = jobCanceled
	case rec.failed == len(rec.Files):
		rec.Status = jobFailed
	case rec.failed > 0:
		rec.Status = jobPartial
	default:
		rec.Status = jobCompleted
	}
	// Failed/canceled jobs cannot serve a retry: drop the dedupe entry so the
	// next submission parses for real. Completed results stay addressable until
	// retention expires, which makes retries after a client timeout cheap.
	if rec.dedupeKey != "" && (rec.Status == jobFailed || rec.Status == jobCanceled) {
		if js.dedupe[rec.dedupeKey] == rec.ID {
			delete(js.dedupe, rec.dedupeKey)
		}
	}
	js.recordUsageLocked(rec)
	if rec.Status == jobFailed {
		js.log.Warn("parse job failed", "job_id", rec.ID, "files", len(rec.Files))
	} else {
		js.log.Info("parse job finished", "job_id", rec.ID, "status", rec.Status,
			"completed", rec.completed, "failed", rec.failed)
	}
}

func (js *jobStore) parseFile(rec *jobRecord, f *jobFileState) (*result.Document, error) {
	ctx := jobContext(rec)
	var (
		data []byte
		err  error
	)
	switch {
	case f.sourceFileID != "":
		data, _, err = js.store.FileBytes(f.sourceFileID)
	case f.localPath != "":
		data, err = js.readLocalFile(f.localPath)
	case f.blobSHA != "":
		data, err = js.store.ReadBlob(f.blobSHA)
	case f.url != "":
		data, err = js.fetchURL(ctx, f.url)
	default:
		err = errors.New("no input content")
	}
	if err != nil {
		return nil, err
	}
	return js.svc.Parse(ctx, f.Name, data, pipeline.ParseOptions{
		PageRange: f.PageRange,
		MaxPages:  js.maxPagesPerFile,
	})
}

// jobContext returns the context a job's work should use: the execution
// context once it has a run slot, otherwise the queue context.
func jobContext(rec *jobRecord) context.Context {
	if rec.execCtx != nil {
		return rec.execCtx
	}
	return rec.ctx
}

// fetchURL downloads a URL source (streaming limited to max_file_size_bytes).
func (js *jobStore) fetchURL(ctx context.Context, rawURL string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, js.urlFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid url source: %w", err)
	}
	resp, err := js.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch url source: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("url source returned status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, js.maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > js.maxFileBytes {
		return nil, ErrTooLarge
	}
	return data, nil
}

func (js *jobStore) readLocalFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("local source is a directory: %s", path)
	}
	if fi.Size() > js.maxFileBytes {
		return nil, ErrTooLarge
	}
	return os.ReadFile(path)
}

func (js *jobStore) setFileRunning(rec *jobRecord, f *jobFileState) {
	js.mu.Lock()
	if rec.ctx.Err() == nil {
		f.Status = fileRunning
	}
	js.mu.Unlock()
}

func (js *jobStore) failFile(rec *jobRecord, f *jobFileState, err error) {
	detail := errorDetailFromParse(err)
	js.mu.Lock()
	f.Status = fileFailed
	f.Error = &detail
	rec.failed++
	js.mu.Unlock()
	js.log.Warn("parse job file failed", "job_id", rec.ID, "file", f.Name, "error", err)
}

// errorDetailFromParse maps a parse error to MinerU error envelope fields.
func errorDetailFromParse(err error) ErrorDetail {
	if errors.Is(err, ErrTooLarge) {
		return detail("invalid_request_error", "file_too_large", err.Error(), "")
	}
	var pe *pipeline.ParseError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "bad_request":
			return detail("invalid_request_error", "invalid_request", pe.Message, "")
		case "invalid_page_range":
			return detail("invalid_request_error", "invalid_page_range", pe.Message, "")
		case "unsupported_type":
			return detail("invalid_request_error", "unsupported_file_type", pe.Message, "")
		case "too_large":
			return detail("invalid_request_error", "file_too_large", pe.Message, "")
		case "timeout":
			return detail("engine_error", "parse_timeout", pe.Message, "")
		}
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.detail
	}
	return detail("engine_error", "parse_failed", err.Error(), "")
}

func resultPageRange(doc *result.Document) string {
	indexes := make([]int, 0, len(doc.Pages))
	for _, p := range doc.Pages {
		indexes = append(indexes, p.Index)
	}
	return mineru.FormatPageRange(indexes)
}

// writeOutputs generates the requested output files and returns references.
func (js *jobStore) writeOutputs(jobID, name string, doc *result.Document, formats []string) (*outputFiles, error) {
	want := make(map[string]bool, len(formats))
	for _, f := range formats {
		want[f] = true
	}
	outs := &outputFiles{}

	var middleJSON, structuredJSON []byte
	if want["middle_json"] || want["zip"] {
		b, err := json.Marshal(doc)
		if err != nil {
			return nil, err
		}
		middleJSON = b
	}
	if want["structured_content"] || want["zip"] {
		b, err := json.Marshal(structuredDocument{Filename: doc.Meta.Filename, Pages: doc.Pages})
		if err != nil {
			return nil, err
		}
		structuredJSON = b
	}

	if want["markdown"] {
		ref, err := js.outputRef(jobID, name+".md", []byte(doc.FullMarkdown))
		if err != nil {
			return nil, err
		}
		outs.Markdown = ref
	}
	if want["middle_json"] {
		ref, err := js.outputRef(jobID, name+".middle.json", middleJSON)
		if err != nil {
			return nil, err
		}
		outs.MiddleJSON = ref
	}
	if want["structured_content"] {
		ref, err := js.outputRef(jobID, name+".structured_content.json", structuredJSON)
		if err != nil {
			return nil, err
		}
		outs.StructuredContent = ref
	}
	if want["zip"] {
		zipBytes, err := buildDocumentZip(doc.FullMarkdown, middleJSON, structuredJSON, doc.Images)
		if err != nil {
			return nil, err
		}
		ref, err := js.outputRef(jobID, name+".zip", zipBytes)
		if err != nil {
			return nil, err
		}
		outs.Zip = ref
	}
	return outs, nil
}

func (js *jobStore) outputRef(jobID, filename string, data []byte) (*outputFileRef, error) {
	id, n, err := js.store.CreateOutputFile(filename, data, jobID)
	if err != nil {
		return nil, err
	}
	return &outputFileRef{FileID: id, Bytes: n}, nil
}

type structuredDocument struct {
	Filename string        `json:"filename"`
	Pages    []result.Page `json:"pages"`
}

// buildDocumentZip builds a self-contained output zip (the SDK reads middle_json.json from it);
// image assets go under images/, corresponding to ![](images/<name>) references in the markdown.
func buildDocumentZip(markdown string, middleJSON, structuredJSON []byte, images []result.Image) ([]byte, error) {
	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)
	entries := []struct {
		name string
		data []byte
	}{
		{"full.md", []byte(markdown)},
		{"middle_json.json", middleJSON},
		{"structured_content.json", structuredJSON},
	}
	seen := make(map[string]struct{}, len(images))
	for _, img := range images {
		if img.Name == "" {
			continue
		}
		if _, dup := seen[img.Name]; dup {
			continue
		}
		seen[img.Name] = struct{}{}
		entries = append(entries, struct {
			name string
			data []byte
		}{"images/" + img.Name, img.Data})
	}
	for _, e := range entries {
		w, err := zw.Create(e.name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (js *jobStore) recordUsageLocked(rec *jobRecord) {
	if rec.usageCounted {
		return
	}
	rec.usageCounted = true
	for _, f := range rec.Files {
		if f.Status != fileCompleted {
			continue
		}
		js.filesProcessed++
		n := mineru.CountPageRange(f.PageRange)
		if n > 0 {
			js.pagesProcessed += int64(n)
		}
	}
}

// ---- queries ----

func (js *jobStore) snapshot(id string) (jobSnapshot, error) {
	js.mu.Lock()
	defer js.mu.Unlock()
	js.collectExpiredLocked()
	rec, ok := js.jobs[id]
	if !ok {
		return jobSnapshot{}, notFound("job_not_found", "Job "+id+" not found")
	}
	return js.snapshotLocked(rec), nil
}

func (js *jobStore) snapshotLocked(rec *jobRecord) jobSnapshot {
	fields := jobStatusFields{
		Status:        rec.Status,
		CreatedAt:     isoTime(rec.CreatedAt),
		Tier:          rec.Tier,
		OutputFormats: append([]string(nil), rec.OutputFormats...),
		AccessLevel:   accessAnonymous,
		Progress:      &jobProgress{Completed: rec.completed, Failed: rec.failed, Total: len(rec.Files)},
		Links: jobLinks{
			Self:   "/parse/jobs/" + rec.ID,
			Cancel: "/parse/jobs/" + rec.ID,
		},
		Files: make([]jobFileResult, 0, len(rec.Files)),
	}
	if rec.StartedAt != nil {
		s := isoTime(*rec.StartedAt)
		fields.StartedAt = &s
	}
	if rec.FinishedAt != nil {
		s := isoTime(*rec.FinishedAt)
		fields.FinishedAt = &s
	}
	for _, f := range rec.Files {
		fields.Files = append(fields.Files, jobFileResult{
			FileID:      f.FileID,
			Name:        f.Name,
			PageRange:   f.PageRange,
			Status:      f.Status,
			Parse:       f.Parse,
			OutputFiles: f.OutputFiles,
			Error:       f.Error,
		})
		if fields.Error == nil && f.Error != nil {
			d := *f.Error
			if f.Name != "" {
				d.Message = f.Name + ": " + d.Message
			}
			fields.Error = &d
		}
	}
	if fields.Error == nil && rec.jobErr != nil {
		d := *rec.jobErr
		fields.Error = &d
	}
	return jobSnapshot{
		ID: rec.ID, Fields: fields,
		CreatedAt: rec.CreatedAt, StartedAt: rec.StartedAt, FinishedAt: rec.FinishedAt,
	}
}

func (js *jobStore) cancel(id string) (string, error) {
	js.mu.Lock()
	defer js.mu.Unlock()
	rec, ok := js.jobs[id]
	if !ok {
		return "", notFound("job_not_found", "Job "+id+" not found")
	}
	if isTerminal(rec.Status) {
		return "", conflict("job_already_terminal", "Job is "+rec.Status)
	}
	rec.Status = jobCanceled
	rec.cancel()
	return isoTime(time.Now().UTC()), nil
}

func isTerminal(status string) bool {
	switch status {
	case jobCompleted, jobPartial, jobFailed, jobCanceled:
		return true
	}
	return false
}

// jobDedupeKey identifies a submission by content hashes plus the options that
// affect its output. It returns "" when any input is not content-addressed, in
// which case deduplication is skipped.
func jobDedupeKey(files []jobInputFile, tier string, formats []string) string {
	if len(files) == 0 {
		return ""
	}
	parts := make([]string, 0, len(files))
	for _, f := range files {
		if f.BlobSHA == "" {
			return ""
		}
		parts = append(parts, f.BlobSHA+"|"+f.PageRange+"|"+f.Name)
	}
	sortedFormats := append([]string(nil), formats...)
	sort.Strings(sortedFormats)
	return tier + "|" + strings.Join(parts, ",") + "|" + strings.Join(sortedFormats, ",")
}

// wait waits until the job reaches a terminal state; request cancellation or timeout does not affect the background job.
// timeout <= 0 means wait forever (until completion or request context cancellation).
func (js *jobStore) wait(ctx context.Context, id string, timeout time.Duration) (jobSnapshot, error) {
	js.mu.Lock()
	rec, ok := js.jobs[id]
	if !ok {
		js.mu.Unlock()
		return jobSnapshot{}, notFound("job_not_found", "Job "+id+" not found")
	}
	done := rec.done
	js.mu.Unlock()

	if timeout <= 0 {
		select {
		case <-done:
		case <-ctx.Done():
		}
		return js.snapshot(id)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
	return js.snapshot(id)
}

func (js *jobStore) list(statusFilter, after string, limit int, order, createdAfter string) jobListResponse {
	if limit <= 0 {
		limit = js.defaultJobLimit
	}
	if limit > js.maxJobLimit {
		limit = js.maxJobLimit
	}
	js.mu.Lock()
	js.collectExpiredLocked()
	recs := make([]*jobRecord, 0, len(js.jobs))
	for _, rec := range js.jobs {
		if statusFilter != "" && !statusAllowed(statusFilter, rec.Status) {
			continue
		}
		if createdAfter != "" && isoTime(rec.CreatedAt) < createdAfter {
			continue
		}
		recs = append(recs, rec)
	}
	sortJobRecords(recs, order != "asc")
	items := make([]jobListItem, 0, len(recs))
	for _, rec := range recs {
		items = append(items, jobListItem{
			JobID:     rec.ID,
			Status:    rec.Status,
			CreatedAt: isoTime(rec.CreatedAt),
			FileCount: len(rec.Files),
		})
	}
	js.mu.Unlock()

	start := 0
	if after != "" {
		for i := range items {
			if items[i].JobID == after {
				start = i + 1
				break
			}
		}
	}
	end := start + limit
	if end > len(items) {
		end = len(items)
	}
	page := items[start:end]
	resp := jobListResponse{Object: "list", Data: page, HasMore: end < len(items)}
	if len(page) > 0 {
		resp.FirstID = strPtr(page[0].JobID)
		resp.LastID = strPtr(page[len(page)-1].JobID)
	}
	return resp
}

func statusAllowed(filter, status string) bool {
	for _, part := range splitComma(filter) {
		if part == status {
			return true
		}
	}
	return false
}

func splitComma(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			if start < i {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func sortJobRecords(recs []*jobRecord, desc bool) {
	sort.SliceStable(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			if desc {
				return a.ID > b.ID
			}
			return a.ID < b.ID
		}
		if desc {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
}

func (js *jobStore) collectExpiredLocked() {
	if js.retention <= 0 {
		return
	}
	now := time.Now()
	for id, rec := range js.jobs {
		if isTerminal(rec.Status) && rec.FinishedAt != nil &&
			rec.FinishedAt.Add(js.retention).Before(now) {
			js.recordUsageLocked(rec)
			if rec.dedupeKey != "" && js.dedupe[rec.dedupeKey] == id {
				delete(js.dedupe, rec.dedupeKey)
			}
			delete(js.jobs, id)
		}
	}
}

func (js *jobStore) usage(accessLevel string) usageResponse {
	js.mu.Lock()
	defer js.mu.Unlock()
	files := js.filesProcessed
	pages := js.pagesProcessed
	for _, rec := range js.jobs {
		if rec.usageCounted {
			continue
		}
		for _, f := range rec.Files {
			if f.Status == fileCompleted {
				files++
				if n := mineru.CountPageRange(f.PageRange); n > 0 {
					pages += int64(n)
				}
			}
		}
	}
	var retentionDays *int
	if js.retention > 0 {
		d := int((js.retention + 23*time.Hour) / (24 * time.Hour))
		retentionDays = &d
	}
	return usageResponse{
		Object:      "usage",
		AccessLevel: accessLevel,
		BillingPeriod: usageBillingPeriod{
			Start: isoTime(js.started),
		},
		Current: usageCurrent{
			PagesProcessed: pages,
			FilesProcessed: files,
			JobsCreated:    js.jobsCreated,
		},
		Limits: usageLimits{
			MaxPagesPerFile:      js.maxPagesPerFile,
			MaxFileSizeBytes:     js.maxFileBytes,
			MaxFilesPerJob:       js.maxFilesPerJob,
			MaxConcurrentJobs:    cap(js.sem),
			MaxFileRetentionDays: retentionDays,
		},
	}
}

// shutdown stops accepting jobs, cancels all active jobs, and waits for them to exit.
func (js *jobStore) shutdown(timeout time.Duration) {
	js.mu.Lock()
	js.closing = true
	for _, rec := range js.jobs {
		if !isTerminal(rec.Status) {
			rec.Status = jobCanceled
			rec.cancel()
		}
	}
	js.mu.Unlock()

	done := make(chan struct{})
	go func() {
		js.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		js.log.Warn("jobs did not finish before shutdown timeout", "timeout", timeout)
	}
}
