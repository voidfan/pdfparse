// Package config loads service configuration: defaults, optional YAML file,
// and MU_* environment overrides (env wins).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server    ServerConfig    `yaml:"server"`
	API       APIConfig       `yaml:"api"`
	Model     ModelConfig     `yaml:"model"`
	Inference InferenceConfig `yaml:"inference"`
	Pipeline  PipelineConfig  `yaml:"pipeline"`
	Log       LogConfig       `yaml:"log"`
}

type ServerConfig struct {
	Port              int           `yaml:"port"`
	ReadTimeout       time.Duration `yaml:"read_timeout"`
	ReadHeaderTimeout time.Duration `yaml:"read_header_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"`
	JanitorInterval   time.Duration `yaml:"janitor_interval"`
	MaxUploadMB       int           `yaml:"max_upload_mb"`       // Per-file limit (MiB, MinerU default 200)
	WaitMaxPages      int           `yaml:"wait_max_pages"`      // Kept for compatibility (V1 API uses wait_timeout)
	MaxFilesPerJob    int           `yaml:"max_files_per_job"`   // Max files per job (default 100)
	MaxConcurrentJobs int           `yaml:"max_concurrent_jobs"` // Number of parse jobs running concurrently (default 1)
	MaxQueuedJobs     int           `yaml:"max_queued_jobs"`     // Max queued + running jobs (default 100; returns 429 when full)
	JobTimeout        time.Duration `yaml:"job_timeout"`         // Per-job execution timeout (default 60m; 0=use default)
	// QueueTimeout only limits how long a job waits in the queue; JobTimeout starts
	// counting once the job actually begins running. With them separate, a large batch import does not time out just because it was queued late.
	QueueTimeout       time.Duration `yaml:"queue_timeout"`        // Per-job queue timeout (default 2h; 0=use default)
	FileRetentionHours int           `yaml:"file_retention_hours"` // File/job retention hours (default 24)
	AllowHTTPSource    bool          `yaml:"allow_http_source"`    // Allow http:// URL sources
	AllowLocalSource   bool          `yaml:"allow_local_source"`   // Allow local sources (off by default)
}

// APIConfig holds API-layer limits, timeouts, and compatibility behavior; these values are no longer hardcoded.
type APIConfig struct {
	MaxJSONBodyMB        int           `yaml:"max_json_body_mb"`     // Max JSON request body
	MaxInlineMB          int           `yaml:"max_inline_mb"`        // Max decoded inline source
	MaxPagesPerFile      int           `yaml:"max_pages_per_file"`   // Max pages selected per parse (enforced before parsing)
	DefaultWaitTimeout   time.Duration `yaml:"default_wait_timeout"` // Default wait for synchronous /v1/file_parse
	MaxWaitTimeout       time.Duration `yaml:"max_wait_timeout"`     // Max allowed wait_timeout
	LegacyWaitTimeout    time.Duration `yaml:"legacy_wait_timeout"`  // 3.x /file_parse wait limit; 0=wait indefinitely
	LegacyMaxPageID      int           `yaml:"legacy_max_page_id"`   // Max start/end_page_id (0-based)
	LegacyBackend        string        `yaml:"legacy_backend"`       // Legacy response backend field
	MaxFormFieldBytes    int64         `yaml:"max_form_field_bytes"` // Legacy multipart scalar field limit
	UploadTTL            time.Duration `yaml:"upload_ttl"`           // Default upload session TTL
	MaxUploadTTL         time.Duration `yaml:"max_upload_ttl"`       // Max upload session TTL
	URLFetchTimeout      time.Duration `yaml:"url_fetch_timeout"`    // URL source download timeout
	FileListDefaultLimit int           `yaml:"file_list_default_limit"`
	FileListMaxLimit     int           `yaml:"file_list_max_limit"`
	JobListDefaultLimit  int           `yaml:"job_list_default_limit"`
	JobListMaxLimit      int           `yaml:"job_list_max_limit"`
}

