package feedback

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedisLimitersUseSeparateKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	user, global := newLimiters(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	ctx := context.Background()

	ok, err := user.Allow(ctx, globalLimitKey)
	require.NoError(t, err)
	assert.True(t, ok)
	_, err = global.Allow(ctx, globalLimitKey)
	require.NoError(t, err)

	assert.Equal(t, "1", mustGet(t, mr, "feedback-ratelimit:user:"+globalLimitKey),
		"a user ID equal to the global key must not share its counter")
	assert.Equal(t, "1", mustGet(t, mr, "feedback-ratelimit:"+globalLimitKey))
}

func mustGet(t *testing.T, mr *miniredis.Miniredis, key string) string {
	t.Helper()
	v, err := mr.Get(key)
	require.NoError(t, err)
	return v
}
