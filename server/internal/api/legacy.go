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
	"strconv"
	"strings"
	"time"

	"mineru/server/internal/mineru"
)

// MinerU 3.x-compatible synchronous parse endpoint (POST /file_parse).
//
// The request is multipart/form-data: files may repeat, and the rest are scalar form fields
// (return_md=true etc.). The response matches the 3.x legacy envelope:
//
//	{task_id, status, backend, file_names, created_at, started_at,
//	 completed_at, error, status_url, result_url, version, results}
//
// where results is keyed by the filename stem with the extension removed.
const (
	legacyDefaultEndPageID = 99999
)

// legacyTimeLayout aligns with the legacy response time format (microseconds + explicit UTC offset).
const legacyTimeLayout = "2006-01-02T15:04:05.000000+00:00"

type legacyParseResponse struct {
	TaskID      string                      `json:"task_id"`
	Status      string                      `json:"status"`
	Backend     string                      `json:"backend"`
	FileNames   []string                    `json:"file_names"`
	CreatedAt   string                      `json:"created_at"`
	StartedAt   *string                     `json:"started_at"`
	CompletedAt *string                     `json:"completed_at"`
	Error       *ErrorDetail                `json:"error"`
	StatusURL   string                      `json:"status_url"`
	ResultURL   string                      `json:"result_url"`
	Version     string                      `json:"version"`
	Results     map[string]legacyFileResult `json:"results"`
}

type legacyFileResult struct {
	MDContent  *string           `json:"md_content,omitempty"`
	MiddleJSON any               `json:"middle_json,omitempty"`
	Images     map[string]string `json:"images,omitempty"`
}

type legacyRequest struct {
	Files        []jobInputFile
	Formats      []string
	ReturnMD     bool
	ReturnMiddle bool
	ReturnImages bool
	Zip          bool
}

type legacyUpload struct {
	name string
	sha  string
	size int64
}

// handleLegacyFileParse implements MinerU 3.x's synchronous /file_parse.
func (s *Server) handleLegacyFileParse(w http.ResponseWriter, r *http.Request) {
	req, err := s.parseLegacyRequest(r)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	snap, err := s.jobs.submit(req.Files, defaultTier, req.Formats)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	snap, err = s.jobs.wait(r.Context(), snap.ID, s.opts.LegacyWaitTimeout)
	if err != nil {
		s.writeAPIError(w, err)
		return
	}
	if r.Context().Err() != nil {
		// Old sync clients time out or disconnect; don't keep parsing for them.
		_, _ = s.jobs.cancel(snap.ID)
		return
	}
	s.writeLegacyResponse(w, r, snap, req)
}

