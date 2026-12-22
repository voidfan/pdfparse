// mineru.go ports MinerU upstream (mineru-vl-utils MinerUClient) image preprocessing:
//
//   - Layout detection input: resize directly to layout_image_size (default 1036×1036,
//     ignoring aspect ratio, bicubic interpolation)
//   - Region recognition input: crop the original image by normalized bbox → rotate by
//     the layout angle → resize_by_need (when the aspect ratio > max_image_edge_ratio,
//     pad with centered white margins to a square ratio; when the short edge <
//     min_image_edge, scale up proportionally)
package imaging

import (
	"image"
	"image/color"
	"image/draw"
	"math"
)

const (
	// DefaultLayoutImageSize is the input edge length (square) for MinerU layout detection.
	DefaultLayoutImageSize = 1036
	// DefaultMinImageEdge is the lower bound on the short edge of a region crop; below it the image is scaled up proportionally.
	DefaultMinImageEdge = 28
	// DefaultMaxImageEdgeRatio is the maximum allowed long-to-short edge ratio of a region crop.
	DefaultMaxImageEdgeRatio = 50
)

// LayoutImage resizes the whole page image directly to size×size (equivalent to PIL
// image.resize((1036, 1036), BICUBIC), ignoring the original aspect ratio).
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

// CropBlock crops a region from the original image by normalized bbox [x1,y1,x2,y2]
// (0..1), then applies MinerU's angle rotation and resize_by_need in order. An
// out-of-bounds bbox is clipped to the image; returns nil when the crop is empty.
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

	// PIL: image.crop((x1*width, y1*height, x2*width, y2*height)),
	// with floating-point coordinates truncated to integers.
	x1, y1, x2, y2 := cropRect(bbox, w, h)
	if x2-x1 < 1 || y2-y1 < 1 {
		return nil
	}

	crop := image.NewRGBA(image.Rect(0, 0, x2-x1, y2-y1))
	draw.Draw(crop, crop.Bounds(), img, image.Pt(b.Min.X+x1, b.Min.Y+y1), draw.Src)

	return ResizeByNeed(rotateByAngle(crop, angle), minEdge, maxRatio)
}

// CropImage crops by normalized bbox [x1,y1,x2,y2] (0..1) and applies angle rotation,
// without resize/padding, for exporting image assets (preserving the page render resolution).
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

// cropRect converts a normalized bbox into a pixel rectangle (out-of-bounds clipping and coordinate truncation match PIL).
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

// ResizeByNeed corresponds to MinerUClient.resize_by_need: first pad white margins per the
// maximum long-to-short edge ratio, then scale up an overly small short edge proportionally
// (bicubic).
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

// rotateByAngle rotates with the semantics of PIL Image.rotate(angle, expand=True):
// positive angles are counterclockwise; only 90/180/270 are handled.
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
