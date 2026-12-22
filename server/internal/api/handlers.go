package api

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mineru/server/internal/mineru"
)

// maxJSONBody limits the JSON request body (at most 100 1MiB inline sources + structural overhead).
const maxJSONBody = 256 << 20

const defaultTier = "standard"

// ---- health / models / tiers / usage ----

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if s.opts.Probe != nil {
		if err := s.opts.Probe(); err != nil {
			s.writeAPIError(w, newAPIError(http.StatusServiceUnavailable,
				"engine_error", "engine_dead", err.Error(), ""))
			return
		}
	}
	sources := []string{"file_id", "url", "inline"}
	if s.opts.AllowLocalSource {
		sources = append(sources, "local")
	}
	writeJSON(w, http.StatusOK, healthResponse{
		Status:  "ok",
		Version: Version,
		Features: healthFeatures{
			Webhook:       false,
			OutputFormats: append([]string(nil), localOutputFormats...),
			Sources:       sources,
		},
	})
}

func (s *Server) modelInfo() modelInfo {
	return modelInfo{
		ID:          s.modelID,
		Object:      "model",
		Created:     s.registeredAt,
		OwnedBy:     "mineru",
		Description: "MinerU virtual model. Quality is selected per request via tier (flash|basic|standard|advanced); this id identifies the server version, not a specific engine.",
	}
}

func (s *Server) handleListModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, modelListResponse{
		Object: "list",
		Data:   []modelInfo{s.modelInfo()},
	})
}

func (s *Server) handleGetModel(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("model") != s.modelID {
		s.writeAPIError(w, notFound("model_not_found",
			fmt.Sprintf("Model '%s' not found", r.PathValue("model"))))
		return
	}
	writeJSON(w, http.StatusOK, s.modelInfo())
}

func (s *Server) handleListTiers(w http.ResponseWriter, _ *http.Request) {
	model := s.modelID
	writeJSON(w, http.StatusOK, tierListResponse{
		Object: "list",
		Data: []tierInfo{{
			ID:           "standard",
			Description:  "Standard parsing for most documents.",
			CurrentModel: &model,
		}},
	})
}

func (s *Server) handleUsage(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.jobs.usage(accessAnonymous))
}

// ---- uploads ----

