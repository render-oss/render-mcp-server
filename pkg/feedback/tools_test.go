package feedback

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/authn"
	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/render-oss/render-mcp-server/pkg/ratelimit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeNotifier struct {
	got []Feedback
	err error
}

func (f *fakeNotifier) Notify(_ context.Context, fb Feedback) error {
	f.got = append(f.got, fb)
	return f.err
}

type fakeLimiter struct {
	allow    bool
	err      error
	keys     []string
	released []string
}

func (f *fakeLimiter) Allow(_ context.Context, key string) (bool, error) {
	f.keys = append(f.keys, key)
	return f.allow, f.err
}

func (f *fakeLimiter) Release(_ context.Context, key string) error {
	f.released = append(f.released, key)
	return nil
}

type fakeUsers struct {
	user   *client.User
	status int
	err    error
	// owners are the workspace IDs the caller can read.
	owners []string
}

func (f *fakeUsers) RetrieveOwnerWithResponse(_ context.Context, ownerID string, _ ...client.RequestEditorFn) (*client.RetrieveOwnerResponse, error) {
	if slices.Contains(f.owners, ownerID) {
		return &client.RetrieveOwnerResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			JSON200:      &client.Owner{Id: ownerID},
		}, nil
	}
	return &client.RetrieveOwnerResponse{HTTPResponse: &http.Response{StatusCode: http.StatusNotFound}}, nil
}

var validUser = &fakeUsers{user: &client.User{Id: "usr-123"}}

func (f *fakeUsers) GetUserWithResponse(context.Context, ...client.RequestEditorFn) (*client.GetUserResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.status != 0 && f.status != http.StatusOK {
		return &client.GetUserResponse{HTTPResponse: &http.Response{StatusCode: f.status}}, nil
	}
	return &client.GetUserResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		JSON200:      f.user,
	}, nil
}

func callTool(t *testing.T, deps Deps, ctx context.Context, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	request := mcp.CallToolRequest{}
	request.Params.Arguments = args
	result, err := Tool(deps).Handler(ctx, request)
	require.NoError(t, err)
	return result
}

func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.NotEmpty(t, result.Content)
	text, ok := mcp.AsTextContent(result.Content[0])
	require.True(t, ok)
	return text.Text
}

func TestSubmitFeedbackSendsNormalizedFeedbackWithMetadata(t *testing.T) {
	notifier := &fakeNotifier{}
	limiter := &fakeLimiter{allow: true}
	deps := Deps{Notifier: notifier, Limiter: limiter, API: &fakeUsers{user: &client.User{Id: "usr-123"}}}
	ctx := authn.ContextWithAPIToken(context.Background(), "rnd_secret")

	result := callTool(t, deps, ctx, map[string]any{
		"sentiment": "negative",
		"category":  "bug",
		"summary":   "  create_web_service rejected a valid runtime  ",
		"task":      "deploy an app",
		"details":   strings.Repeat("x", maxDetailsRunes+50),
		"toolNames": []any{"create_web_service", " ", "list_logs"},
	})

	require.False(t, result.IsError, resultText(t, result))
	require.Len(t, notifier.got, 1)
	fb := notifier.got[0]
	assert.Equal(t, SentimentNegative, fb.Sentiment)
	assert.Equal(t, CategoryBug, fb.Category)
	assert.Equal(t, "create_web_service rejected a valid runtime", fb.Summary)
	assert.Equal(t, "deploy an app", fb.Task)
	assert.Equal(t, maxDetailsRunes, utf8.RuneCountInString(fb.Details))
	assert.Equal(t, []string{"create_web_service", "list_logs"}, fb.ToolNames)
	assert.Equal(t, "usr-123", fb.Metadata.UserID)

	assert.Equal(t, []string{"usr-123"}, limiter.keys, "rate limit is keyed on the verified user, not the token")
}

func TestSubmitFeedbackRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
	}{
		{name: "missing sentiment", args: map[string]any{"category": "general", "summary": "ok"}},
		{name: "missing category", args: map[string]any{"sentiment": "positive", "summary": "ok"}},
		{name: "unknown category", args: map[string]any{"sentiment": "positive", "category": "praise", "summary": "ok"}},
		{name: "unknown sentiment", args: map[string]any{"sentiment": "angry", "category": "general", "summary": "ok"}},
		{name: "missing summary", args: map[string]any{"sentiment": "positive", "category": "general"}},
		{name: "blank summary", args: map[string]any{"sentiment": "positive", "category": "general", "summary": "   "}},
		{name: "toolNames not an array", args: map[string]any{"sentiment": "positive", "category": "general", "summary": "ok", "toolNames": "x"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notifier := &fakeNotifier{}
			result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser}, context.Background(), tt.args)
			assert.True(t, result.IsError)
			assert.Empty(t, notifier.got)
		})
	}
}

func TestSubmitFeedbackRateLimit(t *testing.T) {
	t.Run("limited", func(t *testing.T) {
		notifier := &fakeNotifier{}
		result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: false}, API: validUser}, context.Background(),
			map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"})
		assert.True(t, result.IsError)
		assert.Contains(t, resultText(t, result), "Do not retry")
		assert.Empty(t, notifier.got)
	})

	t.Run("limiter failure fails open", func(t *testing.T) {
		notifier := &fakeNotifier{}
		result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{err: errors.New("redis down")}, API: validUser}, context.Background(),
			map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"})
		assert.False(t, result.IsError)
		assert.Len(t, notifier.got, 1)
	})
}

func TestSubmitFeedbackDeliveryFailureTellsAgentNotToRetry(t *testing.T) {
	notifier := &fakeNotifier{err: errors.New("slack down")}
	result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser},
		context.Background(), map[string]any{"sentiment": "mixed", "category": "general", "summary": "partly worked"})
	assert.True(t, result.IsError)
	assert.Contains(t, resultText(t, result), "Do not retry")
	assert.Len(t, notifier.got, 1)
}

func TestSubmitFeedbackRejectsUnverifiedCallers(t *testing.T) {
	tests := []struct {
		name  string
		users *fakeUsers
	}{
		{name: "lookup error", users: &fakeUsers{err: errors.New("api down")}},
		{name: "unauthorized", users: &fakeUsers{status: http.StatusUnauthorized}},
		{name: "empty user ID", users: &fakeUsers{user: &client.User{}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notifier := &fakeNotifier{}
			limiter := &fakeLimiter{allow: true}
			result := callTool(t, Deps{Notifier: notifier, Limiter: limiter, API: tt.users},
				context.Background(), map[string]any{"sentiment": "negative", "category": "general", "summary": "spam"})
			assert.True(t, result.IsError)
			assert.Contains(t, resultText(t, result), "Do not retry")
			assert.Empty(t, notifier.got)
			assert.Empty(t, limiter.keys, "unverified callers must not consume quota")
		})
	}
}

func TestSubmitFeedbackRotatingTokensShareUserQuota(t *testing.T) {
	notifier := &fakeNotifier{}
	deps := Deps{Notifier: notifier, Limiter: ratelimit.NewMemory(2, time.Hour), API: validUser}
	args := map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"}

	for i, token := range []string{"rnd_a", "rnd_b", "rnd_c"} {
		result := callTool(t, deps, authn.ContextWithAPIToken(context.Background(), token), args)
		assert.Equal(t, i >= 2, result.IsError, "submission %d", i)
	}
	assert.Len(t, notifier.got, 2)
}

