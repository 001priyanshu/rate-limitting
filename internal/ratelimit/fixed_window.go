package ratelimit

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Fixed-window counter: bucket the clock into windows and INCR a per-bucket
// counter. Cheap (O(1) ops, one key) but vulnerable to a 2x burst at the
// window boundary — documented in the README as a known trade-off.
//
// KEYS[1] = key   ARGV[1] = limit   ARGV[2] = window_ms
// returns: { allowed, remaining, retry_after_ms }
var fixedWindowScript = redis.NewScript(`
local key    = KEYS[1]
local limit  = tonumber(ARGV[1])
local window = tonumber(ARGV[2])

local count = redis.call('INCR', key)
if count == 1 then
    redis.call('PEXPIRE', key, window)
end

if count > limit then
    local ttl = redis.call('PTTL', key)
    if ttl < 0 then ttl = window end
    return {0, 0, ttl}
end
return {1, limit - count, 0}
`)

// KEYS[1] = key   ARGV[1] = limit   ARGV[2] = window_ms
// returns: { allowed, remaining, retry_after_ms }
var fixedWindowPeekScript = redis.NewScript(`
local key    = KEYS[1]
local limit  = tonumber(ARGV[1])
local window = tonumber(ARGV[2])

local count = tonumber(redis.call('GET', key)) or 0
local remaining = limit - count
if remaining < 0 then remaining = 0 end

local retry = 0
local allowed = 1
if count >= limit then
    allowed = 0
    retry = redis.call('PTTL', key)
    if retry < 0 then retry = 0 end
end
return {allowed, remaining, retry}
`)

type fixedWindow struct {
	client *redis.Client
	cfg    Config
}

func newFixedWindow(client *redis.Client, cfg Config) *fixedWindow {
	return &fixedWindow{client: client, cfg: cfg}
}

func (f *fixedWindow) Name() string { return StrategyFixedWindow }

func (f *fixedWindow) bucketKey(id string) string {
	bucket := time.Now().UnixMilli() / f.cfg.Window.Milliseconds()
	return redisKey(f.cfg.Prefix, f.Name(), id) + ":" + strconv.FormatInt(bucket, 10)
}

func (f *fixedWindow) Allow(ctx context.Context, key string) (Result, error) {
	raw, err := fixedWindowScript.Run(ctx, f.client,
		[]string{f.bucketKey(key)},
		f.cfg.Limit, f.cfg.Window.Milliseconds(),
	).Result()
	if err != nil {
		return Result{}, err
	}
	return parseTriResult(raw, f.cfg)
}

func (f *fixedWindow) Peek(ctx context.Context, key string) (Result, error) {
	raw, err := fixedWindowPeekScript.Run(ctx, f.client,
		[]string{f.bucketKey(key)},
		f.cfg.Limit, f.cfg.Window.Milliseconds(),
	).Result()
	if err != nil {
		return Result{}, err
	}
	return parseTriResult(raw, f.cfg)
}
