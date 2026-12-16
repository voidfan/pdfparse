package pdf

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"os"
	"testing"
)

var shared Renderer

func TestMain(m *testing.M) {
	r, err := NewRenderer(Options{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "NewRenderer: %v\n", err)
		os.Exit(1)
	}
	shared = r
	os.Exit(m.Run())
}

// makeTestPDF 生成 n 页合法 PDF（letter 612x792，每页一行黑色文字）。
func makeTestPDF(t *testing.T, n int) []byte {
	t.Helper()
	var buf bytes.Buffer
	offsets := make([]int, 0)
	buf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n") // 二进制标记注释行

	writeObj := func(num int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}

	// 对象编号：1=Catalog 2=Pages 3=Font，页 k: 对象 4+2(k-1)，内容流 5+2(k-1)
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
		stream := fmt.Sprintf("BT /F1 24 Tf 72 700 Td (Hello MinerU page %d) Tj ET", k+1)
		writeObj(4+2*k, fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>",
			5+2*k))
		writeObj(5+2*k, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}

	total := 3 + 2*n // 对象数
	xrefPos := buf.Len()
	buf.WriteString("xref\n")
	fmt.Fprintf(&buf, "0 %d\n", total+1)
	buf.WriteString("0000000000 65535 f \n")
	// offsets 按对象号 1..total 顺序写入
	byNum := make(map[int]int, total)
	num := 1
	for _, off := range offsets {
		byNum[num] = off
		num++
	}
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", byNum[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", total+1, xrefPos)
	return buf.Bytes()
}

func TestOpenAndPageCount(t *testing.T) {
	data := makeTestPDF(t, 3)
	doc, err := shared.Open(context.Background(), data)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer doc.Close()
	if got := doc.PageCount(); got != 3 {
		t.Errorf("PageCount() = %d, want 3", got)
	}
}

func TestOpenInvalidData(t *testing.T) {
	_, err := shared.Open(context.Background(), []byte("this is not a pdf"))
	if err == nil {
		t.Fatal("Open(invalid) should error")
	}
}

func TestRenderPageFitsMaxSize(t *testing.T) {
	data := makeTestPDF(t, 1)
	doc, err := shared.Open(context.Background(), data)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer doc.Close()

	img, err := doc.RenderPage(context.Background(), 0, 1036, 1036)
	if err != nil {
		t.Fatalf("RenderPage() error = %v", err)
	}
	b := img.Bounds()
	if b.Dx() > 1036 || b.Dy() > 1036 {
		t.Errorf("rendered %dx%d exceeds 1036x1036", b.Dx(), b.Dy())
	}
	if b.Dx() == 0 || b.Dy() == 0 {
		t.Fatal("rendered empty image")
	}
	// letter 比例 612:792 ≈ 0.773
	ratio := float64(b.Dx()) / float64(b.Dy())
	if ratio < 0.75 || ratio > 0.80 {
		t.Errorf("aspect ratio = %v, want ~0.773", ratio)
	}
	// 页面上应有黑色文字像素
	if !hasDarkPixels(img) {
		t.Error("rendered page has no dark pixels, text missing?")
	}
}

func TestRenderPageOutOfRange(t *testing.T) {
	doc, err := shared.Open(context.Background(), makeTestPDF(t, 1))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer doc.Close()
	if _, err := doc.RenderPage(context.Background(), 1, 512, 512); err == nil {
		t.Error("RenderPage(out of range) should error")
	}
	if _, err := doc.RenderPage(context.Background(), -1, 512, 512); err == nil {
		t.Error("RenderPage(negative) should error")
	}
}

func TestRenderPageCanceledContext(t *testing.T) {
	doc, err := shared.Open(context.Background(), makeTestPDF(t, 1))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer doc.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := doc.RenderPage(ctx, 0, 512, 512); err == nil {
		t.Error("RenderPage with canceled ctx should error")
	}
}

func hasDarkPixels(img image.Image) bool {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y += 2 {
		for x := b.Min.X; x < b.Max.X; x += 2 {
			r, g, bl, _ := img.At(x, y).RGBA()
			lum := color.Gray{Y: uint8((r/257 + g/257 + bl/257) / 3)}.Y
			if lum < 128 {
				return true
			}
		}
	}
	return false
}
