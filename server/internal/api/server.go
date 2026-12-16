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

// Parser 执行一次解析（pipeline.Service 满足）。
type Parser interface {
	Parse(ctx context.Context, filename string, data []byte, opts pipeline.ParseOptions) (*result.Document, error)
}

// Options 配置 V1 API 服务。
type Options struct {
	// Pipeline 执行实际解析（必填）。
	Pipeline Parser
	// Probe 探测推理后端可用性；返回错误时 /health 返回 503。
	Probe func() error
	// StoreRoot 是 blob/上传临时目录；空则使用进程临时目录（关闭时删除）。
	StoreRoot string
	// Retention 是文件/任务保留时长，默认 24h。
	Retention time.Duration
	// MaxFileBytes 是单文件上限，默认 200 MiB。
	MaxFileBytes int64
	// MaxFilesPerJob 是单任务文件数上限，默认 100。
	MaxFilesPerJob int
	// MaxConcurrentJobs 是同时运行的任务数上限，默认 1。
	MaxConcurrentJobs int
	// MaxQueuedJobs 是排队+运行任务数上限；达到上限后新任务返回 429。
	MaxQueuedJobs int
	// JobTimeout 是单个任务的执行超时（从真正开始运行后计时）；0 使用默认 60m。
	JobTimeout time.Duration
	// QueueTimeout 是任务在队列中的最大等待时间；0 使用默认 2h。
	QueueTimeout time.Duration
	// MaxInlineBytes 是 inline 源解码后的上限，默认 1 MiB。
	MaxInlineBytes int64
	// MaxJSONBodyBytes 是 JSON 请求体上限，默认 256 MiB。
	MaxJSONBodyBytes int64
	// MaxPagesPerFile 仅用于 /usage 展示，默认 1000。
	MaxPagesPerFile int
	// DefaultWaitTimeout / MaxWaitTimeout 是同步 /file_parse 的默认与最大等待时长。
	DefaultWaitTimeout time.Duration
	MaxWaitTimeout     time.Duration
	// LegacyWaitTimeout 是旧版 /file_parse 的等待上限；<=0 表示一直等待到完成。
	LegacyWaitTimeout time.Duration
	// MaxFormFieldBytes 是旧版 multipart 单个标量表单字段的上限。
	MaxFormFieldBytes int64
	// LegacyMaxPageID 是旧版 start_page_id/end_page_id 的上限（0 起）。
	LegacyMaxPageID int
	// LegacyBackend 是旧版响应中的 backend 字段。
	LegacyBackend string
	// UploadTTL / MaxUploadTTL 是上传会话的默认/最大有效期。
	UploadTTL    time.Duration
	MaxUploadTTL time.Duration
	// URLFetchTimeout 是 url 源下载超时。
	URLFetchTimeout time.Duration
	// 文件/任务列表的默认与最大分页大小。
	FileListDefaultLimit int
	FileListMaxLimit     int
	JobListDefaultLimit  int
	JobListMaxLimit      int
	// ShutdownTimeout 是优雅停机时等待任务退出的上限。
	ShutdownTimeout time.Duration
	// AllowHTTPSource 允许 http:// 的 url 源（默认只允许 https）。
	AllowHTTPSource bool
	// AllowLocalSource 允许 local 源（默认关闭）。
	AllowLocalSource bool
	Logger           *slog.Logger
}

// Server 实现 MinerU V1 HTTP API。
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

// New 构造 V1 API handler。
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

// routes 同时注册 /v1/... 与去掉版本前缀的路径；旧版同步入口
// POST /file_parse 使用 MinerU 3.x 的 multipart 参数与响应信封。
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
	// 新版同步入口保留 /v1 路径；/file_parse 留给 3.x 兼容实现。
	s.mux.HandleFunc("POST /v1/file_parse", s.handleFileParse)
	s.mux.HandleFunc("POST /file_parse", s.handleLegacyFileParse)
}

// ServeHTTP 带 panic 恢复。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("panic in API handler", "panic", p, "path", r.URL.Path)
			writeAPIErrorInternal(w, http.StatusInternalServerError, "internal server error")
		}
	}()
	s.mux.ServeHTTP(w, r)
}

// Cleanup 清理过期文件/任务（供后台 janitor 调用）。
func (s *Server) Cleanup() int {
	n := s.store.CollectExpired()
	s.jobs.mu.Lock()
	before := len(s.jobs.jobs)
	s.jobs.collectExpiredLocked()
	n += before - len(s.jobs.jobs)
	s.jobs.mu.Unlock()
	return n
}

// Shutdown 取消所有活动任务并等待退出，随后删除临时存储。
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
