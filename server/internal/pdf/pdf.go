// Package pdf renders PDF documents into page images.
//
// By default it prefers the platform-native renderer (CoreGraphics on macOS),
// because PDFium's WebAssembly build has no system font fallback: a PDF without
// embedded CJK fonts would render Chinese as blank. Other platforms (and when explicitly forced) use go-pdfium WASM.
package pdf

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log"
	"math"
	"os"
	"strings"
	"time"

	pdfiumlib "github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
)

// Renderer opens PDF documents.
type Renderer interface {
	Open(ctx context.Context, data []byte) (Doc, error)
	// Close releases the underlying WASM pool.
	Close() error
}

// Doc is an opened PDF document. Not concurrency-safe: a Doc allows only one render call at a time.
type Doc interface {
	PageCount() int
	// PageSize returns the original size of page i (unit: pt, 1pt = 1/72 inch).
	PageSize(i int) (width, height float64, err error)
	// RenderPage renders page i (0-based) to an image with width/height not exceeding maxW/maxH.
	RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error)
	Close() error
}

// Options are PDFium WASM pool params; zero values use fallback defaults.
type Options struct {
	InstanceTimeout time.Duration // Timeout for acquiring an instance
	MinIdle         int
	MaxIdle         int
	MaxTotal        int
}

// errPlatformUnsupported means the current platform has no native renderer; callers should fall back to PDFium.
var errPlatformUnsupported = errors.New("pdf: native renderer not available on this platform")

type wasmRenderer struct {
	pool            pdfiumlib.Pool
	instanceTimeout time.Duration
}

// NewRenderer selects the most suitable renderer for the current platform.
//
// macOS prefers CoreGraphics: PDFium's WASM build cannot load system fonts
// (go-pdfium does not implement fpdf_sysfontinfo), so a PDF without embedded
// CJK fonts renders Chinese as blank; CoreGraphics uses system font fallback
// and renders such documents correctly. Other platforms (and when initialization fails) fall back to PDFium WASM.
//
// You can force the choice with MINERU_PDF_RENDERER=pdfium|coregraphics.
func NewRenderer(opts Options) (Renderer, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MINERU_PDF_RENDERER"))) {
	case "pdfium", "wasm":
		return newPDFiumRenderer(opts)
	case "coregraphics", "cg", "native":
		return newPlatformRenderer(opts)
	}
	if r, err := newPlatformRenderer(opts); err == nil {
		return r, nil
	} else if !errors.Is(err, errPlatformUnsupported) {
		log.Printf("[pdf] native renderer unavailable, falling back to pdfium: %v", err)
	}
	return newPDFiumRenderer(opts)
}

// newPDFiumRenderer initializes the PDFium WASM pool (wazero, in-process).
func newPDFiumRenderer(opts Options) (Renderer, error) {
	if opts.InstanceTimeout <= 0 {
		opts.InstanceTimeout = 30 * time.Second
	}
	if opts.MinIdle <= 0 {
		opts.MinIdle = 1
	}
	if opts.MaxIdle <= 0 {
		opts.MaxIdle = 2
	}
	if opts.MaxTotal <= 0 {
		opts.MaxTotal = opts.MaxIdle
	}
	pool, err := webassembly.Init(webassembly.Config{
		MinIdle:  opts.MinIdle,
		MaxIdle:  opts.MaxIdle,
		MaxTotal: opts.MaxTotal,
	})
	if err != nil {
		return nil, fmt.Errorf("pdf: init pdfium wasm pool: %w", err)
	}
	return &wasmRenderer{pool: pool, instanceTimeout: opts.InstanceTimeout}, nil
}

func (r *wasmRenderer) Open(ctx context.Context, data []byte) (Doc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("pdf: empty document data")
	}
	instance, err := r.pool.GetInstance(r.instanceTimeout)
	if err != nil {
		return nil, fmt.Errorf("pdf: acquire pdfium instance: %w", err)
	}
	buf := append([]byte(nil), data...)
	opened, err := instance.OpenDocument(&requests.OpenDocument{File: &buf})
	if err != nil {
		instance.Close()
		return nil, fmt.Errorf("pdf: open document: %w", err)
	}
	cnt, err := instance.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: opened.Document})
	if err != nil {
		instance.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: opened.Document})
		instance.Close()
		return nil, fmt.Errorf("pdf: get page count: %w", err)
	}
	return &wasmDoc{instance: instance, doc: opened.Document, pages: cnt.PageCount}, nil
}

func (r *wasmRenderer) Close() error {
	return r.pool.Close()
}

