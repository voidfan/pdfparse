// Package pipeline orchestrates a single parse job: input dispatch (PDF/image) → per-page rendering
// (prefetch pipeline) → MinerU two-stage layout processing (layout detection → region crop recognition →
// post-processing → markdown assembly) → result written to jobs.
//
// The two-stage flow aligns with MinerU (mineru-vl-utils MinerUClient):
//   - PDFs are rendered at 200 DPI (long edge no more than 3500px); image inputs use the original image directly;
//   - the whole page is scaled to 1036×1036 for "Layout Detection:";
//   - after cropping by the parsed blocks, rotating by angle, and normalizing by short edge/aspect ratio,
//     recognition is run separately with the Text/Table/Formula/Image Analysis prompts;
//   - deterministic post-processing such as OTSL→HTML, formula delimiters, and merge_prev merging.
//
// When layout output is unavailable, it automatically falls back to single-stage whole-page "Text Recognition:",
// ensuring the job still completes when the model output is abnormal.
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

// Doc is structurally compatible with pdf.Doc (dependency inversion, for test doubles).
type Doc interface {
	PageCount() int
	PageSize(i int) (width, height float64, err error)
	RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error)
	Close() error
}

// Renderer is structurally compatible with pdf.Renderer.
type Renderer interface {
	Open(ctx context.Context, data []byte) (Doc, error)
	Close() error
}

// Deps holds Service dependencies. When MinerU two-stage parameters are zero, upstream defaults are used.
type Deps struct {
	Renderer       Renderer
	Backend        infer.InferenceBackend
	Jobs           *jobs.Manager
	Concurrency    int
	RunConcurrency int // max number of jobs running at once (render pool/memory constraint), default 2
	// PageConcurrency is the number of pages processed at once within the same job: when >1, the next page's layout detection
	// can overlap the previous page's region recognition (batched decode needs multiple requests in flight). Default 1.
	PageConcurrency int
	PerPageTimeout  time.Duration
	MaxPixels       int
	// MaxInputPixels / MaxImageDimension are the input image decode size limits (decompression bomb protection).
	MaxInputPixels    int
	MaxImageDimension int
	Prefetch          int
	BackendName       string // written to Meta.Backend
	ModelName         string // written to Meta.Model
	Logger            *slog.Logger

	// SingleStage disables the two-stage flow and falls back to whole-page "Text Recognition:".
	SingleStage bool
	// RenderDPI is the PDF render DPI (MinerU default 200).
	RenderDPI int
	// RenderMaxEdge is the rendered image long-edge limit (MinerU default 3500px).
	RenderMaxEdge int
	// LayoutImageSize is the layout detection input edge length (MinerU default 1036).
	LayoutImageSize int
	// MinImageEdge / MaxImageEdgeRatio are the short-edge lower bound and max aspect ratio for region crops.
	MinImageEdge      int
	MaxImageEdgeRatio float64
	// ImageAnalysis enables "Image Analysis:" recognition for image/chart.
	ImageAnalysis bool
	// ImageAnalysisImages also runs Image Analysis on generic image blocks.
	// Default false: only chart blocks are analyzed, so decorative photos and
	// screenshots cannot hallucinate text into the index.
	ImageAnalysisImages bool
	// IncludeChartDetails keeps <details> chart/table payloads in the
	// markdown (they always remain in structured_content/middle_json).
	IncludeChartDetails bool
	// ImageAnalysisMinEdge is the short-edge lower bound for image/chart analysis crops;
	// 0 means reuse MinImageEdge (consistent with upstream).
	ImageAnalysisMinEdge int
	// ImageAnalysisMargin expands the bbox by a fraction of the block width/height before image/chart cropping,
	// to catch axes/legends cropped off by the layout box; 0 means no expansion (consistent with upstream).
	ImageAnalysisMargin float64
	// Layout cleanup thresholds (all defaults consistent with upstream).
	DedupeIoU                 float64
	InternalBlockThreshold    float64
	ImageAnalysisMinBlockSize float64
	ImageAnalysisMinBlockArea float64
}

// Service runs parse jobs. Run may be called concurrently by multiple goroutines;
// job concurrency is bounded by RunConcurrency, inference concurrency by the Concurrency semaphore.
type Service struct {
	deps     Deps
	sem      chan struct{}
	runSem   chan struct{}
	log      *slog.Logger
	opts     mineru.Options
	postOpts mineru.PostOptions
}

// maxInputPixels is the fallback pixel limit after decoding a single input image (decompression bomb protection);
// in normal operation it is supplied by the inference.max_input_pixels config.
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

	// Per-stage timings (ms), written to the "page processed" log to locate bottlenecks.
	pageMS      int64
	layoutMS    int64
	recognizeMS int64
	recognized  int // number of region recognition calls (including image analysis)
}

// ParseOptions controls a single parse.
type ParseOptions struct {
	// PageRange is a 1-based page range ("1-5,8", "all", empty=whole document).
	// Only PDF is supported; images accept only empty/"all"/"1".
	PageRange string
	// MaxPages limits the number of pages actually processed in one parse (selected pages); 0=unlimited.
	// The API layer uses it to enforce max_pages_per_file while allowing large files to parse only a subset via page_range.
	MaxPages int
	// OnProgress is called after each page completes (done/total are processed/total pages).
	OnProgress func(done, total int)
}

// ParseError is a parse error carrying an external error code (for the API to map onto the error envelope).
type ParseError struct {
	Code    string
	Message string
}

func (e *ParseError) Error() string { return e.Message }

