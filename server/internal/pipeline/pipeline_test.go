package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mineru/server/internal/infer"
	"mineru/server/internal/jobs"
	"mineru/server/internal/prompt"
)

// ---- fakes ----

type fakeDoc struct {
	pages  int
	failOn int // -1 = do not fail
	delay  time.Duration
	calls  atomic.Int32
	closed bool
}

func (d *fakeDoc) PageCount() int { return d.pages }

func (d *fakeDoc) PageSize(i int) (float64, float64, error) {
	if i < 0 || i >= d.pages {
		return 0, 0, fmt.Errorf("page %d out of range", i)
	}
	return 612, 792, nil // letter
}

func (d *fakeDoc) RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error) {
	d.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i < 0 || i >= d.pages {
		return nil, fmt.Errorf("page %d out of range", i)
	}
	if d.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d.delay):
		}
	}
	if i == d.failOn {
		return nil, errors.New("render boom")
	}
	img := image.NewRGBA(image.Rect(0, 0, 612, 792))
	img.Set(0, 0, color.RGBA{R: uint8(i + 1), A: 255})
	return img, nil
}

func (d *fakeDoc) Close() error { d.closed = true; return nil }

type fakeRenderer struct {
	pages  int
	failOn int
	delay  time.Duration
	doc    *fakeDoc
}

func (r *fakeRenderer) Open(ctx context.Context, data []byte) (Doc, error) {
	r.doc = &fakeDoc{pages: r.pages, failOn: r.failOn, delay: r.delay}
	return r.doc, nil
}
func (r *fakeRenderer) Close() error { return nil }

// trackingBackend records the peak inference concurrency.
type trackingBackend struct {
	inner    infer.InferenceBackend
	inFlight atomic.Int32
	maxSeen  atomic.Int32
}

func (b *trackingBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	cur := b.inFlight.Add(1)
	for {
		old := b.maxSeen.Load()
		if cur <= old || b.maxSeen.CompareAndSwap(old, cur) {
			break
		}
	}
	defer b.inFlight.Add(-1)
	time.Sleep(20 * time.Millisecond)
	return b.inner.Recognize(ctx, img, task)
}
func (b *trackingBackend) Health() error { return b.inner.Health() }
func (b *trackingBackend) Close() error  { return b.inner.Close() }

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newTestService(t *testing.T, r Renderer, backend infer.InferenceBackend, concurrency int, perPage time.Duration) (*Service, *jobs.Manager) {
	t.Helper()
	jm := jobs.NewManager()
	svc := New(Deps{
		Renderer:       r,
		Backend:        backend,
		Jobs:           jm,
		Concurrency:    concurrency,
		PerPageTimeout: perPage,
		MaxPixels:      1036 * 1036,
		Prefetch:       2,
		BackendName:    "mock",
		ModelName:      "test-model",
	})
	return svc, jm
}

func mockBackend(t *testing.T, opts infer.Options) infer.InferenceBackend {
	t.Helper()
	b, err := infer.New("mock", opts)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---- tests ----

func TestRunPDFThreePages(t *testing.T) {
	r := &fakeRenderer{pages: 3, failOn: -1}
	svc, jm := newTestService(t, r, mockBackend(t, infer.Options{}), 1, 10*time.Second)

	job := jm.Create("doc.pdf")
	pdfData := []byte("%PDF-1.4 fake") // the Renderer is a fake, so the header is the only criterion
	if err := svc.Run(job.ID, job.Filename, pdfData); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s, err = %+v", got.Status, got.Err)
	}
	if got.Progress.PagesTotal != 3 || got.Progress.PagesDone != 3 {
		t.Errorf("progress = %+v", got.Progress)
	}
	doc := got.Result
	if doc == nil || len(doc.Pages) != 3 {
		t.Fatalf("result pages = %v", doc)
	}
	for i, p := range doc.Pages {
		if p.Index != i {
			t.Errorf("page[%d].Index = %d", i, p.Index)
		}
		if !strings.Contains(p.Markdown, "Mock") {
			t.Errorf("page[%d] markdown missing mock content: %q", i, p.Markdown)
		}
		if len(p.Blocks) == 0 {
			t.Errorf("page[%d] has no blocks", i)
		}
		if p.Width == 0 || p.Height == 0 {
			t.Errorf("page[%d] dims zero", i)
		}
	}
	if !strings.Contains(doc.FullMarkdown, doc.Pages[0].Markdown) ||
		!strings.Contains(doc.FullMarkdown, doc.Pages[2].Markdown) {
		t.Error("full markdown does not merge pages")
	}
	if doc.Meta.Pages != 3 || doc.Meta.Filename != "doc.pdf" || doc.Meta.Backend != "mock" {
		t.Errorf("meta = %+v", doc.Meta)
	}
	if !r.doc.closed {
		t.Error("doc not closed")
	}
}

