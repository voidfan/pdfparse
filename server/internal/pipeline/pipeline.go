// Package pipeline 编排一次解析任务：输入分流（PDF/图片）→ 逐页渲染
// （prefetch 流水线）→ MinerU 两阶段版面处理（布局检测 → 区域裁剪识别 →
// 后处理 → markdown 组装）→ 结果写入 jobs。
//
// 两阶段流程对齐 MinerU（mineru-vl-utils MinerUClient）：
//   - PDF 以 200 DPI 渲染（长边不超过 3500px），图片输入直接使用原图；
//   - 整页缩放到 1036×1036 做 "Layout Detection:"；
//   - 按解析出的块裁剪、按角度旋转、按短边/长宽比规整后，
//     分别用 Text/Table/Formula/Image Analysis 提示词识别；
//   - OTSL→HTML、公式定界符、merge_prev 合并等确定性后处理。
//
// 布局输出不可用时自动回退到单阶段整页 "Text Recognition:"，
// 保证模型输出异常时任务仍可完成。
package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "golang.org/x/image/webp"
	"mineru/server/internal/imaging"
	"mineru/server/internal/infer"
	"mineru/server/internal/jobs"
	"mineru/server/internal/mdparse"
	"mineru/server/internal/mineru"
	"mineru/server/internal/prompt"
	"mineru/server/internal/result"
)

// Doc 与 pdf.Doc 结构兼容（依赖倒置，便于测试替身）。
type Doc interface {
	PageCount() int
	PageSize(i int) (width, height float64, err error)
	RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error)
	Close() error
}

// Renderer 与 pdf.Renderer 结构兼容。
type Renderer interface {
	Open(ctx context.Context, data []byte) (Doc, error)
	Close() error
}

// Deps 是 Service 依赖。MinerU 两阶段参数为零值时使用上游默认值。
type Deps struct {
	Renderer       Renderer
	Backend        infer.InferenceBackend
	Jobs           *jobs.Manager
	Concurrency    int
	RunConcurrency int // 同时在跑的任务数上限（渲染池/内存约束），默认 2
	// PageConcurrency 是同一任务内同时在处理的页数：>1 时下一页的布局检测
	// 能与上一页的区域识别重叠（合批解码需要多请求同时在途）。默认 1。
	PageConcurrency int
	PerPageTimeout  time.Duration
	MaxPixels       int
	// MaxInputPixels / MaxImageDimension 是输入图像解码尺寸上限（防解压炸弹）。
	MaxInputPixels    int
	MaxImageDimension int
	Prefetch          int
	BackendName       string // 写入 Meta.Backend
	ModelName         string // 写入 Meta.Model
	Logger            *slog.Logger

	// SingleStage 关闭两阶段流程，退回整页 "Text Recognition:"。
	SingleStage bool
	// RenderDPI 是 PDF 渲染 DPI（MinerU 默认 200）。
	RenderDPI int
	// RenderMaxEdge 是渲染图像长边上限（MinerU 默认 3500px）。
	RenderMaxEdge int
	// LayoutImageSize 是布局检测输入边长（MinerU 默认 1036）。
	LayoutImageSize int
	// MinImageEdge / MaxImageEdgeRatio 是区域裁剪图的短边下限与最大长短边比。
	MinImageEdge      int
	MaxImageEdgeRatio float64
	// ImageAnalysis 打开 image/chart 的 "Image Analysis:" 识别。
	ImageAnalysis bool
	// ImageAnalysisImages also runs Image Analysis on generic image blocks.
	// Default false: only chart blocks are analyzed, so decorative photos and
	// screenshots cannot hallucinate text into the index.
	ImageAnalysisImages bool
	// IncludeChartDetails keeps <details> chart/table payloads in the
	// markdown (they always remain in structured_content/middle_json).
	IncludeChartDetails bool
	// ImageAnalysisMinEdge 是 image/chart 分析裁剪图的短边下限，
	// 0 表示沿用 MinImageEdge（与上游一致）。
	ImageAnalysisMinEdge int
	// ImageAnalysisMargin 在 image/chart 裁剪前按块宽高的比例外扩 bbox，
	// 用于兜住被版面框裁掉的坐标轴/图例；0 表示不外扩（与上游一致）。
	ImageAnalysisMargin float64
	// 版面清理阈值（默认均与上游一致）。
	DedupeIoU                 float64
	InternalBlockThreshold    float64
	ImageAnalysisMinBlockSize float64
	ImageAnalysisMinBlockArea float64
}

