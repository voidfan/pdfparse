// Package api implements the MinerU V1 HTTP API (route and request/response
// parameters consistent with mineru-kit api-server): uploads / files / parse jobs / tasks / file_parse /
// health / models / tiers / usage.
//
// The synchronous entry POST /v1/file_parse and the asynchronous entry POST /v1/tasks share the same job
// storage: task_id is job_id, and they can be queried interchangeably.
package api

import (
	"encoding/json"
	"time"
)

// Version is the service's external MinerU compatibility version number (/v1/health, virtual model id).
const Version = "4.0.0"

// Job and file statuses.
const (
	jobQueued    = "queued"
	jobRunning   = "running"
	jobCompleted = "completed"
	jobPartial   = "partial"
	jobFailed    = "failed"
	jobCanceled  = "canceled"

	fileQueued    = "queued"
	fileRunning   = "running"
	fileCompleted = "completed"
	fileFailed    = "failed"

	uploadPending   = "pending"
	uploadCompleted = "completed"
	uploadCancelled = "cancelled"
	uploadExpired   = "expired"
)

// Access level (this service has no API Key, so it is always anonymous).
const accessAnonymous = "anonymous"

// Output formats of the local parse service (MinerU _LOCAL_PARSE_OUTPUT_FORMATS).
var localOutputFormats = []string{"markdown", "middle_json", "structured_content", "zip"}

var localOutputFormatSet = map[string]struct{}{
	"markdown": {}, "middle_json": {}, "structured_content": {}, "zip": {},
}

var tiers = map[string]struct{}{
	"flash": {}, "basic": {}, "standard": {}, "advanced": {},
}

var ocrModes = map[string]struct{}{
	"auto": {}, "txt": {}, "ocr": {},
}

// ErrorDetail aligns with MinerU's ErrorDetail (code/param may be null).
type ErrorDetail struct {
	Type    string  `json:"type"`
	Code    *string `json:"code"`
	Message string  `json:"message"`
	Param   *string `json:"param"`
}

type errorEnvelope struct {
	Error ErrorDetail `json:"error"`
}

func strPtr(s string) *string { return &s }

func detail(typ, code, message string, param string) ErrorDetail {
	d := ErrorDetail{Type: typ, Message: message}
	if code != "" {
		d.Code = strPtr(code)
	}
	if param != "" {
		d.Param = strPtr(param)
	}
	return d
}

// ---- requests ----

type createUploadRequest struct {
	Filename     string        `json:"filename"`
	Bytes        int64         `json:"bytes"`
	MimeType     string        `json:"mime_type"`
	Purpose      string        `json:"purpose"`
	SHA256Sum    *string       `json:"sha256sum"`
	ExpiresAfter *expiresAfter `json:"expires_after"`
}

type expiresAfter struct {
	Anchor  string `json:"anchor"`
	Seconds int64  `json:"seconds"`
}

type completeUploadRequest struct {
	SHA256Sum *string `json:"sha256sum"`
}

type createJobRequest struct {
	Files         []jobFileEntry  `json:"files"`
	Tier          *string         `json:"tier"`
	OCRMode       string          `json:"ocr_mode"`
	OutputFormats []string        `json:"output_formats"`
	Callback      *callbackConfig `json:"callback"`
}

type callbackConfig struct {
	URL    string  `json:"url"`
	Secret *string `json:"secret"`
}

type jobFileEntry struct {
	Source    fileSource `json:"source"`
	PageRange *string    `json:"page_range"`
}

// fileSource is a discriminated union (type: file_id|url|inline|local). UnmarshalJSON
// validates the field set by type, staying close to Pydantic's extra="forbid" behavior.
type fileSource struct {
	Type   string
	FileID string
	URL    string
	Name   string
	Data   string
	Path   string
}

