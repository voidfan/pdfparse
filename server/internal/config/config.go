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
	MaxUploadMB       int           `yaml:"max_upload_mb"`       // 单文件上限（MiB，MinerU 默认 200）
	WaitMaxPages      int           `yaml:"wait_max_pages"`      // 兼容保留（V1 API 使用 wait_timeout）
	MaxFilesPerJob    int           `yaml:"max_files_per_job"`   // 单任务文件数上限（默认 100）
	MaxConcurrentJobs int           `yaml:"max_concurrent_jobs"` // 同时运行的解析任务数（默认 1）
	MaxQueuedJobs     int           `yaml:"max_queued_jobs"`     // 排队+运行任务上限（默认 100；满时返回 429）
	JobTimeout        time.Duration `yaml:"job_timeout"`         // 单任务执行超时（默认 60m；0=使用默认值）
	// QueueTimeout 只约束任务在队列中的等待时间；JobTimeout 从任务真正
	// 开始运行后计时。两者分开后，大批量导入不会因为排在后面而被判超时。
	QueueTimeout       time.Duration `yaml:"queue_timeout"`        // 单任务排队超时（默认 2h；0=使用默认值）
	FileRetentionHours int           `yaml:"file_retention_hours"` // 文件/任务保留时长（默认 24）
	AllowHTTPSource    bool          `yaml:"allow_http_source"`    // 允许 http:// 的 url 源
	AllowLocalSource   bool          `yaml:"allow_local_source"`   // 允许 local 源（默认关闭）
}

// APIConfig 是 API 层的限额、超时与兼容行为参数；代码中不再写死这些值。
type APIConfig struct {
	MaxJSONBodyMB        int           `yaml:"max_json_body_mb"`     // JSON 请求体上限
	MaxInlineMB          int           `yaml:"max_inline_mb"`        // inline 源解码后上限
	MaxPagesPerFile      int           `yaml:"max_pages_per_file"`   // 单次解析选中页数上限（解析前强制）
	DefaultWaitTimeout   time.Duration `yaml:"default_wait_timeout"` // 同步 /v1/file_parse 默认等待
	MaxWaitTimeout       time.Duration `yaml:"max_wait_timeout"`     // wait_timeout 允许的最大值
	LegacyWaitTimeout    time.Duration `yaml:"legacy_wait_timeout"`  // 3.x /file_parse 等待上限；0=一直等待
	LegacyMaxPageID      int           `yaml:"legacy_max_page_id"`   // start/end_page_id 上限（0 起）
	LegacyBackend        string        `yaml:"legacy_backend"`       // 旧版响应 backend 字段
	MaxFormFieldBytes    int64         `yaml:"max_form_field_bytes"` // 旧版 multipart 标量字段上限
	UploadTTL            time.Duration `yaml:"upload_ttl"`           // 上传会话默认有效期
	MaxUploadTTL         time.Duration `yaml:"max_upload_ttl"`       // 上传会话最大有效期
	URLFetchTimeout      time.Duration `yaml:"url_fetch_timeout"`    // url 源下载超时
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
	// UBatch 是 llama.cpp 的 n_ubatch（物理批大小）。版面图 ~1.4k 视觉 token，
	// 默认 512 要分 3 批前填；2048 可一次吃掉整张版面图。0 = 用库默认。
	UBatch int `yaml:"n_ubatch"`
	// FlashAttn: auto | on | off。空/auto 沿用 llama.cpp 默认判定。
	FlashAttn string `yaml:"flash_attn"`
	// Slots 是多序列合批槽位数（llama n_seq_max）：同时在解的请求数上限。
	// ctx_size 会均分为 Slots 份作为每条序列的 prompt+生成预算；1 = 关闭合批。
	Slots int `yaml:"n_batch_slots"`
	// KVUnified 打开 llama 的 kv_unified（所有序列共用一整块 KV）。默认关闭：
	// 合批的前提是每条序列独占 ctx_size/n_batch_slots 的 KV，共用时 n_ctx 被
	// 多条序列争抢，llama_decode 会返回 rc=1（NoKvSlot）。
	KVUnified bool `yaml:"kv_unified"`
	// Rescue 打开「救援上下文」：主上下文把 ctx_size 按 n_batch_slots 切开，
	// 单条请求只有 ctx_size/slots 的物理上限，超出的请求会被截断/降级。开启后
	// 第一次需要时懒创建一个 n_seq_max=1 的第二个上下文（额外约 0.5GB KV），
	// 让这类请求独占重跑一次，保住完整内容。内存紧张可关闭。
	Rescue bool `yaml:"rescue"`
	// RescueCtx 是救援上下文的 n_ctx；0 = 与 ctx_size 相同。
	RescueCtx int `yaml:"rescue_ctx"`
	// LLAMALog 打开 llama.cpp 自身的日志（诊断 KV 布局/分配失败时用）。
	LLAMALog bool `yaml:"llama_log"`
}