// parseLegacyRequest streams the multipart body: files are written directly to blob storage, scalar fields
// are collected into url.Values. Unknown scalar fields are ignored just like 3.x.
func (s *Server) parseLegacyRequest(r *http.Request) (*legacyRequest, error) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" {
		return nil, newAPIError(http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_request",
			"Use multipart/form-data with one or more files fields", "")
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, invalidRequest("invalid multipart form: "+err.Error(), "")
	}

	values := url.Values{}
	var uploads []legacyUpload
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, invalidRequest("invalid multipart form: "+err.Error(), "")
		}
		name := part.FormName()
		filename := part.FileName()
		if filename == "" {
			// scalar form field (return_md, start_page_id, etc.).
			data, err := io.ReadAll(io.LimitReader(part, s.opts.MaxFormFieldBytes+1))
			_ = part.Close()
			if err != nil {
				return nil, invalidRequest("read form field "+name+": "+err.Error(), name)
			}
			if int64(len(data)) > s.opts.MaxFormFieldBytes {
				return nil, invalidRequest("form field is too large", name)
			}
			if name == "files" {
				return nil, invalidRequest("Every files field must contain a named file", "files")
			}
			if name != "" {
				values.Add(name, string(data))
			}
			continue
		}
		if name != "files" {
			_ = part.Close()
			return nil, invalidRequest("Supply one or more files fields", "files")
		}
		if len(uploads) >= s.opts.MaxFilesPerJob {
			_ = part.Close()
			return nil, invalidRequest(fmt.Sprintf("files must contain between 1 and %d entries", s.opts.MaxFilesPerJob), "files")
		}
		sha, n, err := s.store.PutSourceStream(part, s.opts.MaxFileBytes)
		_ = part.Close()
		if err != nil {
			if errors.Is(err, ErrTooLarge) {
				return nil, newAPIError(http.StatusRequestEntityTooLarge, "invalid_request_error",
					"file_too_large", fmt.Sprintf("File exceeds %d bytes", s.opts.MaxFileBytes), "files")
			}
			return nil, invalidRequest("read multipart file: "+err.Error(), "files")
		}
		if n == 0 {
			return nil, invalidRequest("Empty files are not supported", "files")
		}
		uploads = append(uploads, legacyUpload{name: filename, sha: sha, size: n})
	}
	if len(uploads) == 0 {
		return nil, invalidRequest("Supply one or more files fields", "files")
	}

	// This service does not generate upstream 3.x's return_content_list / return_model_output.
	// They are only boolean-validated and then accepted (consistent with 3.x ignoring unknown fields), avoiding
	// existing clients failing entirely for passing one extra option; the response omits the corresponding keys.
	contentList, err := legacyFormBool(values, "return_content_list", false)
	if err != nil {
		return nil, err
	}
	modelOutput, err := legacyFormBool(values, "return_model_output", false)
	if err != nil {
		return nil, err
	}
	for _, opt := range []struct {
		name string
		on   bool
	}{{"return_content_list", contentList}, {"return_model_output", modelOutput}} {
		if opt.on {
			s.log.Warn("legacy option accepted but not emitted", "option", opt.name)
		}
	}
	returnMD, err := legacyFormBool(values, "return_md", true)
	if err != nil {
		return nil, err
	}
	returnMiddle, err := legacyFormBool(values, "return_middle_json", false)
	if err != nil {
		return nil, err
	}
	returnImages, err := legacyFormBool(values, "return_images", false)
	if err != nil {
		return nil, err
	}
	zipOut, err := legacyFormBool(values, "response_format_zip", false)
	if err != nil {
		return nil, err
	}

	maxPageID := s.opts.LegacyMaxPageID
	if maxPageID <= 0 {
		maxPageID = legacyDefaultEndPageID
	}
	start, err := legacyFormInt(values, "start_page_id", 0)
	if err != nil {
		return nil, err
	}
	// When end_page_id is not provided it is treated as "through the last page" (config may tighten the upper bound).
	end, err := legacyFormInt(values, "end_page_id", maxPageID)
	if err != nil {
		return nil, err
	}
	if start < 0 || start > maxPageID {
		return nil, invalidRequest(fmt.Sprintf("start_page_id must be between 0 and %d", maxPageID), "start_page_id")
	}
	if end < 0 || end > maxPageID {
		return nil, invalidRequest(fmt.Sprintf("end_page_id must be between 0 and %d", maxPageID), "end_page_id")
	}
	if start > end {
		return nil, invalidRequest("start_page_id must be less than or equal to end_page_id", "start_page_id")
	}
	pageRange, err := legacyPageRange(start, end, maxPageID)
	if err != nil {
		return nil, err
	}

	req := &legacyRequest{
		ReturnMD:     returnMD,
		ReturnMiddle: returnMiddle,
		ReturnImages: returnImages,
		Zip:          zipOut,
		Formats:      make([]string, 0, 4),
	}
	if returnMD {
		req.Formats = append(req.Formats, "markdown")
	}
	if returnMiddle {
		req.Formats = append(req.Formats, "middle_json")
	}
	if zipOut {
		req.Formats = append(req.Formats, "zip")
	}
	if returnImages && !zipOut {
		// Image assets are stored with the self-contained zip output and extracted for base64 encoding when responding.
		req.Formats = append(req.Formats, "zip")
	}
	for _, u := range uploads {
		req.Files = append(req.Files, jobInputFile{
			Name:      u.name,
			PageRange: pageRange,
			BlobSHA:   u.sha,
		})
	}
	return req, nil
}

