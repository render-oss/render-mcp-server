package session

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/render-oss/render-mcp-server/pkg/config"
)

type redisStore struct {
	c *redis.Client
}

var _ Store = (*redisStore)(nil)

// NewRedisStore connects using a redis:// or rediss:// URL; rediss:// enables TLS.
func NewRedisStore(addr string) (Store, error) {
	o, err := redis.ParseURL(addr)
	if err != nil {
		return nil, err
	}
	return &redisStore{
		c: redis.NewClient(o),
	}, nil
}

func (r *redisStore) Get(ctx context.Context, sessionID string) (Session, error) {
	return &RedisSession{
		c:         r.c,
		sessionID: sessionID,
	}, nil
}

type RedisSession struct {
	c         *redis.Client
	sessionID string
}

var _ Session = (*RedisSession)(nil)

const workspaceField = "workspaceID"

// sessionTTL slides: each successful read refreshes it. It is far longer than
// the 30-minute HTTP idle TTL because the hosted server accepts a session ID on
// any instance after that one forgets it, so an agent can come back to it.
const sessionTTL = 24 * time.Hour

func (r *RedisSession) GetWorkspace(ctx context.Context) (string, error) {
	val, err := r.c.HGet(ctx, r.sessionKey(), workspaceField).Result()
	if errors.Is(err, redis.Nil) {
		return "", config.ErrNoWorkspace
	} else if err != nil {
		return "", err
	}
	r.c.Expire(ctx, r.sessionKey(), sessionTTL) // best effort
	return val, nil
}

func (r *RedisSession) SetWorkspace(ctx context.Context, s string) error {
	_, err := r.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HSet(ctx, r.sessionKey(), workspaceField, s)
		p.Expire(ctx, r.sessionKey(), sessionTTL)
		return nil
	})
	return err
}

func (r *RedisSession) sessionKey() string {
	return "session:" + r.sessionID
}