func (s *fileSource) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var typ string
	if err := json.Unmarshal(raw["type"], &typ); err != nil || typ == "" {
		return &validationError{param: "source.type", message: "source type is required"}
	}
	allowed := map[string]map[string]bool{
		"file_id": {"type": true, "file_id": true},
		"url":     {"type": true, "url": true},
		"inline":  {"type": true, "name": true, "data": true},
		"local":   {"type": true, "path": true},
	}
	keys, ok := allowed[typ]
	if !ok {
		return &validationError{param: "source.type", message: "unsupported source type: " + typ}
	}
	for k := range raw {
		if !keys[k] {
			return &validationError{param: "source." + k, message: "unexpected field for source type " + typ}
		}
	}
	s.Type = typ
	switch typ {
	case "file_id":
		if err := json.Unmarshal(raw["file_id"], &s.FileID); err != nil || s.FileID == "" {
			return &validationError{param: "source.file_id", message: "file_id is required"}
		}
	case "url":
		if err := json.Unmarshal(raw["url"], &s.URL); err != nil || s.URL == "" {
			return &validationError{param: "source.url", message: "url is required"}
		}
	case "inline":
		if err := json.Unmarshal(raw["name"], &s.Name); err != nil || s.Name == "" {
			return &validationError{param: "source.name", message: "name is required"}
		}
		if err := json.Unmarshal(raw["data"], &s.Data); err != nil || s.Data == "" {
			return &validationError{param: "source.data", message: "data is required"}
		}
	case "local":
		if err := json.Unmarshal(raw["path"], &s.Path); err != nil || s.Path == "" {
			return &validationError{param: "source.path", message: "path is required"}
		}
	}
	return nil
}

// validationError is a structural validation error from the JSON decoding stage.
type validationError struct {
	param   string
	message string
}

func (e *validationError) Error() string { return e.message }

// ---- responses: uploads / files ----

type uploadResponse struct {
	ID            string            `json:"id"`
	Object        string            `json:"object"`
	Bytes         int64             `json:"bytes"`
	CreatedAt     int64             `json:"created_at"`
	ExpiresAt     int64             `json:"expires_at"`
	Filename      string            `json:"filename"`
	Purpose       string            `json:"purpose"`
	MimeType      string            `json:"mime_type"`
	SHA256Sum     *string           `json:"sha256sum"`
	Status        string            `json:"status"`
	UploadURL     *string           `json:"upload_url"`
	UploadMethod  *string           `json:"upload_method"`
	UploadHeaders map[string]string `json:"upload_headers"`
	File          *fileObject       `json:"file"`
}

type fileObject struct {
	ID        string  `json:"id"`
	Object    string  `json:"object"`
	Bytes     int64   `json:"bytes"`
	CreatedAt int64   `json:"created_at"`
	ExpiresAt *int64  `json:"expires_at"`
	Filename  string  `json:"filename"`
	Purpose   string  `json:"purpose"`
	SHA256Sum *string `json:"sha256sum"`
}

type fileListResponse struct {
	Object  string       `json:"object"`
	Data    []fileObject `json:"data"`
	FirstID *string      `json:"first_id"`
	LastID  *string      `json:"last_id"`
	HasMore bool         `json:"has_more"`
}

type fileDeletionResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Deleted bool   `json:"deleted"`
}

// ---- responses: jobs / tasks ----

type jobLinks struct {
	Self   string `json:"self"`
	Cancel string `json:"cancel"`
}

type jobProgress struct {
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
	Total     int `json:"total"`
}

type fileParseInfo struct {
	ModelUsed     *string `json:"model_used"`
	DurationMS    *int64  `json:"duration_ms"`
	ParserVersion *string `json:"parser_version"`
}

type outputFileRef struct {
	FileID string `json:"file_id"`
	Bytes  int64  `json:"bytes"`
}

type outputFiles struct {
	Markdown          *outputFileRef `json:"markdown"`
	MiddleJSON        *outputFileRef `json:"middle_json"`
	StructuredContent *outputFileRef `json:"structured_content"`
	HTML              *outputFileRef `json:"html"`
	LaTeX             *outputFileRef `json:"latex"`
	Docx              *outputFileRef `json:"docx"`
	Zip               *outputFileRef `json:"zip"`
}