// legacyPageRange converts the 0-based, inclusive start/end_page_id into the internal page range.
// When end takes the default sentinel value 99999, it means "through the last page".
func legacyPageRange(start, end, maxPageID int) (string, error) {
	if start == 0 && end >= maxPageID {
		return "", nil
	}
	if end >= maxPageID {
		return strconv.Itoa(start+1) + "-", nil
	}
	norm, err := mineru.NormalizePageRange(fmt.Sprintf("%d-%d", start+1, end+1))
	if err != nil {
		return "", invalidRequest(err.Error(), "start_page_id")
	}
	return norm, nil
}

func legacyFormBool(v url.Values, key string, def bool) (bool, error) {
	if !v.Has(key) {
		return def, nil
	}
	switch strings.ToLower(strings.TrimSpace(v.Get(key))) {
	case "":
		return def, nil
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, invalidRequest(key+" must be true or false", key)
}

func legacyFormInt(v url.Values, key string, def int) (int, error) {
	if !v.Has(key) {
		return def, nil
	}
	raw := strings.TrimSpace(v.Get(key))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, invalidRequest(key+" must be an integer", key)
	}
	return n, nil
}

// writeLegacyResponse renders a job snapshot into the legacy envelope. When parsing fails, file-level errors are
// aggregated into the top-level error field (partial also emits it, so exceptions are not silently swallowed).
func (s *Server) writeLegacyResponse(w http.ResponseWriter, r *http.Request, snap jobSnapshot, req *legacyRequest) {
	envelope := s.legacyEnvelope(r, snap)
	if !isTerminal(snap.Fields.Status) {
		writeJSON(w, http.StatusAccepted, envelope)
		return
	}
	if snap.Fields.Status == jobFailed || snap.Fields.Status == jobCanceled {
		envelope.Error = legacyFirstError(snap)
		s.writeLegacyFailure(w, snap, envelope)
		return
	}
	if snap.Fields.Status == jobPartial {
		// partial: return the successful files' results while writing the failure reason into error.
		envelope.Error = legacyFirstError(snap)
	}
	if req.Zip {
		s.writeTaskZip(w, snap)
		return
	}
	if err := s.fillLegacyResults(envelope, snap, req); err != nil {
		s.writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, envelope)
}

func (s *Server) writeLegacyFailure(w http.ResponseWriter, snap jobSnapshot, envelope legacyParseResponse) {
	status := http.StatusInternalServerError
	if snap.Fields.Status == jobCanceled {
		status = http.StatusConflict
	}
	writeJSON(w, status, envelope)
}

func (s *Server) legacyEnvelope(r *http.Request, snap jobSnapshot) legacyParseResponse {
	base := requestBaseURL(r) + "/tasks/" + snap.ID
	envelope := legacyParseResponse{
		TaskID:    snap.ID,
		Status:    legacyStatus(snap),
		Backend:   s.legacyBackend(),
		FileNames: legacyFileNames(snap),
		CreatedAt: legacyTime(snap.CreatedAt),
		StatusURL: base,
		ResultURL: base + "/result",
		Version:   Version,
		Results:   map[string]legacyFileResult{},
	}
	if snap.StartedAt != nil {
		v := legacyTime(*snap.StartedAt)
		envelope.StartedAt = &v
	}
	if snap.FinishedAt != nil {
		v := legacyTime(*snap.FinishedAt)
		envelope.CompletedAt = &v
	}
	return envelope
}