// Service 执行解析任务。Run 可被多个 goroutine 并发调用；
// 任务并发由 RunConcurrency 约束，推理并发由 Concurrency 信号量约束。
type Service struct {
	deps     Deps
	sem      chan struct{}
	runSem   chan struct{}
	log      *slog.Logger
	opts     mineru.Options
	postOpts mineru.PostOptions
}

// maxInputPixels 是单张输入图像解码后的像素上限（防解压炸弹）的兜底值；
// 正常运行时由配置 inference.max_input_pixels 提供。
const (
	maxInputPixels    = 50_000_000
	maxImageDimension = 30_000
)

func New(d Deps) *Service {
	if d.Concurrency < 1 {
		d.Concurrency = 1
	}
	if d.RunConcurrency < 1 {
		d.RunConcurrency = 2
	}
	if d.PageConcurrency < 1 {
		d.PageConcurrency = 1
	}
	if d.Prefetch < 1 {
		d.Prefetch = 1
	}
	if d.MaxPixels <= 0 {
		d.MaxPixels = 1036 * 1036
	}
	if d.PerPageTimeout <= 0 {
		d.PerPageTimeout = 300 * time.Second
	}
	if d.RenderDPI <= 0 {
		d.RenderDPI = 200
	}
	if d.RenderMaxEdge <= 0 {
		d.RenderMaxEdge = 3500
	}
	if d.LayoutImageSize <= 0 {
		d.LayoutImageSize = imaging.DefaultLayoutImageSize
	}
	if d.MinImageEdge <= 0 {
		d.MinImageEdge = imaging.DefaultMinImageEdge
	}
	if d.MaxImageEdgeRatio <= 0 {
		d.MaxImageEdgeRatio = imaging.DefaultMaxImageEdgeRatio
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	opts := mineru.DefaultOptions()
	opts.ImageAnalysis = d.ImageAnalysis
	opts.ImageAnalysisImages = d.ImageAnalysisImages
	if d.DedupeIoU > 0 {
		opts.DedupIoU = d.DedupeIoU
	}
	if d.InternalBlockThreshold > 0 {
		opts.InternalBlockThreshold = d.InternalBlockThreshold
	}
	if d.ImageAnalysisMinBlockSize > 0 {
		opts.ImageAnalysisMinBlockSize = d.ImageAnalysisMinBlockSize
	}
	if d.ImageAnalysisMinBlockArea > 0 {
		opts.ImageAnalysisMinBlockArea = d.ImageAnalysisMinBlockArea
	}
	return &Service{
		deps:     d,
		sem:      make(chan struct{}, d.Concurrency),
		runSem:   make(chan struct{}, d.RunConcurrency),
		log:      logger,
		opts:     opts,
		postOpts: mineru.DefaultPostOptions(),
	}
}

type renderedPage struct {
	index int
	img   image.Image
	err   error
}

type pageResult struct {
	markdown string
	blocks   []result.Block
	warnings []string
	width    int
	height   int
	images   []result.Image

	// 分阶段耗时（毫秒），写入 "page processed" 日志用于定位瓶颈。
	pageMS      int64
	layoutMS    int64
	recognizeMS int64
	recognized  int // 区域识别调用数（含 image analysis）
}

// ParseOptions 控制单次解析。
type ParseOptions struct {
	// PageRange 是 1 起页范围（"1-5,8"、"all"、空=全书）。
	// 仅 PDF 支持；图片只接受空/"all"/"1"。
	PageRange string
	// MaxPages 限制一次解析实际处理的页数（选中页数）；0=不限制。
	// API 层用它落实 max_pages_per_file，同时允许大文件通过 page_range 只解析子集。
	MaxPages int
	// OnProgress 在每页完成后回调（done/total 为已处理/总页数）。
	OnProgress func(done, total int)
}

// ParseError 是带对外错误码的解析错误（供 API 映射到错误信封）。
type ParseError struct {
	Code    string
	Message string
}

func (e *ParseError) Error() string { return e.Message }

func parseErr(code, format string, args ...any) error {
	return &ParseError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Run 同步执行任务全程并把结果写入 jobs（供 parse-cli 使用）。
// 返回值仅用于日志；任务成败一律体现在 job 状态上。
func (s *Service) Run(jobID, filename string, data []byte) error {
	ctx := s.deps.Jobs.Ctx(jobID)
	if ctx == nil {
		return fmt.Errorf("pipeline: unknown job %s", jobID)
	}
	if err := s.deps.Jobs.MarkRunning(jobID); err != nil {
		return fmt.Errorf("pipeline: mark running: %w", err)
	}
	doc, err := s.Parse(ctx, filename, data, ParseOptions{
		OnProgress: func(done, total int) { s.deps.Jobs.SetProgress(jobID, total, done) },
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // 任务已被取消，状态由 Cancel 写入
		}
		code := "internal"
		if pe, ok := err.(*ParseError); ok && pe.Code != "" {
			code = pe.Code
		}
		return s.fail(ctx, jobID, code, err.Error())
	}
	if err := s.deps.Jobs.Succeed(jobID, doc); err != nil {
		return fmt.Errorf("pipeline: succeed: %w", err)
	}
	s.log.Info("task succeeded", "task_id", jobID, "pages", len(doc.Pages),
		"duration_ms", doc.Meta.DurationMS)
	return nil
}

// Parse 在调用方 ctx 下执行一次完整解析，返回结果文档。
// 可被多个 goroutine 并发调用；任务级并发由 runSem 约束。
func (s *Service) Parse(ctx context.Context, filename string, data []byte, opts ParseOptions) (*result.Document, error) {
	select {
	case s.runSem <- struct{}{}:
		defer func() { <-s.runSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.parseDocument(ctx, filename, data, opts)
}

// parseDocument 执行渲染→逐页处理→组装结果（调用方已持有 runSem）。
func (s *Service) parseDocument(ctx context.Context, filename string, data []byte, opts ParseOptions) (*result.Document, error) {
	maxPixels := s.deps.MaxInputPixels
	if maxPixels <= 0 {
		maxPixels = maxInputPixels
	}
	maxDim := s.deps.MaxImageDimension
	if maxDim <= 0 {
		maxDim = maxImageDimension
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	var waitRender func()
	var closer func()
	// 停机顺序：先取消 → 等渲染 goroutine 退出 → 再关文档，
	// 保证 Close 不与进行中的 RenderPage 竞态（pdfium 实例非并发安全）。
	defer func() {
		cancelRun()
		if waitRender != nil {
			waitRender()
		}
		if closer != nil {
			closer()
		}
	}()

	start := time.Now()
	isPDF := bytes.HasPrefix(data, []byte("%PDF"))
	s.log.Info("parse started", "file", filename, "bytes", len(data), "pdf", isPDF,
		"page_range", opts.PageRange, "two_stage", !s.deps.SingleStage,
		"dpi", s.deps.RenderDPI, "max_edge", s.deps.RenderMaxEdge)

	var (
		pagesCh <-chan renderedPage
		total   int
	)
	if isPDF {
		doc, err := s.deps.Renderer.Open(runCtx, data)
		if err != nil {
			return nil, parseErr("internal", "open pdf: %v", err)
		}
		closer = func() { _ = doc.Close() }
		count := doc.PageCount()
		if count <= 0 {
			return nil, parseErr("bad_request", "pdf has no pages")
		}
		selected, err := mineru.ParsePageRange(opts.PageRange, count)
		if err != nil {
			return nil, parseErr("invalid_page_range", "%v", err)
		}
		if opts.MaxPages > 0 && len(selected) > opts.MaxPages {
			return nil, parseErr("page_limit_exceeded",
				"selected %d pages exceeds the limit of %d", len(selected), opts.MaxPages)
		}
		total = len(selected)
		s.log.Info("pdf opened", "file", filename, "pages", count,
			"selected_pages", total, "page_range", opts.PageRange)
		pagesCh, waitRender = s.renderPipeline(runCtx, doc, selected)
	} else {
		// 解压炸弹防线：先看头部尺寸，再真正解码
		icfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, parseErr("unsupported_type",
				"input is neither PDF nor a supported image")
		}
		if icfg.Width*icfg.Height > maxPixels || icfg.Width > maxDim || icfg.Height > maxDim {
			return nil, parseErr("too_large",
				"image dimensions %dx%d exceed limit (%d pixels, max edge %d)",
				icfg.Width, icfg.Height, maxPixels, maxDim)
		}
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, parseErr("unsupported_type",
				"input is neither PDF nor a supported image")
		}
		b := img.Bounds()
		s.log.Info("image loaded", "file", filename, "width", b.Dx(), "height", b.Dy())
		if selected, err := mineru.ParsePageRange(opts.PageRange, 1); err != nil || len(selected) != 1 || selected[0] != 0 {
			return nil, parseErr("invalid_page_range", "page_range is only supported for PDF input")
		}
		total = 1
		ch := make(chan renderedPage, 1)
		ch <- renderedPage{index: 0, img: img}
		close(ch)
		pagesCh = ch
	}

	// 页面级流水：PageConcurrency>1 时下一页的布局检测与上一页的区域识别重叠，
	// 后端能同时看到多页的请求（合批更满）。结果按页序组装，输出与串行一致。
	//
	// 失败隔离分两档：
	//   - 渲染失败、页超时：整份文档立即终止（渲染池/后端已经不可用，
	//     继续跑只会产出更多坏页）；
	//   - 单页处理失败：留一个空页 + 告警继续，只有失败页数超过容忍上限
	//     （或全部失败）才终止。41 页里坏 1 页，不该让另外 40 页作废。
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		fatalErr  error // 渲染失败/页超时：终止整份文档
		fatalPage = -1  // 出错页下标；-1 表示渲染阶段失败
		failCount int   // 已隔离的失败页数
		firstFail error // 第一个被隔离的页面错误（汇总进最终错误/告警）
		failPage  = -1
		done      atomic.Int32
		submitted int
	)
	results := make([]pageResult, total)
	order := make([]int, total)
	pageSem := make(chan struct{}, s.deps.PageConcurrency)

submit:
	for rp := range pagesCh {
		if rp.err != nil {
			mu.Lock()
			if fatalErr == nil {
				fatalErr = fmt.Errorf("render page %d: %w", rp.index+1, rp.err)
				fatalPage = -1
			}
			mu.Unlock()
			cancelRun()
			break
		}
		select {
		case pageSem <- struct{}{}:
		case <-runCtx.Done():
			break submit
		}
		mu.Lock()
		if fatalErr != nil {
			mu.Unlock()
			<-pageSem
			break submit
		}
		i := submitted
		submitted++
		order[i] = rp.index
		mu.Unlock()

		wg.Add(1)
		go func(i int, rp renderedPage) {
			defer wg.Done()
			defer func() { <-pageSem }()

			pageStart := time.Now()
			pr, err := s.processPage(runCtx, rp.index, rp.img)
			if err != nil {
				if runCtx.Err() != nil {
					return // 用户取消：Run 会返回 ctx.Err()，不必记成页面失败
				}
				if errors.Is(err, context.DeadlineExceeded) {
					mu.Lock()
					if fatalErr == nil {
						fatalErr = err
						fatalPage = rp.index
					}
					mu.Unlock()
					cancelRun()
					return
				}
				// 单页失败：留空页 + 告警，继续处理其它页。
				ib := rp.img.Bounds()
				pr = pageResult{
					width:    ib.Dx(),
					height:   ib.Dy(),
					warnings: []string{fmt.Sprintf("page failed: %v", err)},
				}
				mu.Lock()
				failCount++
				if firstFail == nil {
					firstFail = err
					failPage = rp.index
				}
				mu.Unlock()
				s.log.Warn("page failed; leaving it empty and continuing",
					"page", rp.index+1, "error", err)
			}
			pr.pageMS = time.Since(pageStart).Milliseconds()
			results[i] = pr
			n := int(done.Add(1))
			s.log.Info("page processed", "page", rp.index+1, "done", n, "total", total,
				"duration_ms", pr.pageMS,
				"layout_ms", pr.layoutMS, "recognize_ms", pr.recognizeMS, "calls", pr.recognized,
				"blocks", len(pr.blocks), "markdown_chars", len(pr.markdown),
				"warnings", len(pr.warnings))
			if opts.OnProgress != nil {
				opts.OnProgress(n, total)
			}
		}(i, rp)
	}
	wg.Wait()

	mu.Lock()
	fatal, fPage, nFailed, firstPageErr, firstErrPage :=
		fatalErr, fatalPage, failCount, firstFail, failPage
	mu.Unlock()

	if err := fatal; err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, parseErr("timeout",
				"page %d exceeded per_page_timeout (%s)", fPage+1, s.deps.PerPageTimeout)
		}
		if fPage < 0 {
			return nil, parseErr("internal", "%v", err)
		}
		return nil, parseErr("internal", "page %d: %v", fPage+1, err)
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 容忍少量坏页：max(2, 页数的 10%)。超过上限或全部失败才判整份失败，
	// 否则把失败汇总成文档级告警，其余页照常输出。
	maxFailedPages := submitted / 10
	if maxFailedPages < 2 {
		maxFailedPages = 2
	}
	if nFailed > 0 && (nFailed == submitted || nFailed > maxFailedPages) {
		return nil, parseErr("internal",
			"%d of %d pages failed (first: page %d: %v)",
			nFailed, submitted, firstErrPage+1, firstPageErr)
	}
	var pageFailWarning string
	if nFailed > 0 {
		pageFailWarning = fmt.Sprintf("%d of %d pages failed and were left empty (first: page %d: %v)",
			nFailed, submitted, firstErrPage+1, firstPageErr)
		s.log.Warn("parse finished with failed pages", "pages_failed", nFailed,
			"pages_total", submitted, "first_page", firstErrPage+1, "error", firstPageErr)
	}

	var (
		pages    = make([]result.Page, 0, submitted)
		warnings []string
		images   []result.Image
		seenImg  = make(map[string]struct{})
		mdParts  = make([]string, 0, submitted)
	)
	if pageFailWarning != "" {
		// 放在最前面：客户端先看到"有页失败"，再看逐页明细。
		warnings = append(warnings, pageFailWarning)
	}
	for i := 0; i < submitted; i++ {
		pr, idx := results[i], order[i]
		for _, w := range pr.warnings {
			warnings = append(warnings, fmt.Sprintf("page %d: %s", idx+1, w))
		}
		pages = append(pages, result.Page{
			Index:    idx,
			Width:    pr.width,
			Height:   pr.height,
			Markdown: pr.markdown,
			Blocks:   pr.blocks,
			Warnings: pr.warnings,
		})
		mdParts = append(mdParts, pr.markdown)
		for _, img := range pr.images {
			if _, ok := seenImg[img.Name]; ok {
				continue
			}
			seenImg[img.Name] = struct{}{}
			images = append(images, img)
		}
	}

	doc := &result.Document{
		Meta: result.Meta{
			Filename:   filename,
			Pages:      total,
			Backend:    s.deps.BackendName,
			DurationMS: time.Since(start).Milliseconds(),
			Model:      s.deps.ModelName,
			Warnings:   warnings,
		},
		FullMarkdown: strings.Join(mdParts, "\n\n"),
		Pages:        pages,
		Images:       images,
	}
	s.log.Info("parse finished", "file", filename, "pages", total,
		"duration_ms", doc.Meta.DurationMS, "markdown_chars", len(doc.FullMarkdown),
		"warnings", len(warnings))
	return doc, nil
}

// processPage 在单页超时内执行 MinerU 两阶段处理（或回退单阶段）。
func (s *Service) processPage(ctx context.Context, index int, img image.Image) (pageResult, error) {
	pageCtx, cancel := context.WithTimeout(ctx, s.deps.PerPageTimeout)
	defer cancel()

	b := img.Bounds()
	pr := pageResult{width: b.Dx(), height: b.Dy()}

	if s.deps.SingleStage {
		return s.processSingleStage(pageCtx, index, img, pr)
	}

	layoutImg := imaging.LayoutImage(img, s.deps.LayoutImageSize)
	layoutStart := time.Now()
	layoutOut, err := s.recognize(pageCtx, layoutImg, prompt.LayoutDetection)
	if err != nil {
		if !errors.Is(err, infer.ErrPartialOutput) {
			return pageResult{}, err
		}
		// 有损成功：用已经生成的那部分布局。若解析不出块，下面的空布局
		// 回退会兜住（整页识别），页面仍然有内容。
		pr.warnings = append(pr.warnings,
			"layout detection truncated (backend resource limit)")
	}
	blocks, warns := mineru.ParseLayout(layoutOut, s.opts)
	pr.warnings = append(pr.warnings, warns...)
	pr.layoutMS = time.Since(layoutStart).Milliseconds()
	lb := layoutImg.Bounds()
	s.log.Info("layout detected", "page", index+1, "blocks", len(blocks),
		"duration_ms", pr.layoutMS,
		"input", fmt.Sprintf("%dx%d", lb.Dx(), lb.Dy()),
		"output_chars", len(layoutOut), "warnings", len(warns))
	if len(blocks) == 0 {
		// 模型未按记号流输出（或输出为空）：回退整页识别，保证任务可用。
		s.log.Warn("layout detection unavailable; falling back to whole-page recognition",
			"page", index+1, "output_chars", len(layoutOut))
		pr.warnings = append(pr.warnings,
			"layout detection unavailable, fell back to whole-page recognition")
		return s.processSingleStage(pageCtx, index, img, pr)
	}

	sourceBlocks := len(blocks)
	blocks, tasks := mineru.PrepareExtract(blocks, s.opts)
	s.log.Debug("blocks prepared", "page", index+1, "blocks", len(blocks),
		"filtered", sourceBlocks-len(blocks), "to_recognize", len(tasks))

	// 区域识别并发提交：后端按多序列合批解码，同时在途的请求越多单批越划算。
	// 并发度由 inference.concurrency 信号量约束（recognize 里限流）；
	// 结果按 tasks 下标回收，保证输出顺序与串行时完全一致。
	//
	// 块之间互相隔离：某个块失败（或后端因资源问题只交回半截）不会连坐同页
	// 其它块。只有整页所有区域都失败时，这一页才算失败，交给页面级隔离。
	type blockOut struct {
		content string
		durMS   int64
		warn    string
		skip    bool // 空裁剪：该块不产出内容，不计为失败
		err     error
	}
	outs := make([]blockOut, len(tasks))
	var wg sync.WaitGroup
	for i := range tasks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			task := tasks[i]
			blk := blocks[task.Index]
			minEdge := s.deps.MinImageEdge
			bbox := blk.BBox
			if task.Task == prompt.ImageAnalysis {
				if s.deps.ImageAnalysisMinEdge > minEdge {
					minEdge = s.deps.ImageAnalysisMinEdge
				}
				bbox = expandBBox(bbox, s.deps.ImageAnalysisMargin)
			}
			blockStart := time.Now()
			crop := imaging.CropBlock(img, bbox, blk.Angle,
				minEdge, s.deps.MaxImageEdgeRatio)
			if crop == nil {
				outs[i].skip = true
				outs[i].warn = fmt.Sprintf("skipped %s block with empty crop at [%v]", blk.Type, blk.BBox)
				s.log.Debug("skipped empty crop", "page", index+1, "type", blk.Type)
				return
			}
			out, err := s.recognize(pageCtx, crop, task.Task)
			outs[i].durMS = time.Since(blockStart).Milliseconds()
			if err != nil && !errors.Is(err, infer.ErrPartialOutput) {
				outs[i].err = err
				return
			}
			if err != nil {
				// 有损成功：用已生成的内容，记一条告警。
				outs[i].warn = fmt.Sprintf("%s block output truncated (backend resource limit)", blk.Type)
			}
			if task.Task == prompt.ImageAnalysis {
				if cleaned, degenerate := mineru.SanitizeImageAnalysisOutput(out); degenerate {
					outs[i].warn = fmt.Sprintf("discarded degenerate %s output (%d chars)", blk.Type, len(out))
					s.log.Warn("discarded degenerate image analysis output",
						"page", index+1, "type", blk.Type, "chars", len(out))
					out = cleaned
				}
			}
			outs[i].content = out
			cb := crop.Bounds()
			s.log.Debug("block recognized", "page", index+1, "index", task.Index,
				"type", blk.Type, "prompt", strings.TrimSpace(task.Task.String()),
				"crop", fmt.Sprintf("%dx%d", cb.Dx(), cb.Dy()),
				"duration_ms", outs[i].durMS, "chars", len(out), "partial", err != nil)
		}(i)
	}
	wg.Wait()
	if err := pageCtx.Err(); err != nil {
		// 页超时 / 整份取消：不是单块能解决的问题，交给上层。
		return pageResult{}, err
	}
	failed := 0
	var firstErr error
	for i := range outs {
		pr.recognizeMS += outs[i].durMS
		if outs[i].err == nil {
			continue
		}
		if firstErr == nil {
			firstErr = outs[i].err
		}
		failed++
		blk := blocks[tasks[i].Index]
		pr.warnings = append(pr.warnings,
			fmt.Sprintf("%s block at [%v] failed: %v", blk.Type, blk.BBox, outs[i].err))
		s.log.Warn("block recognition failed", "page", index+1,
			"type", blk.Type, "bbox", blk.BBox, "error", outs[i].err)
	}
	if len(tasks) > 0 && failed == len(tasks) {
		// 所有区域都失败：这一页确实没有可用内容，由页面级隔离决定去留。
		return pageResult{}, firstErr
	}
	for i := range outs {
		if outs[i].skip {
			pr.warnings = append(pr.warnings, outs[i].warn)
			continue
		}
		if outs[i].err != nil {
			continue
		}
		if outs[i].warn != "" {
			pr.warnings = append(pr.warnings, outs[i].warn)
		}
		blocks[tasks[i].Index].Content = outs[i].content
		pr.recognized++
	}

	blocks = mineru.PostProcess(blocks, s.postOpts)
	// 后处理会把 pure_table/pure_formula 的图像块改判为表格/公式，
	// 因此抽取素材放在后处理之后：只为最终仍是 image/chart 的块保存图片。
	pr.images = s.extractImages(img, blocks)
	pr.markdown = mineru.MarkdownWithOptions(blocks, mineru.MarkdownOptions{
		IncludeChartDetails: s.deps.IncludeChartDetails,
		PageIndex:           index,
	})
	pr.blocks = mineru.ResultBlocks(blocks, index)
	s.log.Debug("page post-processed", "page", index+1, "blocks", len(blocks),
		"result_blocks", len(pr.blocks), "images", len(pr.images),
		"markdown_chars", len(pr.markdown))
	return pr, nil
}