func TestRunSingleImage(t *testing.T) {
	svc, jm := newTestService(t, &fakeRenderer{failOn: -1}, mockBackend(t, infer.Options{}), 1, 10*time.Second)
	job := jm.Create("page.png")
	if err := svc.Run(job.ID, job.Filename, pngBytes(t, 200, 300)); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v", got.Status, got.Err)
	}
	if len(got.Result.Pages) != 1 {
		t.Errorf("pages = %d, want 1", len(got.Result.Pages))
	}
}

func TestUnsupportedInputFails(t *testing.T) {
	svc, jm := newTestService(t, &fakeRenderer{failOn: -1}, mockBackend(t, infer.Options{}), 1, time.Second)
	job := jm.Create("mystery.bin")
	_ = svc.Run(job.ID, job.Filename, []byte{0x00, 0x01, 0x02})
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusFailed || got.Err == nil || got.Err.Code != "unsupported_type" {
		t.Errorf("status=%s err=%+v, want failed/unsupported_type", got.Status, got.Err)
	}
}

func TestSemaphoreSerializesInference(t *testing.T) {
	tracker := &trackingBackend{inner: mockBackend(t, infer.Options{})}
	svc, jm := newTestService(t, &fakeRenderer{pages: 4, failOn: -1}, tracker, 1, 10*time.Second)

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			job := jm.Create(fmt.Sprintf("d%d.pdf", i))
			_ = svc.Run(job.ID, job.Filename, []byte("%PDF-1.4"))
		}(i)
	}
	wg.Wait()

	if got := tracker.maxSeen.Load(); got != 1 {
		t.Errorf("max in-flight inference = %d, want 1 (semaphore)", got)
	}
}

func TestPerPageTimeoutFails(t *testing.T) {
	backend := mockBackend(t, infer.Options{MockLatency: time.Second})
	svc, jm := newTestService(t, &fakeRenderer{pages: 1, failOn: -1}, backend, 1, 50*time.Millisecond)
	job := jm.Create("slow.pdf")
	_ = svc.Run(job.ID, job.Filename, []byte("%PDF-1.4"))
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusFailed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
	if got.Err.Code != "timeout" || !strings.Contains(got.Err.Message, "per_page_timeout") {
		t.Errorf("err = %+v, want timeout/per_page_timeout", got.Err)
	}
}

func TestCancelStopsPipeline(t *testing.T) {
	backend := mockBackend(t, infer.Options{MockLatency: 100 * time.Millisecond})
	r := &fakeRenderer{pages: 50, failOn: -1}
	svc, jm := newTestService(t, r, backend, 1, 5*time.Second)
	job := jm.Create("big.pdf")

	done := make(chan struct{})
	go func() { _ = svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); close(done) }()

	time.Sleep(150 * time.Millisecond)
	if !jm.Cancel(job.ID) {
		t.Fatal("Cancel() = false")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusCanceled {
		t.Errorf("status = %s, want canceled", got.Status)
	}
	if got.Progress.PagesDone >= 50 {
		t.Errorf("all pages processed despite cancel: %d", got.Progress.PagesDone)
	}
}

func TestRendererErrorFails(t *testing.T) {
	svc, jm := newTestService(t, &fakeRenderer{pages: 2, failOn: 1}, mockBackend(t, infer.Options{}), 1, 10*time.Second)
	job := jm.Create("bad.pdf")
	_ = svc.Run(job.ID, job.Filename, []byte("%PDF-1.4"))
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusFailed || got.Err == nil || !strings.Contains(got.Err.Message, "render boom") {
		t.Errorf("status=%s err=%+v, want failed with render boom", got.Status, got.Err)
	}
}

// ---- final-review fixes: C2 race, I1 run concurrency, I2 decode bomb ----

// raceDoc records whether Close happened while RenderPage was executing (C2 race probe).
type raceDoc struct {
	fakeDoc
	rendering       atomic.Bool
	closedWhileBusy atomic.Bool
}

func (d *raceDoc) RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error) {
	d.rendering.Store(true)
	defer d.rendering.Store(false)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(100 * time.Millisecond):
	}
	if i < 0 || i >= d.pages {
		return nil, fmt.Errorf("page %d out of range", i)
	}
	return image.NewRGBA(image.Rect(0, 0, 100, 100)), nil
}

func (d *raceDoc) Close() error {
	if d.rendering.Load() {
		d.closedWhileBusy.Store(true)
	}
	d.closed = true
	return nil
}

type raceRenderer struct{ doc *raceDoc }

