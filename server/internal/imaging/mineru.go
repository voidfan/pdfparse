// mineru.go 移植 MinerU 上游（mineru-vl-utils MinerUClient）的图像预处理：
//
//   - 布局检测输入：直接 resize 到 layout_image_size（默认 1036×1036，
//     不保持宽高比，双三次插值）
//   - 区域识别输入：按归一化 bbox 裁剪原图 → 按版面角度旋转 →
//     resize_by_need（长宽比 > max_image_edge_ratio 时白边居中补成方形比例；
//     短边 < min_image_edge 时按比例放大）
package imaging

import (
	"image"
	"image/color"
	"image/draw"
	"math"
)

const (
	// DefaultLayoutImageSize 是 MinerU 布局检测的输入边长（正方形）。
	DefaultLayoutImageSize = 1036
	// DefaultMinImageEdge 是区域裁剪图短边的下限；小于该值时按比例放大。
	DefaultMinImageEdge = 28
	// DefaultMaxImageEdgeRatio 是区域裁剪图允许的最大长短边比。
	DefaultMaxImageEdgeRatio = 50
)

// LayoutImage 把整页图直接缩放到 size×size（对应 PIL
// image.resize((1036, 1036), BICUBIC)，忽略原始宽高比）。
func LayoutImage(img image.Image, size int) image.Image {
	if size <= 0 {
		size = DefaultLayoutImageSize
	}
	b := img.Bounds()
	if b.Dx() == size && b.Dy() == size {
		return img
	}
	return resize(img, size, size)
}

// CropBlock 按归一化 bbox [x1,y1,x2,y2]（0..1）从原图裁剪区域，
// 依次执行 MinerU 的角度旋转与 resize_by_need。bbox 越界会被裁剪到图像内；
// 裁剪结果为空时返回 nil。
func CropBlock(img image.Image, bbox [4]float64, angle, minEdge int, maxRatio float64) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	if minEdge <= 0 {
		minEdge = DefaultMinImageEdge
	}
	if maxRatio <= 0 {
		maxRatio = DefaultMaxImageEdgeRatio
	}

	// PIL: image.crop((x1*width, y1*height, x2*width, y2*height))，
	// 浮点坐标按截断取整。
	x1, y1, x2, y2 := cropRect(bbox, w, h)
	if x2-x1 < 1 || y2-y1 < 1 {
		return nil
	}

	crop := image.NewRGBA(image.Rect(0, 0, x2-x1, y2-y1))
	draw.Draw(crop, crop.Bounds(), img, image.Pt(b.Min.X+x1, b.Min.Y+y1), draw.Src)

	return ResizeByNeed(rotateByAngle(crop, angle), minEdge, maxRatio)
}

// CropImage 按归一化 bbox [x1,y1,x2,y2]（0..1）裁剪并做角度旋转，
// 不做 resize/补边，用于导出图片素材（保持页面渲染分辨率）。
func CropImage(img image.Image, bbox [4]float64, angle int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	x1, y1, x2, y2 := cropRect(bbox, w, h)
	if x2-x1 < 1 || y2-y1 < 1 {
		return nil
	}
	crop := image.NewRGBA(image.Rect(0, 0, x2-x1, y2-y1))
	draw.Draw(crop, crop.Bounds(), img, image.Pt(b.Min.X+x1, b.Min.Y+y1), draw.Src)
	return rotateByAngle(crop, angle)
}

// cropRect 把归一化 bbox 换算成像素矩形（越界裁剪、坐标截断与 PIL 一致）。
func cropRect(bbox [4]float64, w, h int) (x1, y1, x2, y2 int) {
	x1 = clampInt(int(bbox[0]*float64(w)), 0, w)
	y1 = clampInt(int(bbox[1]*float64(h)), 0, h)
	x2 = clampInt(int(bbox[2]*float64(w)), 0, w)
	y2 = clampInt(int(bbox[3]*float64(h)), 0, h)
	if x1 > x2 {
		x1, x2 = x2, x1
	}
	if y1 > y2 {
		y1, y2 = y2, y1
	}
	return x1, y1, x2, y2
}

// ResizeByNeed 对应 MinerUClient.resize_by_need：先按最大长短边比补白边，
// 再把过小的短边等比放大（双三次）。
func ResizeByNeed(img image.Image, minEdge int, maxRatio float64) image.Image {
	if minEdge <= 0 {
		minEdge = DefaultMinImageEdge
	}
	if maxRatio <= 0 {
		maxRatio = DefaultMaxImageEdgeRatio
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return img
	}

	if ratio := float64(maxInt(w, h)) / float64(minInt(w, h)); ratio > maxRatio {
		var nw, nh int
		if w > h {
			nw, nh = w, int(math.Ceil(float64(w)/maxRatio))
		} else {
			nw, nh = int(math.Ceil(float64(h)/maxRatio)), h
		}
		canvas := image.NewRGBA(image.Rect(0, 0, nw, nh))
		fillWhite(canvas)
		offX := int(float64(nw-w) / 2)
		offY := int(float64(nh-h) / 2)
		draw.Draw(canvas, image.Rect(offX, offY, offX+w, offY+h), img, b.Min, draw.Src)
		img, w, h = canvas, nw, nh
	}

	if minInt(w, h) < minEdge {
		scale := float64(minEdge) / float64(minInt(w, h))
		nw := int(math.Ceil(float64(w) * scale))
		nh := int(math.Ceil(float64(h) * scale))
		img = resize(img, nw, nh)
	}
	return img
}

// rotateByAngle 按 PIL Image.rotate(angle, expand=True) 的语义旋转：
// 正角度为逆时针，仅处理 90/180/270。
func rotateByAngle(img image.Image, angle int) image.Image {
	switch angle {
	case 90:
		return rotate90CCW(img)
	case 180:
		return rotate180(img)
	case 270:
		return rotate90CW(img)
	default:
		return img
	}
}

func rotate90CCW(src image.Image) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, sh, sw))
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			dst.Set(y, sw-1-x, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

func rotate90CW(src image.Image) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, sh, sw))
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			dst.Set(sh-1-y, x, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

func rotate180(src image.Image) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, sw, sh))
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			dst.Set(sw-1-x, sh-1-y, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

func fillWhite(img *image.RGBA) {
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	draw.Draw(img, img.Bounds(), &image.Uniform{C: white}, image.Point{}, draw.Src)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
