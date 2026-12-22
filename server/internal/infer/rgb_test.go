package infer

import (
	"image"
	"image/color"
	"testing"
)

func TestToRGBRGBA(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	img.Set(1, 0, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	img.Set(0, 1, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	img.Set(1, 1, color.RGBA{R: 255, G: 255, B: 255, A: 255})

	w, h, pix := toRGB(img)
	if w != 2 || h != 2 {
		t.Fatalf("size = %dx%d, want 2x2", w, h)
	}
	want := []byte{
		10, 20, 30, 200, 100, 50,
		0, 0, 0, 255, 255, 255,
	}
	if string(pix) != string(want) {
		t.Fatalf("pix = %v, want %v", pix, want)
	}
}

func TestToRGBRGBAPremultiplied(t *testing.T) {
	// RGBA stores premultiplied values: translucent pure red = (128,0,0,128), while the PNG holds (255,0,0,128).
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 128, G: 0, B: 0, A: 128})

	_, _, pix := toRGB(img)
	if got := (color.RGBA{R: pix[0], G: pix[1], B: pix[2], A: 255}); got != (color.RGBA{R: 255, A: 255}) {
		t.Fatalf("pix = %v, want un-premultiplied {255 0 0}", pix)
	}
}

func TestToRGBSubImage(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 10), G: uint8(y * 10), B: 7, A: 255})
		}
	}
	sub := img.SubImage(image.Rect(1, 2, 3, 4)).(*image.RGBA)

	w, h, pix := toRGB(sub)
	if w != 2 || h != 2 {
		t.Fatalf("size = %dx%d, want 2x2", w, h)
	}
	want := []byte{
		10, 20, 7, 20, 20, 7,
		10, 30, 7, 20, 30, 7,
	}
	if string(pix) != string(want) {
		t.Fatalf("pix = %v, want %v", pix, want)
	}
}

func TestToRGBNRGBA(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.NRGBA{R: 1, G: 2, B: 3, A: 4})

	_, _, pix := toRGB(img)
	if want := []byte{1, 2, 3}; string(pix) != string(want) {
		t.Fatalf("pix = %v, want %v", pix, want)
	}
}

func TestToRGBGray(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 2, 1))
	img.SetGray(0, 0, color.Gray{Y: 9})
	img.SetGray(1, 0, color.Gray{Y: 240})

	_, _, pix := toRGB(img)
	if want := []byte{9, 9, 9, 240, 240, 240}; string(pix) != string(want) {
		t.Fatalf("pix = %v, want %v", pix, want)
	}
}

func TestToRGBYCbCr(t *testing.T) {
	img := image.NewYCbCr(image.Rect(0, 0, 1, 1), image.YCbCrSubsampleRatio444)
	img.Y[0], img.Cb[0], img.Cr[0] = 76, 85, 255 // red

	_, _, pix := toRGB(img)
	if pix[0] < 250 || pix[1] > 5 || pix[2] > 5 {
		t.Fatalf("pix = %v, want ~{255 0 0}", pix)
	}
}

func TestToRGBFallback(t *testing.T) {
	// *image.Gray16 is not on the fast path; it goes through the default branch (NRGBAModel conversion).
	img := image.NewGray16(image.Rect(0, 0, 1, 1))
	img.SetGray16(0, 0, color.Gray16{Y: 0x8080})

	_, _, pix := toRGB(img)
	if len(pix) != 3 || pix[0] != 0x80 || pix[0] != pix[1] || pix[1] != pix[2] {
		t.Fatalf("pix = %v, want gray 0x80 replicated", pix)
	}
}

func TestToRGBEmpty(t *testing.T) {
	w, h, pix := toRGB(image.NewRGBA(image.Rect(0, 0, 0, 0)))
	if w != 0 || h != 0 || pix != nil {
		t.Fatalf("toRGB(empty) = %d,%d,%v; want 0,0,nil", w, h, pix)
	}
}