func (r *raceRenderer) Open(ctx context.Context, data []byte) (Doc, error) {
	r.doc = &raceDoc{fakeDoc: fakeDoc{pages: 20, failOn: -1}}
	return r.doc, nil
}
func (r *raceRenderer) Close() error { return nil }

func TestCancelDoesNotCloseDocDuringRender(t *testing.T) {
	r := &raceRenderer{}
	backend := mockBackend(t, infer.Options{MockLatency: 50 * time.Millisecond})
	svc, jm := newTestService(t, r, backend, 1, 10*time.Second)
	job := jm.Create("race.pdf")

	done := make(chan struct{})
	go func() { _ = svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); close(done) }()
	time.Sleep(120 * time.Millisecond)
	jm.Cancel(job.ID)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if r.doc.closedWhileBusy.Load() {
		t.Error("doc.Close() ran while RenderPage in flight (C2 race)")
	}
	if !r.doc.closed {
		t.Error("doc was never closed")
	}
}

// countingRenderer tracks the number of concurrently open documents (I1 job-level concurrency limit probe).
type countingRenderer struct {
	open    atomic.Int32
	maxOpen atomic.Int32
	pages   int
}

type countingDoc struct {
	fakeDoc
	r *countingRenderer
}

func (d *countingDoc) Close() error {
	d.r.open.Add(-1)
	d.closed = true
	return nil
}

func (r *countingRenderer) Open(ctx context.Context, data []byte) (Doc, error) {
	cur := r.open.Add(1)
	for {
		old := r.maxOpen.Load()
		if cur <= old || r.maxOpen.CompareAndSwap(old, cur) {
			break
		}
	}
	time.Sleep(30 * time.Millisecond) // keep it open for a while
	return &countingDoc{fakeDoc: fakeDoc{pages: r.pages, failOn: -1}, r: r}, nil
}
func (r *countingRenderer) Close() error { return nil }

func TestRunConcurrencyLimitsParallelTasks(t *testing.T) {
	r := &countingRenderer{pages: 2}
	jm := jobs.NewManager()
	svc := New(Deps{
		Renderer: r, Backend: mockBackend(t, infer.Options{MockLatency: 30 * time.Millisecond}),
		Jobs: jm, Concurrency: 1, RunConcurrency: 2,
		PerPageTimeout: 10 * time.Second, MaxPixels: 1036 * 1036, Prefetch: 1,
	})
	var wg sync.WaitGroup
	ids := make([]string, 5)
	for i := 0; i < 5; i++ {
		ids[i] = jm.Create(fmt.Sprintf("c%d.pdf", i)).ID
	}
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = svc.Run(ids[i], fmt.Sprintf("c%d.pdf", i), []byte("%PDF-1.4"))
		}(i)
	}
	wg.Wait()
	if got := r.maxOpen.Load(); got > 2 {
		t.Errorf("max concurrently open docs = %d, want <= 2 (RunConcurrency)", got)
	}
	for _, id := range ids { // queued rather than failed: all jobs succeed
		j, _ := jm.Get(id)
		if j.Status != jobs.StatusSucceeded {
			t.Errorf("task %s status = %s, want succeeded", id, j.Status)
		}
	}
}

// bigPNG generates a PNG whose IHDR claims 10000x10000 (100 million pixels) but with tiny data (I2 decompression bomb).
func bigPNG(t *testing.T) []byte {
	t.Helper()
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	data := img.Bytes()
	// PNG: 8-byte signature + [len(4)] [IHDR(4)] [width(4)] [height(4)] ...
	binaryBigEndianPut(data[16:20], 10000)
	binaryBigEndianPut(data[20:24], 10000)
	// recompute the IHDR CRC: chunk data = "IHDR" + 13 bytes (data[12:29])
	crc := crc32Check(data[12:29])
	binaryBigEndianPut(data[29:33], crc)
	return data
}

func crc32Check(b []byte) uint32 { return crc32.ChecksumIEEE(b) }

func binaryBigEndianPut(b []byte, v uint32) {
	_ = b[3]
	b[0] = byte(v >> 24)
	b[1] = byte(v >> 16)
	b[2] = byte(v >> 8)
	b[3] = byte(v)
}

func TestDecodeBombRejected(t *testing.T) {
	svc, jm := newTestService(t, &fakeRenderer{failOn: -1}, mockBackend(t, infer.Options{}), 1, 10*time.Second)
	job := jm.Create("bomb.png")
	_ = svc.Run(job.ID, job.Filename, bigPNG(t))
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusFailed || got.Err == nil || got.Err.Code != "too_large" {
		t.Errorf("status=%s err=%+v, want failed/too_large", got.Status, got.Err)
	}
}

// ---- MinerU two-stage flow ----

// scriptedBackend returns preset output by task and records the call sequence.
type scriptedBackend struct {
	mu      sync.Mutex
	calls   []prompt.Task
	layout  string
	text    string
	table   string
	formula string
	image   string
}

