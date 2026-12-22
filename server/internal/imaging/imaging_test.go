package imaging

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func solid(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	return img
}

func TestFitToPixelBudgetKeepsSmallImage(t *testing.T) {
	img := solid(100, 200)
	got := FitToPixelBudget(img, 1036*1036)
	if got.Bounds().Dx() != 100 || got.Bounds().Dy() != 200 {
		t.Errorf("small image resized to %v, want unchanged 100x200", got.Bounds())
	}
}

func TestFitToPixelBudgetScalesDown(t *testing.T) {
	img := solid(2000, 3000)
	budget := 1036 * 1036
	got := FitToPixelBudget(img, budget)
	b := got.Bounds()
	if b.Dx()*b.Dy() > budget {
		t.Errorf("scaled %dx%d exceeds budget %d", b.Dx(), b.Dy(), budget)
	}
	// Aspect ratio preserved (2:3, tolerance 2%)
	ratio := float64(b.Dx()) / float64(b.Dy())
	if diff := ratio - 2.0/3.0; diff > 0.013 || diff < -0.013 {
		t.Errorf("aspect ratio = %v, want ~0.667", ratio)
	}
}

func TestAlignTo28(t *testing.T) {
	cases := []struct{ w, h, ww, hh int }{
		{1036, 1036, 1036, 1036}, // already a multiple of 28
		{100, 50, 112, 56},       // round to nearest
		{10, 10, 28, 28},         // minimum 28
		{0, 30, 28, 28},          // invalid input clamped to minimum
	}
	for _, c := range cases {
		w, h := AlignTo28(c.w, c.h)
		if w != c.ww || h != c.hh {
			t.Errorf("AlignTo28(%d,%d) = (%d,%d), want (%d,%d)", c.w, c.h, w, h, c.ww, c.hh)
		}
	}
}

func TestPrepareProduces28AlignedWithinBudget(t *testing.T) {
	budget := 1036 * 1036
	img := solid(3000, 2000)
	got := Prepare(img, budget)
	b := got.Bounds()
	if b.Dx()%28 != 0 || b.Dy()%28 != 0 {
		t.Errorf("Prepare dims %dx%d not 28-aligned", b.Dx(), b.Dy())
	}
	if b.Dx()*b.Dy() > budget {
		t.Errorf("Prepare %dx%d exceeds budget %d", b.Dx(), b.Dy(), budget)
	}
}

func TestPrepareSmallImageAlignedUp(t *testing.T) {
	got := Prepare(solid(100, 50), 1036*1036)
	b := got.Bounds()
	if b.Dx() != 112 || b.Dy() != 56 {
		t.Errorf("Prepare(100x50) = %dx%d, want 112x56", b.Dx(), b.Dy())
	}
}

func TestEncodePNGRoundTrip(t *testing.T) {
	img := solid(64, 32)
	data, err := EncodePNG(img)
	if err != nil {
		t.Fatalf("EncodePNG() error = %v", err)
	}
	decoded, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode() error = %v", err)
	}
	if decoded.Bounds().Dx() != 64 || decoded.Bounds().Dy() != 32 {
		t.Errorf("round-trip dims = %v, want 64x32", decoded.Bounds())
	}
}
