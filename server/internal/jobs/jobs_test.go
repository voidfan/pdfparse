package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"mineru/server/internal/result"
)

func TestCreateAssignsUniqueIDsAndQueued(t *testing.T) {
	m := NewManager()
	j1 := m.Create("a.pdf")
	j2 := m.Create("b.pdf")
	if j1.ID == "" || j1.ID == j2.ID {
		t.Fatalf("IDs not unique: %q %q", j1.ID, j2.ID)
	}
	if j1.Status != StatusQueued {
		t.Errorf("status = %s, want queued", j1.Status)
	}
	if j1.Filename != "a.pdf" {
		t.Errorf("filename = %q", j1.Filename)
	}
}

func TestGetReturnsCopy(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	got, ok := m.Get(j.ID)
	if !ok {
		t.Fatal("Get() not found")
	}
	got.Status = StatusSucceeded // modify the copy
	again, _ := m.Get(j.ID)
	if again.Status != StatusQueued {
		t.Errorf("store mutated via returned copy: %s", again.Status)
	}
	if _, ok := m.Get("no-such-id"); ok {
		t.Error("Get(unknown) should return false")
	}
}

func TestHappyPathTransitions(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")

	if err := m.MarkRunning(j.ID); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}
	m.SetProgress(j.ID, 10, 3)
	got, _ := m.Get(j.ID)
	if got.Status != StatusRunning {
		t.Errorf("status = %s, want running", got.Status)
	}
	if got.Progress.PagesTotal != 10 || got.Progress.PagesDone != 3 {
		t.Errorf("progress = %+v", got.Progress)
	}

	doc := &result.Document{FullMarkdown: "# hi"}
	if err := m.Succeed(j.ID, doc); err != nil {
		t.Fatalf("Succeed: %v", err)
	}
	got, _ = m.Get(j.ID)
	if got.Status != StatusSucceeded || got.Result != doc {
		t.Errorf("after succeed: %+v", got.Status)
	}
}

func TestInvalidTransitionsRejected(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	if err := m.Succeed(j.ID, &result.Document{}); err == nil {
		t.Error("queued -> succeeded should be rejected")
	}
	if err := m.MarkRunning(j.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkRunning(j.ID); err == nil {
		t.Error("running -> running should be rejected")
	}
	if err := m.Fail(j.ID, "internal", "boom"); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkRunning(j.ID); err == nil {
		t.Error("failed -> running should be rejected")
	}
}

func TestCancelQueuedJobCancelsContext(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	ctx := m.Ctx(j.ID)
	if ctx == nil {
		t.Fatal("Ctx() = nil")
	}
	if !m.Cancel(j.ID) {
		t.Fatal("Cancel() = false")
	}
	select {
	case <-ctx.Done():
	default:
		t.Error("ctx not canceled after Cancel()")
	}
	got, _ := m.Get(j.ID)
	if got.Status != StatusCanceled {
		t.Errorf("status = %s, want canceled", got.Status)
	}
	// repeated cancel returns false
	if m.Cancel(j.ID) {
		t.Error("second Cancel() = true, want false")
	}
}

func TestCancelRunningJob(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	_ = m.MarkRunning(j.ID)
	ctx := m.Ctx(j.ID)
	if !m.Cancel(j.ID) {
		t.Fatal("Cancel() = false")
	}
	if ctx.Err() == nil {
		t.Error("ctx not canceled")
	}
}

func TestCtxCanceledPropagatesToContextCause(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	ctx := m.Ctx(j.ID)
	m.Cancel(j.ID)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("ctx.Err() = %v, want context.Canceled", ctx.Err())
	}
}

func TestFailRecordsError(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	_ = m.MarkRunning(j.ID)
	if err := m.Fail(j.ID, "internal", "boom"); err != nil {
		t.Fatal(err)
	}
	got, _ := m.Get(j.ID)
	if got.Status != StatusFailed || got.Err == nil ||
		got.Err.Code != "internal" || got.Err.Message != "boom" {
		t.Errorf("job = %+v err = %+v", got.Status, got.Err)
	}
}

func TestCancelAfterFinishIsNoop(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	_ = m.MarkRunning(j.ID)
	_ = m.Fail(j.ID, "internal", "boom")
	if m.Cancel(j.ID) {
		t.Error("Cancel on finished job = true, want false")
	}
	got, _ := m.Get(j.ID)
	if got.Status != StatusFailed {
		t.Errorf("status overwritten to %s", got.Status)
	}
}

// the Store interface exists and MemoryStore implements it.
var _ Store = (*MemoryStore)(nil)

// ---- final-review fixes: I3 CancelAll, I6 TTL cleanup ----

func TestCancelAllCancelsActiveOnly(t *testing.T) {
	m := NewManager()
	j1 := m.Create("queued.pdf")
	j2 := m.Create("running.pdf")
	j3 := m.Create("failed.pdf")
	_ = m.MarkRunning(j2.ID)
	_ = m.MarkRunning(j3.ID)
	_ = m.Fail(j3.ID, "internal", "boom")
	ctx1, ctx2 := m.Ctx(j1.ID), m.Ctx(j2.ID)

	n := m.CancelAll()
	if n != 2 {
		t.Errorf("CancelAll() = %d, want 2", n)
	}
	if ctx1.Err() == nil || ctx2.Err() == nil {
		t.Error("active job contexts not canceled")
	}
	s1, _ := m.Get(j1.ID)
	s2, _ := m.Get(j2.ID)
	s3, _ := m.Get(j3.ID)
	if s1.Status != StatusCanceled || s2.Status != StatusCanceled {
		t.Errorf("statuses = %s/%s, want canceled/canceled", s1.Status, s2.Status)
	}
	if s3.Status != StatusFailed {
		t.Errorf("terminal job overwritten to %s", s3.Status)
	}
}

func TestCleanupRemovesOldTerminalJobsOnly(t *testing.T) {
	m := NewManager()
	old := m.Create("old.pdf")
	fresh := m.Create("fresh.pdf")
	active := m.Create("active.pdf")
	_ = m.MarkRunning(old.ID)
	_ = m.Succeed(old.ID, &result.Document{})
	_ = m.MarkRunning(fresh.ID)
	_ = m.Fail(fresh.ID, "internal", "boom")

	// retention=1h: everything just finished is kept
	if n := m.Cleanup(time.Hour, time.Now()); n != 0 {
		t.Errorf("Cleanup(1h) removed %d, want 0", n)
	}
	// retention=0 + future time: terminal jobs are cleaned, active jobs are kept
	if n := m.Cleanup(0, time.Now().Add(time.Second)); n != 2 {
		t.Errorf("Cleanup(0) removed %d, want 2", n)
	}
	if _, ok := m.Get(old.ID); ok {
		t.Error("old terminal job survived cleanup")
	}
	if _, ok := m.Get(fresh.ID); ok {
		t.Error("fresh terminal job survived cleanup")
	}
	if _, ok := m.Get(active.ID); !ok {
		t.Error("active job was cleaned up")
	}
}

func TestFinishedAtSetOnTerminal(t *testing.T) {
	m := NewManager()
	j := m.Create("x.pdf")
	_ = m.MarkRunning(j.ID)
	_ = m.Succeed(j.ID, &result.Document{})
	got, _ := m.Get(j.ID)
	if got.FinishedAt.IsZero() {
		t.Error("FinishedAt not set on terminal transition")
	}
}