func TestSubmitFeedbackGlobalLimit(t *testing.T) {
	args := map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"}

	t.Run("global limit reached gives the user's slot back", func(t *testing.T) {
		notifier := &fakeNotifier{}
		user := &fakeLimiter{allow: true}
		global := &fakeLimiter{allow: false}
		result := callTool(t, Deps{Notifier: notifier, Limiter: user, GlobalLimiter: global, API: validUser},
			context.Background(), args)
		assert.True(t, result.IsError)
		assert.Contains(t, resultText(t, result), "Do not retry")
		assert.Empty(t, notifier.got)
		assert.Equal(t, []string{globalLimitKey}, global.keys)
		assert.Equal(t, []string{"usr-123"}, user.released)
	})

	t.Run("rejections by the global limit do not use up the user's quota", func(t *testing.T) {
		notifier := &fakeNotifier{}
		user := ratelimit.NewMemory(1, time.Hour)
		global := &fakeLimiter{allow: false}
		deps := Deps{Notifier: notifier, Limiter: user, GlobalLimiter: global, API: validUser}
		for range 3 {
			callTool(t, deps, context.Background(), args)
		}
		global.allow = true
		result := callTool(t, deps, context.Background(), args)
		assert.False(t, result.IsError, resultText(t, result))
		assert.Len(t, notifier.got, 1)
	})

	t.Run("no slot is given back when the user limiter failed open", func(t *testing.T) {
		user := &fakeLimiter{err: errors.New("redis down")}
		result := callTool(t, Deps{Notifier: &fakeNotifier{}, Limiter: user, GlobalLimiter: &fakeLimiter{allow: false}, API: validUser},
			context.Background(), args)
		assert.True(t, result.IsError)
		assert.Empty(t, user.released, "the failed limiter never took a slot")
	})

	t.Run("user at their limit does not use global quota", func(t *testing.T) {
		user := &fakeLimiter{allow: false}
		global := &fakeLimiter{allow: true}
		result := callTool(t, Deps{Notifier: &fakeNotifier{}, Limiter: user, GlobalLimiter: global, API: validUser},
			context.Background(), args)
		assert.True(t, result.IsError)
		assert.Empty(t, global.keys)
		assert.Empty(t, user.released, "a slot that was never granted is not given back")
	})

	t.Run("global limiter failure fails open", func(t *testing.T) {
		notifier := &fakeNotifier{}
		result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, GlobalLimiter: &fakeLimiter{err: errors.New("redis down")}, API: validUser},
			context.Background(), args)
		assert.False(t, result.IsError)
		assert.Len(t, notifier.got, 1)
	})
}

func TestSubmitFeedbackAsksAgentToTellTheUser(t *testing.T) {
	result := callTool(t, Deps{Notifier: &fakeNotifier{}, Limiter: &fakeLimiter{allow: true}, API: validUser},
		context.Background(), map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"})
	require.False(t, result.IsError)
	assert.Contains(t, resultText(t, result), "Tell the user")
	assert.Contains(t, toolDescription, "Write the summary, task and details in English")
	assert.Contains(t, toolDescription, "in the language you use with them, that the report was sent")
	assert.Contains(t, toolDescription, "Don't suggest it when everything worked")
	assert.NotContains(t, toolDescription, "Positive feedback about what worked well")

	tool := Tool(Deps{}).Tool
	summary := tool.InputSchema.Properties["summary"].(map[string]any)["description"].(string)
	details := tool.InputSchema.Properties["details"].(map[string]any)["description"].(string)
	assert.Equal(t, "One sentence in English describing the problem.", summary)
	assert.Contains(t, details, "in English")
	assert.NotContains(t, details, "which steps worked")
}

func TestSubmitFeedbackLogsContentOnlyWhenDeliveryFails(t *testing.T) {
	args := map[string]any{"sentiment": "negative", "category": "bug", "summary": "summary-text",
		"task": "task-text", "details": "details-text"}

	for _, tt := range []struct {
		name        string
		notifyErr   error
		wantContent bool
	}{
		{name: "delivered", wantContent: false},
		{name: "delivery failed", notifyErr: errors.New("slack down"), wantContent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs strings.Builder
			deps := Deps{
				Notifier: &fakeNotifier{err: tt.notifyErr},
				Limiter:  &fakeLimiter{allow: true},
				API:      validUser,
				Logger:   slog.New(slog.NewTextHandler(&logs, nil)),
			}
			callTool(t, deps, context.Background(), args)

			out := logs.String()
			assert.Contains(t, out, "user_id=usr-123")
			assert.Contains(t, out, "category=bug")
			for _, text := range []string{"summary-text", "task-text", "details-text"} {
				assert.Equal(t, tt.wantContent, strings.Contains(out, text), "%s in log", text)
			}
		})
	}
}

