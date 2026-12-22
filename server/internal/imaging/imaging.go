// Package imaging provides image preprocessing before model input: pixel-budget scaling,
// Qwen2.5-VL 28×28 patch alignment, and PNG encoding.
package imaging

import (
	"bytes"
	"image"
	"image/png"
	"math"

	"golang.org/x/image/draw"
)

// patchSize is the patch edge length of the Qwen2.5-VL vision tower.
const patchSize = 28

// FitToPixelBudget scales the image proportionally so w*h <= maxPixels; returns it unchanged if already within budget.
func FitToPixelBudget(img image.Image, maxPixels int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w*h <= maxPixels || maxPixels <= 0 {
		return img
	}
	scale := math.Sqrt(float64(maxPixels) / float64(w*h))
	nw := max(1, int(math.Floor(float64(w)*scale)))
	nh := max(1, int(math.Floor(float64(h)*scale)))
	// Rounding error may still slightly exceed the budget: shrink the longer edge until it fits
	for nw*nh > maxPixels && (nw > 1 || nh > 1) {
		if nw >= nh {
			nw--
		} else {
			nh--
		}
	}
	return resize(img, nw, nh)
}

// AlignTo28 rounds width and height to the nearest multiple of 28, minimum 28.
func AlignTo28(w, h int) (int, int) {
	return alignDim(w), alignDim(h)
}

func alignDim(v int) int {
	if v <= patchSize/2 {
		return patchSize
	}
	n := int(math.Round(float64(v) / float64(patchSize)))
	if n < 1 {
		n = 1
	}
	return n * patchSize
}

// Prepare first scales proportionally to the pixel budget, then aligns dimensions to a
// multiple of 28; if nearest alignment would exceed the budget it aligns down instead, so
// the result does not exceed maxPixels.
func Prepare(img image.Image, maxPixels int) image.Image {
	fit := FitToPixelBudget(img, maxPixels)
	b := fit.Bounds()
	w, h := b.Dx(), b.Dy()
	aw, ah := AlignTo28(w, h)
	if maxPixels > 0 && aw*ah > maxPixels {
		aw = max(patchSize, (w/patchSize)*patchSize)
		ah = max(patchSize, (h/patchSize)*patchSize)
		// Still over budget after aligning down (extremely small budget): shrink further proportionally
		for aw*ah > maxPixels && (aw > patchSize || ah > patchSize) {
			if aw >= ah {
				aw -= patchSize
			} else {
				ah -= patchSize
			}
		}
	}
	if aw == w && ah == h {
		return fit
	}
	return resize(fit, aw, ah)
}

// EncodePNG encodes to PNG bytes.
func EncodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func resize(img image.Image, w, h int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Src, nil)
	return dst
}