func (b *scriptedBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	b.mu.Lock()
	b.calls = append(b.calls, task)
	b.mu.Unlock()
	switch task {
	case prompt.LayoutDetection:
		return b.layout, nil
	case prompt.TableRecognition:
		return b.table, nil
	case prompt.FormulaRecognition:
		return b.formula, nil
	case prompt.ImageAnalysis:
		return b.image, nil
	default:
		return b.text, nil
	}
}

func (b *scriptedBackend) Health() error { return nil }
func (b *scriptedBackend) Close() error  { return nil }

func (b *scriptedBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls)
}

func TestTwoStageLayoutPipeline(t *testing.T) {
	be := &scriptedBackend{
		layout: "<|box_start|>50 50 900 100<|box_end|><|ref_start|>title<|ref_end|>" +
			"<|box_start|>50 120 900 200<|box_end|><|ref_start|>text<|ref_end|>" +
			"<|box_start|>50 220 900 400<|box_end|><|ref_start|>table<|ref_end|>" +
			"<|box_start|>50 420 900 500<|box_end|><|ref_start|>equation<|ref_end|>",
		text:    "Hello world",
		table:   "<fcel>A<fcel>B<nl><fcel>1<fcel>2<nl>",
		formula: "E=mc^2",
	}
	svc, jm := newTestService(t, &fakeRenderer{pages: 1, failOn: -1}, be, 1, 10*time.Second)
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v", got.Status, got.Err)
	}
	page := got.Result.Pages[0]
	if !strings.Contains(page.Markdown, "<table><tr><td>A</td><td>B</td></tr>") {
		t.Errorf("table not converted to HTML: %q", page.Markdown)
	}
	if !strings.Contains(page.Markdown, "$$\nE=mc^2\n$$") {
		t.Errorf("equation not wrapped: %q", page.Markdown)
	}
	if len(page.Blocks) != 4 {
		t.Fatalf("blocks = %d, want 4: %+v", len(page.Blocks), page.Blocks)
	}
	if page.Blocks[0].Type != "heading" || page.Blocks[1].Type != "paragraph" ||
		page.Blocks[2].Type != "table" || page.Blocks[3].Type != "formula" {
		t.Errorf("block types = %s/%s/%s/%s", page.Blocks[0].Type, page.Blocks[1].Type,
			page.Blocks[2].Type, page.Blocks[3].Type)
	}
	if want := "[0.05,0.05,0.9,0.1]"; string(page.Blocks[0].BBox) != want {
		t.Errorf("bbox = %s, want %s", page.Blocks[0].BBox, want)
	}
	if page.Blocks[2].Format != "html" {
		t.Errorf("table format = %q, want html", page.Blocks[2].Format)
	}
	if page.Blocks[3].Latex != "E=mc^2" {
		t.Errorf("latex = %q", page.Blocks[3].Latex)
	}
	// layout detection + 4 region recognitions.
	if n := be.callCount(); n != 5 {
		t.Errorf("inference calls = %d, want 5", n)
	}
}

// After region recognition switched to concurrent submission (for backend batching), each block's result must still land on its original index.
func TestTwoStageConcurrentBlocksKeepOrder(t *testing.T) {
	inner := &scriptedBackend{
		layout: "<|box_start|>50 50 900 100<|box_end|><|ref_start|>title<|ref_end|>" +
			"<|box_start|>50 120 900 200<|box_end|><|ref_start|>text<|ref_end|>" +
			"<|box_start|>50 220 900 400<|box_end|><|ref_start|>table<|ref_end|>" +
			"<|box_start|>50 420 900 500<|box_end|><|ref_start|>equation<|ref_end|>",
		text:    "Hello world",
		table:   "<fcel>A<fcel>B<nl><fcel>1<fcel>2<nl>",
		formula: "E=mc^2",
	}
	// trackingBackend sleeps 20ms per call, ensuring multiple blocks are recognizing simultaneously in the concurrency window.
	be := &trackingBackend{inner: inner}
	svc, jm := newTestService(t, &fakeRenderer{pages: 1, failOn: -1}, be, 4, 30*time.Second)
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v", got.Status, got.Err)
	}
	if n := be.maxSeen.Load(); n < 2 {
		t.Errorf("blocks were not recognized concurrently: max in flight = %d", n)
	}
	page := got.Result.Pages[0]
	if len(page.Blocks) != 4 {
		t.Fatalf("blocks = %d, want 4: %+v", len(page.Blocks), page.Blocks)
	}
	if page.Blocks[1].Text != "Hello world" {
		t.Errorf("paragraph text = %q, want %q", page.Blocks[1].Text, "Hello world")
	}
	if page.Blocks[2].Format != "html" {
		t.Errorf("table format = %q, want html (content landed on the wrong block?)", page.Blocks[2].Format)
	}
	if page.Blocks[3].Latex != "E=mc^2" {
		t.Errorf("latex = %q, want E=mc^2", page.Blocks[3].Latex)
	}
	if n := inner.callCount(); n != 5 {
		t.Errorf("inference calls = %d, want 5", n)
	}
}

