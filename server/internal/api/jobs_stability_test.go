package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"mineru/server/internal/pipeline"
	"mineru/server/internal/result"
)

type blockingParser struct {
	started chan struct{}
}

func (p *blockingParser) Parse(ctx context.Context, _ string, _ []byte, _ pipeline.ParseOptions) (*result.Document, error) {
	select {
	case <-p.started:
	default:
		close(p.started)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func stabilityStore(t *testing.T, parser Parser, concurrency, maxQueued int, timeout time.Duration) (*jobStore, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "a.pdf")
	if err := os.WriteFile(path, []byte("%PDF-1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := NewStore("", storeOptions{Retention: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return newJobStore(store, parser, log, concurrency, maxQueued, timeout, 2*time.Hour, time.Hour,
		1<<20, 1, 10, 20, 100, time.Second), path
}

func submitLocal(t *testing.T, js *jobStore, path string) (jobSnapshot, error) {
	t.Helper()
	return js.submit([]jobInputFile{{Name: "a.pdf", LocalPath: path}}, "standard", []string{"markdown"})
}

func TestJobStoreRejectsWhenQueueFull(t *testing.T) {
	p := &blockingParser{started: make(chan struct{})}
	js, path := stabilityStore(t, p, 1, 1, time.Minute)
	defer js.shutdown(time.Second)

	if _, err := submitLocal(t, js, path); err != nil {
		t.Fatalf("first submit: %v", err)
	}
	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("parser did not start")
	}

	_, err := submitLocal(t, js, path)
	if err == nil {
		t.Fatal("expected queue_full for the second job")
	}
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.detail.Code == nil || *apiErr.detail.Code != "queue_full" {
		t.Fatalf("error = %T %v, want queue_full", err, err)
	}
}

func TestJobStoreTotalTimeout(t *testing.T) {
	p := &blockingParser{started: make(chan struct{})}
	js, path := stabilityStore(t, p, 1, 10, 50*time.Millisecond)
	defer js.shutdown(time.Second)

	snap, err := submitLocal(t, js, path)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	done, err := js.wait(context.Background(), snap.ID, time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if done.Fields.Status != jobFailed {
		t.Fatalf("status = %s, want failed", done.Fields.Status)
	}
	if done.Fields.Error == nil || done.Fields.Error.Code == nil || *done.Fields.Error.Code != "job_timeout" {
		t.Fatalf("error = %+v, want job_timeout", done.Fields.Error)
	}
}

// sequencedParser blocks its first call until release, then returns a document.
// Later calls return immediately. It is used to keep the single run slot busy
// while a second job waits in the queue.
type sequencedParser struct {
	calls        atomic.Int32
	firstStarted chan struct{}
	release      chan struct{}
}

func (p *sequencedParser) Parse(ctx context.Context, name string, _ []byte, _ pipeline.ParseOptions) (*result.Document, error) {
	if p.calls.Add(1) == 1 {
		close(p.firstStarted)
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &result.Document{
		Meta:         result.Meta{Filename: name, Pages: 1},
		FullMarkdown: "# parsed",
	}, nil
}

// TestJobStoreExecutionTimeoutStartsAfterQueueWait pins the fix for bulk
// ingestion: a job that waited longer than job_timeout in the queue must still
// get a full execution budget once it starts.
func TestJobStoreExecutionTimeoutStartsAfterQueueWait(t *testing.T) {
	p := &sequencedParser{firstStarted: make(chan struct{}), release: make(chan struct{})}
	js, path := stabilityStore(t, p, 1, 10, 80*time.Millisecond)
	defer js.shutdown(time.Second)

	if _, err := submitLocal(t, js, path); err != nil {
		t.Fatalf("first submit: %v", err)
	}
	select {
	case <-p.firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first job did not start")
	}

	second, err := submitLocal(t, js, path)
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	// Longer than job_timeout: under the old behaviour this consumed the
	// second job's execution budget before it ever ran.
	time.Sleep(150 * time.Millisecond)
	close(p.release)

	done, err := js.wait(context.Background(), second.ID, 2*time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if done.Fields.Status != jobCompleted {
		t.Fatalf("second job status = %s, want completed (error=%+v)", done.Fields.Status, done.Fields.Error)
	}
}

func TestJobStoreDeduplicatesActiveSubmission(t *testing.T) {
	p := &blockingParser{started: make(chan struct{})}
	js, path := stabilityStore(t, p, 1, 10, time.Minute)
	defer js.shutdown(time.Second)

	first, err := js.submit([]jobInputFile{{Name: "a.pdf", LocalPath: path, BlobSHA: "abc123"}}, "standard", []string{"markdown"})
	if err != nil {
		t.Fatalf("first submit: %v", err)
	}
	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("parser did not start")
	}

	second, err := js.submit([]jobInputFile{{Name: "a.pdf", LocalPath: path, BlobSHA: "abc123"}}, "standard", []string{"markdown"})
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("second job ID = %s, want the existing job %s", second.ID, first.ID)
	}
}

type fixedParser struct{}

func (fixedParser) Parse(_ context.Context, name string, _ []byte, _ pipeline.ParseOptions) (*result.Document, error) {
	return &result.Document{
		Meta:         result.Meta{Filename: name, Pages: 1},
		FullMarkdown: "# parsed",
	}, nil
}

// TestJobStoreDeduplicatesCompletedSubmission covers the retry-after-timeout
// path: the first attempt finished (possibly after the client gave up), so the
// retry should get the same finished job instead of parsing again.
func TestJobStoreDeduplicatesCompletedSubmission(t *testing.T) {
	js, path := stabilityStore(t, fixedParser{}, 1, 10, time.Minute)
	defer js.shutdown(time.Second)

	files := []jobInputFile{{Name: "a.pdf", LocalPath: path, BlobSHA: "abc123"}}
	first, err := js.submit(files, "standard", []string{"markdown"})
	if err != nil {
		t.Fatalf("first submit: %v", err)
	}
	done, err := js.wait(context.Background(), first.ID, 2*time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if done.Fields.Status != jobCompleted {
		t.Fatalf("first job status = %s, want completed", done.Fields.Status)
	}

	second, err := js.submit(files, "standard", []string{"markdown"})
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("second job ID = %s, want the completed job %s", second.ID, first.ID)
	}
	if second.Fields.Status != jobCompleted {
		t.Fatalf("second job status = %s, want completed", second.Fields.Status)
	}
}