func (s *Server) handleCreateUpload(w http.ResponseWriter, r *http.Request) {
	var req createUploadRequest
	if err := s.decodeJSONBody(w, r, &req); err != nil {
		s.writeAPIError(w, err)
		return
	}
	resp, err := s.store.CreateUpload(req, requestBaseURL(r))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetUpload(w http.ResponseWriter, r *http.Request) {
	resp, err := s.store.GetUpload(r.PathValue("upload_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUploadContent(w http.ResponseWriter, r *http.Request) {
	if err := s.store.StoreUploadStream(r.PathValue("upload_id"), r.Body); err != nil {
		s.writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	var req completeUploadRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		s.writeAPIError(w, invalidRequest("read request body: "+err.Error(), ""))
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			s.writeAPIError(w, mapDecodeError(err))
			return
		}
	}
	resp, err := s.store.CompleteUpload(r.PathValue("upload_id"), req.SHA256Sum)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCancelUpload(w http.ResponseWriter, r *http.Request) {
	resp, err := s.store.CancelUpload(r.PathValue("upload_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = strings.TrimSpace(strings.Split(p, ",")[0])
	}
	return scheme + "://" + r.Host
}

// ---- files ----

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := s.opts.FileListDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > s.opts.FileListMaxLimit {
			s.writeAPIError(w, invalidRequest(
				fmt.Sprintf("limit must be between 1 and %d", s.opts.FileListMaxLimit), "limit"))
			return
		}
		limit = n
	}
	order := q.Get("order")
	if order == "" {
		order = "desc"
	}
	if order != "asc" && order != "desc" {
		s.writeAPIError(w, invalidRequest("order must be asc or desc", "order"))
		return
	}
	purpose := q.Get("purpose")
	if purpose != "" && !validPurpose(purpose) {
		s.writeAPIError(w, invalidRequest("purpose must be parse, parse_output or input_image", "purpose"))
		return
	}
	writeJSON(w, http.StatusOK, s.store.ListFiles(q.Get("after"), limit, order, purpose))
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	obj, err := s.store.GetFile(r.PathValue("file_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, obj)
}

func (s *Server) handleGetFileContent(w http.ResponseWriter, r *http.Request) {
	data, err := s.store.ReadFileContent(r.PathValue("file_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("file_id")
	if err := s.store.DeleteFile(id); err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fileDeletionResponse{ID: id, Object: "file", Deleted: true})
}

// ---- parse jobs ----

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	sub, err := s.prepareSubmission(w, r, false)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	snap, err := s.jobs.submit(sub.Files, sub.Tier, sub.OutputFormats)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, jobAsyncResponse{JobID: snap.ID, jobStatusFields: snap.Fields})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	snap, err := s.jobs.snapshot(r.PathValue("job_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, jobAsyncResponse{JobID: snap.ID, jobStatusFields: snap.Fields})
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := s.opts.JobListDefaultLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > s.opts.JobListMaxLimit {
			s.writeAPIError(w, invalidRequest(
				fmt.Sprintf("limit must be between 1 and %d", s.opts.JobListMaxLimit), "limit"))
			return
		}
		limit = n
	}
	order := q.Get("order")
	if order == "" {
		order = "desc"
	}
	if order != "asc" && order != "desc" {
		s.writeAPIError(w, invalidRequest("order must be asc or desc", "order"))
		return
	}
	writeJSON(w, http.StatusOK, s.jobs.list(q.Get("status"), q.Get("after"), limit, order, q.Get("created_after")))
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	canceledAt, err := s.jobs.cancel(r.PathValue("job_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, jobCancelResponse{
		JobID:      r.PathValue("job_id"),
		Status:     jobCanceled,
		CanceledAt: canceledAt,
	})
}

// ---- tasks ----

func (s *Server) taskResponse(snap jobSnapshot) taskStatusResponse {
	base := "/tasks/" + snap.ID
	t := taskStatusResponse{
		TaskID:          snap.ID,
		StatusURL:       base,
		ResultURL:       base + "/result",
		jobStatusFields: snap.Fields,
	}
	t.Links = jobLinks{Self: base, Cancel: base}
	return t
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	sub, err := s.prepareSubmission(w, r, false)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	snap, err := s.jobs.submit(sub.Files, sub.Tier, sub.OutputFormats)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.taskResponse(snap))
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	snap, err := s.jobs.snapshot(r.PathValue("task_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.taskResponse(snap))
}

func (s *Server) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("task_id")
	if _, err := s.jobs.cancel(id); err != nil {
		s.writeAPIError(w, err)
		return
	}
	snap, err := s.jobs.snapshot(id)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.taskResponse(snap))
}

func (s *Server) handleTaskResult(w http.ResponseWriter, r *http.Request) {
	format := r.URL.Query().Get("response_format")
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "zip" {
		s.writeAPIError(w, invalidRequest("response_format must be json or zip", "response_format"))
		return
	}
	snap, err := s.jobs.snapshot(r.PathValue("task_id"))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	s.writeTaskResult(w, r, snap, format)
}

func (s *Server) handleFileParse(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	format := q.Get("response_format")
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "zip" {
		s.writeAPIError(w, invalidRequest("response_format must be json or zip", "response_format"))
		return
	}
	waitTimeout := s.opts.DefaultWaitTimeout
	if raw := q.Get("wait_timeout"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || time.Duration(n)*time.Second > s.opts.MaxWaitTimeout {
			s.writeAPIError(w, invalidRequest(fmt.Sprintf("wait_timeout must be between 1 and %d",
				int(s.opts.MaxWaitTimeout/time.Second)), "wait_timeout"))
			return
		}
		waitTimeout = time.Duration(n) * time.Second
	}
	sub, err := s.prepareSubmission(w, r, true)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	if format == "zip" && !containsString(sub.OutputFormats, "zip") {
		sub.OutputFormats = append(sub.OutputFormats, "zip")
	}
	snap, err := s.jobs.submit(sub.Files, sub.Tier, sub.OutputFormats)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	snap, err = s.jobs.wait(r.Context(), snap.ID, waitTimeout)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	if r.Context().Err() != nil {
		// The sync client is gone; stop the GPU work instead of finishing for
		// nobody. Async /tasks jobs are not canceled on poll disconnect.
		_, _ = s.jobs.cancel(snap.ID)
		return
	}
	s.writeTaskResult(w, r, snap, format)
}

// ---- submission ----

type submission struct {
	Files         []jobInputFile
	Tier          string
	OutputFormats []string
}

func (s *Server) prepareSubmission(w http.ResponseWriter, r *http.Request, sync bool) (*submission, error) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	params := r.URL.Query()
	if sync {
		params.Del("response_format")
		params.Del("wait_timeout")
	}
	switch mediaType {
	case "application/json":
		if len(params) > 0 {
			return nil, invalidRequest("JSON parse options must be supplied in the request body", "")
		}
		var body createJobRequest
		if err := s.decodeJSONBody(w, r, &body); err != nil {
			return nil, err
		}
		return s.submissionFromJSON(body)
	case "multipart/form-data":
		return s.submissionFromMultipart(r, params)
	case "application/octet-stream":
		return s.submissionFromRaw(r, params)
	default:
		return nil, newAPIError(http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_request",
			"Use application/json, multipart/form-data or application/octet-stream", "")
	}
}

func (s *Server) submissionFromJSON(body createJobRequest) (*submission, error) {
	if body.Callback != nil {
		return nil, invalidRequest("Webhook callbacks are not supported by this service", "callback")
	}
	if len(body.Files) == 0 || len(body.Files) > s.opts.MaxFilesPerJob {
		return nil, invalidRequest(fmt.Sprintf("files must contain between 1 and %d entries", s.opts.MaxFilesPerJob), "files")
	}
	tier, err := s.resolveTier(body.Tier)
	if err != nil {
		return nil, err
	}
	if err := s.validateOCRMode(body.OCRMode); err != nil {
		return nil, err
	}
	formats := body.OutputFormats
	if len(formats) == 0 {
		formats = []string{"markdown"}
	}
	if err := s.validateFormats(formats); err != nil {
		return nil, err
	}
	sub := &submission{Tier: tier, OutputFormats: formats}
	for i, entry := range body.Files {
		pageRange := ""
		if entry.PageRange != nil {
			norm, err := mineru.NormalizePageRange(*entry.PageRange)
			if err != nil {
				return nil, invalidRequest(err.Error(), fmt.Sprintf("files.%d.page_range", i))
			}
			pageRange = norm
		}
		f, err := s.resolveSource(entry.Source, pageRange, i)
		if err != nil {
			return nil, err
		}
		sub.Files = append(sub.Files, f)
	}
	return sub, nil
}

func (s *Server) submissionFromMultipart(r *http.Request, params url.Values) (*submission, error) {
	opts, err := s.parseUploadOptions(params)
	if err != nil {
		return nil, err
	}
	if opts.Filename != nil || opts.SHA256Sum != nil {
		return nil, invalidRequest("filename and sha256sum are only supported for raw uploads", "")
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, invalidRequest("invalid multipart form: "+err.Error(), "")
	}
	sub := &submission{Tier: opts.Tier, OutputFormats: opts.OutputFormats}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalidRequest("invalid multipart form: "+err.Error(), "")
		}
		if part.FormName() != "files" {
			_ = part.Close()
			return nil, invalidRequest("Supply one or more files fields", "files")
		}
		name := part.FileName()
		if name == "" {
			_ = part.Close()
			return nil, invalidRequest("Every files field must contain a named file", "files")
		}
		if len(sub.Files) >= s.opts.MaxFilesPerJob {
			_ = part.Close()
			return nil, invalidRequest(fmt.Sprintf("files must contain between 1 and %d entries", s.opts.MaxFilesPerJob), "files")
		}
		sha, n, err := s.store.PutSourceStream(part, s.opts.MaxFileBytes)
		_ = part.Close()
		if err != nil {
			if errors.Is(err, ErrTooLarge) {
				return nil, newAPIError(http.StatusRequestEntityTooLarge, "invalid_request_error",
					"file_too_large", "File exceeds 200 MiB", "")
			}
			return nil, invalidRequest("read multipart file: "+err.Error(), "files")
		}
		if n == 0 {
			return nil, invalidRequest("Empty files are not supported", "files")
		}
		fileID := s.store.AddSourceFile(name, sha, n).ID
		sub.Files = append(sub.Files, jobInputFile{
			FileID:       &fileID,
			Name:         name,
			PageRange:    opts.PageRange,
			SourceFileID: fileID,
			BlobSHA:      sha,
		})
	}
	if len(sub.Files) == 0 {
		return nil, invalidRequest("Supply one or more files fields", "files")
	}
	return sub, nil
}

