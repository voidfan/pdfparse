package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"mineru/server/internal/pipeline"
	"mineru/server/internal/result"
)

// Parser runs a single parse (satisfied by pipeline.Service).
type Parser interface {
	Parse(ctx context.Context, filename string, data []byte, opts pipeline.ParseOptions) (*result.Document, error)
}

// Options configures the V1 API service.
type Options struct {
	// Pipeline performs the actual parse (required).
	Pipeline Parser
	// Probe probes inference backend availability; /health returns 503 when it returns an error.
	Probe func() error
	// StoreRoot is the blob/upload temp directory; empty uses the process temp directory (removed on close).
	StoreRoot string
	// Retention is the file/job retention duration, default 24h.
	Retention time.Duration
	// MaxFileBytes is the per-file limit, default 200 MiB.
	MaxFileBytes int64
	// MaxFilesPerJob is the per-job file count limit, default 100.
	MaxFilesPerJob int
	// MaxConcurrentJobs is the number of concurrently running jobs, default 1.
	MaxConcurrentJobs int
	// MaxQueuedJobs is the queued+running job count limit; new jobs return 429 once reached.
	MaxQueuedJobs int
	// JobTimeout is the execution timeout for a single job (timed from when it actually starts running); 0 uses the default 60m.
	JobTimeout time.Duration
	// QueueTimeout is the maximum time a job may wait in the queue; 0 uses the default 2h.
	QueueTimeout time.Duration
	// MaxInlineBytes is the limit after decoding an inline source, default 1 MiB.
	MaxInlineBytes int64
	// MaxJSONBodyBytes is the JSON request body limit, default 256 MiB.
	MaxJSONBodyBytes int64
	// MaxPagesPerFile is only used for /usage display, default 1000.
	MaxPagesPerFile int
	// DefaultWaitTimeout / MaxWaitTimeout are the default and maximum wait durations for synchronous /file_parse.
	DefaultWaitTimeout time.Duration
	MaxWaitTimeout     time.Duration
	// LegacyWaitTimeout is the wait limit for the legacy /file_parse; <=0 means wait until completion.
	LegacyWaitTimeout time.Duration
	// MaxFormFieldBytes is the limit for a single scalar form field in legacy multipart.
	MaxFormFieldBytes int64
	// LegacyMaxPageID is the upper bound for legacy start_page_id/end_page_id (0-based).
	LegacyMaxPageID int
	// LegacyBackend is the backend field in legacy responses.
	LegacyBackend string
	// UploadTTL / MaxUploadTTL are the default/max validity duration of upload sessions.
	UploadTTL    time.Duration
	MaxUploadTTL time.Duration
	// URLFetchTimeout is the download timeout for url sources.
	URLFetchTimeout time.Duration
	// Default and maximum page sizes for file/job listing.
	FileListDefaultLimit int
	FileListMaxLimit     int
	JobListDefaultLimit  int
	JobListMaxLimit      int
	// ShutdownTimeout is the limit for waiting for jobs to exit during graceful shutdown.
	ShutdownTimeout time.Duration
	// AllowHTTPSource allows http:// url sources (only https is allowed by default).
	AllowHTTPSource bool
	// AllowLocalSource allows local sources (disabled by default).
	AllowLocalSource bool
	Logger           *slog.Logger
}

// Server implements the MinerU V1 HTTP API.
type Server struct {
	opts Options
	log  *slog.Logger

	store *Store
	jobs  *jobStore
	mux   *http.ServeMux

	modelID      string
	registeredAt int64
}

func (o *Options) applyDefaults() {
	if o.Retention <= 0 {
		o.Retention = defaultRetention
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = maxFileBytes
	}
	if o.MaxFilesPerJob <= 0 {
		o.MaxFilesPerJob = maxFilesPerJob
	}
	if o.MaxConcurrentJobs <= 0 {
		o.MaxConcurrentJobs = 1
	}
	if o.MaxQueuedJobs <= 0 {
		o.MaxQueuedJobs = 100
	}
	if o.JobTimeout <= 0 {
		o.JobTimeout = 60 * time.Minute
	}
	if o.QueueTimeout <= 0 {
		o.QueueTimeout = 2 * time.Hour
	}
	if o.MaxInlineBytes <= 0 {
		o.MaxInlineBytes = maxInlineBytes
	}
	if o.MaxJSONBodyBytes <= 0 {
		o.MaxJSONBodyBytes = maxJSONBody
	}
	if o.MaxPagesPerFile <= 0 {
		o.MaxPagesPerFile = 1000
	}
	if o.DefaultWaitTimeout <= 0 {
		o.DefaultWaitTimeout = defaultSyncWaitTimeout
	}
	if o.MaxWaitTimeout <= 0 {
		o.MaxWaitTimeout = defaultMaxWaitTimeout
	}
	if o.LegacyMaxPageID <= 0 {
		o.LegacyMaxPageID = legacyDefaultEndPageID
	}
	if o.MaxFormFieldBytes <= 0 {
		o.MaxFormFieldBytes = 64 << 10
	}
	if o.LegacyBackend == "" {
		o.LegacyBackend = "vlm-llama-cpp"
	}
	if o.UploadTTL <= 0 {
		o.UploadTTL = defaultUploadTTL
	}
	if o.MaxUploadTTL <= 0 {
		o.MaxUploadTTL = maxUploadTTL
	}
	if o.URLFetchTimeout <= 0 {
		o.URLFetchTimeout = defaultURLFetchTimeout
	}
	if o.FileListDefaultLimit <= 0 {
		o.FileListDefaultLimit = defaultFileLimit
	}
	if o.FileListMaxLimit <= 0 {
		o.FileListMaxLimit = maxFileLimit
	}
	if o.JobListDefaultLimit <= 0 {
		o.JobListDefaultLimit = defaultJobLimit
	}
	if o.JobListMaxLimit <= 0 {
		o.JobListMaxLimit = maxJobLimit
	}
	if o.ShutdownTimeout <= 0 {
		o.ShutdownTimeout = 60 * time.Second
	}
}