// expandBBox 按块宽高的比例向四周外扩归一化 bbox，结果限制在 [0,1]。
func expandBBox(bbox [4]float64, margin float64) [4]float64 {
	if margin <= 0 {
		return bbox
	}
	dx := (bbox[2] - bbox[0]) * margin
	dy := (bbox[3] - bbox[1]) * margin
	clamp := func(v float64) float64 {
		if v < 0 {
			return 0
		}
		if v > 1 {
			return 1
		}
		return v
	}
	return [4]float64{
		clamp(bbox[0] - dx), clamp(bbox[1] - dy),
		clamp(bbox[2] + dx), clamp(bbox[3] + dy),
	}
}

// extractImages 为 image/chart 块裁剪原始图片，按内容哈希命名
// （sha256.jpg），并把文件名写回版面块供 Markdown 输出 ![](images/<name>)。
func (s *Service) extractImages(page image.Image, blocks []mineru.Block) []result.Image {
	var out []result.Image
	for i := range blocks {
		if blocks[i].Type != mineru.TypeImage && blocks[i].Type != mineru.TypeChart {
			continue
		}
		crop := imaging.CropImage(page, blocks[i].BBox, blocks[i].Angle)
		if crop == nil {
			continue
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, crop, &jpeg.Options{Quality: 90}); err != nil {
			s.log.Warn("image encode failed", "type", blocks[i].Type, "error", err)
			continue
		}
		sum := sha256.Sum256(buf.Bytes())
		name := hex.EncodeToString(sum[:]) + ".jpg"
		blocks[i].ImageName = name
		out = append(out, result.Image{Name: name, Data: buf.Bytes()})
	}
	return out
}