// rendezvousBackend blocks until 2 concurrent calls have accumulated, used to deterministically verify page-level concurrency
// (without relying on sleep timing).
type rendezvousBackend struct {
	inner   infer.InferenceBackend
	mu      sync.Mutex
	n       int
	release chan struct{}
	once    sync.Once
	hit     atomic.Bool
}

func newRendezvous(inner infer.InferenceBackend) *rendezvousBackend {
	return &rendezvousBackend{inner: inner, release: make(chan struct{})}
}

func (b *rendezvousBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	b.mu.Lock()
	b.n++
	if b.n >= 2 {
		b.hit.Store(true)
		b.once.Do(func() { close(b.release) })
	}
	b.mu.Unlock()
	select {
	case <-b.release:
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return "", ctx.Err()
	}
	b.mu.Lock()
	b.n--
	b.mu.Unlock()
	return b.inner.Recognize(ctx, img, task)
}
func (b *rendezvousBackend) Health() error { return b.inner.Health() }
func (b *rendezvousBackend) Close() error  { return b.inner.Close() }

// With page-level concurrency, results are still assembled in page order (Markdown/Pages/image dedup order all unchanged).
func TestPageConcurrencyKeepsOrder(t *testing.T) {
	be := newRendezvous(mockBackend(t, infer.Options{}))
	// inference concurrency > 1 is a prerequisite for page-level concurrency to take effect (otherwise sem serializes the two pages' recognitions too).
	svc, jm := newTestService(t, &fakeRenderer{pages: 3, failOn: -1, delay: 5 * time.Millisecond}, be, 2, 30*time.Second)
	svc.deps.PageConcurrency = 2

	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v", got.Status, got.Err)
	}
	if !be.hit.Load() {
		t.Error("pages were not processed concurrently (no two recognitions overlapped)")
	}
	if len(got.Result.Pages) != 3 {
		t.Fatalf("pages = %d, want 3", len(got.Result.Pages))
	}
	for i, p := range got.Result.Pages {
		if p.Index != i {
			t.Errorf("pages[%d].Index = %d, want %d (order must follow the document)", i, p.Index, i)
		}
	}
	if n := strings.Count(got.Result.FullMarkdown, "## Mock heading"); n != 3 {
		t.Errorf("markdown sections = %d, want 3", n)
	}
}

func TestTwoStageExtractsImages(t *testing.T) {
	be := &scriptedBackend{
		layout: "<|box_start|>50 50 900 400<|box_end|><|ref_start|>image<|ref_end|>" +
			"<|box_start|>50 420 900 500<|box_end|><|ref_start|>image_caption<|ref_end|>",
		text: "Fig. 1. caption",
		image: "<|class_start|>chart<|class_end|>" +
			"<|sub_class_start|>line<|sub_class_end|>" +
			"<|content_start|>| x | y |\n| --- | --- |\n| 1 | 2 |<|content_end|>",
	}
	jm := jobs.NewManager()
	svc := New(Deps{
		Renderer:            &fakeRenderer{pages: 1, failOn: -1},
		Backend:             be,
		Jobs:                jm,
		Concurrency:         1,
		PerPageTimeout:      10 * time.Second,
		MaxPixels:           1036 * 1036,
		Prefetch:            1,
		ImageAnalysis:       true,
		ImageAnalysisImages: true,
		IncludeChartDetails: true,
		BackendName:         "mock",
		ModelName:           "test-model",
	})
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v", got.Status, got.Err)
	}
	if len(got.Result.Images) != 1 {
		t.Fatalf("images = %d, want 1", len(got.Result.Images))
	}
	name := got.Result.Images[0].Name
	if len(name) != 64+len(".jpg") || !strings.HasSuffix(name, ".jpg") {
		t.Errorf("image name = %q, want sha256.jpg", name)
	}
	md := got.Result.Pages[0].Markdown
	if !strings.Contains(md, "![](images/"+name+")") {
		t.Errorf("markdown missing image ref: %q", md)
	}
	if !strings.Contains(md, "<details>\n<summary>line</summary>") {
		t.Errorf("markdown missing chart details: %q", md)
	}
}

// recordingBackend records the input size of ImageAnalysis calls.
type recordingBackend struct {
	inner *scriptedBackend
	mu    sync.Mutex
	sizes []image.Point
}

