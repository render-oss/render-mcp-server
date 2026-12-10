package feedback

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/redis/go-redis/v9"
	"github.com/render-oss/render-mcp-server/pkg/authn"
	"github.com/render-oss/render-mcp-server/pkg/client"
)

// WebhookURLEnvKey holds the Slack incoming webhook URL. Unset disables feedback.
const WebhookURLEnvKey = "FEEDBACK_SLACK_WEBHOOK_URL"

// Feature is everything the hosted server needs to enable feedback.
type Feature struct {
	Tools []server.ServerTool
	// Instructions are sent to clients at initialize.
	Instructions string
	sessions     SessionBinder
	logger       *slog.Logger
}

// AddHooks binds each new MCP session to the credential that initialized it,
// so feedback can later prove a session belongs to its caller, and records
// the client's name and version for every instance to see.
func (f *Feature) AddHooks(hooks *server.Hooks) {
	if f.sessions == nil {
		return
	}
	hooks.AddAfterInitialize(func(ctx context.Context, _ any, req *mcp.InitializeRequest, _ *mcp.InitializeResult) {
		var info mcp.Implementation
		if req != nil {
			info = req.Params.ClientInfo
		}
		bindSession(ctx, f.sessions, info, f.logger)
	})
}

func bindSession(ctx context.Context, sessions SessionBinder, info mcp.Implementation, logger *slog.Logger) {
	cs := server.ClientSessionFromContext(ctx)
	token := authn.APITokenFromContext(ctx)
	if cs == nil || cs.SessionID() == "" || token == "" {
		return
	}
	binding := SessionBinding{
		CredentialHash: credentialHash(token),
		ClientName:     cleanLine(info.Name, maxClientInfoRunes),
		ClientVersion:  cleanLine(info.Version, maxClientInfoRunes),
	}
	if err := sessions.Bind(ctx, cs.SessionID(), binding); err != nil {
		// Feedback from this session will leave the session out; nothing else
		// depends on the binding.
		logger.WarnContext(ctx, "feedback session binding failed", "error", err)
	}
}

// FromEnv enables feedback when FEEDBACK_SLACK_WEBHOOK_URL is set, and returns
// nil otherwise. When redisURL is set, rate limits and session bindings are
// shared across instances.
func FromEnv(c *client.ClientWithResponses, redisURL string, logger *slog.Logger, opts ...Options) (*Feature, error) {
	webhookURL := os.Getenv(WebhookURLEnvKey)
	if webhookURL == "" {
		return nil, nil
	}
	if err := validateWebhookURL(webhookURL); err != nil {
		return nil, err
	}

	var cfg Options
	if len(opts) > 0 {
		cfg = opts[0]
	}

	var rc *redis.Client
	var sessions SessionBinder
	if redisURL != "" {
		opts, err := redis.ParseURL(redisURL)
		if err != nil {
			return nil, fmt.Errorf("feedback Redis: %w", err)
		}
		rc = redis.NewClient(opts)
		sessions = newRedisSessionBinder(rc)
	} else {
		sessions = NewMemorySessionBinder()
	}
	userLimiter, globalLimiter := newLimiters(rc)

	return New(Deps{
		Notifier:      NewSlackNotifier(webhookURL),
		Limiter:       userLimiter,
		GlobalLimiter: globalLimiter,
		API:           c,
		Sessions:      sessions,
		Logger:        logger,
		Options:       cfg,
	}), nil
}

// New builds the feature from its dependencies.
func New(deps Deps) *Feature {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	return &Feature{
		Tools:        []server.ServerTool{Tool(deps)},
		Instructions: serverInstructions(deps.Options),
		sessions:     deps.Sessions,
		logger:       deps.Logger,
	}
}

// validateWebhookURL fails startup on a malformed webhook URL, so the tool is
// never advertised while every submission would fail. The error never
// includes the URL, which is a secret.
func validateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("%s must be an https URL", WebhookURLEnvKey)
	}
	return nil
}
