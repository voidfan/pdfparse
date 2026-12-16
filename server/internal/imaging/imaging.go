// Package imaging 提供模型输入前的图像预处理：像素预算缩放、
// Qwen2.5-VL 28×28 patch 对齐、PNG 编码。
package imaging

import (
	"bytes"
	"image"
	"image/png"
	"math"

	"golang.org/x/image/draw"
)

// patchSize 是 Qwen2.5-VL 视觉塔的 patch 边长。
const patchSize = 28

// FitToPixelBudget 等比缩放图像使 w*h <= maxPixels；已在预算内则原样返回。
func FitToPixelBudget(img image.Image, maxPixels int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w*h <= maxPixels || maxPixels <= 0 {
		return img
	}
	scale := math.Sqrt(float64(maxPixels) / float64(w*h))
	nw := max(1, int(math.Floor(float64(w)*scale)))
	nh := max(1, int(math.Floor(float64(h)*scale)))
	// 取整误差可能仍略超预算：收缩较长边直到达标
	for nw*nh > maxPixels && (nw > 1 || nh > 1) {
		if nw >= nh {
			nw--
		} else {
			nh--
		}
	}
	return resize(img, nw, nh)
}

// AlignTo28 把宽高就近对齐到 28 的倍数，最小 28。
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

// Prepare 先按像素预算等比缩放，再把尺寸对齐到 28 倍数；
// 若就近对齐会超出预算则改为向下对齐，保证结果不超过 maxPixels。
func Prepare(img image.Image, maxPixels int) image.Image {
	fit := FitToPixelBudget(img, maxPixels)
	b := fit.Bounds()
	w, h := b.Dx(), b.Dy()
	aw, ah := AlignTo28(w, h)
	if maxPixels > 0 && aw*ah > maxPixels {
		aw = max(patchSize, (w/patchSize)*patchSize)
		ah = max(patchSize, (h/patchSize)*patchSize)
		// 向下对齐后仍超预算（极端小预算）时按比例再收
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

// EncodePNG 编码为 PNG 字节。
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