type ModelConfig struct {
	Backend   string  `yaml:"backend"` // "yzma" | "mock"
	Path      string  `yaml:"path"`
	MMProj    string  `yaml:"mmproj"`
	LibDir    string  `yaml:"lib_dir"`
	NGL       int     `yaml:"ngl"`
	Threads   int     `yaml:"threads"`
	CtxSize   int     `yaml:"ctx_size"`
	MaxTokens int     `yaml:"max_tokens"`
	Temp      float32 `yaml:"temp"`
	// UBatch is llama.cpp's n_ubatch (physical batch size). A layout image has ~1.4k vision tokens;
	// the default 512 needs 3 prefill batches; 2048 can consume a whole layout image at once. 0 = use library default.
	UBatch int `yaml:"n_ubatch"`
	// FlashAttn: auto | on | off. Empty/auto uses llama.cpp's default decision.
	FlashAttn string `yaml:"flash_attn"`
	// Slots is the number of multi-sequence batching slots (llama n_seq_max): the max number of requests decoding at once.
	// ctx_size is split evenly into Slots parts as each sequence's prompt+generation budget; 1 = disable batching.
	Slots int `yaml:"n_batch_slots"`
	// KVUnified enables llama's kv_unified (all sequences share one KV block). Off by default:
	// batching requires each sequence to own ctx_size/n_batch_slots of KV; when shared, n_ctx is
	// contested by multiple sequences and llama_decode returns rc=1 (NoKvSlot).
	KVUnified bool `yaml:"kv_unified"`
	// Rescue enables the "rescue context": the main context splits ctx_size by n_batch_slots,
	// so a single request has a physical limit of ctx_size/slots and larger requests are truncated/degraded. When enabled,
	// a second n_seq_max=1 context (about 0.5GB extra KV) is lazily created on first need,
	// letting such requests rerun exclusively once and keep full content. Can be disabled when memory is tight.
	Rescue bool `yaml:"rescue"`
	// RescueCtx is the rescue context's n_ctx; 0 = same as ctx_size.
	RescueCtx int `yaml:"rescue_ctx"`
	// LLAMALog enables llama.cpp's own logging (for diagnosing KV layout/allocation failures).
	LLAMALog bool `yaml:"llama_log"`
}

type InferenceConfig struct {
	Concurrency    int           `yaml:"concurrency"`
	PerPageTimeout time.Duration `yaml:"per_page_timeout"`
	MaxPixels      int           `yaml:"max_pixels"`
	// PromptReserve is the headroom in ctx_size reserved for prompt/vision tokens.
	PromptReserve int `yaml:"prompt_reserve"`
	// MaxInputPixels / MaxImageDimension are input image decode size limits (decompression-bomb protection).
	MaxInputPixels     int           `yaml:"max_input_pixels"`
	MaxImageDimension  int           `yaml:"max_image_dimension"`
	PDFInstanceTimeout time.Duration `yaml:"pdf_instance_timeout"`
	PDFPoolMinIdle     int           `yaml:"pdf_pool_min_idle"`
	PDFPoolMaxIdle     int           `yaml:"pdf_pool_max_idle"`
	PDFPoolMaxTotal    int           `yaml:"pdf_pool_max_total"`
}