type wasmDoc struct {
	instance pdfiumlib.Pdfium
	doc      references.FPDF_DOCUMENT
	pages    int
	closed   bool
}

func (d *wasmDoc) PageCount() int { return d.pages }

func (d *wasmDoc) PageSize(i int) (float64, float64, error) {
	if d.closed {
		return 0, 0, errors.New("pdf: document closed")
	}
	if i < 0 || i >= d.pages {
		return 0, 0, fmt.Errorf("pdf: page index %d out of range [0,%d)", i, d.pages)
	}
	size, err := d.instance.FPDF_GetPageSizeByIndex(&requests.FPDF_GetPageSizeByIndex{
		Document: d.doc, Index: i,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("pdf: page size: %w", err)
	}
	if size.Width <= 0 || size.Height <= 0 {
		return 0, 0, fmt.Errorf("pdf: invalid page size %vx%v", size.Width, size.Height)
	}
	return size.Width, size.Height, nil
}

func (d *wasmDoc) RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.closed {
		return nil, errors.New("pdf: document closed")
	}
	if i < 0 || i >= d.pages {
		return nil, fmt.Errorf("pdf: page index %d out of range [0,%d)", i, d.pages)
	}
	if maxW <= 0 || maxH <= 0 {
		return nil, errors.New("pdf: maxW/maxH must be positive")
	}

	size, err := d.instance.FPDF_GetPageSizeByIndex(&requests.FPDF_GetPageSizeByIndex{
		Document: d.doc, Index: i,
	})
	if err != nil {
		return nil, fmt.Errorf("pdf: page size: %w", err)
	}
	if size.Width <= 0 || size.Height <= 0 {
		return nil, fmt.Errorf("pdf: invalid page size %vx%v", size.Width, size.Height)
	}

	// The target size is computed by the caller per MinerU rules (DPI/72, long-edge cap)
	// and passed in; here we only fit proportionally, with no extra scale cap.
	scale := math.Min(float64(maxW)/size.Width, float64(maxH)/size.Height)
	w := max(1, int(math.Round(size.Width*scale)))
	h := max(1, int(math.Round(size.Height*scale)))

	bitmap, err := d.instance.FPDFBitmap_Create(&requests.FPDFBitmap_Create{
		Width: w, Height: h, Alpha: 0, // 0=opaque, format BGRA, stride=4w
	})
	if err != nil {
		return nil, fmt.Errorf("pdf: create bitmap: %w", err)
	}
	defer d.instance.FPDFBitmap_Destroy(&requests.FPDFBitmap_Destroy{Bitmap: bitmap.Bitmap})

	if _, err := d.instance.FPDFBitmap_FillRect(&requests.FPDFBitmap_FillRect{
		Bitmap: bitmap.Bitmap, Left: 0, Top: 0, Width: w, Height: h,
		Color: 0xFFFFFFFF, // white background
	}); err != nil {
		return nil, fmt.Errorf("pdf: fill background: %w", err)
	}

	if _, err := d.instance.FPDF_RenderPageBitmap(&requests.FPDF_RenderPageBitmap{
		Bitmap: bitmap.Bitmap,
		Page:   requests.Page{ByIndex: &requests.PageByIndex{Document: d.doc, Index: i}},
		StartX: 0, StartY: 0, SizeX: w, SizeY: h,
	}); err != nil {
		return nil, fmt.Errorf("pdf: render page %d: %w", i, err)
	}

	bufResp, err := d.instance.FPDFBitmap_GetBuffer(&requests.FPDFBitmap_GetBuffer{Bitmap: bitmap.Bitmap})
	if err != nil {
		return nil, fmt.Errorf("pdf: get bitmap buffer: %w", err)
	}
	if len(bufResp.Buffer) < 4*w*h {
		return nil, fmt.Errorf("pdf: short bitmap buffer %d < %d", len(bufResp.Buffer), 4*w*h)
	}

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	src := bufResp.Buffer
	for p := 0; p < w*h; p++ {
		// PDFium BGRA → Go RGBA
		img.Pix[4*p+0] = src[4*p+2]
		img.Pix[4*p+1] = src[4*p+1]
		img.Pix[4*p+2] = src[4*p+0]
		img.Pix[4*p+3] = 255
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return img, nil
}

func (d *wasmDoc) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	_, err := d.instance.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: d.doc})
	instErr := d.instance.Close() // return to pool
	if err != nil {
		return fmt.Errorf("pdf: close document: %w", err)
	}
	return instErr
}