// processSingleStage 是回退路径：整页按像素预算预处理后直接识别为 markdown。
func (s *Service) processSingleStage(ctx context.Context, index int, img image.Image, pr pageResult) (pageResult, error) {
	start := time.Now()
	prepared := imaging.Prepare(img, s.deps.MaxPixels)
	pb := prepared.Bounds()
	md, err := s.recognize(ctx, prepared, prompt.TextRecognition)
	if err != nil {
		if !errors.Is(err, infer.ErrPartialOutput) {
			return pageResult{}, err
		}
		pr.warnings = append(pr.warnings,
			"whole-page recognition truncated (backend resource limit)")
	}
	blocks, warns := mdparse.Parse(md, index)
	pr.warnings = append(pr.warnings, warns...)
	pr.markdown = md
	pr.blocks = blocks
	s.log.Info("page recognized (single-stage)", "page", index+1,
		"duration_ms", time.Since(start).Milliseconds(),
		"input", fmt.Sprintf("%dx%d", pb.Dx(), pb.Dy()),
		"markdown_chars", len(md), "blocks", len(blocks), "warnings", len(warns))
	return pr, nil
}

// renderPipeline 按给定页下标以 prefetch 缓冲并发渲染页图像；
// 返回的 wait 等待渲染 goroutine 退出。
func (s *Service) renderPipeline(ctx context.Context, doc Doc, indexes []int) (<-chan renderedPage, func()) {
	ch := make(chan renderedPage, s.deps.Prefetch)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(ch)
		for _, i := range indexes {
			if ctx.Err() != nil {
				return
			}
			start := time.Now()
			img, err := s.renderPage(ctx, doc, i)
			if err != nil {
				s.log.Warn("page render failed", "page", i+1, "error", err)
			} else {
				b := img.Bounds()
				s.log.Debug("page rendered", "page", i+1, "width", b.Dx(), "height", b.Dy(),
					"duration_ms", time.Since(start).Milliseconds())
			}
			select {
			case ch <- renderedPage{index: i, img: img, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return ch, wg.Wait
}

// renderPage 按 MinerU 规则确定渲染尺寸：scale = dpi/72，
// 若长边 * scale 超过 maxRenderEdge 则改用 maxRenderEdge/长边。
func (s *Service) renderPage(ctx context.Context, doc Doc, i int) (image.Image, error) {
	wpt, hpt, err := doc.PageSize(i)
	if err != nil {
		return nil, err
	}
	scale := float64(s.deps.RenderDPI) / 72.0
	if longSide := math.Max(wpt, hpt); longSide > 0 && s.deps.RenderMaxEdge > 0 {
		if longSide*scale > float64(s.deps.RenderMaxEdge) {
			scale = float64(s.deps.RenderMaxEdge) / longSide
		}
	}
	w := int(math.Round(wpt * scale))
	h := int(math.Round(hpt * scale))
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	return doc.RenderPage(ctx, i, w, h)
}

// recognizeRetryDelay 是识别失败后重试前的等待：模型侧偶发失败（KV 耗尽、
// 单次解码出错）后端需要一点时间回收状态，稍等再提交比立刻重试成功率高。
const recognizeRetryDelay = 200 * time.Millisecond

// recognize 在信号量约束下执行一次 VLM 识别（超时由页级 ctx 控制）。
//
// 一次失败就重试一次：单页里几十个块，任何一个块失败都会让这一页少一块内容；
// 重试的代价远小于丢掉内容。确定性错误（prompt 超预算、任务取消）会立刻再次
// 失败，不会放大耗时。infer.ErrPartialOutput 是资源受限下的"有损成功"：后端
// 已经把生成到一半的内容交回来了，重试既救不回那半截，又要再花一次前填，
// 因此直接返回，由调用方按告警处理。
func (s *Service) recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	out, err := s.recognizeOnce(ctx, img, task)
	if err == nil || errors.Is(err, infer.ErrPartialOutput) || ctx.Err() != nil ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return out, err
	}
	s.log.Warn("vlm recognize failed; retrying once", "task", task.String(), "error", err)
	select {
	case <-time.After(recognizeRetryDelay):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	out, err2 := s.recognizeOnce(ctx, img, task)
	if err2 != nil {
		return "", fmt.Errorf("%w (retry: %v)", err, err2)
	}
	return out, nil
}

// recognizeOnce 在信号量约束下执行一次 VLM 识别。
func (s *Service) recognizeOnce(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return s.deps.Backend.Recognize(ctx, img, task)
}

// fail 写入失败状态（任务已取消时静默跳过）。
func (s *Service) fail(ctx context.Context, jobID, code, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := s.deps.Jobs.Fail(jobID, code, message); err != nil {
		return err
	}
	s.log.Warn("task failed", "task_id", jobID, "code", code, "error", message)
	return errors.New(message)
}