func (s *Server) submissionFromRaw(r *http.Request, params url.Values) (*submission, error) {
	opts, err := s.parseUploadOptions(params)
	if err != nil {
		return nil, err
	}
	if opts.Filename == nil {
		return nil, invalidRequest("filename is required for raw uploads", "filename")
	}
	raw := r.Header.Get("Content-Length")
	if raw == "" {
		return nil, newAPIError(http.StatusLengthRequired, "invalid_request_error", "invalid_request",
			"Content-Length is required for raw uploads", "")
	}
	declared, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || declared <= 0 || declared > s.opts.MaxFileBytes {
		return nil, newAPIError(http.StatusRequestEntityTooLarge, "invalid_request_error",
			"file_too_large", "Invalid raw file size", "")
	}

	// Hash hit: do not read the request body; reuse the existing blob directly.
	if opts.SHA256Sum != nil {
		if size, ok := s.store.HasBlob(*opts.SHA256Sum); ok {
			if size != declared {
				return nil, invalidRequestCode("upload_size_mismatch", "Declared size does not match cached bytes", "")
			}
			fileID := s.store.AddSourceFile(*opts.Filename, *opts.SHA256Sum, size).ID
			return &submission{
				Files: []jobInputFile{{
					FileID: &fileID, Name: *opts.Filename, PageRange: opts.PageRange, SourceFileID: fileID,
					BlobSHA: *opts.SHA256Sum,
				}},
				Tier:          opts.Tier,
				OutputFormats: opts.OutputFormats,
			}, nil
		}
	}

	sha, n, err := s.store.PutSourceStream(r.Body, s.opts.MaxFileBytes)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return nil, newAPIError(http.StatusRequestEntityTooLarge, "invalid_request_error",
				"file_too_large", "File exceeds 200 MiB", "")
		}
		return nil, invalidRequest("read request body: "+err.Error(), "")
	}
	if n != declared {
		return nil, invalidRequestCode("upload_size_mismatch", "Declared size does not match uploaded bytes", "")
	}
	if opts.SHA256Sum != nil && sha != *opts.SHA256Sum {
		return nil, invalidRequestCode("file_hash_mismatch", "SHA-256 mismatch", "sha256sum")
	}
	fileID := s.store.AddSourceFile(*opts.Filename, sha, n).ID
	return &submission{
		Files: []jobInputFile{{
			FileID: &fileID, Name: *opts.Filename, PageRange: opts.PageRange, SourceFileID: fileID,
			BlobSHA: sha,
		}},
		Tier:          opts.Tier,
		OutputFormats: opts.OutputFormats,
	}, nil
}

