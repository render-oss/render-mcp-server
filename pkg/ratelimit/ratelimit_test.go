package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// clockedLimiter is a limiter whose window can be moved forward.
type clockedLimiter struct {
	Limiter
	advance func(time.Duration)
}

func newMemoryForTest(t *testing.T, limit int) clockedLimiter {
	t.Helper()
	l := NewMemory(limit, time.Hour).(*memoryLimiter)
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }
	return clockedLimiter{Limiter: l, advance: func(d time.Duration) { now = now.Add(d) }}
}

func newRedisForTest(t *testing.T, limit int) clockedLimiter {
	t.Helper()
	mr := miniredis.RunT(t)
	l := NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}), "test:", limit, time.Hour)
	return clockedLimiter{Limiter: l, advance: mr.FastForward}
}

// Both implementations must behave the same.
func TestLimiterContract(t *testing.T) {
	for name, newLimiter := range map[string]func(*testing.T, int) clockedLimiter{
		"memory": newMemoryForTest,
		"redis":  newRedisForTest,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			allow := func(l Limiter, key string) bool {
				t.Helper()
				ok, err := l.Allow(ctx, key)
				require.NoError(t, err)
				return ok
			}

			t.Run("limits each key separately and resets after the window", func(t *testing.T) {
				l := newLimiter(t, 2)
				assert.True(t, allow(l, "a"))
				assert.True(t, allow(l, "a"))
				assert.False(t, allow(l, "a"))
				assert.True(t, allow(l, "b"), "keys are limited independently")

				l.advance(time.Hour)
				assert.True(t, allow(l, "a"), "limit resets after the window")
			})

			t.Run("rejected attempts are not counted", func(t *testing.T) {
				l := newLimiter(t, 1)
				assert.True(t, allow(l, "a"))
				for range 5 {
					assert.False(t, allow(l, "a"))
				}
				require.NoError(t, l.Release(ctx, "a"))
				assert.True(t, allow(l, "a"), "one release frees one attempt, however many were rejected")
			})

			t.Run("release gives back an allowed attempt", func(t *testing.T) {
				l := newLimiter(t, 1)
				require.NoError(t, l.Release(ctx, "never-seen"), "releasing an unknown key does nothing")
				assert.True(t, allow(l, "a"))
				assert.False(t, allow(l, "a"))

				require.NoError(t, l.Release(ctx, "a"))
				assert.True(t, allow(l, "a"), "a released attempt can be used again")
			})

			t.Run("extra releases do not raise the limit", func(t *testing.T) {
				l := newLimiter(t, 1)
				assert.True(t, allow(l, "a"))
				for range 3 {
					require.NoError(t, l.Release(ctx, "a"))
				}
				assert.True(t, allow(l, "a"))
				assert.False(t, allow(l, "a"), "the count never goes below zero")
			})
		})
	}
}

func TestRedisLimiterKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	l := NewRedis(rc, "prefix:", 1, time.Hour)
	ctx := context.Background()

	_, err := l.Allow(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, time.Hour, mr.TTL("prefix:a"))

	t.Run("repairs a counter with no TTL, even at the limit", func(t *testing.T) {
		require.NoError(t, mr.Set("prefix:b", "1"))
		ok, err := l.Allow(ctx, "b")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Equal(t, time.Hour, mr.TTL("prefix:b"))
	})

	t.Run("release after the window resets does not create a key without a TTL", func(t *testing.T) {
		mr.FastForward(time.Hour)
		require.NoError(t, l.Release(ctx, "a"))
		assert.False(t, mr.Exists("prefix:a"))
	})

	t.Run("limiters sharing a client keep separate counts", func(t *testing.T) {
		other := NewRedis(rc, "other:", 1, time.Hour)
		ok, err := l.Allow(ctx, "c")
		require.NoError(t, err)
		assert.True(t, ok)
		ok, err = other.Allow(ctx, "c")
		require.NoError(t, err)
		assert.True(t, ok)
	})
}
