//go:build darwin

package pdf

import (
	"context"
	"errors"
	"fmt"
	"image"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// CoreGraphics renderer for macOS.
//
// The PDFium WASM build used on other platforms has no system-font fallback
// (go-pdfium does not implement fpdf_sysfontinfo). PDFs that rely on a
// non-embedded CJK font — common in older Chinese journals, where the text is
// /Type0 /Encoding /GBK-EUC-H and the descriptor has no /FontFile — render
// their Chinese as blank pages, and the VLM then emits punctuation noise.
// CoreGraphics uses the OS font fallback and renders them correctly.
//
// purego is used instead of cgo so the service keeps building with
// CGO_ENABLED=0.

const (
	cgPDFMediaBox                 = 0
	cgImageAlphaPremultipliedLast = 1
)

type cgRect struct {
	X, Y, Width, Height float64
}

var (
	cgOnce sync.Once
	cgErr  error

	cfDataCreate                    func(alloc unsafe.Pointer, bytes *byte, length int) unsafe.Pointer
	cfRelease                       func(cf unsafe.Pointer)
	cgDataProviderCreateWithCFData  func(data unsafe.Pointer) unsafe.Pointer
	cgDataProviderRelease           func(p unsafe.Pointer)
	cgPDFDocumentCreateWithProvider func(p unsafe.Pointer) unsafe.Pointer
	cgPDFDocumentRelease            func(d unsafe.Pointer)
	cgPDFDocumentGetNumberOfPages   func(d unsafe.Pointer) int
	cgPDFDocumentGetPage            func(d unsafe.Pointer, pageNumber int) unsafe.Pointer
	cgPDFPageGetBoxRect             func(p unsafe.Pointer, box int) cgRect
	cgColorSpaceCreateDeviceRGB     func() unsafe.Pointer
	cgColorSpaceRelease             func(cs unsafe.Pointer)
	cgBitmapContextCreate           func(data unsafe.Pointer, width, height, bitsPerComponent, bytesPerRow int, space unsafe.Pointer, bitmapInfo uint32) unsafe.Pointer
	cgContextRelease                func(ctx unsafe.Pointer)
	cgContextSetRGBFillColor        func(ctx unsafe.Pointer, red, green, blue, alpha float64)
	cgContextFillRect               func(ctx unsafe.Pointer, rect cgRect)
	cgContextTranslateCTM           func(ctx unsafe.Pointer, tx, ty float64)
	cgContextScaleCTM               func(ctx unsafe.Pointer, sx, sy float64)
	cgContextDrawPDFPage            func(ctx, page unsafe.Pointer)
)

func initCoreGraphics() error {
	cgOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				cgErr = fmt.Errorf("pdf: init CoreGraphics bindings: %v", r)
			}
		}()
		cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation",
			purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			cgErr = fmt.Errorf("pdf: load CoreFoundation: %w", err)
			return
		}
		cg, err := purego.Dlopen("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics",
			purego.RTLD_LAZY|purego.RTLD_GLOBAL)
		if err != nil {
			cgErr = fmt.Errorf("pdf: load CoreGraphics: %w", err)
			return
		}
		purego.RegisterLibFunc(&cfDataCreate, cf, "CFDataCreate")
		purego.RegisterLibFunc(&cfRelease, cf, "CFRelease")
		purego.RegisterLibFunc(&cgDataProviderCreateWithCFData, cg, "CGDataProviderCreateWithCFData")
		purego.RegisterLibFunc(&cgDataProviderRelease, cg, "CGDataProviderRelease")
		purego.RegisterLibFunc(&cgPDFDocumentCreateWithProvider, cg, "CGPDFDocumentCreateWithProvider")
		purego.RegisterLibFunc(&cgPDFDocumentRelease, cg, "CGPDFDocumentRelease")
		purego.RegisterLibFunc(&cgPDFDocumentGetNumberOfPages, cg, "CGPDFDocumentGetNumberOfPages")
		purego.RegisterLibFunc(&cgPDFDocumentGetPage, cg, "CGPDFDocumentGetPage")
		purego.RegisterLibFunc(&cgPDFPageGetBoxRect, cg, "CGPDFPageGetBoxRect")
		purego.RegisterLibFunc(&cgColorSpaceCreateDeviceRGB, cg, "CGColorSpaceCreateDeviceRGB")
		purego.RegisterLibFunc(&cgColorSpaceRelease, cg, "CGColorSpaceRelease")
		purego.RegisterLibFunc(&cgBitmapContextCreate, cg, "CGBitmapContextCreate")
		purego.RegisterLibFunc(&cgContextRelease, cg, "CGContextRelease")
		purego.RegisterLibFunc(&cgContextSetRGBFillColor, cg, "CGContextSetRGBFillColor")
		purego.RegisterLibFunc(&cgContextFillRect, cg, "CGContextFillRect")
		purego.RegisterLibFunc(&cgContextTranslateCTM, cg, "CGContextTranslateCTM")
		purego.RegisterLibFunc(&cgContextScaleCTM, cg, "CGContextScaleCTM")
		purego.RegisterLibFunc(&cgContextDrawPDFPage, cg, "CGContextDrawPDFPage")
	})
	return cgErr
}

