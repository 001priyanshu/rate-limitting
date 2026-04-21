package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Token-bucket: capacity tokens, refilled at limit/window per ms. A request
// costs one token. Bucket state (tokens, last_refill_ms) lives in a Redis
// hash; refill+consume happens atomically inside one Lua script.
//
// KEYS[1]=key  ARGV[1]=capacity  ARGV[2]=refill_per_ms  ARGV[3]=now_ms
// ARGV[4]=cost ARGV[5]=ttl_ms
// returns: { allowed, remaining, retry_after_ms }
var tokenBucketScript = redis.NewScript(`
local key      = KEYS[1]
local capacity = tonumber(ARGV[1])
local rate     = tonumber(ARGV[2])
local now      = tonumber(ARGV[3])
local cost     = tonumber(ARGV[4])
local ttl      = tonumber(ARGV[5])

local bucket = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(bucket[1])
local ts     = tonumber(bucket[2])
if tokens == nil then tokens = capacity end
if ts == nil then ts = now end

local elapsed = now - ts
if elapsed < 0 then elapsed = 0 end
local refilled = math.min(capacity, tokens + elapsed * rate)

if refilled >= cost then
    refilled = refilled - cost
    redis.call('HMSET', key, 'tokens', refilled, 'ts', now)
    redis.call('PEXPIRE', key, ttl)
    return {1, math.floor(refilled), 0}
end

redis.call('HMSET', key, 'tokens', refilled, 'ts', now)
redis.call('PEXPIRE', key, ttl)
local wait = math.ceil((cost - refilled) / rate)
return {0, math.floor(refilled), wait}
`)

// KEYS[1]=key  ARGV[1]=capacity  ARGV[2]=refill_per_ms  ARGV[3]=now_ms
// returns: { allowed, remaining, retry_after_ms }  (does not mutate stored state)
var tokenBucketPeekScript = redis.NewScript(`
local key      = KEYS[1]
local capacity = tonumber(ARGV[1])
local rate     = tonumber(ARGV[2])
local now      = tonumber(ARGV[3])

local bucket = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(bucket[1])
local ts     = tonumber(bucket[2])
if tokens == nil then tokens = capacity end
if ts == nil then ts = now end

local elapsed = now - ts
if elapsed < 0 then elapsed = 0 end
local refilled = math.min(capacity, tokens + elapsed * rate)

local allowed = 1
local retry = 0
if refilled < 1 then
    allowed = 0
    retry = math.ceil((1 - refilled) / rate)
end
return {allowed, math.floor(refilled), retry}
`)

type tokenBucket struct {
	client *redis.Client
	cfg    Config
	// refillPerMs = limit / window_ms
	refillPerMs float64
	ttlMs       int64
}

func newTokenBucket(client *redis.Client, cfg Config) *tokenBucket {
	return &tokenBucket{
		client:      client,
		cfg:         cfg,
		refillPerMs: float64(cfg.Limit) / float64(cfg.Window.Milliseconds()),
		// Keep the bucket around for 2 windows of idle time.
		ttlMs: cfg.Window.Milliseconds() * 2,
	}
}

func (t *tokenBucket) Name() string { return StrategyTokenBucket }

func (t *tokenBucket) Allow(ctx context.Context, key string) (Result, error) {
	raw, err := tokenBucketScript.Run(ctx, t.client,
		[]string{redisKey(t.cfg.Prefix, t.Name(), key)},
		t.cfg.Limit, fmtFloat(t.refillPerMs), time.Now().UnixMilli(), 1, t.ttlMs,
	).Result()
	if err != nil {
		return Result{}, err
	}
	return parseTriResult(raw, t.cfg)
}

func (t *tokenBucket) Peek(ctx context.Context, key string) (Result, error) {
	raw, err := tokenBucketPeekScript.Run(ctx, t.client,
		[]string{redisKey(t.cfg.Prefix, t.Name(), key)},
		t.cfg.Limit, fmtFloat(t.refillPerMs), time.Now().UnixMilli(),
	).Result()
	if err != nil {
		return Result{}, err
	}
	return parseTriResult(raw, t.cfg)
}

func fmtFloat(f float64) string {
	// %.10g keeps tiny refill rates accurate when Lua parses with tonumber.
	return fmt.Sprintf("%.10g", f)
}
