package config

import (
	"time"

	"ratelimit-service/internal/ratelimit"
)

// Tuning holds non-secret knobs. Kept in code (not env) so a deploy can't
// silently drift them — change = code review.
var Tuning = struct {
	AsyncWorkers        int
	AsyncQueueSize      int
	AsyncMaxRetry       int
	AsyncEnqueueTimeout time.Duration
	ShutdownTimeout     time.Duration
}{
	AsyncWorkers:        4,
	AsyncQueueSize:      1024,
	AsyncMaxRetry:       3,
	AsyncEnqueueTimeout: 500 * time.Millisecond,
	ShutdownTimeout:     15 * time.Second,
}

// RouteLimit declares a rate-limiting strategy + budget for a route group.
// Routes with different workloads deserve different shapes; wire new ones
// by adding a field here and binding it in the router.
type RouteLimit struct {
	Strategy string
	Config   ratelimit.Config
}

// RateLimits picks a strategy per route. Both routes honour the spec cap of
// 5 requests per user per minute; the strategy differs to demonstrate the
// pluggable shape — writes use sliding-window for fairness, reads use
// fixed-window because it is cheaper per call.
var RateLimits = struct {
	Write RouteLimit // POST /request
	Read  RouteLimit // GET  /stats
}{
	Write: RouteLimit{
		Strategy: ratelimit.StrategySlidingWindow,
		Config:   ratelimit.Config{Limit: 5, Window: 60 * time.Second},
	},
	Read: RouteLimit{
		Strategy: ratelimit.StrategyFixedWindow,
		Config:   ratelimit.Config{Limit: 5, Window: 60 * time.Second},
	},
}
