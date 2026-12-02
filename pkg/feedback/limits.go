package feedback

import (
	"context"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/render-oss/render-mcp-server/pkg/ratelimit"
)

// RateLimit is how many submissions one verified user may make per
// RateWindow. GlobalRateLimit caps all users together, so many accounts
// cannot flood the channel or exhaust Slack's webhook rate limit.
const (
	RateLimit       = 10
	GlobalRateLimit = 100
	RateWindow      = time.Hour
)

// globalLimitKey is the global limiter's only key.
const globalLimitKey = "global"

// newLimiters returns the per-user and global limiters, shared through Redis
// when rc is set and in memory otherwise.
func newLimiters(rc *redis.Client) (user, global ratelimit.Limiter) {
	if rc == nil {
		return ratelimit.NewMemory(RateLimit, RateWindow), ratelimit.NewMemory(GlobalRateLimit, RateWindow)
	}
	return ratelimit.NewRedis(rc, "feedback-ratelimit:user:", RateLimit, RateWindow),
		ratelimit.NewRedis(rc, "feedback-ratelimit:", GlobalRateLimit, RateWindow)
}

// allowSubmission checks the per-user limit, then the global one. Checking the
// user first means a user at their own limit does not use up global quota.
// If the global limit then rejects, the user's slot is given back, so a
// submission that was never sent does not count against them.
func allowSubmission(ctx context.Context, user, global ratelimit.Limiter, userID string, logger *slog.Logger) bool {
	userAllowed, userCounted := allow(ctx, user, userID, logger)
	if !userAllowed {
		return false
	}
	if globalAllowed, _ := allow(ctx, global, globalLimitKey, logger); globalAllowed {
		return true
	}
	// Give back only a slot the user limiter actually took. When it failed
	// open, there is nothing to give back.
	if userCounted {
		if err := user.Release(ctx, userID); err != nil {
			logger.WarnContext(ctx, "feedback rate limiter release failed", "error", err)
		}
	}
	return false
}

// allow reports whether limiter lets key through, and whether the limiter
// counted the attempt. A nil limiter allows everything without counting.
// Limiter errors fail open, also without counting: callers are already
// verified, and losing the rate limit briefly is better than losing feedback.
func allow(ctx context.Context, limiter ratelimit.Limiter, key string, logger *slog.Logger) (allowed, counted bool) {
	if limiter == nil {
		return true, false
	}
	allowed, err := limiter.Allow(ctx, key)
	if err != nil {
		logger.WarnContext(ctx, "feedback rate limiter failed", "error", err)
		return true, false
	}
	return allowed, allowed
}
