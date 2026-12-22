package infer

import (
	"context"
	"fmt"
	"image"
	"time"

	"mineru/server/internal/prompt"
)

// mockBackend is a pure-Go fake backend: it emits deterministic markdown, can simulate latency, and honors ctx cancellation.
type mockBackend struct {
	latency time.Duration
}

func newMock(opts Options) *mockBackend {
	return &mockBackend{latency: opts.MockLatency}
}

func (m *mockBackend) Recognize(ctx context.Context, img image.Image, task prompt.Task) (string, error) {
	if !task.Valid() {
		return "", fmt.Errorf("infer/mock: invalid task %d", int(task))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if m.latency > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(m.latency):
		}
	}
	b := img.Bounds()
	return fmt.Sprintf("## Mock heading\n\n"+
		"Mock markdown from backend=mock task=%q image=%dx%d.\n\n"+
		"| col A | col B |\n| --- | --- |\n| 1 | 2 |\n",
		task.String(), b.Dx(), b.Dy()), nil
}

func (m *mockBackend) Health() error { return nil }
func (m *mockBackend) Close() error  { return nil }
