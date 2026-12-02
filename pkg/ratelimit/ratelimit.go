// Package ratelimit provides fixed-window rate limits keyed by string, in
// memory for a single instance or in Redis to share them across instances.
//
// Both implementations count only attempts they allow, so a caller who keeps
// trying after reaching the limit does not push its count further.
package ratelimit

import (
	"context"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Limiter allows up to a fixed number of attempts per key in each window.
type Limiter interface {
	// Allow reports whether key may make another attempt in the current
	// window, and counts it if so.
	Allow(ctx context.Context, key string) (bool, error)
	// Release gives back an attempt that Allow allowed, for work that did not
	// go ahead. Call it only after Allow returned true. It does nothing once
	// the window has reset.
	Release(ctx context.Context, key string) error
}

type memoryLimiter struct {
	limit  int
	window time.Duration
	now    func() time.Time

	mu      sync.Mutex
	buckets map[string]memoryBucket
}

type memoryBucket struct {
	count   int
	resetAt time.Time
}

// NewMemory keeps counts in this process. Use it when there is one instance,
// or when per-instance limits are acceptable.
func NewMemory(limit int, window time.Duration) Limiter {
	return &memoryLimiter{
		limit:   limit,
		window:  window,
		now:     time.Now,
		buckets: map[string]memoryBucket{},
	}
}

func (l *memoryLimiter) Allow(_ context.Context, key string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	bucket := l.buckets[key]
	if !now.Before(bucket.resetAt) {
		// Drop expired buckets so the map does not grow without bound.
		for k, b := range l.buckets {
			if !now.Before(b.resetAt) {
				delete(l.buckets, k)
			}
		}
		bucket = memoryBucket{resetAt: now.Add(l.window)}
	}
	if bucket.count >= l.limit {
		return false, nil
	}
	bucket.count++
	l.buckets[key] = bucket
	return true, nil
}

func (l *memoryLimiter) Release(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if bucket, ok := l.buckets[key]; ok && l.now().Before(bucket.resetAt) && bucket.count > 0 {
		bucket.count--
		l.buckets[key] = bucket
	}
	return nil
}

type redisLimiter struct {
	c         *redis.Client
	keyPrefix string
	limit     int
	window    time.Duration
}

// NewRedis shares counts across instances through c. Each key is stored at
// keyPrefix+key, so give every limiter that shares a client its own prefix.
func NewRedis(c *redis.Client, keyPrefix string, limit int, window time.Duration) Limiter {
	return &redisLimiter{c: c, keyPrefix: keyPrefix, limit: limit, window: window}
}

// allowScript counts an attempt if the key is under its limit, and sets the
// window's expiry, in one atomic step. It also repairs a counter that has no
// TTL, so a key never outlives its window. It uses only commands available on
// every Redis and Valkey version.
var allowScript = redis.NewScript(`
local count = tonumber(redis.call("GET", KEYS[1]) or "0")
local allowed = 0
if count < tonumber(ARGV[2]) then
	redis.call("INCR", KEYS[1])
	allowed = 1
end
if redis.call("PTTL", KEYS[1]) < 0 then
	redis.call("PEXPIRE", KEYS[1], ARGV[1])
end
return allowed
`)

// releaseScript gives back one attempt, unless the window has already reset
// and the key expired: a plain DECR would then create a key with no TTL.
var releaseScript = redis.NewScript(`
if tonumber(redis.call("GET", KEYS[1]) or "0") > 0 then
	return redis.call("DECR", KEYS[1])
end
return 0
`)

func (l *redisLimiter) Allow(ctx context.Context, key string) (bool, error) {
	allowed, err := allowScript.Run(ctx, l.c, []string{l.keyPrefix + key}, l.window.Milliseconds(), l.limit).Int()
	if err != nil {
		return false, err
	}
	return allowed == 1, nil
}

func (l *redisLimiter) Release(ctx context.Context, key string) error {
	return releaseScript.Run(ctx, l.c, []string{l.keyPrefix + key}).Err()
}
