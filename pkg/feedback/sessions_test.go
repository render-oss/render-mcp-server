package feedback

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemorySessionBinder(t *testing.T) {
	b := NewMemorySessionBinder().(*memorySessions)
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }
	ctx := context.Background()

	_, ok, err := b.Bound(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok)

	want := SessionBinding{CredentialHash: "h1", ClientName: "claude-code", ClientVersion: "2.1"}
	require.NoError(t, b.Bind(ctx, "s1", want))
	got, ok, _ := b.Bound(ctx, "s1")
	assert.True(t, ok)
	assert.Equal(t, want, got)

	now = now.Add(sessionBindingTTL)
	_, ok, _ = b.Bound(ctx, "s1")
	assert.False(t, ok, "bindings expire")
	require.NoError(t, b.Bind(ctx, "s2", SessionBinding{CredentialHash: "h2"}))
	assert.NotContains(t, b.bindings, "s1", "expired bindings are swept")
}

func TestMemorySessionBinderIsCapped(t *testing.T) {
	b := NewMemorySessionBinder().(*memorySessions)
	b.max = 3
	ctx := context.Background()
	for _, id := range []string{"s1", "s2", "s3", "s4"} {
		require.NoError(t, b.Bind(ctx, id, SessionBinding{CredentialHash: id}))
	}
	assert.Len(t, b.bindings, 3)
	assert.Equal(t, 3, b.order.Len())
	_, ok, _ := b.Bound(ctx, "s1")
	assert.False(t, ok, "the oldest binding is evicted at the cap")
	got, ok, _ := b.Bound(ctx, "s4")
	assert.True(t, ok)
	assert.Equal(t, "s4", got.CredentialHash)
}

func TestMemorySessionBinderRebindReplaces(t *testing.T) {
	b := NewMemorySessionBinder().(*memorySessions)
	b.max = 2
	ctx := context.Background()
	require.NoError(t, b.Bind(ctx, "s1", SessionBinding{CredentialHash: "old"}))
	require.NoError(t, b.Bind(ctx, "s2", SessionBinding{CredentialHash: "h2"}))
	require.NoError(t, b.Bind(ctx, "s1", SessionBinding{CredentialHash: "new"}))
	assert.Equal(t, 2, b.order.Len(), "rebinding does not add a second entry")

	got, _, _ := b.Bound(ctx, "s1")
	assert.Equal(t, "new", got.CredentialHash)
	require.NoError(t, b.Bind(ctx, "s3", SessionBinding{CredentialHash: "h3"}))
	_, ok, _ := b.Bound(ctx, "s2")
	assert.False(t, ok, "rebinding makes s1 the newest, so s2 is evicted first")
	_, ok, _ = b.Bound(ctx, "s1")
	assert.True(t, ok)
}

func TestMemorySessionBinderConcurrentUse(t *testing.T) {
	b := NewMemorySessionBinder().(*memorySessions)
	b.max = 50
	ctx := context.Background()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				id := fmt.Sprintf("s%d-%d", g, i%60)
				_ = b.Bind(ctx, id, SessionBinding{CredentialHash: id})
				_, _, _ = b.Bound(ctx, id)
			}
		}()
	}
	wg.Wait()
	assert.LessOrEqual(t, len(b.bindings), 50)
	assert.Equal(t, len(b.bindings), b.order.Len())
}

func TestRedisSessionBinder(t *testing.T) {
	mr := miniredis.RunT(t)
	b := newRedisSessionBinder(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	ctx := context.Background()

	_, ok, err := b.Bound(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok)

	want := SessionBinding{CredentialHash: credentialHash("rnd_a"), ClientName: "claude-code", ClientVersion: "2.1"}
	require.NoError(t, b.Bind(ctx, "s1", want))
	got, ok, err := b.Bound(ctx, "s1")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, want, got)
	assert.NotEqual(t, credentialHash("rnd_a"), credentialHash("rnd_b"))
	stored, err := mr.Get(sessionBindingKey("s1"))
	require.NoError(t, err)
	assert.NotContains(t, stored, "rnd_a", "the credential itself is never stored")

	mr.FastForward(sessionBindingTTL)
	_, ok, err = b.Bound(ctx, "s1")
	require.NoError(t, err)
	assert.False(t, ok)
}

// A value this code cannot read, such as one written by an older version,
// counts as no binding instead of failing feedback.
func TestRedisSessionBinderIgnoresUnreadableValues(t *testing.T) {
	mr := miniredis.RunT(t)
	b := newRedisSessionBinder(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	for _, value := range []string{credentialHash("rnd_a"), "{}", "{"} {
		require.NoError(t, mr.Set(sessionBindingKey("s1"), value))
		_, ok, err := b.Bound(context.Background(), "s1")
		require.NoError(t, err)
		assert.False(t, ok, value)
	}
}
