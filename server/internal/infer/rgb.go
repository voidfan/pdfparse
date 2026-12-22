package infer

import (
	"image"
	"image/color"
)

// toRGB converts a Go image into row-major RGB24 bytes (3 bytes per pixel, alpha
// discarded), for direct use by mtmd.BitmapInit.
//
// This path replaces "PNG encode → stb_image decode": the pixel result is identical
// (Go's PNG encoder writes non-premultiplied NRGBA, and stb_image takes the RGB
// channels then drops alpha), but it saves the tens to hundreds of milliseconds of
// compression/decoding per page. yzma_backend.go only accepts *image.RGBA (the
// product of PDF rendering and cropping); the other types are for fallback and tests.
func toRGB(img image.Image) (w, h int, pix []byte) {
	b := img.Bounds()
	w, h = b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0, 0, nil
	}
	pix = make([]byte, w*h*3)

	switch src := img.(type) {
	case *image.RGBA:
		// image.RGBA is alpha-premultiplied; only after un-premultiplying are these the pixels stored in a PNG.
		for y := 0; y < h; y++ {
			i := (b.Min.Y-src.Rect.Min.Y+y)*src.Stride + (b.Min.X-src.Rect.Min.X)*4
			o := y * w * 3
			for x := 0; x < w; x++ {
				r, g, bl, a := src.Pix[i], src.Pix[i+1], src.Pix[i+2], src.Pix[i+3]
				switch a {
				case 0xff:
				case 0:
					r, g, bl = 0, 0, 0
				default:
					r = uint8(uint32(r) * 0xff / uint32(a))
					g = uint8(uint32(g) * 0xff / uint32(a))
					bl = uint8(uint32(bl) * 0xff / uint32(a))
				}
				pix[o], pix[o+1], pix[o+2] = r, g, bl
				i += 4
				o += 3
			}
		}
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			i := (b.Min.Y-src.Rect.Min.Y+y)*src.Stride + (b.Min.X-src.Rect.Min.X)*4
			o := y * w * 3
			for x := 0; x < w; x++ {
				pix[o], pix[o+1], pix[o+2] = src.Pix[i], src.Pix[i+1], src.Pix[i+2]
				i += 4
				o += 3
			}
		}
	case *image.Gray:
		for y := 0; y < h; y++ {
			i := (b.Min.Y-src.Rect.Min.Y+y)*src.Stride + (b.Min.X - src.Rect.Min.X)
			o := y * w * 3
			for x := 0; x < w; x++ {
				v := src.Pix[i]
				pix[o], pix[o+1], pix[o+2] = v, v, v
				i++
				o += 3
			}
		}
	case *image.YCbCr:
		for y := 0; y < h; y++ {
			yi := src.YOffset(b.Min.X, b.Min.Y+y)
			o := y * w * 3
			for x := 0; x < w; x++ {
				ci := src.COffset(b.Min.X+x, b.Min.Y+y)
				r, g, bl := color.YCbCrToRGB(src.Y[yi], src.Cb[ci], src.Cr[ci])
				pix[o], pix[o+1], pix[o+2] = r, g, bl
				yi++
				o += 3
			}
		}
	default:
		for y := 0; y < h; y++ {
			o := y * w * 3
			for x := 0; x < w; x++ {
				c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
				pix[o], pix[o+1], pix[o+2] = c.R, c.G, c.B
				o += 3
			}
		}
	}
	return w, h, pix
}
