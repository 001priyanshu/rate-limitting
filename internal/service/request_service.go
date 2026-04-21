// Package service holds the business logic. Handlers stay thin; this is where
// orchestration between the limiter, queue, and repo lives.
package service

import (
	"context"
	"encoding/json"
	"time"

	"ratelimit-service/internal/queue"
	"ratelimit-service/internal/ratelimit"
	"ratelimit-service/internal/repository"
)

type RequestService struct {
	repo        repository.Repository
	writer      *queue.AsyncWriter
	writeLimiter ratelimit.Limiter // used for Peek in /stats; reflects the POST /request budget
}

// New wires the service. The limiter passed here is the one whose remaining
// budget /stats should report — i.e. the POST /request limiter.
func New(repo repository.Repository, writer *queue.AsyncWriter, writeLimiter ratelimit.Limiter) *RequestService {
	return &RequestService{repo: repo, writer: writer, writeLimiter: writeLimiter}
}

// Submit is called AFTER the rate-limit middleware has approved the call.
// The write goes through the async queue so the hot path does not block on
// Postgres latency; a 503 is returned only if the queue is saturated.
func (s *RequestService) Submit(ctx context.Context, userID string, payload json.RawMessage) error {
	return s.writer.Enqueue(ctx, queue.Task{
		UserID:    userID,
		Payload:   payload,
		CreatedAt: time.Now(),
	})
}

// Stats is the per-user snapshot served by GET /stats.
type Stats struct {
	UserID             string    `json:"user_id"`
	Strategy           string    `json:"strategy"`
	TotalRequests      int64     `json:"total_requests"`
	RequestsLastMinute int64     `json:"requests_last_minute"`
	CurrentLimit       int       `json:"current_limit"`
	CurrentRemaining   int       `json:"current_limit_remaining"`
	WindowSeconds      int       `json:"window_seconds"`
	RetryAfterMillis   int64     `json:"retry_after_ms,omitempty"`
	GeneratedAt        time.Time `json:"generated_at"`
	Note               string    `json:"note,omitempty"`
}

func (s *RequestService) GetStats(ctx context.Context, userID string) (*Stats, error) {
	total, err := s.repo.CountByUser(ctx, userID)
	if err != nil {
		return nil, err
	}

	// Peek the write limiter for remaining budget. Use Postgres for the minute
	// count because it survives process restarts and is strategy-agnostic.
	peek, err := s.writeLimiter.Peek(ctx, userID)
	if err != nil {
		return nil, err
	}

	since := time.Now().Add(-peek.Window)
	lastMin, err := s.repo.CountByUserSince(ctx, userID, since)
	if err != nil {
		return nil, err
	}

	return &Stats{
		UserID:             userID,
		Strategy:           s.writeLimiter.Name(),
		TotalRequests:      total,
		RequestsLastMinute: lastMin,
		CurrentLimit:       peek.Limit,
		CurrentRemaining:   peek.Remaining,
		WindowSeconds:      int(peek.Window.Seconds()),
		RetryAfterMillis:   peek.RetryAfter.Milliseconds(),
		GeneratedAt:        time.Now().UTC(),
		Note:               "requests_last_minute reads from Postgres and may lag by the async write queue depth",
	}, nil
}
