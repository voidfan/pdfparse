// Package adapters 提供跨内部包的接线胶水（避免 cmd 重复定义）。
package adapters

import (
	"context"
	"image"

	"mineru/server/internal/config"
	"mineru/server/internal/infer"
	"mineru/server/internal/jobs"
	"mineru/server/internal/pdf"
	"mineru/server/internal/pipeline"
)

// InferOptions 从配置构造推理后端参数。
func InferOptions(cfg config.Config) infer.Options {
	return infer.Options{
		ModelPath:     cfg.Model.Path,
		MMProjPath:    cfg.Model.MMProj,
		LibDir:        cfg.Model.LibDir,
		NGPU:          cfg.Model.NGL,
		Threads:       cfg.Model.Threads,
		NumCtx:        cfg.Model.CtxSize,
		MaxTokens:     cfg.Model.MaxTokens,
		Temp:          cfg.Model.Temp,
		PromptReserve: cfg.Inference.PromptReserve,
		UBatch:        cfg.Model.UBatch,
		FlashAttn:     cfg.Model.FlashAttn,
		Slots:         cfg.Model.Slots,
		KVUnified:     cfg.Model.KVUnified,
		Rescue:        cfg.Model.Rescue,
		RescueCtx:     cfg.Model.RescueCtx,
		LLAMALog:      cfg.Model.LLAMALog,
	}
}

// InferConcurrency 是 pipeline 的在途识别数：与后端合批槽位对齐——
// 少了凑不满一批，多了只是排在信号量上等待。
func InferConcurrency(cfg config.Config) int {
	n := cfg.Inference.Concurrency
	if n < 1 {
		n = 1
	}
	if cfg.Model.Backend == "yzma" && cfg.Model.Slots > 0 && n > cfg.Model.Slots {
		n = cfg.Model.Slots
	}
	return n
}

// PDFOptions 从配置构造 PDFium WASM 池参数。
func PDFOptions(cfg config.Config) pdf.Options {
	return pdf.Options{
		InstanceTimeout: cfg.Inference.PDFInstanceTimeout,
		MinIdle:         cfg.Inference.PDFPoolMinIdle,
		MaxIdle:         cfg.Inference.PDFPoolMaxIdle,
		MaxTotal:        cfg.Inference.PDFPoolMaxTotal,
	}
}

// PDFRenderer 把 pdf.Renderer 适配到 pipeline.Renderer。
type PDFRenderer struct{ R pdf.Renderer }

type pdfDocAdapter struct{ d pdf.Doc }

func (a pdfDocAdapter) PageCount() int { return a.d.PageCount() }
func (a pdfDocAdapter) PageSize(i int) (float64, float64, error) {
	return a.d.PageSize(i)
}
func (a pdfDocAdapter) RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error) {
	return a.d.RenderPage(ctx, i, maxW, maxH)
}
func (a pdfDocAdapter) Close() error { return a.d.Close() }

func (r PDFRenderer) Open(ctx context.Context, data []byte) (pipeline.Doc, error) {
	d, err := r.R.Open(ctx, data)
	if err != nil {
		return nil, err
	}
	return pdfDocAdapter{d: d}, nil
}

func (r PDFRenderer) Close() error { return r.R.Close() }

// PipelineDeps 从配置组装 pipeline 依赖的公共字段。
func PipelineDeps(cfg config.Config, renderer pipeline.Renderer, backend infer.InferenceBackend, jm *jobs.Manager) pipeline.Deps {
	return pipeline.Deps{
		Renderer:          renderer,
		Backend:           backend,
		Jobs:              jm,
		Concurrency:       InferConcurrency(cfg),
		RunConcurrency:    cfg.Pipeline.RunConcurrency,
		PageConcurrency:   cfg.Pipeline.PageConcurrency,
		PerPageTimeout:    cfg.Inference.PerPageTimeout,
		MaxPixels:         cfg.Inference.MaxPixels,
		MaxInputPixels:    cfg.Inference.MaxInputPixels,
		MaxImageDimension: cfg.Inference.MaxImageDimension,
		Prefetch:          cfg.Pipeline.RenderPrefetch,
		BackendName:       cfg.Model.Backend,
		ModelName:         cfg.Model.Path,

		SingleStage:               !cfg.Pipeline.TwoStage,
		RenderDPI:                 cfg.Pipeline.RenderDPI,
		RenderMaxEdge:             cfg.Pipeline.RenderMaxEdge,
		LayoutImageSize:           cfg.Pipeline.LayoutImageSize,
		MinImageEdge:              cfg.Pipeline.MinImageEdge,
		MaxImageEdgeRatio:         cfg.Pipeline.MaxImageEdgeRatio,
		ImageAnalysisMinEdge:      cfg.Pipeline.ImageAnalysisMinEdge,
		ImageAnalysisMargin:       cfg.Pipeline.ImageAnalysisMargin,
		ImageAnalysis:             cfg.Pipeline.ImageAnalysis,
		ImageAnalysisImages:       cfg.Pipeline.ImageAnalysisImages,
		IncludeChartDetails:       cfg.Pipeline.IncludeChartDetails,
		DedupeIoU:                 cfg.Pipeline.LayoutDedupIoU,
		InternalBlockThreshold:    cfg.Pipeline.InternalBlockRatio,
		ImageAnalysisMinBlockSize: cfg.Pipeline.ImageAnalysisMinBlockSize,
		ImageAnalysisMinBlockArea: cfg.Pipeline.ImageAnalysisMinBlockArea,
	}
}