func (s *Server) fillLegacyResults(envelope legacyParseResponse, snap jobSnapshot, req *legacyRequest) error {
	for _, f := range snap.Fields.Files {
		if f.Status != fileCompleted {
			continue
		}
		entry := legacyFileResult{}
		if req.ReturnMD {
			data, err := s.readOutput(f, "markdown")
			if err != nil {
				return err
			}
			md := string(data)
			entry.MDContent = &md
		}
		if req.ReturnMiddle {
			data, err := s.readOutput(f, "middle_json")
			if err != nil {
				return err
			}
			var v any
			if err := json.Unmarshal(data, &v); err != nil {
				return newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
					"middle_json output is not valid JSON", "")
			}
			entry.MiddleJSON = v
		}
		if req.ReturnImages {
			imgs, err := s.legacyImages(f)
			if err != nil {
				return err
			}
			entry.Images = imgs
		}
		envelope.Results[legacyFileStem(f.Name)] = entry
	}
	return nil
}

// legacyImages extracts assets under images/ from the file's self-contained zip output, keyed by the filename
// referenced in markdown (without directory) with base64-encoded content as the value, aligning with 3.x's
// results.<stem>.images.
func (s *Server) legacyImages(f jobFileResult) (map[string]string, error) {
	ref := outputRefByName(f.OutputFiles, "zip")
	if ref == nil {
		return nil, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
			fmt.Sprintf("images output is missing for %s", f.Name), "")
	}
	data, err := s.store.ReadFileContent(ref.FileID)
	if err != nil {
		return nil, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
			fmt.Sprintf("images output is missing for %s: %v", f.Name, err), "")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
			"images output is not a valid zip for "+f.Name, "")
	}
	out := make(map[string]string)
	for _, zf := range zr.File {
		name, ok := strings.CutPrefix(zf.Name, "images/")
		if !ok || name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
				fmt.Sprintf("read image %s for %s: %v", name, f.Name, err), "")
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return nil, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
				fmt.Sprintf("read image %s for %s: %v", name, f.Name, err), "")
		}
		out[name] = base64.StdEncoding.EncodeToString(b)
	}
	return out, nil
}

func (s *Server) readOutput(f jobFileResult, name string) ([]byte, error) {
	ref := outputRefByName(f.OutputFiles, name)
	if ref == nil {
		return nil, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
			fmt.Sprintf("%s output is missing for %s", name, f.Name), "")
	}
	data, err := s.store.ReadFileContent(ref.FileID)
	if err != nil {
		return nil, newAPIError(http.StatusBadGateway, "api_error", "invalid_response",
			fmt.Sprintf("%s output is missing for %s: %v", name, f.Name, err), "")
	}
	return data, nil
}

func (s *Server) legacyBackend() string {
	if s.opts.LegacyBackend != "" {
		return s.opts.LegacyBackend
	}
	return "vlm-llama-cpp"
}

func legacyStatus(snap jobSnapshot) string {
	switch snap.Fields.Status {
	case jobCompleted, jobPartial:
		return jobCompleted
	case jobFailed:
		return jobFailed
	case jobCanceled:
		return jobCanceled
	}
	return snap.Fields.Status
}

func legacyFileNames(snap jobSnapshot) []string {
	names := make([]string, 0, len(snap.Fields.Files))
	for _, f := range snap.Fields.Files {
		names = append(names, legacyFileStem(f.Name))
	}
	return names
}

// legacyFirstError returns the first file error (with filename) for the legacy envelope's error field.
func legacyFirstError(snap jobSnapshot) *ErrorDetail {
	return snap.Fields.Error
}

// legacyFileStem reproduces pathlib.Path(name).stem: remove the directory and the final extension.
func legacyFileStem(name string) string {
	base := name
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	base = path.Base(base)
	ext := path.Ext(base)
	if ext == "" || ext == base {
		return base
	}
	return strings.TrimSuffix(base, ext)
}

func legacyTime(t time.Time) string { return t.UTC().Format(legacyTimeLayout) }