func (b *recordingBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	if task == prompt.ImageAnalysis {
		b.mu.Lock()
		b.sizes = append(b.sizes, img.Bounds().Size())
		b.mu.Unlock()
	}
	return b.inner.Recognize(ctx, img, task)
}
func (b *recordingBackend) Health() error { return b.inner.Health() }
func (b *recordingBackend) Close() error  { return b.inner.Close() }

func TestImageAnalysisCropMargin(t *testing.T) {
	be := &scriptedBackend{
		layout: "<|box_start|>200 200 700 700<|box_end|><|ref_start|>image<|ref_end|>",
		image: "<|class_start|>chart<|class_end|><|sub_class_start|>line<|sub_class_end|>" +
			"<|content_start|>| x | y |<|content_end|>",
	}
	rec := &recordingBackend{inner: be}
	jm := jobs.NewManager()
	svc := New(Deps{
		Renderer:             &fakeRenderer{pages: 1, failOn: -1},
		Backend:              rec,
		Jobs:                 jm,
		Concurrency:          1,
		PerPageTimeout:       10 * time.Second,
		MaxPixels:            1036 * 1036,
		Prefetch:             1,
		ImageAnalysis:        true,
		ImageAnalysisImages:  true,
		ImageAnalysisMinEdge: 200,
		ImageAnalysisMargin:  0.05,
		BackendName:          "mock",
		ModelName:            "test-model",
	})
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(rec.sizes) != 1 {
		t.Fatalf("image analysis calls = %d, want 1", len(rec.sizes))
	}
	// page 612×792, bbox 0.2..0.7 = 306×396; expand 5% (dx=0.025 per side)
	// → x: int(0.175*612)=107 .. int(0.725*612)=443 → 336
	//    y: int(0.175*792)=138 .. int(0.725*792)=574 → 436
	if got, want := rec.sizes[0], (image.Point{X: 336, Y: 436}); got != want {
		t.Errorf("image analysis crop = %v, want %v (margin applied, no upscale)", got, want)
	}
}

func TestParseRejectsPagesOverLimit(t *testing.T) {
	svc, _ := newTestService(t, &fakeRenderer{pages: 3, failOn: -1}, mockBackend(t, infer.Options{}), 1, 10*time.Second)
	_, err := svc.Parse(context.Background(), "doc.pdf", []byte("%PDF-1.4"), ParseOptions{MaxPages: 2})
	if err == nil {
		t.Fatal("expected page limit error")
	}
	pe, ok := err.(*ParseError)
	if !ok || pe.Code != "page_limit_exceeded" {
		t.Fatalf("error = %T %v, want ParseError page_limit_exceeded", err, err)
	}
}

func TestParsePageRangeCanStayUnderLimit(t *testing.T) {
	svc, jm := newTestService(t, &fakeRenderer{pages: 3, failOn: -1}, mockBackend(t, infer.Options{}), 1, 10*time.Second)
	job := jm.Create("doc.pdf")
	doc, err := svc.Parse(context.Background(), job.Filename, []byte("%PDF-1.4"), ParseOptions{
		PageRange: "1-2",
		MaxPages:  2,
	})
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	if len(doc.Pages) != 2 {
		t.Fatalf("pages = %d, want 2", len(doc.Pages))
	}
}

func TestTwoStageFallsBackOnUnusableLayout(t *testing.T) {
	be := &scriptedBackend{layout: "plain markdown, no layout markup", text: "fallback text"}
	svc, jm := newTestService(t, &fakeRenderer{pages: 1, failOn: -1}, be, 1, 10*time.Second)
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v", got.Status, got.Err)
	}
	if md := got.Result.Pages[0].Markdown; !strings.Contains(md, "fallback text") {
		t.Errorf("markdown = %q", md)
	}
	found := false
	for _, w := range got.Result.Meta.Warnings {
		if strings.Contains(w, "fell back") {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings = %v, want fallback warning", got.Result.Meta.Warnings)
	}
	if n := be.callCount(); n != 2 {
		t.Errorf("inference calls = %d, want 2 (layout + fallback)", n)
	}
}

func TestTwoStageCropsRotatedBlock(t *testing.T) {
	be := &scriptedBackend{
		layout: "<|box_start|>100 100 900 200<|box_end|><|ref_start|>text<|ref_end|><|rotate_right|>",
		text:   "rotated text",
	}
	svc, jm := newTestService(t, &fakeRenderer{pages: 1, failOn: -1}, be, 1, 10*time.Second)
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v", got.Status, got.Err)
	}
	if md := got.Result.Pages[0].Markdown; !strings.Contains(md, "rotated text") {
		t.Errorf("markdown = %q", md)
	}
}

// ---- recognition retry ----