type PipelineConfig struct {
	RenderPrefetch int `yaml:"render_prefetch"`
	RunConcurrency int `yaml:"run_concurrency"` // Max concurrently running jobs
	// PageConcurrency is the number of pages processed concurrently within one job: with >1, the next page's layout detection
	// overlaps the previous page's region recognition, so batched decoding keeps having work.
	PageConcurrency int `yaml:"page_concurrency"`

	// MinerU layout processing params (defaults aligned with mineru-vl-utils / docvortex).
	TwoStage          bool    `yaml:"two_stage"`            // Two-stage (layout detection → region recognition)
	RenderDPI         int     `yaml:"render_dpi"`           // PDF render DPI
	RenderMaxEdge     int     `yaml:"render_max_edge"`      // Max long edge of rendered image (px)
	LayoutImageSize   int     `yaml:"layout_image_size"`    // Layout detection input edge length
	MinImageEdge      int     `yaml:"min_image_edge"`       // Min short edge of region crop
	MaxImageEdgeRatio float64 `yaml:"max_image_edge_ratio"` // Max long/short edge ratio of region crop
	ImageAnalysis     bool    `yaml:"image_analysis"`       // Image analysis for image/chart
	// ImageAnalysisImages controls whether plain image blocks also get image analysis; default false, only charts are analyzed.
	ImageAnalysisImages bool `yaml:"image_analysis_images"`
	// IncludeChartDetails controls whether <details> chart data goes into markdown.
	// When off, it is still kept in structured_content/middle_json, just not part of markdown chunking.
	IncludeChartDetails       bool    `yaml:"include_chart_details"`
	ImageAnalysisMinEdge      int     `yaml:"image_analysis_min_edge"` // Min short edge of image/chart crop (0=use min_image_edge)
	ImageAnalysisMargin       float64 `yaml:"image_analysis_margin"`   // Image/chart crop margin ratio (0=no margin)
	LayoutDedupIoU            float64 `yaml:"layout_dedup_iou"`        // IoU threshold for layout box dedup
	InternalBlockRatio        float64 `yaml:"internal_block_ratio"`    // Coverage threshold for blocks inside tables / captions inside images
	ImageAnalysisMinBlockSize float64 `yaml:"image_analysis_min_block_size"`
	ImageAnalysisMinBlockArea float64 `yaml:"image_analysis_min_block_area"`
}

type LogConfig struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"` // "text" | "json"
}

func defaults() Config {
	return Config{
		Server: ServerConfig{
			Port:               8080,
			ReadTimeout:        10 * time.Minute, // Covers request body reads; a 200MB upload must not be cut off after 30s
			ReadHeaderTimeout:  10 * time.Second,
			IdleTimeout:        120 * time.Second,
			ShutdownTimeout:    60 * time.Second,
			JanitorInterval:    10 * time.Minute,
			MaxUploadMB:        200,
			WaitMaxPages:       3,
			MaxFilesPerJob:     100,
			MaxConcurrentJobs:  1,
			MaxQueuedJobs:      100,
			JobTimeout:         60 * time.Minute,
			QueueTimeout:       2 * time.Hour,
			FileRetentionHours: 24,
		},
		API: APIConfig{
			MaxJSONBodyMB:        256,
			MaxInlineMB:          1,
			MaxPagesPerFile:      1000,
			DefaultWaitTimeout:   300 * time.Second,
			MaxWaitTimeout:       3600 * time.Second,
			LegacyWaitTimeout:    0,
			LegacyMaxPageID:      99999,
			LegacyBackend:        "vlm-llama-cpp",
			MaxFormFieldBytes:    64 << 10,
			UploadTTL:            time.Hour,
			MaxUploadTTL:         720 * time.Hour,
			URLFetchTimeout:      60 * time.Second,
			FileListDefaultLimit: 100,
			FileListMaxLimit:     1000,
			JobListDefaultLimit:  20,
			JobListMaxLimit:      100,
		},
		Model: ModelConfig{
			Backend:   "mock",
			NGL:       0,
			Threads:   4,
			CtxSize:   16384,
			MaxTokens: 8192,
			Temp:      0.0,
			UBatch:    2048,
			FlashAttn: "auto",
			Slots:     4,
			Rescue:    true,
		},
		Inference: InferenceConfig{
			Concurrency:        4,
			PerPageTimeout:     300 * time.Second,
			MaxPixels:          1036 * 1036,
			PromptReserve:      2048,
			MaxInputPixels:     50_000_000,
			MaxImageDimension:  30_000,
			PDFInstanceTimeout: 30 * time.Second,
			PDFPoolMinIdle:     1,
			PDFPoolMaxIdle:     2,
			PDFPoolMaxTotal:    2,
		},
		Pipeline: PipelineConfig{
			RenderPrefetch:    2,
			RunConcurrency:    2,
			PageConcurrency:   4,
			TwoStage:          true,
			RenderDPI:         200,
			RenderMaxEdge:     3500,
			LayoutImageSize:   1036,
			MinImageEdge:      28,
			MaxImageEdgeRatio: 50,
			// Consistent with the MinerU V1 service: "Image Analysis:" for image/chart is on by default,
			// charts output a <details> data table, image blocks output ![](images/<name>).
			ImageAnalysis: true,
			// Plain image blocks skip image analysis by default; only charts are analyzed: decorative photos/screenshots
			// are easily hallucinated into text by small models. Set MU_PIPELINE_IMAGE_ANALYSIS_IMAGES=true when needed.
			ImageAnalysisImages: false,
			// Chart data goes only into structured_content/middle_json by default, not markdown;
			// set MU_PIPELINE_INCLUDE_CHART_DETAILS=true to index <details> as well.
			IncludeChartDetails:       false,
			LayoutDedupIoU:            0.9,
			InternalBlockRatio:        0.9,
			ImageAnalysisMinBlockSize: 0.1,
			ImageAnalysisMinBlockArea: 0.01,
		},
		Log: LogConfig{Level: "info", Format: "text"},
	}
}