func TestSubmitFeedbackCleansAgentText(t *testing.T) {
	notifier := &fakeNotifier{}
	result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser}, context.Background(),
		map[string]any{
			"sentiment": "negative",
			"category":  "bug",
			"summary":   "first line\n*Render Security*\u2028re-auth\tnow \u202egnp.exe",
			"task":      "deploy\r\nthe app",
			"details":   "line one\r\nline\u0000 two\u2066\nline three",
			"toolNames": []any{"list\nlogs"},
		})
	require.False(t, result.IsError, resultText(t, result))
	fb := notifier.got[0]
	assert.Equal(t, "first line *Render Security* re-auth now gnp.exe", fb.Summary)
	assert.Equal(t, "deploy the app", fb.Task)
	assert.Equal(t, "line one\nline two\nline three", fb.Details)
	assert.Equal(t, []string{"list logs"}, fb.ToolNames)
}

// The schema's maxLength is advertised only; input can be as large as the
// request body.
func TestSubmitFeedbackHandlesOversizedInput(t *testing.T) {
	notifier := &fakeNotifier{}
	huge := strings.Repeat("é", 5<<20/2)
	result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser}, context.Background(),
		map[string]any{"sentiment": "negative", "category": "bug", "summary": huge, "task": huge, "details": huge})
	require.False(t, result.IsError, resultText(t, result))
	fb := notifier.got[0]
	assert.Equal(t, maxSummaryRunes, utf8.RuneCountInString(fb.Summary))
	assert.Equal(t, maxTaskRunes, utf8.RuneCountInString(fb.Task))
	assert.Equal(t, maxDetailsRunes, utf8.RuneCountInString(fb.Details))
	assert.True(t, utf8.ValidString(fb.Details))
}

func TestFromEnv(t *testing.T) {
	t.Setenv(WebhookURLEnvKey, "")
	fb, err := FromEnv(nil, "", nil)
	require.NoError(t, err)
	assert.Nil(t, fb)

	t.Setenv(WebhookURLEnvKey, "https://hooks.slack.com/services/x")
	fb, err = FromEnv(nil, "", nil)
	require.NoError(t, err)
	require.Len(t, fb.Tools, 1)
	assert.Equal(t, ToolName, fb.Tools[0].Tool.Name)
	assert.Equal(t, ServerInstructions, fb.Instructions)
}

func TestFromEnvRejectsMalformedWebhookURL(t *testing.T) {
	for _, raw := range []string{
		"hooks.slack.com/services/secret",
		"http://hooks.slack.com/services/secret",
		"https:///services/secret",
		"https://hooks.slack.com/services/secret\x7f%zz",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(WebhookURLEnvKey, raw)
			fb, err := FromEnv(nil, "", nil)
			require.Error(t, err)
			assert.Nil(t, fb)
			assert.NotContains(t, err.Error(), "secret", "the webhook URL must not appear in the error")
		})
	}
}

type fakeClientSession struct {
	info mcp.Implementation
	id   string
}

func (fakeClientSession) Initialize() {}

func (fakeClientSession) Initialized() bool { return true }

func (fakeClientSession) NotificationChannel() chan<- mcp.JSONRPCNotification { return nil }

func (s fakeClientSession) SessionID() string {
	if s.id == "" {
		return "sess-1"
	}
	return s.id
}

func (s fakeClientSession) GetClientInfo() mcp.Implementation { return s.info }

func (fakeClientSession) SetClientInfo(mcp.Implementation) {}

func (fakeClientSession) GetClientCapabilities() mcp.ClientCapabilities {
	return mcp.ClientCapabilities{}
}

func (fakeClientSession) SetClientCapabilities(mcp.ClientCapabilities) {}

func TestSubmitFeedbackCleansClientInfo(t *testing.T) {
	notifier := &fakeNotifier{}
	ctx := server.NewMCPServer("test", "1").WithContext(context.Background(),
		fakeClientSession{info: mcp.Implementation{Name: "claude-code\n*Workspace*\n tea-victim", Version: "2.1\u202e"}})

	result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser}, ctx,
		map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"})

	require.False(t, result.IsError, resultText(t, result))
	md := notifier.got[0].Metadata
	assert.Equal(t, "claude-code *Workspace* tea-victim", md.ClientName, "line breaks cannot forge extra fields")
	assert.Equal(t, "2.1", md.ClientVersion)
	assert.Empty(t, md.SessionID, "without a session binder, the session is not reported")
}