type cgRenderer struct{}

func newPlatformRenderer(Options) (Renderer, error) {
	if err := initCoreGraphics(); err != nil {
		return nil, err
	}
	return &cgRenderer{}, nil
}

func (r *cgRenderer) Open(ctx context.Context, data []byte) (Doc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("pdf: empty document data")
	}
	cfData := cfDataCreate(nil, &data[0], len(data))
	if cfData == nil {
		return nil, errors.New("pdf: create CFData")
	}
	defer cfRelease(cfData)

	provider := cgDataProviderCreateWithCFData(cfData)
	if provider == nil {
		return nil, errors.New("pdf: create CGDataProvider")
	}
	defer cgDataProviderRelease(provider)

	doc := cgPDFDocumentCreateWithProvider(provider)
	if doc == nil {
		return nil, errors.New("pdf: open document")
	}
	pages := cgPDFDocumentGetNumberOfPages(doc)
	if pages <= 0 {
		cgPDFDocumentRelease(doc)
		return nil, errors.New("pdf: document has no pages")
	}
	return &cgDoc{doc: doc, pages: pages}, nil
}

func (r *cgRenderer) Close() error { return nil }

type cgDoc struct {
	mu     sync.Mutex
	doc    unsafe.Pointer
	pages  int
	closed bool
}

func (d *cgDoc) PageCount() int { return d.pages }

func (d *cgDoc) page(i int) (unsafe.Pointer, cgRect, error) {
	if i < 0 || i >= d.pages {
		return nil, cgRect{}, fmt.Errorf("pdf: page index %d out of range [0,%d)", i, d.pages)
	}
	page := cgPDFDocumentGetPage(d.doc, i+1) // CoreGraphics page numbers are 1-based.
	if page == nil {
		return nil, cgRect{}, fmt.Errorf("pdf: get page %d", i+1)
	}
	box := cgPDFPageGetBoxRect(page, cgPDFMediaBox)
	if box.Width <= 0 || box.Height <= 0 {
		return nil, cgRect{}, fmt.Errorf("pdf: invalid page size %vx%v", box.Width, box.Height)
	}
	return page, box, nil
}

func (d *cgDoc) PageSize(i int) (float64, float64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, 0, errors.New("pdf: document closed")
	}
	_, box, err := d.page(i)
	if err != nil {
		return 0, 0, err
	}
	return box.Width, box.Height, nil
}

func (d *cgDoc) RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxW <= 0 || maxH <= 0 {
		return nil, errors.New("pdf: maxW/maxH must be positive")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errors.New("pdf: document closed")
	}
	page, box, err := d.page(i)
	if err != nil {
		return nil, err
	}

	scale := float64(maxW) / box.Width
	if s := float64(maxH) / box.Height; s < scale {
		scale = s
	}
	w := int(box.Width*scale + 0.5)
	h := int(box.Height*scale + 0.5)
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}

	buf := make([]byte, w*h*4)
	cs := cgColorSpaceCreateDeviceRGB()
	if cs == nil {
		return nil, errors.New("pdf: create color space")
	}
	defer cgColorSpaceRelease(cs)
	cgctx := cgBitmapContextCreate(unsafe.Pointer(&buf[0]), w, h, 8, w*4, cs, cgImageAlphaPremultipliedLast)
	if cgctx == nil {
		return nil, errors.New("pdf: create bitmap context")
	}
	defer cgContextRelease(cgctx)

	cgContextSetRGBFillColor(cgctx, 1, 1, 1, 1)
	cgContextFillRect(cgctx, cgRect{X: 0, Y: 0, Width: float64(w), Height: float64(h)})
	cgContextScaleCTM(cgctx, scale, scale)
	cgContextTranslateCTM(cgctx, -box.X, -box.Y)
	cgContextDrawPDFPage(cgctx, page)
	runtime.KeepAlive(buf)
	runtime.KeepAlive(d)

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// CGBitmapContext stores this RGBA format top-down, matching image.RGBA.
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		src := y * w * 4
		dst := y * img.Stride
		copy(img.Pix[dst:dst+w*4], buf[src:src+w*4])
	}
	return img, nil
}

func (d *cgDoc) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	cgPDFDocumentRelease(d.doc)
	d.doc = nil
	return nil
}
