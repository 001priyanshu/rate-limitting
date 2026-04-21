// Package queue implements a bounded in-process write queue that decouples
// the hot request path from Postgres latency and transient faults.
//
// Design notes (concurrency is the interesting bit):
//
//   - A buffered channel is the queue; N worker goroutines drain it.
//   - sync.RWMutex guards the closed flag so Enqueue and Stop cannot race
//     the channel close (sending on a closed channel panics).
//   - sync.WaitGroup lets Stop block until all workers finish draining.
//   - atomic counters expose cheap metrics without per-call locks.
//   - Transient DB errors are retried inline with exponential backoff, capped
//     at MaxRetry. Dropped tasks are logged for visibility.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"ratelimit-service/internal/repository"
)

var (
	ErrWriterClosed = errors.New("async writer is closed")
	ErrQueueFull    = errors.New("async writer queue is full")
)

// Task is one pending DB write.
type Task struct {
	UserID    string
	Payload   json.RawMessage
	CreatedAt time.Time
	attempt   int
}

// Stats is a snapshot of writer activity for observability.
type Stats struct {
	Enqueued uint64
	Written  uint64
	Retried  uint64
	Dropped  uint64
	Failed   uint64
}

type AsyncWriter struct {
	repo           repository.Repository
	queue          chan Task
	workers        int
	maxRetry       int
	enqueueTimeout time.Duration
	logger         *slog.Logger

	mu     sync.RWMutex
	closed bool

	wg sync.WaitGroup

	// atomic counters — safe under concurrent read/write.
	enqueued uint64
	written  uint64
	retried  uint64
	dropped  uint64
	failed   uint64
}

type Options struct {
	Workers        int
	QueueSize      int
	MaxRetry       int
	EnqueueTimeout time.Duration
	Logger         *slog.Logger
}

func NewAsyncWriter(repo repository.Repository, opts Options) *AsyncWriter {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = 1024
	}
	if opts.MaxRetry < 0 {
		opts.MaxRetry = 0
	}
	return &AsyncWriter{
		repo:           repo,
		queue:          make(chan Task, opts.QueueSize),
		workers:        opts.Workers,
		maxRetry:       opts.MaxRetry,
		enqueueTimeout: opts.EnqueueTimeout,
		logger:         opts.Logger,
	}
}

// Start spins up the worker pool. Call once.
func (w *AsyncWriter) Start() {
	for i := 0; i < w.workers; i++ {
		w.wg.Add(1)
		go w.worker(i)
	}
}

// Enqueue hands off a task to the worker pool. If the queue is full it blocks
// up to enqueueTimeout before giving up — backpressure, not silent drop.
func (w *AsyncWriter) Enqueue(ctx context.Context, t Task) error {
	w.mu.RLock()
	if w.closed {
		w.mu.RUnlock()
		return ErrWriterClosed
	}
	// Hold the RLock across the send so Stop cannot close the channel beneath us.
	defer w.mu.RUnlock()

	timer := time.NewTimer(w.enqueueTimeout)
	defer timer.Stop()

	select {
	case w.queue <- t:
		atomic.AddUint64(&w.enqueued, 1)
		return nil
	case <-timer.C:
		atomic.AddUint64(&w.dropped, 1)
		return ErrQueueFull
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop closes the queue and waits for workers to drain, bounded by timeout.
func (w *AsyncWriter) Stop(timeout time.Duration) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	close(w.queue)
	w.mu.Unlock()

	done := make(chan struct{})
	go func() { w.wg.Wait(); close(done) }()

	select {
	case <-done:
		w.logger.Info("async writer drained cleanly")
	case <-time.After(timeout):
		w.logger.Warn("async writer stop timed out", "timeout", timeout)
	}
}

// Snapshot returns a consistent-ish view of writer counters.
func (w *AsyncWriter) Snapshot() Stats {
	return Stats{
		Enqueued: atomic.LoadUint64(&w.enqueued),
		Written:  atomic.LoadUint64(&w.written),
		Retried:  atomic.LoadUint64(&w.retried),
		Dropped:  atomic.LoadUint64(&w.dropped),
		Failed:   atomic.LoadUint64(&w.failed),
	}
}

func (w *AsyncWriter) worker(id int) {
	defer w.wg.Done()
	// Each task carries its own shortish timeout, independent of request ctx.
	for t := range w.queue {
		w.process(t, id)
	}
}

func (w *AsyncWriter) process(t Task, workerID int) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := w.repo.Insert(ctx, repository.Request{
			ID:        uuid.New(),
			UserID:    t.UserID,
			Payload:   t.Payload,
			CreatedAt: t.CreatedAt,
		})
		cancel()

		if err == nil {
			atomic.AddUint64(&w.written, 1)
			return
		}

		if t.attempt >= w.maxRetry {
			atomic.AddUint64(&w.failed, 1)
			w.logger.Error("write failed permanently",
				"worker", workerID, "user_id", t.UserID, "attempts", t.attempt+1, "err", err)
			return
		}

		t.attempt++
		atomic.AddUint64(&w.retried, 1)
		backoff := time.Duration(1<<t.attempt) * 100 * time.Millisecond
		w.logger.Warn("write failed, retrying",
			"worker", workerID, "attempt", t.attempt, "backoff", backoff, "err", err)
		time.Sleep(backoff)
	}
}
