package feedback

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// The hosted server accepts any well-formed MCP session ID from a client: it
// runs on several instances and does not track which sessions it issued. So a
// session ID on its own proves nothing about who is calling. To report a
// session in feedback without letting a client claim someone else's (or an
// invented one), each session is bound at initialize to a hash of the
// credential that created it. Feedback reports the session, and the workspace
// stored in it, only when the caller presents that same credential.
//
// The binding also keeps the client name and version from initialize. mcp-go
// holds them only in the memory of the instance that handled initialize, so
// without this, feedback that lands on another instance would show the client
// as unknown.

// sessionBindingTTL outlives any realistic session; bindings are small.
const sessionBindingTTL = 24 * time.Hour

// SessionBinding is what the server records about a session at initialize.
type SessionBinding struct {
	// CredentialHash is credentialHash of the token that initialized the session.
	CredentialHash string `json:"credentialHash"`
	// ClientName and ClientVersion are client-reported, cleaned and capped
	// before they are stored.
	ClientName    string `json:"clientName,omitempty"`
	ClientVersion string `json:"clientVersion,omitempty"`
}

// SessionBinder records which credential initialized each MCP session.
type SessionBinder interface {
	// Bind records the binding for sessionID.
	Bind(ctx context.Context, sessionID string, binding SessionBinding) error
	// Bound returns the binding for sessionID, or false if there is none.
	Bound(ctx context.Context, sessionID string) (SessionBinding, bool, error)
}

// credentialHash identifies a credential without storing it.
func credentialHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// maxMemoryBindings caps the in-memory binder. Initialize binds a session
// before the credential is verified, so anyone can add bindings; without a
// cap they would grow for a whole TTL. Past the cap the oldest binding is
// dropped, and feedback from that session leaves the session out.
const maxMemoryBindings = 10_000

// memorySessions keeps bindings in insertion order. Every binding has the same
// TTL, so that is also expiry order: expired bindings are always at the
// front, and sweeping them or evicting the oldest costs O(1) per binding.
type memorySessions struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu       sync.Mutex
	order    *list.List // of *memoryBinding, oldest first
	bindings map[string]*list.Element
}

type memoryBinding struct {
	sessionID string
	binding   SessionBinding
	expiresAt time.Time
}

func NewMemorySessionBinder() SessionBinder {
	return &memorySessions{
		ttl:      sessionBindingTTL,
		max:      maxMemoryBindings,
		now:      time.Now,
		order:    list.New(),
		bindings: map[string]*list.Element{},
	}
}

func (m *memorySessions) Bind(_ context.Context, sessionID string, binding SessionBinding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if e, ok := m.bindings[sessionID]; ok {
		m.remove(e)
	}
	for front := m.order.Front(); front != nil; front = m.order.Front() {
		if now.Before(front.Value.(*memoryBinding).expiresAt) && m.order.Len() < m.max {
			break
		}
		m.remove(front)
	}
	m.bindings[sessionID] = m.order.PushBack(&memoryBinding{
		sessionID: sessionID, binding: binding, expiresAt: now.Add(m.ttl),
	})
	return nil
}

func (m *memorySessions) remove(e *list.Element) {
	delete(m.bindings, e.Value.(*memoryBinding).sessionID)
	m.order.Remove(e)
}

func (m *memorySessions) Bound(_ context.Context, sessionID string) (SessionBinding, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.bindings[sessionID]
	if !ok {
		return SessionBinding{}, false, nil
	}
	b := e.Value.(*memoryBinding)
	if !m.now().Before(b.expiresAt) {
		return SessionBinding{}, false, nil
	}
	return b.binding, true, nil
}

type redisSessions struct {
	c   *redis.Client
	ttl time.Duration
}

func newRedisSessionBinder(c *redis.Client) SessionBinder {
	return &redisSessions{c: c, ttl: sessionBindingTTL}
}

func (r *redisSessions) Bind(ctx context.Context, sessionID string, binding SessionBinding) error {
	value, err := json.Marshal(binding)
	if err != nil {
		return err
	}
	return r.c.Set(ctx, sessionBindingKey(sessionID), value, r.ttl).Err()
}

func (r *redisSessions) Bound(ctx context.Context, sessionID string) (SessionBinding, bool, error) {
	value, err := r.c.Get(ctx, sessionBindingKey(sessionID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return SessionBinding{}, false, nil
	}
	if err != nil {
		return SessionBinding{}, false, err
	}
	var binding SessionBinding
	if err := json.Unmarshal(value, &binding); err != nil || binding.CredentialHash == "" {
		// Treat a value this code cannot read as no binding: feedback then
		// leaves the session out rather than failing.
		return SessionBinding{}, false, nil
	}
	return binding, true, nil
}

func sessionBindingKey(sessionID string) string {
	return "feedback-session:" + sessionID
}