func parseErr(code, format string, args ...any) error {
	return &ParseError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Run synchronously executes the whole job and writes the result to jobs (used by parse-cli).
// The return value is only for logging; job success/failure is always reflected in the job status.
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
			return ctx.Err() // job already canceled; status is written by Cancel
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

// Parse runs a full parse under the caller's ctx and returns the result document.
// It may be called concurrently by multiple goroutines; job-level concurrency is bounded by runSem.
func (s *Service) Parse(ctx context.Context, filename string, data []byte, opts ParseOptions) (*result.Document, error) {
	select {
	case s.runSem <- struct{}{}:
		defer func() { <-s.runSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.parseDocument(ctx, filename, data, opts)
}

// parseDocument performs render→per-page processing→result assembly (the caller already holds runSem).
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
	// Shutdown order: cancel first → wait for the render goroutine to exit → then close the document,
	// ensuring Close does not race with an in-flight RenderPage (pdfium instances are not concurrency-safe).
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
		// Decompression bomb defense: check the header dimensions first, then actually decode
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

	// Page-level pipeline: when PageConcurrency>1, the next page's layout detection overlaps the previous page's region recognition,
	// so the backend can see requests from multiple pages at once (fuller batching). Results are assembled in page order, matching serial output.
	//
	// Failure isolation has two tiers:
	//   - render failure, page timeout: the whole document terminates immediately (the render pool/backend is already
	//     unavailable, continuing would only produce more bad pages);
	//   - single-page processing failure: leave an empty page + warning and continue; terminate only when the failed
	//     page count exceeds the tolerance limit (or all pages fail). 1 bad page out of 41 should not invalidate the other 40.
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		fatalErr  error // render failure/page timeout: terminate the whole document
		fatalPage = -1  // index of the failing page; -1 means the render stage failed
		failCount int   // number of isolated failed pages
		firstFail error // first isolated page error (aggregated into the final error/warning)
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
					return // user canceled: Run will return ctx.Err(), no need to record a page failure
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
				// Single-page failure: leave an empty page + warning and continue processing other pages.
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

	// Tolerate a few bad pages: max(2, 10% of pages). Fail the whole document only when the limit is exceeded or all pages fail;
	// otherwise aggregate the failures into a document-level warning and output the remaining pages as usual.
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
		// Put it first: the client sees "some pages failed" before the per-page details.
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

// processPage runs MinerU two-stage processing within the per-page timeout (or falls back to single-stage).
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
		// Partial success: use the layout part already generated. If blocks cannot be parsed, the empty-layout
		// fallback below handles it (whole-page recognition), so the page still has content.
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
		// The model did not emit a token stream (or output was empty): fall back to whole-page recognition to keep the job usable.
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

	// Region recognition submitted concurrently: the backend batches decode across multiple sequences, so more requests in flight
	// make each batch more efficient. Concurrency is bounded by the inference.concurrency semaphore (throttled in recognize);
	// results are collected by tasks index, guaranteeing output order identical to serial execution.
	//
	// Blocks are isolated from each other: one block failing (or the backend returning only half due to resource issues) does not
	// affect other blocks on the same page. The page counts as failed only when all regions on it fail, handled by page-level isolation.
	type blockOut struct {
		content string
		durMS   int64
		warn    string
		skip    bool // empty crop: this block produces no content and does not count as a failure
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
				// Partial success: use the content already generated and record a warning.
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
		// Page timeout / whole-document cancel: not something a single block can solve; hand it to the upper layer.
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
		// All regions failed: this page truly has no usable content; page-level isolation decides whether it stays.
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
	// Post-processing reclassifies pure_table/pure_formula image blocks into tables/formulas,
	// so asset extraction happens after post-processing: save images only for blocks still image/chart in the end.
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

// expandBBox expands the normalized bbox outward by a fraction of the block width/height, clamped to [0,1].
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

// extractImages crops the original image for image/chart blocks, naming them by content hash
// (sha256.jpg), and writes the filename back to the layout block for markdown output ![](images/<name>).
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

// processSingleStage is the fallback path: preprocess the whole page under the pixel budget, then recognize it directly as markdown.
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

// renderPipeline concurrently renders page images for the given page indexes with a prefetch buffer;
// the returned wait waits for the render goroutine to exit.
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

// renderPage determines the render size per MinerU rules: scale = dpi/72,
// and if long edge * scale exceeds maxRenderEdge, uses maxRenderEdge/long edge instead.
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

// recognizeRetryDelay is the wait before retrying after a recognition failure: occasional model-side failures (KV exhaustion,
// a single decode error) need a moment for the backend to reclaim state; a short wait succeeds more often than an immediate retry.
const recognizeRetryDelay = 200 * time.Millisecond

// recognize runs one VLM recognition under the semaphore constraint (timeout controlled by the page-level ctx).
//
// Retry once after a failure: dozens of blocks per page, and any block failing loses content for that page;
// the cost of a retry is far less than dropping content. Deterministic errors (prompt over budget, task canceled) fail again
// immediately and do not inflate latency. infer.ErrPartialOutput is a "partial success" under resource limits: the backend
// has already returned the half-generated content; a retry cannot recover that half and would spend another prefill,
// so it returns directly and the caller handles it as a warning.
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

// recognizeOnce runs one VLM recognition under the semaphore constraint.
func (s *Service) recognizeOnce(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return s.deps.Backend.Recognize(ctx, img, task)
}

// fail writes the failure status (silently skipped if the job is already canceled).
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