// Load returns the merged configuration. yamlPath may be empty (defaults +
// env only). An explicitly given but unreadable yamlPath is an error.
func Load(yamlPath string) (Config, error) {
	cfg := defaults()

	if p := yamlPath; p != "" {
		data, err := os.ReadFile(p)
		if err != nil {
			return Config{}, fmt.Errorf("read config file: %w", err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(false)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("parse config file %s: %w", p, err)
		}
	} else if p := os.Getenv("MU_CONFIG"); p != "" {
		return Load(p)
	}

	if err := applyEnv(&cfg); err != nil {
		return Config{}, err
	}
	cfg.normalize()
	return cfg, nil
}

// normalize fixes zero/negative values and keeps related params consistent, avoiding runtime zero timeouts,
// ticker panics, or defaults exceeding limits.
func (c *Config) normalize() {
	d := defaults()
	if c.Server.Port <= 0 {
		c.Server.Port = d.Server.Port
	}
	if c.Server.ReadTimeout <= 0 {
		c.Server.ReadTimeout = d.Server.ReadTimeout
	}
	if c.Server.ReadHeaderTimeout <= 0 {
		c.Server.ReadHeaderTimeout = d.Server.ReadHeaderTimeout
	}
	if c.Server.IdleTimeout <= 0 {
		c.Server.IdleTimeout = d.Server.IdleTimeout
	}
	if c.Server.ShutdownTimeout <= 0 {
		c.Server.ShutdownTimeout = d.Server.ShutdownTimeout
	}
	if c.Server.JanitorInterval <= 0 {
		c.Server.JanitorInterval = d.Server.JanitorInterval
	}
	if c.Server.MaxUploadMB <= 0 {
		c.Server.MaxUploadMB = d.Server.MaxUploadMB
	}
	if c.Server.MaxFilesPerJob <= 0 {
		c.Server.MaxFilesPerJob = d.Server.MaxFilesPerJob
	}
	if c.Server.MaxConcurrentJobs <= 0 {
		c.Server.MaxConcurrentJobs = d.Server.MaxConcurrentJobs
	}
	if c.Server.MaxQueuedJobs <= 0 {
		c.Server.MaxQueuedJobs = d.Server.MaxQueuedJobs
	}
	if c.Server.JobTimeout <= 0 {
		c.Server.JobTimeout = d.Server.JobTimeout
	}
	if c.Server.QueueTimeout <= 0 {
		c.Server.QueueTimeout = d.Server.QueueTimeout
	}
	if c.Server.FileRetentionHours <= 0 {
		c.Server.FileRetentionHours = d.Server.FileRetentionHours
	}

	if c.API.MaxJSONBodyMB <= 0 {
		c.API.MaxJSONBodyMB = d.API.MaxJSONBodyMB
	}
	if c.API.MaxInlineMB <= 0 {
		c.API.MaxInlineMB = d.API.MaxInlineMB
	}
	if c.API.MaxPagesPerFile <= 0 {
		c.API.MaxPagesPerFile = d.API.MaxPagesPerFile
	}
	if c.API.DefaultWaitTimeout <= 0 {
		c.API.DefaultWaitTimeout = d.API.DefaultWaitTimeout
	}
	if c.API.MaxWaitTimeout <= 0 {
		c.API.MaxWaitTimeout = d.API.MaxWaitTimeout
	}
	if c.API.MaxWaitTimeout < c.API.DefaultWaitTimeout {
		c.API.DefaultWaitTimeout = c.API.MaxWaitTimeout
	}
	if c.API.LegacyMaxPageID <= 0 {
		c.API.LegacyMaxPageID = d.API.LegacyMaxPageID
	}
	if c.API.UploadTTL <= 0 {
		c.API.UploadTTL = d.API.UploadTTL
	}
	if c.API.MaxUploadTTL < c.API.UploadTTL {
		c.API.MaxUploadTTL = c.API.UploadTTL
	}
	if c.API.URLFetchTimeout <= 0 {
		c.API.URLFetchTimeout = d.API.URLFetchTimeout
	}
	if c.API.FileListDefaultLimit <= 0 {
		c.API.FileListDefaultLimit = d.API.FileListDefaultLimit
	}
	if c.API.FileListMaxLimit <= 0 {
		c.API.FileListMaxLimit = d.API.FileListMaxLimit
	}
	if c.API.FileListMaxLimit < c.API.FileListDefaultLimit {
		c.API.FileListDefaultLimit = c.API.FileListMaxLimit
	}
	if c.API.JobListDefaultLimit <= 0 {
		c.API.JobListDefaultLimit = d.API.JobListDefaultLimit
	}
	if c.API.JobListMaxLimit <= 0 {
		c.API.JobListMaxLimit = d.API.JobListMaxLimit
	}
	if c.API.JobListMaxLimit < c.API.JobListDefaultLimit {
		c.API.JobListDefaultLimit = c.API.JobListMaxLimit
	}
	if c.API.LegacyBackend == "" {
		c.API.LegacyBackend = d.API.LegacyBackend
	}
	if c.API.MaxFormFieldBytes <= 0 {
		c.API.MaxFormFieldBytes = d.API.MaxFormFieldBytes
	}

	if c.Inference.Concurrency <= 0 {
		c.Inference.Concurrency = d.Inference.Concurrency
	}
	if c.Inference.PerPageTimeout <= 0 {
		c.Inference.PerPageTimeout = d.Inference.PerPageTimeout
	}
	if c.Inference.MaxPixels <= 0 {
		c.Inference.MaxPixels = d.Inference.MaxPixels
	}
	if c.Inference.PromptReserve <= 0 {
		c.Inference.PromptReserve = d.Inference.PromptReserve
	}
	if c.Inference.MaxInputPixels <= 0 {
		c.Inference.MaxInputPixels = d.Inference.MaxInputPixels
	}
	if c.Inference.MaxImageDimension <= 0 {
		c.Inference.MaxImageDimension = d.Inference.MaxImageDimension
	}
	if c.Inference.PDFInstanceTimeout <= 0 {
		c.Inference.PDFInstanceTimeout = d.Inference.PDFInstanceTimeout
	}
	if c.Inference.PDFPoolMinIdle <= 0 {
		c.Inference.PDFPoolMinIdle = d.Inference.PDFPoolMinIdle
	}
	if c.Inference.PDFPoolMaxIdle <= 0 {
		c.Inference.PDFPoolMaxIdle = d.Inference.PDFPoolMaxIdle
	}
	if c.Inference.PDFPoolMaxTotal <= 0 {
		c.Inference.PDFPoolMaxTotal = d.Inference.PDFPoolMaxTotal
	}
	if c.Inference.PDFPoolMaxTotal < c.Inference.PDFPoolMaxIdle {
		c.Inference.PDFPoolMaxTotal = c.Inference.PDFPoolMaxIdle
	}

	// n_ubatch must be <= n_ctx (llama.cpp allocates compute buffers by ubatch); negative means unset.
	if c.Model.UBatch < 0 {
		c.Model.UBatch = 0
	}
	if c.Model.CtxSize > 0 && c.Model.UBatch > c.Model.CtxSize {
		c.Model.UBatch = c.Model.CtxSize
	}
	// Batch slots: max 8 (more gives no gain on a single GPU), min 1 (= disable batching).
	if c.Model.Slots <= 0 {
		c.Model.Slots = d.Model.Slots
	}
	if c.Model.Slots > 8 {
		c.Model.Slots = 8
	}
	// Rescue context: negative means "same as ctx_size"; smaller than ctx_size is pointless
	// (its value is being larger than the per-sequence budget), but explicitly smaller is allowed to save memory.
	if c.Model.RescueCtx < 0 {
		c.Model.RescueCtx = 0
	}
	if c.Pipeline.PageConcurrency <= 0 {
		c.Pipeline.PageConcurrency = d.Pipeline.PageConcurrency
	}
	if c.Pipeline.PageConcurrency > 8 {
		c.Pipeline.PageConcurrency = 8
	}
}

func applyEnv(cfg *Config) error {
	var firstErr error
	setErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	envStr := func(key string, dst *string) {
		if v, ok := os.LookupEnv(key); ok {
			*dst = v
		}
	}
	envInt := func(key string, dst *int) {
		if v, ok := os.LookupEnv(key); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				setErr(fmt.Errorf("env %s=%q: %w", key, v, err))
				return
			}
			*dst = n
		}
	}
	envInt64 := func(key string, dst *int64) {
		if v, ok := os.LookupEnv(key); ok {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				setErr(fmt.Errorf("env %s=%q: %w", key, v, err))
				return
			}
			*dst = n
		}
	}
	envFloat32 := func(key string, dst *float32) {
		if v, ok := os.LookupEnv(key); ok {
			f, err := strconv.ParseFloat(v, 32)
			if err != nil {
				setErr(fmt.Errorf("env %s=%q: %w", key, v, err))
				return
			}
			*dst = float32(f)
		}
	}
	envDur := func(key string, dst *time.Duration) {
		if v, ok := os.LookupEnv(key); ok {
			d, err := time.ParseDuration(v)
			if err != nil {
				setErr(fmt.Errorf("env %s=%q: %w", key, v, err))
				return
			}
			*dst = d
		}
	}
	envBool := func(key string, dst *bool) {
		if v, ok := os.LookupEnv(key); ok {
			b, err := strconv.ParseBool(v)
			if err != nil {
				setErr(fmt.Errorf("env %s=%q: %w", key, v, err))
				return
			}
			*dst = b
		}
	}
	envFloat64 := func(key string, dst *float64) {
		if v, ok := os.LookupEnv(key); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				setErr(fmt.Errorf("env %s=%q: %w", key, v, err))
				return
			}
			*dst = f
		}
	}

	envInt("MU_SERVER_PORT", &cfg.Server.Port)
	envDur("MU_SERVER_READ_TIMEOUT", &cfg.Server.ReadTimeout)
	envDur("MU_SERVER_READ_HEADER_TIMEOUT", &cfg.Server.ReadHeaderTimeout)
	envDur("MU_SERVER_IDLE_TIMEOUT", &cfg.Server.IdleTimeout)
	envDur("MU_SERVER_SHUTDOWN_TIMEOUT", &cfg.Server.ShutdownTimeout)
	envDur("MU_SERVER_JANITOR_INTERVAL", &cfg.Server.JanitorInterval)
	envInt("MU_SERVER_MAX_UPLOAD_MB", &cfg.Server.MaxUploadMB)
	envInt("MU_SERVER_WAIT_MAX_PAGES", &cfg.Server.WaitMaxPages)
	envInt("MU_SERVER_MAX_FILES_PER_JOB", &cfg.Server.MaxFilesPerJob)
	envInt("MU_SERVER_MAX_CONCURRENT_JOBS", &cfg.Server.MaxConcurrentJobs)
	envInt("MU_SERVER_MAX_QUEUED_JOBS", &cfg.Server.MaxQueuedJobs)
	envDur("MU_SERVER_JOB_TIMEOUT", &cfg.Server.JobTimeout)
	envDur("MU_SERVER_QUEUE_TIMEOUT", &cfg.Server.QueueTimeout)
	envInt("MU_SERVER_FILE_RETENTION_HOURS", &cfg.Server.FileRetentionHours)
	envBool("MU_SERVER_ALLOW_HTTP_SOURCE", &cfg.Server.AllowHTTPSource)
	envBool("MU_SERVER_ALLOW_LOCAL_SOURCE", &cfg.Server.AllowLocalSource)

	envInt("MU_API_MAX_JSON_BODY_MB", &cfg.API.MaxJSONBodyMB)
	envInt("MU_API_MAX_INLINE_MB", &cfg.API.MaxInlineMB)
	envInt("MU_API_MAX_PAGES_PER_FILE", &cfg.API.MaxPagesPerFile)
	envDur("MU_API_DEFAULT_WAIT_TIMEOUT", &cfg.API.DefaultWaitTimeout)
	envDur("MU_API_MAX_WAIT_TIMEOUT", &cfg.API.MaxWaitTimeout)
	envDur("MU_API_LEGACY_WAIT_TIMEOUT", &cfg.API.LegacyWaitTimeout)
	envInt("MU_API_LEGACY_MAX_PAGE_ID", &cfg.API.LegacyMaxPageID)
	envStr("MU_API_LEGACY_BACKEND", &cfg.API.LegacyBackend)
	envInt64("MU_API_MAX_FORM_FIELD_BYTES", &cfg.API.MaxFormFieldBytes)
	envDur("MU_API_UPLOAD_TTL", &cfg.API.UploadTTL)
	envDur("MU_API_MAX_UPLOAD_TTL", &cfg.API.MaxUploadTTL)
	envDur("MU_API_URL_FETCH_TIMEOUT", &cfg.API.URLFetchTimeout)
	envInt("MU_API_FILE_LIST_DEFAULT_LIMIT", &cfg.API.FileListDefaultLimit)
	envInt("MU_API_FILE_LIST_MAX_LIMIT", &cfg.API.FileListMaxLimit)
	envInt("MU_API_JOB_LIST_DEFAULT_LIMIT", &cfg.API.JobListDefaultLimit)
	envInt("MU_API_JOB_LIST_MAX_LIMIT", &cfg.API.JobListMaxLimit)

	envStr("MU_MODEL_BACKEND", &cfg.Model.Backend)
	envStr("MU_MODEL_PATH", &cfg.Model.Path)
	envStr("MU_MODEL_MMPROJ", &cfg.Model.MMProj)
	envStr("MU_MODEL_LIB_DIR", &cfg.Model.LibDir)
	envInt("MU_MODEL_NGL", &cfg.Model.NGL)
	envInt("MU_MODEL_THREADS", &cfg.Model.Threads)
	envInt("MU_MODEL_CTX_SIZE", &cfg.Model.CtxSize)
	envInt("MU_MODEL_MAX_TOKENS", &cfg.Model.MaxTokens)
	envFloat32("MU_MODEL_TEMP", &cfg.Model.Temp)
	envInt("MU_MODEL_N_UBATCH", &cfg.Model.UBatch)
	envStr("MU_MODEL_FLASH_ATTN", &cfg.Model.FlashAttn)
	envInt("MU_MODEL_N_BATCH_SLOTS", &cfg.Model.Slots)
	envBool("MU_MODEL_KV_UNIFIED", &cfg.Model.KVUnified)
	envBool("MU_MODEL_RESCUE", &cfg.Model.Rescue)
	envInt("MU_MODEL_RESCUE_CTX", &cfg.Model.RescueCtx)
	envBool("MU_MODEL_LLAMA_LOG", &cfg.Model.LLAMALog)

	envInt("MU_INFERENCE_CONCURRENCY", &cfg.Inference.Concurrency)
	envDur("MU_INFERENCE_PER_PAGE_TIMEOUT", &cfg.Inference.PerPageTimeout)
	envInt("MU_INFERENCE_MAX_PIXELS", &cfg.Inference.MaxPixels)
	envInt("MU_INFERENCE_PROMPT_RESERVE", &cfg.Inference.PromptReserve)
	envInt("MU_INFERENCE_MAX_INPUT_PIXELS", &cfg.Inference.MaxInputPixels)
	envInt("MU_INFERENCE_MAX_IMAGE_DIMENSION", &cfg.Inference.MaxImageDimension)
	envDur("MU_INFERENCE_PDF_INSTANCE_TIMEOUT", &cfg.Inference.PDFInstanceTimeout)
	envInt("MU_INFERENCE_PDF_POOL_MIN_IDLE", &cfg.Inference.PDFPoolMinIdle)
	envInt("MU_INFERENCE_PDF_POOL_MAX_IDLE", &cfg.Inference.PDFPoolMaxIdle)
	envInt("MU_INFERENCE_PDF_POOL_MAX_TOTAL", &cfg.Inference.PDFPoolMaxTotal)

	envInt("MU_PIPELINE_RENDER_PREFETCH", &cfg.Pipeline.RenderPrefetch)
	envInt("MU_PIPELINE_RUN_CONCURRENCY", &cfg.Pipeline.RunConcurrency)
	envInt("MU_PIPELINE_PAGE_CONCURRENCY", &cfg.Pipeline.PageConcurrency)
	envBool("MU_PIPELINE_TWO_STAGE", &cfg.Pipeline.TwoStage)
	envInt("MU_PIPELINE_RENDER_DPI", &cfg.Pipeline.RenderDPI)
	envInt("MU_PIPELINE_RENDER_MAX_EDGE", &cfg.Pipeline.RenderMaxEdge)
	envInt("MU_PIPELINE_LAYOUT_IMAGE_SIZE", &cfg.Pipeline.LayoutImageSize)
	envInt("MU_PIPELINE_MIN_IMAGE_EDGE", &cfg.Pipeline.MinImageEdge)
	envFloat64("MU_PIPELINE_MAX_IMAGE_EDGE_RATIO", &cfg.Pipeline.MaxImageEdgeRatio)
	envBool("MU_PIPELINE_IMAGE_ANALYSIS", &cfg.Pipeline.ImageAnalysis)
	envBool("MU_PIPELINE_IMAGE_ANALYSIS_IMAGES", &cfg.Pipeline.ImageAnalysisImages)
	envBool("MU_PIPELINE_INCLUDE_CHART_DETAILS", &cfg.Pipeline.IncludeChartDetails)
	envInt("MU_PIPELINE_IMAGE_ANALYSIS_MIN_EDGE", &cfg.Pipeline.ImageAnalysisMinEdge)
	envFloat64("MU_PIPELINE_IMAGE_ANALYSIS_MARGIN", &cfg.Pipeline.ImageAnalysisMargin)
	envFloat64("MU_PIPELINE_LAYOUT_DEDUP_IOU", &cfg.Pipeline.LayoutDedupIoU)
	envFloat64("MU_PIPELINE_INTERNAL_BLOCK_RATIO", &cfg.Pipeline.InternalBlockRatio)
	envFloat64("MU_PIPELINE_IMAGE_ANALYSIS_MIN_BLOCK_SIZE", &cfg.Pipeline.ImageAnalysisMinBlockSize)
	envFloat64("MU_PIPELINE_IMAGE_ANALYSIS_MIN_BLOCK_AREA", &cfg.Pipeline.ImageAnalysisMinBlockArea)

	envStr("MU_LOG_LEVEL", &cfg.Log.Level)
	envStr("MU_LOG_FORMAT", &cfg.Log.Format)

	return firstErr
}
