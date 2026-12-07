package session

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRedisSession(t *testing.T) (*miniredis.Miniredis, Session) {
	t.Helper()
	mr := miniredis.RunT(t)
	store, err := NewRedisStore("redis://" + mr.Addr())
	require.NoError(t, err)
	s, err := store.Get(context.Background(), "abc")
	require.NoError(t, err)
	return mr, s
}

func TestRedisSessionTTLSlides(t *testing.T) {
	ctx := context.Background()
	mr, s := newTestRedisSession(t)

	require.NoError(t, s.SetWorkspace(ctx, "tea-1"))
	assert.Equal(t, sessionTTL, mr.TTL("session:abc"))

	mr.FastForward(sessionTTL - time.Hour)
	got, err := s.GetWorkspace(ctx)
	require.NoError(t, err)
	assert.Equal(t, "tea-1", got)
	assert.Equal(t, sessionTTL, mr.TTL("session:abc"), "read should refresh the TTL")

	mr.FastForward(sessionTTL + time.Second)
	_, err = s.GetWorkspace(ctx)
	assert.ErrorIs(t, err, config.ErrNoWorkspace)
}

func TestRedisSessionReadAddsTTLToLegacyKey(t *testing.T) {
	mr, s := newTestRedisSession(t)
	mr.HSet("session:abc", workspaceField, "tea-1") // written before keys had a TTL
	require.Zero(t, mr.TTL("session:abc"))

	_, err := s.GetWorkspace(context.Background())
	require.NoError(t, err)
	assert.Equal(t, sessionTTL, mr.TTL("session:abc"))
}
