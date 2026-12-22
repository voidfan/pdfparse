// Command gen-testdata generates static sample files for smoke-test:
// testdata/sample.pdf (3 letter pages with text) and testdata/sample.png.
package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
)

func main() {
	dir := "testdata"
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.pdf"), makePDF(3), 0o644); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.png"), makePNG(), 0o644); err != nil {
		panic(err)
	}
	fmt.Println("wrote", filepath.Join(dir, "sample.pdf"), "and sample.png")
}

func makePDF(n int) []byte {
	var buf bytes.Buffer
	offsets := []int{}
	buf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	writeObj := func(num int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	kids := ""
	for k := 0; k < n; k++ {
		if k > 0 {
			kids += " "
		}
		kids += fmt.Sprintf("%d 0 R", 4+2*k)
	}
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids, n))
	writeObj(3, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	for k := 0; k < n; k++ {
		stream := fmt.Sprintf("BT /F1 24 Tf 72 700 Td (Sample page %d for mineru-api smoke test) Tj ET", k+1)
		writeObj(4+2*k, fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>",
			5+2*k))
		writeObj(5+2*k, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}
	total := 3 + 2*n
	xrefPos := buf.Len()
	buf.WriteString("xref\n")
	fmt.Fprintf(&buf, "0 %d\n", total+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", total+1, xrefPos)
	return buf.Bytes()
}

// makePNG generates an 800x600 gradient image + dark bar (so VLM/mock output differences are visible).
func makePNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 800, 600))
	for y := 0; y < 600; y++ {
		for x := 0; x < 800; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x / 4), G: uint8(y / 3), B: 200, A: 255})
		}
	}
	draw.Draw(img, image.Rect(50, 250, 750, 350), image.NewUniform(color.RGBA{20, 20, 40, 255}), image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}