type uploadOptions struct {
	Tier          string
	OCRMode       string
	PageRange     string
	OutputFormats []string
	Filename      *string
	SHA256Sum     *string
}

func (s *Server) parseUploadOptions(q url.Values) (uploadOptions, error) {
	allowed := map[string]bool{
		"tier": true, "ocr_mode": true, "page_range": true,
		"output_formats": true, "filename": true, "sha256sum": true,
	}
	for key := range q {
		if !allowed[key] {
			return uploadOptions{}, invalidRequest("unexpected query parameter: "+key, key)
		}
	}
	var opts uploadOptions
	tier := q.Get("tier")
	if q.Has("tier") && tier == "" {
		return uploadOptions{}, invalidRequest("tier must be one of flash, basic, standard, advanced", "tier")
	}
	resolved, err := s.resolveTier(&tier)
	if err != nil {
		return uploadOptions{}, err
	}
	opts.Tier = resolved

	opts.OCRMode = q.Get("ocr_mode")
	if opts.OCRMode == "" {
		opts.OCRMode = "auto"
	}
	if err := s.validateOCRMode(opts.OCRMode); err != nil {
		return uploadOptions{}, err
	}

	pageRange, err := mineru.NormalizePageRange(q.Get("page_range"))
	if err != nil {
		return uploadOptions{}, invalidRequest(err.Error(), "page_range")
	}
	opts.PageRange = pageRange

	opts.OutputFormats = q["output_formats"]
	if len(opts.OutputFormats) == 0 {
		opts.OutputFormats = []string{"markdown"}
	}
	if err := s.validateFormats(opts.OutputFormats); err != nil {
		return uploadOptions{}, err
	}

	if q.Has("filename") {
		name := q.Get("filename")
		if name == "" {
			return uploadOptions{}, invalidRequest("filename must not be empty", "filename")
		}
		opts.Filename = &name
	}
	if q.Has("sha256sum") {
		sha := q.Get("sha256sum")
		if !sha256Re.MatchString(sha) {
			return uploadOptions{}, invalidRequest("sha256sum must be 64 lowercase hex characters", "sha256sum")
		}
		opts.SHA256Sum = &sha
	}
	return opts, nil
}