// flakyBackend makes the first n calls for the specified task fail; the rest delegate to inner.
type flakyBackend struct {
	inner infer.InferenceBackend
	task  prompt.Task
	mu    sync.Mutex
	left  int
	tries int
}

func (b *flakyBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	b.mu.Lock()
	fail := task == b.task && b.left > 0
	if fail {
		b.left--
	}
	if task == b.task {
		b.tries++
	}
	b.mu.Unlock()
	if fail {
		return "", errors.New("infer/yzma: decode failed rc=1")
	}
	return b.inner.Recognize(ctx, img, task)
}

func (b *flakyBackend) Health() error { return nil }
func (b *flakyBackend) Close() error  { return nil }

func (b *flakyBackend) taskTries() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tries
}

func newFlaky(t *testing.T, failText int) (*flakyBackend, *Service, *jobs.Manager) {
	t.Helper()
	inner := &scriptedBackend{
		layout: "<|box_start|>50 120 900 200<|box_end|><|ref_start|>text<|ref_end|>",
		text:   "Hello world",
	}
	be := &flakyBackend{inner: inner, task: prompt.TextRecognition, left: failText}
	svc, jm := newTestService(t, &fakeRenderer{pages: 1, failOn: -1}, be, 1, 10*time.Second)
	return be, svc, jm
}

// A single recognition failure (e.g. KV exhaustion) should succeed after one retry instead of failing the page/job.
func TestRecognizeRetriesTransientFailure(t *testing.T) {
	be, svc, jm := newFlaky(t, 1)
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v, want succeeded after retry", got.Status, got.Err)
	}
	if md := got.Result.Pages[0].Markdown; !strings.Contains(md, "Hello world") {
		t.Errorf("markdown = %q", md)
	}
	// 1 failure + 1 success.
	if n := be.taskTries(); n != 2 {
		t.Errorf("text recognize tries = %d, want 2 (fail + retry)", n)
	}
}

// On persistent failure, retry only once, then report the error faithfully without unbounded retries.
func TestRecognizeGivesUpAfterOneRetry(t *testing.T) {
	be, svc, jm := newFlaky(t, 10)
	job := jm.Create("doc.pdf")
	_ = svc.Run(job.ID, job.Filename, []byte("%PDF-1.4"))
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusFailed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
	if got.Err == nil || !strings.Contains(got.Err.Message, "rc=1") {
		t.Errorf("error = %+v, want decode failure surfaced", got.Err)
	}
	if n := be.taskTries(); n != 2 {
		t.Errorf("text recognize tries = %d, want 2 (one retry only)", n)
	}
}

// ---- stability: partial success / page-level failure isolation ----

func hasWarning(warnings []string, substr string) bool {
	for _, w := range warnings {
		if strings.Contains(w, substr) {
			return true
		}
	}
	return false
}

// partialBackend returns a "partial success" for the specified task: partial text + infer.ErrPartialOutput.
type partialBackend struct {
	inner *scriptedBackend
	task  prompt.Task
	out   string
	calls atomic.Int32
}

func (b *partialBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	if task == b.task {
		b.calls.Add(1)
		return b.out, infer.ErrPartialOutput
	}
	return b.inner.Recognize(ctx, img, task)
}
func (b *partialBackend) Health() error { return nil }
func (b *partialBackend) Close() error  { return nil }

// When the backend returns only half the content due to resource issues, the page should keep that content and record a warning,
// neither retrying (a retry cannot recover the half and costs another prefill) nor failing the job.
func TestPartialOutputIsUsedWithWarning(t *testing.T) {
	inner := &scriptedBackend{
		layout: "<|box_start|>50 120 900 200<|box_end|><|ref_start|>text<|ref_end|>",
	}
	be := &partialBackend{inner: inner, task: prompt.TextRecognition, out: "half a paragr"}
	svc, jm := newTestService(t, &fakeRenderer{pages: 1, failOn: -1}, be, 1, 10*time.Second)
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v, want succeeded (partial output is a lossy success)", got.Status, got.Err)
	}
	if md := got.Result.Pages[0].Markdown; !strings.Contains(md, "half a paragr") {
		t.Errorf("markdown = %q, want the partial text kept", md)
	}
	if !hasWarning(got.Result.Meta.Warnings, "truncated") {
		t.Errorf("warnings = %v, want truncation warning", got.Result.Meta.Warnings)
	}
	if n := be.calls.Load(); n != 1 {
		t.Errorf("text recognize calls = %d, want 1 (no retry for partial output)", n)
	}
	// layout runs once through inner (region recognition is intercepted by partialBackend and does not reach inner).
	if n := inner.callCount(); n != 1 {
		t.Errorf("layout calls = %d, want 1", n)
	}
}

