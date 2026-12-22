// Package jobs provides the in-memory job table, state machine, and cancellation propagation for parse jobs.
//
// State machine: queued → running → succeeded | failed | canceled;
// queued/running can be interrupted by Cancel (the associated ctx is canceled synchronously).
// MVP is an in-memory implementation; the Store interface reserves the SQLite/Redis replacement point.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"mineru/server/internal/result"
)

// Status is the job status.
type Status string

const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

// Progress is page-level progress.
type Progress struct {
	PagesTotal int `json:"pages_total"`
	PagesDone  int `json:"pages_done"`
}

// APIError is the content of the external error envelope.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

// Job is a single parse job.
type Job struct {
	ID        string           `json:"task_id"`
	Filename  string           `json:"-"`
	Mode      string           `json:"-"` // auto|markdown|json|both (response field filtering)
	Status    Status           `json:"status"`
	Progress  Progress         `json:"progress"`
	Result    *result.Document `json:"result,omitempty"`
	Err       *APIError        `json:"error,omitempty"`
	CreatedAt time.Time        `json:"-"`
	// FinishedAt is the moment the job entered a terminal state (basis for TTL cleanup).
	FinishedAt time.Time `json:"-"`
}

// Store is the job persistence abstraction (MVP: MemoryStore).
type Store interface {
	Put(job *Job) error
	Get(id string) (*Job, bool)
	All() []*Job
	Delete(id string)
}

// MemoryStore is a locked in-memory job table.
type MemoryStore struct {
	mu   sync.RWMutex
	jobs map[string]*Job
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{jobs: make(map[string]*Job)}
}

func (s *MemoryStore) Put(job *Job) error {
	if job.ID == "" {
		return errors.New("jobs: empty ID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *job
	s.jobs[job.ID] = &cp
	return nil
}

func (s *MemoryStore) Get(id string) (*Job, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, false
	}
	cp := *j
	return &cp, true
}

func (s *MemoryStore) All() []*Job {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		cp := *j
		out = append(out, &cp)
	}
	return out
}

func (s *MemoryStore) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, id)
}

// Manager provides state machine transitions and cancellation propagation on top of Store.
type Manager struct {
	store   Store
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	ctxs    map[string]context.Context
	seq     atomic.Uint64
}

func NewManager() *Manager {
	return &Manager{
		store:   NewMemoryStore(),
		cancels: make(map[string]context.CancelFunc),
		ctxs:    make(map[string]context.Context),
	}
}

// Create registers a new job (queued) and returns a copy of it.
func (m *Manager) Create(filename string) *Job {
	id := fmt.Sprintf("t_%d_%d", time.Now().UnixNano(), m.seq.Add(1))
	job := &Job{ID: id, Filename: filename, Status: StatusQueued, CreatedAt: time.Now()}
	// create the ctx before storing, ensuring Ctx is always available after Get
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.ctxs[id] = ctx
	m.cancels[id] = cancel
	m.mu.Unlock()
	_ = m.store.Put(job)
	cp := *job
	return &cp
}

// Get returns a copy of the job.
func (m *Manager) Get(id string) (*Job, bool) { return m.store.Get(id) }

// Ctx returns the job's cancellation context; nil for an unknown job.
func (m *Manager) Ctx(id string) context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ctxs[id]
}

// SetMode records the response field filtering mode (both|markdown|json).
func (m *Manager) SetMode(id, mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.store.Get(id)
	if !ok {
		return
	}
	j.Mode = mode
	_ = m.store.Put(j)
}

// MarkRunning queued → running.
func (m *Manager) MarkRunning(id string) error {
	return m.transition(id, StatusRunning, func(j *Job) {})
}

// SetProgress updates page progress (only meaningful when running, but writing total is also allowed while queued).
func (m *Manager) SetProgress(id string, total, done int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.store.Get(id)
	if !ok {
		return
	}
	j.Progress = Progress{PagesTotal: total, PagesDone: done}
	_ = m.store.Put(j)
}

// Succeed running → succeeded.
func (m *Manager) Succeed(id string, doc *result.Document) error {
	return m.transition(id, StatusSucceeded, func(j *Job) { j.Result = doc })
}

// Fail queued/running → failed.
func (m *Manager) Fail(id string, code, message string) error {
	return m.transition(id, StatusFailed, func(j *Job) {
		j.Err = &APIError{Code: code, Message: message}
	})
}

// Cancel cancels a queued/running job and triggers its ctx; returns false for a finished job.
func (m *Manager) Cancel(id string) bool {
	m.mu.Lock()
	cancel := m.cancels[id]
	m.mu.Unlock()
	if cancel == nil {
		return false
	}
	err := m.transition(id, StatusCanceled, func(j *Job) {
		if j.Err == nil {
			j.Err = &APIError{Code: "canceled", Message: "task canceled by user"}
		}
	})
	if err != nil {
		return false
	}
	cancel() // transition already cleaned up the registration; this triggers the cancellation itself
	return true
}

func (m *Manager) transition(id string, to Status, mutate func(*Job)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.store.Get(id)
	if !ok {
		return fmt.Errorf("jobs: unknown task %s", id)
	}
	if !validTransition(j.Status, to) {
		return fmt.Errorf("jobs: invalid transition %s -> %s for %s", j.Status, to, id)
	}
	mutate(j)
	j.Status = to
	// Terminal states automatically release cancellation resources and record the completion time
	if to == StatusSucceeded || to == StatusFailed || to == StatusCanceled {
		j.FinishedAt = time.Now()
		m.cleanupLocked(id)
	}
	return m.store.Put(j)
}

func validTransition(from, to Status) bool {
	switch to {
	case StatusRunning:
		return from == StatusQueued
	case StatusSucceeded:
		return from == StatusRunning // success must go through running
	case StatusFailed, StatusCanceled:
		return from == StatusQueued || from == StatusRunning
	default:
		return false
	}
}

// cleanupLocked releases ctx/cancel; the caller must hold m.mu.
func (m *Manager) cleanupLocked(id string) {
	if cancel, ok := m.cancels[id]; ok {
		cancel() // idempotent; ensures derived resources are released
		delete(m.cancels, id)
	}
	delete(m.ctxs, id)
}

// CancelAll cancels all active jobs (for graceful shutdown) and returns the number successfully canceled.
func (m *Manager) CancelAll() int {
	m.mu.Lock()
	ids := make([]string, 0, len(m.ctxs))
	for id := range m.ctxs {
		ids = append(ids, id)
	}
	m.mu.Unlock()

	n := 0
	for _, id := range ids {
		if m.Cancel(id) {
			n++
		}
	}
	return n
}

// Cleanup deletes jobs that entered a terminal state longer than retention ago and returns the number deleted.
// Called periodically by the background janitor to prevent the in-memory job table from growing without bound.
func (m *Manager) Cleanup(retention time.Duration, now time.Time) int {
	n := 0
	for _, j := range m.store.All() {
		switch j.Status {
		case StatusSucceeded, StatusFailed, StatusCanceled:
			if !j.FinishedAt.IsZero() && now.Sub(j.FinishedAt) > retention {
				m.store.Delete(j.ID)
				n++
			}
		}
	}
	return n
}