func (s *Server) resolveTier(tier *string) (string, error) {
	if tier == nil || strings.TrimSpace(*tier) == "" {
		return defaultTier, nil
	}
	t := strings.ToLower(strings.TrimSpace(*tier))
	if _, ok := tiers[t]; !ok {
		return "", invalidRequest("tier must be one of flash, basic, standard, advanced", "tier")
	}
	return t, nil
}

func (s *Server) validateOCRMode(mode string) error {
	if mode == "" {
		return nil
	}
	if _, ok := ocrModes[mode]; !ok {
		return invalidRequest("ocr_mode must be one of auto, txt, ocr", "ocr_mode")
	}
	return nil
}

func (s *Server) validateFormats(formats []string) error {
	for _, f := range formats {
		switch f {
		case "html", "latex", "docx":
			return newAPIError(http.StatusForbidden, "permission_error", "feature_requires_api_key",
				fmt.Sprintf("Output format '%s' requires an API key", f), "")
		}
		if _, ok := localOutputFormatSet[f]; !ok {
			return invalidRequestCode("unsupported_output_format", "Unknown output format: "+f, "output_formats")
		}
	}
	return nil
}

func (s *Server) resolveSource(src fileSource, pageRange string, index int) (jobInputFile, error) {
	param := fmt.Sprintf("files.%d.source", index)
	switch src.Type {
	case "file_id":
		rec, ok := s.store.fileLookup(src.FileID)
		if !ok {
			return jobInputFile{}, notFound("file_not_found", "File "+src.FileID+" not found")
		}
		id := rec.ID
		return jobInputFile{FileID: &id, Name: rec.Filename, PageRange: pageRange, SourceFileID: id}, nil
	case "inline":
		data, err := base64.StdEncoding.Strict().DecodeString(src.Data)
		if err != nil {
			return jobInputFile{}, invalidRequestCode("invalid_request", "inline source data must be valid base64", param)
		}
		if len(data) == 0 {
			return jobInputFile{}, invalidRequest("Empty files are not supported", param)
		}
		if int64(len(data)) > s.opts.MaxInlineBytes {
			return jobInputFile{}, invalidRequest(
				fmt.Sprintf("inline source exceeds max_inline_bytes (%d)", s.opts.MaxInlineBytes), param)
		}
		sha, err := s.store.PutSourceBytes(data)
		if err != nil {
			return jobInputFile{}, err
		}
		return jobInputFile{Name: src.Name, PageRange: pageRange, BlobSHA: sha}, nil
	case "url":
		u, err := url.Parse(src.URL)
		if err != nil || u.Host == "" {
			return jobInputFile{}, invalidRequest("url source must use http or https", param)
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
		case "http":
			if !s.opts.AllowHTTPSource {
				return jobInputFile{}, invalidRequestCode("unsupported_source",
					"url source must use https unless --allow-http-source is enabled", param)
			}
		default:
			return jobInputFile{}, invalidRequestCode("unsupported_source",
				"url source must use http or https", param)
		}
		name := path.Base(u.Path)
		if name == "." || name == "/" || name == "" {
			name = "unknown"
		}
		return jobInputFile{Name: name, PageRange: pageRange, URL: src.URL}, nil
	case "local":
		if !s.opts.AllowLocalSource {
			return jobInputFile{}, invalidRequestCode("unsupported_source",
				"local source is disabled; enable --allow-local-source", param)
		}
		return jobInputFile{Name: filepath.Base(src.Path), PageRange: pageRange, LocalPath: src.Path}, nil
	}
	return jobInputFile{}, invalidRequest("unsupported source type", param)
}

