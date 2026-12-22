package infer

import (
	"context"
	"errors"
	"image"
	"strings"
	"testing"
	"time"

	"mineru/server/internal/prompt"
)

func testImage(w, h int) image.Image {
	return image.NewRGBA(image.Rect(0, 0, w, h))
}

func TestNewMockBackend(t *testing.T) {
	b, err := New("mock", Options{})
	if err != nil {
		t.Fatalf("New(mock) error = %v", err)
	}
	defer b.Close()
	if err := b.Health(); err != nil {
		t.Errorf("Health() = %v", err)
	}
}

func TestNewUnknownBackend(t *testing.T) {
	if _, err := New("bogus", Options{}); err == nil {
		t.Fatal("New(bogus) should error")
	}
}

func TestMockRecognizeDeterministic(t *testing.T) {
	b, err := New("mock", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	img := testImage(800, 1036)
	got1, err := b.Recognize(context.Background(), img, prompt.TextRecognition)
	if err != nil {
		t.Fatalf("Recognize() error = %v", err)
	}
	got2, _ := b.Recognize(context.Background(), img, prompt.TextRecognition)
	if got1 != got2 {
		t.Errorf("mock not deterministic:\n%q\nvs\n%q", got1, got2)
	}
	// The output should look like markdown and carry task and size hints
	if !strings.Contains(got1, "#") {
		t.Errorf("mock output has no markdown heading: %q", got1)
	}
	if !strings.Contains(got1, "800") || !strings.Contains(got1, "1036") {
		t.Errorf("mock output missing image dims: %q", got1)
	}

	other, _ := b.Recognize(context.Background(), img, prompt.TableRecognition)
	if other == got1 {
		t.Error("different tasks should produce different mock output")
	}
}

func TestMockRecognizeCanceledContext(t *testing.T) {
	b, err := New("mock", Options{MockLatency: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Recognize(ctx, testImage(10, 10), prompt.TextRecognition); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestMockRecognizeTimeoutDuringLatency(t *testing.T) {
	b, err := New("mock", Options{MockLatency: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := b.Recognize(ctx, testImage(10, 10), prompt.TextRecognition); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("Recognize did not return promptly on timeout: %v", elapsed)
	}
}