type InferenceConfig struct {
	Concurrency    int           `yaml:"concurrency"`
	PerPageTimeout time.Duration `yaml:"per_page_timeout"`
	MaxPixels      int           `yaml:"max_pixels"`
	// PromptReserve 是 ctx_size 中预留给 prompt/vision token 的余量。
	PromptReserve int `yaml:"prompt_reserve"`
	// MaxInputPixels / MaxImageDimension 是输入图像解码尺寸上限（防解压炸弹）。
	MaxInputPixels     int           `yaml:"max_input_pixels"`
	MaxImageDimension  int           `yaml:"max_image_dimension"`
	PDFInstanceTimeout time.Duration `yaml:"pdf_instance_timeout"`
	PDFPoolMinIdle     int           `yaml:"pdf_pool_min_idle"`
	PDFPoolMaxIdle     int           `yaml:"pdf_pool_max_idle"`
	PDFPoolMaxTotal    int           `yaml:"pdf_pool_max_total"`
}

type PipelineConfig struct {
	RenderPrefetch int `yaml:"render_prefetch"`
	RunConcurrency int `yaml:"run_concurrency"` // 同时在跑的任务数上限
	// PageConcurrency 是同一任务内并发处理的页数：>1 时下一页的布局检测
	// 与上一页的区域识别重叠，合批解码才能持续有活干。
	PageConcurrency int `yaml:"page_concurrency"`

	// MinerU 版面处理参数（默认值与 mineru-vl-utils / docvortex 对齐）。
	TwoStage          bool    `yaml:"two_stage"`            // 两阶段（布局检测→区域识别）
	RenderDPI         int     `yaml:"render_dpi"`           // PDF 渲染 DPI
	RenderMaxEdge     int     `yaml:"render_max_edge"`      // 渲染图像长边上限（px）
	LayoutImageSize   int     `yaml:"layout_image_size"`    // 布局检测输入边长
	MinImageEdge      int     `yaml:"min_image_edge"`       // 区域裁剪短边下限
	MaxImageEdgeRatio float64 `yaml:"max_image_edge_ratio"` // 区域裁剪最大长短边比
	ImageAnalysis     bool    `yaml:"image_analysis"`       // image/chart 图像分析
	// ImageAnalysisImages 决定普通 image 块是否也做图像分析；默认 false，只分析 chart。
	ImageAnalysisImages bool `yaml:"image_analysis_images"`
	// IncludeChartDetails 决定 <details> 图表数据是否进入 markdown。
	// 关闭时仍保留在 structured_content/middle_json 中，只是不参与 markdown 分块。
	IncludeChartDetails       bool    `yaml:"include_chart_details"`
	ImageAnalysisMinEdge      int     `yaml:"image_analysis_min_edge"` // image/chart 裁剪短边下限（0=沿用 min_image_edge）
	ImageAnalysisMargin       float64 `yaml:"image_analysis_margin"`   // image/chart 裁剪外扩比例（0=不外扩）
	LayoutDedupIoU            float64 `yaml:"layout_dedup_iou"`        // 布局框去重 IoU 阈值
	InternalBlockRatio        float64 `yaml:"internal_block_ratio"`    // 表格内部块/图内标题覆盖率阈值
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
			ReadTimeout:        10 * time.Minute, // 覆盖请求体读取；200MB 上传不能被 30s 截断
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
			// 与 MinerU V1 服务一致：默认开启 image/chart 的 "Image Analysis:"，
			// 图表会输出 <details> 数据表，图片块输出 ![](images/<name>)。
			ImageAnalysis: true,
			// 普通 image 块默认不做图像分析，只分析 chart：装饰性照片/截图
			// 容易被小模型幻觉成文本。需要时设置 MU_PIPELINE_IMAGE_ANALYSIS_IMAGES=true。
			ImageAnalysisImages: false,
			// 图表数据默认只进 structured_content/middle_json，不进入 markdown；
			// 需要把 <details> 一起索引时设置 MU_PIPELINE_INCLUDE_CHART_DETAILS=true。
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

// normalize 修补零值/负值并保持关联参数自洽，避免运行期出现零超时、
// ticker panic 或默认值大于上限等问题。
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

	// n_ubatch 必须 <= n_ctx（llama.cpp 按 ubatch 分配计算缓冲）；负数视为未设置。
	if c.Model.UBatch < 0 {
		c.Model.UBatch = 0
	}
	if c.Model.CtxSize > 0 && c.Model.UBatch > c.Model.CtxSize {
		c.Model.UBatch = c.Model.CtxSize
	}
	// 合批槽位：上限 8（再多对单卡无收益），下限 1（= 关闭合批）。
	if c.Model.Slots <= 0 {
		c.Model.Slots = d.Model.Slots
	}
	if c.Model.Slots > 8 {
		c.Model.Slots = 8
	}
	// 救援上下文：负数视为「与 ctx_size 相同」；比 ctx_size 还小没有意义
	// （它的价值就在于比 per-sequence 预算大），但允许显式设小以省内存。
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