// ---- task result rendering ----

func (s *Server) writeTaskResult(w http.ResponseWriter, r *http.Request, snap jobSnapshot, format string) {
	status := snap.Fields.Status
	if !isTerminal(status) {
		writeJSON(w, http.StatusAccepted, s.taskResponse(snap))
		return
	}
	if status == jobFailed || status == jobCanceled {
		writeJSON(w, http.StatusConflict, s.taskResponse(snap))
		return
	}
	if format == "zip" {
		s.writeTaskZip(w, snap)
		return
	}
	resp := s.taskResponse(snap)
	result := taskResultResponse{
		TaskID:          resp.TaskID,
		StatusURL:       resp.StatusURL,
		ResultURL:       resp.ResultURL,
		jobStatusFields: resp.jobStatusFields,
		Files:           make([]taskFileContent, 0, len(snap.Fields.Files)),
	}
	result.Links = resp.Links
	for _, f := range snap.Fields.Files {
		content := map[string]any{}
		if f.Status == fileCompleted {
			for _, name := range []string{"markdown", "middle_json", "structured_content"} {
				if !containsString(snap.Fields.OutputFormats, name) {
					continue
				}
				ref := outputRefByName(f.OutputFiles, name)
				if ref == nil {
					s.writeAPIError(w, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
						name+" output is missing", ""))
					return
				}
				data, err := s.store.ReadFileContent(ref.FileID)
				if err != nil {
					s.writeAPIError(w, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
						name+" output is missing", ""))
					return
				}
				if name == "markdown" {
					content[name] = string(data)
					continue
				}
				var v any
				if err := json.Unmarshal(data, &v); err != nil {
					s.writeAPIError(w, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
						name+" output is not valid JSON", ""))
					return
				}
				content[name] = v
			}
		}
		result.Files = append(result.Files, taskFileContent{jobFileResult: f, Content: content})
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) writeTaskZip(w http.ResponseWriter, snap jobSnapshot) {
	if !containsString(snap.Fields.OutputFormats, "zip") {
		s.writeAPIError(w, invalidRequestCode("unsupported_output_format",
			"Request zip in output_formats when submitting the task", ""))
		return
	}
	var archives []zipArchive
	for i, f := range snap.Fields.Files {
		if f.Status != fileCompleted {
			continue
		}
		ref := outputRefByName(f.OutputFiles, "zip")
		if ref == nil {
			s.writeAPIError(w, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
				"ZIP output is missing", ""))
			return
		}
		data, err := s.store.ReadFileContent(ref.FileID)
		if err != nil {
			s.writeAPIError(w, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
				"ZIP output is missing", ""))
			return
		}
		archives = append(archives, zipArchive{index: i, data: data})
	}
	if len(snap.Fields.Files) == 1 {
		if len(archives) == 0 {
			s.writeAPIError(w, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
				"ZIP output is missing", ""))
			return
		}
		s.writeZip(w, snap, archives[0].data)
		return
	}
	manifest, err := json.Marshal(s.taskResponse(snap))
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	data, err := combineArchives(archives, manifest)
	if err != nil {
		s.writeAPIError(w, newAPIError(http.StatusBadGateway, "api_error", "invalid_response", err.Error(), ""))
		return
	}
	s.writeZip(w, snap, data)
}

