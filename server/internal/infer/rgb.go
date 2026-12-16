package infer

import (
	"image"
	"image/color"
)

// toRGB 把 Go 图像转成 RGB24 行优先字节（每像素 3 字节，丢弃 alpha），
// 供 mtmd.BitmapInit 直接使用。
//
// 这条路径替代「PNG 编码 → stb_image 解码」：像素结果一致（Go 的 PNG 编码器
// 按非预乘 NRGBA 写盘，stb_image 取 RGB 通道后丢弃 alpha），但省掉了每页
// 数十到数百毫秒的压缩/解码开销。yzma_backend.go 只接收 *image.RGBA（PDF 渲染
// 与 crop 的产物），其余类型用于兜底与测试。
func toRGB(img image.Image) (w, h int, pix []byte) {
	b := img.Bounds()
	w, h = b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0, 0, nil
	}
	pix = make([]byte, w*h*3)

	switch src := img.(type) {
	case *image.RGBA:
		// image.RGBA 是 alpha 预乘的；反预乘后才是 PNG 里保存的像素。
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