type jobFileResult struct {
	FileID      *string        `json:"file_id"`
	Name        string         `json:"name"`
	PageRange   string         `json:"page_range"`
	Status      string         `json:"status"`
	Parse       *fileParseInfo `json:"parse"`
	OutputFiles *outputFiles   `json:"output_files"`
	Error       *ErrorDetail   `json:"error"`
}

// jobStatusFields are the fields shared by job and task responses.
type jobStatusFields struct {
	Status        string          `json:"status"`
	CreatedAt     string          `json:"created_at"`
	StartedAt     *string         `json:"started_at"`
	FinishedAt    *string         `json:"finished_at"`
	Tier          string          `json:"tier"`
	OutputFormats []string        `json:"output_formats"`
	AccessLevel   string          `json:"access_level"`
	Progress      *jobProgress    `json:"progress"`
	Files         []jobFileResult `json:"files"`
	Links         jobLinks        `json:"links"`
	// Error aggregates the first file-level failure (helps callers read the cause directly when the job fails).
	Error *ErrorDetail `json:"error,omitempty"`
}

type jobAsyncResponse struct {
	JobID string `json:"job_id"`
	jobStatusFields
}

type taskStatusResponse struct {
	TaskID    string `json:"task_id"`
	StatusURL string `json:"status_url"`
	ResultURL string `json:"result_url"`
	jobStatusFields
}

// taskFileContent inlines markdown/JSON content on the file result.
type taskFileContent struct {
	jobFileResult
	Content map[string]any `json:"content"`
}

type taskResultResponse struct {
	TaskID    string `json:"task_id"`
	StatusURL string `json:"status_url"`
	ResultURL string `json:"result_url"`
	jobStatusFields
	Files []taskFileContent `json:"files"`
}

type jobListItem struct {
	JobID     string `json:"job_id"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	FileCount int    `json:"file_count"`
}

type jobListResponse struct {
	Object  string        `json:"object"`
	Data    []jobListItem `json:"data"`
	FirstID *string       `json:"first_id"`
	LastID  *string       `json:"last_id"`
	HasMore bool          `json:"has_more"`
}

type jobCancelResponse struct {
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	CanceledAt string `json:"canceled_at"`
}

// ---- responses: health / models / tiers / usage ----

type healthFeatures struct {
	Webhook       bool     `json:"webhook"`
	OutputFormats []string `json:"output_formats"`
	Sources       []string `json:"sources"`
}

type healthResponse struct {
	Status   string         `json:"status"`
	Version  string         `json:"version"`
	Features healthFeatures `json:"features"`
}

type modelInfo struct {
	ID          string `json:"id"`
	Object      string `json:"object"`
	Created     int64  `json:"created"`
	OwnedBy     string `json:"owned_by"`
	Description string `json:"description"`
}

type modelListResponse struct {
	Object string      `json:"object"`
	Data   []modelInfo `json:"data"`
}

type tierInfo struct {
	ID           string  `json:"id"`
	Description  string  `json:"description"`
	CurrentModel *string `json:"current_model"`
}

type tierListResponse struct {
	Object string     `json:"object"`
	Data   []tierInfo `json:"data"`
}

type usageBillingPeriod struct {
	Start string  `json:"start"`
	End   *string `json:"end"`
}

type usageCurrent struct {
	PagesProcessed int64 `json:"pages_processed"`
	FilesProcessed int64 `json:"files_processed"`
	JobsCreated    int64 `json:"jobs_created"`
}

type usageLimits struct {
	MaxPagesPerFile      int   `json:"max_pages_per_file"`
	MaxFileSizeBytes     int64 `json:"max_file_size_bytes"`
	MaxFilesPerJob       int   `json:"max_files_per_job"`
	MaxConcurrentJobs    int   `json:"max_concurrent_jobs"`
	MaxFileRetentionDays *int  `json:"max_file_retention_days"`
}

type usageResponse struct {
	Object        string             `json:"object"`
	AccessLevel   string             `json:"access_level"`
	BillingPeriod usageBillingPeriod `json:"billing_period"`
	Current       usageCurrent       `json:"current"`
	Limits        usageLimits        `json:"limits"`
}

// isoTime formats a MinerU timestamp (ISO-8601 UTC, second precision).
func isoTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }
