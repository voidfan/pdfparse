// Package infer 定义推理后端抽象：进程内 VLM 单页识别。
//
// 真实后端 yzma（llama.cpp purego FFI）仅在 -tags llamacpp 构建下可用；
// 默认构建提供 mock 后端，用于无模型环境的全链路开发与测试。
package infer

import (
	"context"
	"errors"
	"fmt"
	"image"
	"time"

	"mineru/server/internal/prompt"
)

// ErrPartialOutput 表示后端因为资源问题（典型是 KV cache 耗尽且无法恢复）提前
// 结束了生成，返回的是已经生成的那部分内容。调用方应按"有损成功"处理：使用返回
// 的文本并记一条告警，而不是让整页、乃至整份文档失败 —— 丢掉一个块的尾部，远好过
// 让已经解析完的几十页全部作废。
var ErrPartialOutput = errors.New("infer: partial output")

// Options 是后端初始化参数。Mock* 字段仅 mock 后端使用。
type Options struct {
	ModelPath  string
	MMProjPath string
	LibDir     string // llama.cpp 共享库目录（yzma）
	NGPU       int    // GPU offload 层数
	Threads    int
	NumCtx     int
	MaxTokens  int
	Temp       float32
	// PromptReserve 是 ctx_size 中预留给 prompt/vision token 的余量。
	PromptReserve int
	// UBatch 是 llama.cpp 的物理批大小 n_ubatch：prompt/vision token 每次
	// llama_decode 最多吃掉多少。0 表示不覆盖（库默认 512）。
	// 版面图约有 1k 视觉 token，调大能减少分批次数。
	UBatch int
	// FlashAttn 控制 flash attention："auto"(默认) | "on" | "off"。
	FlashAttn string
	// Slots 是多序列合批的槽位数（llama n_seq_max）：同时在解的请求数上限。
	// 1 = 关闭合批（退回单序列串行）。ctx_size 会均分为 Slots 份，
	// 每份是单条序列的 prompt+生成预算。
	Slots int
	// KVUnified 让所有序列共用一整块 KV（llama kv_unified）。合批依赖
	// "每条序列独占 ctx_size/Slots"，所以默认关闭。
	KVUnified bool
	// Rescue 打开「救援上下文」：主上下文按 Slots 切分 n_ctx，单条请求的物理
	// 上限只有 ctx_size/Slots；超过的请求主路径重启多少次都放不下。开启后会
	// 在第一次需要时懒创建一个 n_seq_max=1 的上下文（n_ctx_seq = 整段 ctx_size），
	// 让这类请求独占重跑，保住内容；代价是多一份 KV（约 0.5GB）与串行的计算。
	Rescue bool
	// RescueCtx 是救援上下文的 n_ctx；0 = 与 NumCtx 相同。
	RescueCtx int
	// LLAMALog 打开 llama.cpp 自身日志（诊断用，默认关闭）。
	LLAMALog bool

	MockLatency time.Duration
}

// InferenceBackend 对单页图像执行一次 VLM 识别。
type InferenceBackend interface {
	// Recognize 按任务类型（如整页转 markdown）识别图像，返回模型原始输出。
	Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error)
	// Health 探测后端可用性（模型已加载、共享库可调用）。
	Health() error
	Close() error
}

// New 按名称构造后端："mock" | "yzma"。
func New(kind string, opts Options) (InferenceBackend, error) {
	switch kind {
	case "mock":
		return newMock(opts), nil
	case "yzma":
		return newYzma(opts)
	default:
		return nil, fmt.Errorf("infer: unknown backend %q (want mock|yzma)", kind)
	}
}
