// Package jobs 提供解析任务的内存任务表、状态机与取消传播。
//
// 状态机：queued → running → succeeded | failed | canceled；
// queued/running 可被 Cancel 打断（关联 ctx 同步取消）。
// MVP 为内存实现；Store 接口预留 SQLite/Redis 替换点。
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

// Status 是任务状态。
type Status string

const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

// Progress 是页级进度。
type Progress struct {
	PagesTotal int `json:"pages_total"`
	PagesDone  int `json:"pages_done"`
}

// APIError 是对外错误信封内容。
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

// Job 是一次解析任务。
type Job struct {
	ID        string           `json:"task_id"`
	Filename  string           `json:"-"`
	Mode      string           `json:"-"` // auto|markdown|json|both（响应字段过滤）
	Status    Status           `json:"status"`
	Progress  Progress         `json:"progress"`
	Result    *result.Document `json:"result,omitempty"`
	Err       *APIError        `json:"error,omitempty"`
	CreatedAt time.Time        `json:"-"`
	// FinishedAt 是进入终态的时刻（TTL 清理依据）。
	FinishedAt time.Time `json:"-"`
}

// Store 是任务持久化抽象（MVP：MemoryStore）。
type Store interface {
	Put(job *Job) error
	Get(id string) (*Job, bool)
	All() []*Job
	Delete(id string)
}

// MemoryStore 是加锁的内存任务表。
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

// Manager 在 Store 之上提供状态机转换与取消传播。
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

// Create 登记新任务（queued），返回其副本。
func (m *Manager) Create(filename string) *Job {
	id := fmt.Sprintf("t_%d_%d", time.Now().UnixNano(), m.seq.Add(1))
	job := &Job{ID: id, Filename: filename, Status: StatusQueued, CreatedAt: time.Now()}
	// 先建 ctx 再入库，保证 Get 后 Ctx 一定可用
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.ctxs[id] = ctx
	m.cancels[id] = cancel
	m.mu.Unlock()
	_ = m.store.Put(job)
	cp := *job
	return &cp
}

// Get 返回任务副本。
func (m *Manager) Get(id string) (*Job, bool) { return m.store.Get(id) }

// Ctx 返回任务的取消上下文；未知任务返回 nil。
func (m *Manager) Ctx(id string) context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ctxs[id]
}

// SetMode 记录响应字段过滤模式（both|markdown|json）。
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

// MarkRunning queued → running。
func (m *Manager) MarkRunning(id string) error {
	return m.transition(id, StatusRunning, func(j *Job) {})
}

// SetProgress 更新页进度（仅 running 有意义，但 queued 也允许写入 total）。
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

// Succeed running → succeeded。
func (m *Manager) Succeed(id string, doc *result.Document) error {
	return m.transition(id, StatusSucceeded, func(j *Job) { j.Result = doc })
}

// Fail queued/running → failed。
func (m *Manager) Fail(id string, code, message string) error {
	return m.transition(id, StatusFailed, func(j *Job) {
		j.Err = &APIError{Code: code, Message: message}
	})
}

// Cancel 取消 queued/running 任务并触发其 ctx；已结束任务返回 false。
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
	cancel() // transition 已清理注册项，这里触发取消本身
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
	// 终态自动释放取消资源并记录完成时刻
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
		return from == StatusRunning // 成功必须经过 running
	case StatusFailed, StatusCanceled:
		return from == StatusQueued || from == StatusRunning
	default:
		return false
	}
}

// cleanupLocked 释放 ctx/cancel；调用方必须持有 m.mu。
func (m *Manager) cleanupLocked(id string) {
	if cancel, ok := m.cancels[id]; ok {
		cancel() // 幂等；确保派生资源释放
		delete(m.cancels, id)
	}
	delete(m.ctxs, id)
}

// CancelAll 取消所有活动任务（优雅停机用），返回成功取消的数量。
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

// Cleanup 删除进入终态超过 retention 的任务，返回删除数量。
// 由后台 janitor 定期调用，防止内存任务表无界增长。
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