func (s *Server) writeZip(w http.ResponseWriter, snap jobSnapshot, data []byte) {
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.zip"`, snap.ID))
	w.Header().Set("X-MinerU-Task-Id", snap.ID)
	w.Header().Set("X-MinerU-Task-Status", snap.Fields.Status)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type zipArchive struct {
	index int
	data  []byte
}

func combineArchives(archives []zipArchive, manifest []byte) ([]byte, error) {
	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)
	mw, err := zw.Create("manifest.json")
	if err != nil {
		return nil, err
	}
	if _, err := mw.Write(manifest); err != nil {
		return nil, err
	}
	for _, a := range archives {
		zr, err := zip.NewReader(bytes.NewReader(a.data), int64(len(a.data)))
		if err != nil {
			return nil, fmt.Errorf("invalid ZIP member: %w", err)
		}
		for _, info := range zr.File {
			if !safeZipName(info.Name) {
				return nil, errors.New("Invalid ZIP member path")
			}
			rc, err := info.Open()
			if err != nil {
				return nil, err
			}
			dst, err := zw.Create(fmt.Sprintf("%04d/%s", a.index+1, info.Name))
			if err != nil {
				_ = rc.Close()
				return nil, err
			}
			if _, err := io.Copy(dst, rc); err != nil {
				_ = rc.Close()
				return nil, err
			}
			_ = rc.Close()
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func safeZipName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

func outputRefByName(o *outputFiles, name string) *outputFileRef {
	if o == nil {
		return nil
	}
	switch name {
	case "markdown":
		return o.Markdown
	case "middle_json":
		return o.MiddleJSON
	case "structured_content":
		return o.StructuredContent
	case "zip":
		return o.Zip
	}
	return nil
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// ---- JSON helpers ----

func (s *Server) decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, s.opts.MaxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return mapDecodeError(err)
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return invalidRequest("request body must contain a single JSON object", "")
	}
	return nil
}

func mapDecodeError(err error) error {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return newAPIError(http.StatusRequestEntityTooLarge, "invalid_request_error", "file_too_large",
			"Request body too large", "")
	}
	var ve *validationError
	if errors.As(err, &ve) {
		return invalidRequest(ve.message, ve.param)
	}
	if errors.Is(err, io.EOF) {
		return invalidRequest("request body is required", "")
	}
	return invalidRequest(err.Error(), "")
}