// colorDoc renders each page as a single background color (R = 20*(page index+1)); the backend uses it to tell which page it is processing.
type colorDoc struct{ fakeDoc }

func (d *colorDoc) RenderPage(ctx context.Context, i int, maxW, maxH int) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i < 0 || i >= d.pages {
		return nil, fmt.Errorf("page %d out of range", i)
	}
	img := image.NewRGBA(image.Rect(0, 0, 612, 792))
	draw.Draw(img, img.Bounds(),
		&image.Uniform{C: color.RGBA{R: uint8(20 * (i + 1)), G: 100, B: 50, A: 255}},
		image.Point{}, draw.Src)
	return img, nil
}

type colorRenderer struct{ pages int }

func (r *colorRenderer) Open(ctx context.Context, data []byte) (Doc, error) {
	return &colorDoc{fakeDoc: fakeDoc{pages: r.pages, failOn: -1}}, nil
}
func (r *colorRenderer) Close() error { return nil }

// pageFailBackend makes the given recognition type fail for specified pages based on page tint (others delegate to inner).
type pageFailBackend struct {
	inner  *scriptedBackend
	failOn map[uint8]bool
	task   prompt.Task
}

func pageTint(img image.Image) uint8 {
	b := img.Bounds()
	r, _, _, _ := img.At(b.Min.X, b.Min.Y).RGBA()
	return uint8(r >> 8)
}

func (b *pageFailBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	if task == b.task && b.failOn[pageTint(img)] {
		return "", errors.New("infer/yzma: decode failed rc=1")
	}
	return b.inner.Recognize(ctx, img, task)
}
func (b *pageFailBackend) Health() error { return nil }
func (b *pageFailBackend) Close() error  { return nil }

func oneTextBlock() *scriptedBackend {
	return &scriptedBackend{
		layout: "<|box_start|>50 120 900 200<|box_end|><|ref_start|>text<|ref_end|>",
		text:   "page body",
	}
}

// 1 bad page out of 41 should not invalidate the other 40: the job succeeds, the bad page is left empty + warning.
func TestFailedPageIsIsolated(t *testing.T) {
	be := &pageFailBackend{
		inner:  oneTextBlock(),
		failOn: map[uint8]bool{20 * 2: true}, // page 2
		task:   prompt.TextRecognition,
	}
	svc, jm := newTestService(t, &colorRenderer{pages: 3}, be, 1, 10*time.Second)
	job := jm.Create("doc.pdf")
	if err := svc.Run(job.ID, job.Filename, []byte("%PDF-1.4")); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusSucceeded {
		t.Fatalf("status = %s err=%+v, want succeeded with one empty page", got.Status, got.Err)
	}
	if len(got.Result.Pages) != 3 {
		t.Fatalf("pages = %d, want 3 (failed page must still occupy its slot)", len(got.Result.Pages))
	}
	for _, i := range []int{0, 2} {
		if md := got.Result.Pages[i].Markdown; !strings.Contains(md, "page body") {
			t.Errorf("page %d markdown = %q, want content preserved", i+1, md)
		}
	}
	if md := got.Result.Pages[1].Markdown; md != "" {
		t.Errorf("page 2 markdown = %q, want empty", md)
	}
	if !hasWarning(got.Result.Pages[1].Warnings, "page failed") {
		t.Errorf("page 2 warnings = %v, want page failed", got.Result.Pages[1].Warnings)
	}
	if !hasWarning(got.Result.Meta.Warnings, "1 of 3 pages failed") {
		t.Errorf("document warnings = %v, want failure summary", got.Result.Meta.Warnings)
	}
	if got.Progress.PagesDone != 3 {
		t.Errorf("progress done = %d, want 3 (failed page still counts)", got.Progress.PagesDone)
	}
}

// When the failed page count exceeds the tolerance limit (max(2, 10% of pages)), the whole job still fails.
func TestTooManyFailedPagesFailsJob(t *testing.T) {
	be := &pageFailBackend{
		inner:  oneTextBlock(),
		failOn: map[uint8]bool{20 * 2: true, 20 * 3: true, 20 * 4: true}, // pages 2/3/4
		task:   prompt.TextRecognition,
	}
	svc, jm := newTestService(t, &colorRenderer{pages: 4}, be, 1, 10*time.Second)
	job := jm.Create("doc.pdf")
	_ = svc.Run(job.ID, job.Filename, []byte("%PDF-1.4"))
	got, _ := jm.Get(job.ID)
	if got.Status != jobs.StatusFailed {
		t.Fatalf("status = %s, want failed (3 of 4 pages broken)", got.Status)
	}
	if got.Err == nil || !strings.Contains(got.Err.Message, "3 of 4 pages failed") {
		t.Errorf("error = %+v, want failure summary", got.Err)
	}
}
