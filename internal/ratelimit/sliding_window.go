package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Sliding-window-log algorithm: a Redis sorted set keyed by user, with one
// entry per request (score = unix-millis). We drop expired entries, count the
// rest, and either add the new one or reject — all inside a single Lua script
// so concurrent clients cannot race.
//
// KEYS[1] = key   ARGV[1] = now_ms   ARGV[2] = window_ms
// ARGV[3] = limit ARGV[4] = unique member
// returns: { allowed, remaining, retry_after_ms }
var slidingWindowScript = redis.NewScript(`
local key    = KEYS[1]
local now    = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit  = tonumber(ARGV[3])
local member = ARGV[4]

redis.call('ZREMRANGEBYSCORE', key, 0, now - window)
local count = redis.call('ZCARD', key)

if count < limit then
    redis.call('ZADD', key, now, member)
    redis.call('PEXPIRE', key, window)
    return {1, limit - count - 1, 0}
end

local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
local retry = 0
if #oldest >= 2 then
    retry = (tonumber(oldest[2]) + window) - now
    if retry < 0 then retry = 0 end
end
return {0, 0, retry}
`)

// KEYS[1] = key   ARGV[1] = now_ms   ARGV[2] = window_ms   ARGV[3] = limit
// returns: { allowed, remaining, retry_after_ms }
var slidingWindowPeekScript = redis.NewScript(`
local key    = KEYS[1]
local now    = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit  = tonumber(ARGV[3])

redis.call('ZREMRANGEBYSCORE', key, 0, now - window)
local count = redis.call('ZCARD', key)
local remaining = limit - count
if remaining < 0 then remaining = 0 end

local allowed = 1
local retry = 0
if count >= limit then
    allowed = 0
    local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
    if #oldest >= 2 then
        retry = (tonumber(oldest[2]) + window) - now
        if retry < 0 then retry = 0 end
    end
end
return {allowed, remaining, retry}
`)

type slidingWindow struct {
	client *redis.Client
	cfg    Config
}

func newSlidingWindow(client *redis.Client, cfg Config) *slidingWindow {
	return &slidingWindow{client: client, cfg: cfg}
}

func (s *slidingWindow) Name() string { return StrategySlidingWindow }

func (s *slidingWindow) Allow(ctx context.Context, key string) (Result, error) {
	now := time.Now().UnixMilli()
	windowMs := s.cfg.Window.Milliseconds()
	member := fmt.Sprintf("%d-%s", now, uuid.NewString())

	raw, err := slidingWindowScript.Run(ctx, s.client,
		[]string{redisKey(s.cfg.Prefix, s.Name(), key)},
		now, windowMs, s.cfg.Limit, member,
	).Result()
	if err != nil {
		return Result{}, err
	}
	return parseTriResult(raw, s.cfg)
}

func (s *slidingWindow) Peek(ctx context.Context, key string) (Result, error) {
	now := time.Now().UnixMilli()
	windowMs := s.cfg.Window.Milliseconds()

	raw, err := slidingWindowPeekScript.Run(ctx, s.client,
		[]string{redisKey(s.cfg.Prefix, s.Name(), key)},
		now, windowMs, s.cfg.Limit,
	).Result()
	if err != nil {
		return Result{}, err
	}
	return parseTriResult(raw, s.cfg)
}

func parseTriResult(raw any, cfg Config) (Result, error) {
	arr, ok := raw.([]any)
	if !ok || len(arr) < 3 {
		return Result{}, fmt.Errorf("unexpected script return: %#v", raw)
	}
	allowed, _ := arr[0].(int64)
	remaining, _ := arr[1].(int64)
	retry, _ := arr[2].(int64)
	return Result{
		Allowed:    allowed == 1,
		Limit:      cfg.Limit,
		Remaining:  int(remaining),
		Window:     cfg.Window,
		RetryAfter: time.Duration(retry) * time.Millisecond,
	}, nil
}