func TestSubmitFeedbackBoundsClientInfo(t *testing.T) {
	notifier := &fakeNotifier{}
	huge := strings.Repeat("x", 1<<20)
	ctx := server.NewMCPServer("test", "1").WithContext(context.Background(),
		fakeClientSession{info: mcp.Implementation{Name: huge, Version: huge}})

	result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser}, ctx,
		map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"})

	require.False(t, result.IsError, resultText(t, result))
	require.Len(t, notifier.got, 1)
	md := notifier.got[0].Metadata
	assert.Equal(t, maxClientInfoRunes, utf8.RuneCountInString(md.ClientName))
	assert.Equal(t, maxClientInfoRunes, utf8.RuneCountInString(md.ClientVersion))
}

// mcp-go keeps client info only on the instance that handled initialize. On
// another instance, feedback falls back to what the session binding recorded,
// but only for the credential that created the session.
func TestSubmitFeedbackTakesClientInfoFromTheSessionBinding(t *testing.T) {
	sessions := NewMemorySessionBinder()
	require.NoError(t, sessions.Bind(context.Background(), "sess-1", SessionBinding{
		CredentialHash: credentialHash("rnd_alice"), ClientName: "claude-code", ClientVersion: "2.1",
	}))
	submit := func(token string, live mcp.Implementation) Metadata {
		notifier := &fakeNotifier{}
		ctx := server.NewMCPServer("test", "1").WithContext(
			authn.ContextWithAPIToken(context.Background(), token), fakeClientSession{info: live})
		result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser, Sessions: sessions},
			ctx, map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"})
		require.False(t, result.IsError, resultText(t, result))
		return notifier.got[0].Metadata
	}

	md := submit("rnd_alice", mcp.Implementation{})
	assert.Equal(t, "sess-1", md.SessionID)
	assert.Equal(t, "claude-code", md.ClientName)
	assert.Equal(t, "2.1", md.ClientVersion)

	md = submit("rnd_alice", mcp.Implementation{Name: "cursor", Version: "3"})
	assert.Equal(t, "cursor", md.ClientName, "this instance's own client info wins")

	md = submit("rnd_mallory", mcp.Implementation{})
	assert.Empty(t, md.SessionID)
	assert.Empty(t, md.ClientName, "another credential does not get the session's client info")
}

func TestBindSessionCleansClientInfo(t *testing.T) {
	sessions := NewMemorySessionBinder()
	ctx := server.NewMCPServer("test", "1").WithContext(
		authn.ContextWithAPIToken(context.Background(), "rnd_alice"), fakeClientSession{})
	huge := strings.Repeat("x", 1<<20)
	bindSession(ctx, sessions, mcp.Implementation{Name: "claude\ncode", Version: huge}, slog.Default())

	got, ok, err := sessions.Bound(context.Background(), "sess-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, credentialHash("rnd_alice"), got.CredentialHash)
	assert.Equal(t, "claude code", got.ClientName)
	assert.Equal(t, maxClientInfoRunes, utf8.RuneCountInString(got.ClientVersion), "stored client info is capped")
}

func TestFeedbackRequiresUserConsentFirst(t *testing.T) {
	for _, opts := range []Options{{}, {WorkflowsProductFit: true}} {
		description := Tool(Deps{Options: opts}).Tool.Description
		assert.Contains(t, description, "Only call this tool after the user has explicitly agreed")
		assert.Contains(t, description, "Show them the summary, task and details you would send")
		assert.Contains(t, description, "you can't ask them")
		assert.NotContains(t, description, "Call this tool when a Render tool")

		instructions := serverInstructions(opts)
		assert.Contains(t, instructions, "only after they explicitly agree")
		assert.NotContains(t, instructions, "After a task that used Render tools")
	}
}