// New constructs the V1 API handler.
func New(opts Options) (*Server, error) {
	if opts.Pipeline == nil {
		return nil, errors.New("api: Pipeline is required")
	}
	opts.applyDefaults()
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	store, err := NewStore(opts.StoreRoot, storeOptions{
		Retention:        opts.Retention,
		UploadTTL:        opts.UploadTTL,
		MaxUploadTTL:     opts.MaxUploadTTL,
		MaxFileBytes:     opts.MaxFileBytes,
		DefaultFileLimit: opts.FileListDefaultLimit,
		MaxFileLimit:     opts.FileListMaxLimit,
	})
	if err != nil {
		return nil, err
	}
	s := &Server{
		opts:         opts,
		log:          logger,
		store:        store,
		mux:          http.NewServeMux(),
		modelID:      "mineru-" + Version,
		registeredAt: time.Now().Unix(),
	}
	s.jobs = newJobStore(store, opts.Pipeline, logger, opts.MaxConcurrentJobs, opts.MaxQueuedJobs,
		opts.JobTimeout, opts.QueueTimeout, opts.Retention, opts.MaxFileBytes, opts.MaxFilesPerJob, opts.MaxPagesPerFile,
		opts.JobListDefaultLimit, opts.JobListMaxLimit, opts.URLFetchTimeout)
	s.routes()
	return s, nil
}

// routes registers both /v1/... and version-prefix-stripped paths; the legacy synchronous entry
// POST /file_parse uses MinerU 3.x multipart parameters and response envelope.
func (s *Server) routes() {
	rt := []struct {
		method  string
		path    string
		handler http.HandlerFunc
	}{
		{http.MethodGet, "/health", s.handleHealth},
		{http.MethodGet, "/models", s.handleListModels},
		{http.MethodGet, "/models/{model}", s.handleGetModel},
		{http.MethodGet, "/tiers", s.handleListTiers},
		{http.MethodGet, "/usage", s.handleUsage},

		{http.MethodPost, "/uploads", s.handleCreateUpload},
		{http.MethodGet, "/uploads/{upload_id}", s.handleGetUpload},
		{http.MethodPut, "/uploads/{upload_id}/content", s.handleUploadContent},
		{http.MethodPost, "/uploads/{upload_id}/complete", s.handleCompleteUpload},
		{http.MethodPost, "/uploads/{upload_id}/cancel", s.handleCancelUpload},

		{http.MethodGet, "/files", s.handleListFiles},
		{http.MethodGet, "/files/{file_id}", s.handleGetFile},
		{http.MethodGet, "/files/{file_id}/content", s.handleGetFileContent},
		{http.MethodDelete, "/files/{file_id}", s.handleDeleteFile},

		{http.MethodPost, "/parse/jobs", s.handleCreateJob},
		{http.MethodGet, "/parse/jobs", s.handleListJobs},
		{http.MethodGet, "/parse/jobs/{job_id}", s.handleGetJob},
		{http.MethodDelete, "/parse/jobs/{job_id}", s.handleCancelJob},

		{http.MethodPost, "/tasks", s.handleCreateTask},
		{http.MethodGet, "/tasks/{task_id}", s.handleGetTask},
		{http.MethodDelete, "/tasks/{task_id}", s.handleCancelTask},
		{http.MethodGet, "/tasks/{task_id}/result", s.handleTaskResult},
	}
	for _, r := range rt {
		s.mux.HandleFunc(r.method+" "+r.path, r.handler)
		s.mux.HandleFunc(r.method+" /v1"+r.path, r.handler)
	}
	// The new synchronous entry keeps the /v1 path; /file_parse is left to the 3.x compatibility implementation.
	s.mux.HandleFunc("POST /v1/file_parse", s.handleFileParse)
	s.mux.HandleFunc("POST /file_parse", s.handleLegacyFileParse)
}

// ServeHTTP with panic recovery.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("panic in API handler", "panic", p, "path", r.URL.Path)
			writeAPIErrorInternal(w, http.StatusInternalServerError, "internal server error")
		}
	}()
	s.mux.ServeHTTP(w, r)
}

// Cleanup removes expired files/jobs (for the background janitor).
func (s *Server) Cleanup() int {
	n := s.store.CollectExpired()
	s.jobs.mu.Lock()
	before := len(s.jobs.jobs)
	s.jobs.collectExpiredLocked()
	n += before - len(s.jobs.jobs)
	s.jobs.mu.Unlock()
	return n
}

// Shutdown cancels all active jobs and waits for them to exit, then deletes the temp storage.
func (s *Server) Shutdown(ctx context.Context) error {
	timeout := s.opts.ShutdownTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	s.jobs.shutdown(timeout)
	return s.store.Close()
}

func writeAPIErrorInternal(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, errorEnvelope{Error: detail("api_error", "internal_error", message, "")})
}
