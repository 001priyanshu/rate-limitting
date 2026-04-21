// Package ratelimit exposes a pluggable Limiter abstraction with multiple
// Redis-backed implementations. Each implementation uses server-side Lua
// scripts so that the check-and-update is atomic across concurrent clients.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Strategy names accepted by NewLimiter.
const (
	StrategySlidingWindow = "sliding_window"
	StrategyFixedWindow   = "fixed_window"
	StrategyTokenBucket   = "token_bucket"
)

// Result captures the outcome of an Allow / Peek call.
type Result struct {
	Allowed    bool
	Limit      int
	Remaining  int
	Window     time.Duration
	RetryAfter time.Duration
}

// Limiter is the contract every rate-limiting strategy must satisfy.
// Implementations MUST be safe for concurrent use and atomic across processes.
type Limiter interface {
	// Allow consumes a slot for key. Allowed=false means the caller is over budget.
	Allow(ctx context.Context, key string) (Result, error)
	// Peek reports remaining budget without consuming.
	Peek(ctx context.Context, key string) (Result, error)
	// Name returns the strategy name (useful for logs / /stats).
	Name() string
}

// Config bundles the knobs shared across strategies.
type Config struct {
	Limit  int
	Window time.Duration
	// Prefix is prepended to every Redis key, e.g. "ratelimit".
	Prefix string
}

var ErrUnknownStrategy = errors.New("unknown rate limit strategy")

// NewLimiter is the factory. Add a new strategy by adding a case here.
func NewLimiter(strategy string, client *redis.Client, cfg Config) (Limiter, error) {
	if cfg.Prefix == "" {
		cfg.Prefix = "ratelimit"
	}
	switch strategy {
	case StrategySlidingWindow:
		return newSlidingWindow(client, cfg), nil
	case StrategyFixedWindow:
		return newFixedWindow(client, cfg), nil
	case StrategyTokenBucket:
		return newTokenBucket(client, cfg), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownStrategy, strategy)
	}
}

func redisKey(prefix, strategy, id string) string {
	return fmt.Sprintf("%s:%s:%s", prefix, strategy, id)
}
