package imaging

import (
	"image"
	"image/color"
	"testing"
)

func solidRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	return img
}

func TestLayoutImageResizesIgnoringAspect(t *testing.T) {
	img := solidRGBA(200, 300)
	got := LayoutImage(img, 1036)
	b := got.Bounds()
	if b.Dx() != 1036 || b.Dy() != 1036 {
		t.Fatalf("size = %dx%d, want 1036x1036", b.Dx(), b.Dy())
	}
}

func TestCropBlockNormalizedBBox(t *testing.T) {
	img := solidRGBA(100, 200)
	got := CropBlock(img, [4]float64{0.1, 0.2, 0.5, 0.6}, 0, 1, 1000)
	if got == nil {
		t.Fatal("CropBlock returned nil")
	}
	b := got.Bounds()
	if b.Dx() != 40 || b.Dy() != 80 {
		t.Errorf("crop size = %dx%d, want 40x80", b.Dx(), b.Dy())
	}
}

func TestCropBlockRotate90CCW(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255}) // red dot at top-left
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			if x == 0 && y == 0 {
				continue
			}
			img.Set(x, y, color.RGBA{B: 255, A: 255})
		}
	}
	got := CropBlock(img, [4]float64{0, 0, 1, 1}, 90, 1, 1000)
	b := got.Bounds()
	if b.Dx() != 2 || b.Dy() != 4 {
		t.Fatalf("rotated size = %dx%d, want 2x4", b.Dx(), b.Dy())
	}
	r, _, _, _ := got.At(0, b.Dy()-1).RGBA()
	if r>>8 < 200 {
		t.Errorf("red pixel not at bottom-left after 90° CCW: %v", got.At(0, b.Dy()-1))
	}
}

func TestResizeByNeedPadsWideImage(t *testing.T) {
	img := solidRGBA(100, 1) // aspect ratio 100 > 50
	got := ResizeByNeed(img, 1, 50)
	b := got.Bounds()
	if b.Dx() != 100 || b.Dy() != 2 {
		t.Errorf("padded size = %dx%d, want 100x2", b.Dx(), b.Dy())
	}
	// Content centered: row 0 is the original image, row 1 is the white margin (the offset rounds to 0 for 100x2).
	r, g, bl, _ := got.At(50, 1).RGBA()
	if r>>8 != 255 || g>>8 != 255 || bl>>8 != 255 {
		t.Errorf("padding pixel = (%d,%d,%d), want white", r>>8, g>>8, bl>>8)
	}
}

func TestResizeByNeedUpscalesTinyEdge(t *testing.T) {
	img := solidRGBA(100, 2)
	got := ResizeByNeed(img, 28, 1000)
	b := got.Bounds()
	if b.Dy() != 28 {
		t.Errorf("height = %d, want 28", b.Dy())
	}
	if b.Dx() != 1400 { // ceil(100 * 28/2)
		t.Errorf("width = %d, want 1400", b.Dx())
	}
}

func TestCropBlockInvalidReturnsNil(t *testing.T) {
	img := solidRGBA(10, 10)
	if got := CropBlock(img, [4]float64{0, 0, 0.001, 0.001}, 0, 1, 1000); got != nil {
		t.Errorf("got %v, want nil for sub-pixel crop", got)
	}
}
