package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	blueprintclient "github.com/render-oss/render-mcp-server/pkg/client/blueprints"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/feedback"
	"github.com/render-oss/render-mcp-server/pkg/logging"
	"github.com/render-oss/render-mcp-server/pkg/oauth"
	"github.com/render-oss/render-mcp-server/pkg/postgres"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingHandler stands in for the MCP server and reports whether it was reached.
func recordingHandler() (http.Handler, *bool) {
	called := false
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})
	return h, &called
}

func TestToolCallLogLevel(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  slog.Level
	}{
		{name: "default", value: "", want: slog.LevelDebug},
		{name: "configured", value: "INFO", want: slog.LevelInfo},
		{name: "invalid", value: "invalid", want: slog.LevelDebug},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TOOL_CALL_LOG_LEVEL", tt.value)

			require.Equal(t, tt.want, toolCallLogLevelFromEnv())
		})
	}
}

func TestHTTPWorkspaceSelection(t *testing.T) {
	t.Run("selections are isolated by session ID", func(t *testing.T) {
		httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)

		firstSessionID := initializeHTTPSession(t, httpTransport)
		secondSessionID := initializeHTTPSession(t, httpTransport)
		require.NotEqual(t, firstSessionID, secondSessionID)
		firstSelection := callHTTPTool(t, httpTransport, firstSessionID, "select_workspace", map[string]any{"ownerID": "tea-first"})
		require.False(t, firstSelection.IsError)
		secondSelection := callHTTPTool(t, httpTransport, secondSessionID, "select_workspace", map[string]any{"ownerID": "tea-second"})
		require.False(t, secondSelection.IsError)

		firstResult := callHTTPTool(t, httpTransport, firstSessionID, "list_services", nil)
		require.False(t, firstResult.IsError)
		require.Equal(t, "tea-first", renderAPI.lastWorkspaceID())
		require.Equal(t, 1, renderAPI.servicesCallCount)

		secondResult := callHTTPTool(t, httpTransport, secondSessionID, "list_services", nil)
		require.False(t, secondResult.IsError)
		require.Equal(t, "tea-second", renderAPI.lastWorkspaceID())
		require.Equal(t, 2, renderAPI.servicesCallCount)
	})

	t.Run("explicit workspace overrides apply only to the current request", func(t *testing.T) {
		httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)

		sessionID := initializeHTTPSession(t, httpTransport)
		selection := callHTTPTool(t, httpTransport, sessionID, "select_workspace", map[string]any{"ownerID": "tea-selected"})
		require.False(t, selection.IsError)

		result := callHTTPTool(t, httpTransport, sessionID, "list_services", nil)
		require.False(t, result.IsError)
		require.Equal(t, "tea-selected", renderAPI.lastWorkspaceID())
		require.Equal(t, 1, renderAPI.servicesCallCount)

		override := callHTTPTool(t, httpTransport, sessionID, "list_services", map[string]any{"workspaceId": "tea-explicit"})
		require.False(t, override.IsError)
		require.Equal(t, "tea-explicit", renderAPI.lastWorkspaceID())
		require.Equal(t, 2, renderAPI.servicesCallCount)

		result = callHTTPTool(t, httpTransport, sessionID, "list_services", nil)
		require.False(t, result.IsError)
		require.Equal(t, "tea-selected", renderAPI.lastWorkspaceID())
		require.Equal(t, 3, renderAPI.servicesCallCount)
	})

	t.Run("stored selection survives idle cleanup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var expiredSessionIDs []string
			apiClient, _ := newTestRenderClient(t)
			mcpServer, httpTransport := newStreamableHTTPServer(apiClient, session.NewInMemoryStore())
			// add a new hook for testing to track the sdk unregistering idle sessions
			mcpServer.GetHooks().AddOnUnregisterSession(func(_ context.Context, clientSession server.ClientSession) {
				expiredSessionIDs = append(expiredSessionIDs, clientSession.SessionID())
			})
			t.Cleanup(func() { require.NoError(t, httpTransport.Shutdown(t.Context())) })

			sessionID := initializeHTTPSession(t, httpTransport)
			selection := callHTTPTool(t, httpTransport, sessionID, "select_workspace", map[string]any{"ownerID": "tea-selected"})
			require.False(t, selection.IsError)

			// Advance the fake clock past idle expiry and a subsequent cleanup sweep.
			synctest.Sleep(2 * httpSessionIdleTTL)
			require.Equal(t, []string{sessionID}, expiredSessionIDs)

			// SDK cleanup leaves the separate workspace store intact, and the ID
			// manager still accepts this ID. Revisit if workspace persistence or
			// session ID validation changes.
			result := callHTTPTool(t, httpTransport, sessionID, "get_selected_workspace", nil)

			require.False(t, result.IsError)
			require.NotEmpty(t, result.Content)
			text, ok := result.Content[0].(mcp.TextContent)
			require.True(t, ok)
			require.Contains(t, text.Text, "tea-selected")
		})
	})
}

// HTTP workspace selections are stored by MCP session ID, which sessionless requests lack.
func TestHTTPRejectsSessionlessToolCalls(t *testing.T) {
	apiClient, _ := newTestRenderClient(t)
	_, httpTransport := newStreamableHTTPServer(apiClient, session.NewInMemoryStore())
	t.Cleanup(func() { require.NoError(t, httpTransport.Shutdown(t.Context())) })

	meta := new(mcp.Meta)
	sessionlessProtocol := mcp.ProtocolVersion20260728
	meta.SetProtocolVersion(sessionlessProtocol)
	meta.SetClientCapabilities(mcp.ClientCapabilities{})
	request := mcp.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(1),
		Method:  string(mcp.MethodToolsCall),
		Params: mcp.CallToolParams{
			Name: "get_selected_workspace",
			Meta: meta,
		},
	}
	body, err := json.Marshal(request)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req = req.WithContext(logging.ContextWithDefaultLogger(req.Context()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Protocol-Version", sessionlessProtocol)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", "get_selected_workspace")
	rec := httptest.NewRecorder()

	httpTransport.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var response transport.JSONRPCResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Empty(t, response.Result)
	require.NotNil(t, response.Error)

	var protocolErr mcp.UnsupportedProtocolVersionError
	require.ErrorAs(t, response.Error.AsError(), &protocolErr)
	require.Equal(t, mcp.LegacyProtocolVersions(), protocolErr.Supported)
}

func TestStdioProtocolCompatibility(t *testing.T) {
	t.Run("initialize negotiates a session-based version and tools read the configured workspace", func(t *testing.T) {
		t.Setenv("RENDER_API_KEY", "test-token")
		configPath := filepath.Join(t.TempDir(), "mcp-server.yaml")
		require.NoError(t, os.WriteFile(configPath, []byte("version: 1\nworkspace: tea-stdio\n"), 0600))
		t.Setenv("RENDER_CONFIG_PATH", configPath)
		apiClient, _ := newTestRenderClient(t)
		_, stdioTransport := newStdioServer(apiClient)

		// we want to confirm the protocol gets downgraded
		givenVersion := mcp.ProtocolVersion20260728
		wantVersion := mcp.ProtocolVersion20251125
		require.Greater(t, givenVersion, wantVersion)

		// The server handles requests concurrently, so wait for each response
		// before sending the next request, like a real client.
		stdinReader, stdinWriter := io.Pipe()
		stdoutReader, stdoutWriter := io.Pipe()
		listenErr := make(chan error, 1)
		go func() {
			listenErr <- stdioTransport.Listen(logging.ContextWithDefaultLogger(t.Context()), stdinReader, stdoutWriter)
			stdoutWriter.Close()
		}()
		encoder := json.NewEncoder(stdinWriter)
		decoder := json.NewDecoder(stdoutReader)

		require.NoError(t, encoder.Encode(mcp.JSONRPCRequest{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(1),
			Method:  string(mcp.MethodInitialize),
			Params: mcp.InitializeParams{
				ProtocolVersion: givenVersion,
				Capabilities:    mcp.ClientCapabilities{},
				ClientInfo:      mcp.Implementation{Name: "test", Version: "1"},
			},
		}))
		var initialized struct {
			ID     int
			Result mcp.InitializeResult
			Error  *mcp.JSONRPCErrorDetails
		}
		require.NoError(t, decoder.Decode(&initialized))
		require.Equal(t, 1, initialized.ID)
		require.Nil(t, initialized.Error)
		require.Equal(t, wantVersion, initialized.Result.ProtocolVersion)

		require.NoError(t, encoder.Encode(mcp.JSONRPCRequest{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(2),
			Method:  string(mcp.MethodToolsCall),
			Params:  mcp.CallToolParams{Name: "get_selected_workspace"},
		}))
		var response struct {
			ID     int
			Result mcp.CallToolResult
			Error  *mcp.JSONRPCErrorDetails
		}
		require.NoError(t, decoder.Decode(&response))
		require.Equal(t, 2, response.ID)
		require.Nil(t, response.Error)
		require.False(t, response.Result.IsError)
		require.NotEmpty(t, response.Result.Content)
		text, ok := response.Result.Content[0].(mcp.TextContent)
		require.True(t, ok)
		require.Contains(t, text.Text, "tea-stdio")

		// Drain any late writes so Listen can return.
		go io.Copy(io.Discard, stdoutReader)
		require.NoError(t, stdinWriter.Close())
		require.NoError(t, <-listenErr)
	})
}

func TestStdioSessionlessWorkspaceSelection(t *testing.T) {
	t.Run("subsequent calls use the selected workspace", func(t *testing.T) {
		t.Setenv("RENDER_API_KEY", "test-token")
		configPath := filepath.Join(t.TempDir(), "mcp-server.yaml")
		require.NoError(t, os.WriteFile(configPath, []byte("version: 1\nworkspace: tea-initial\n"), 0600))
		t.Setenv("RENDER_CONFIG_PATH", configPath)
		apiClient, renderAPI := newTestRenderClient(t)
		mcpClient := newSessionlessStdioTestClient(t, apiClient)

		selection, err := mcpClient.CallTool(t.Context(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "select_workspace", Arguments: map[string]any{"ownerID": "tea-selected"}},
		})
		require.NoError(t, err)
		require.False(t, selection.IsError)

		services, err := mcpClient.CallTool(t.Context(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "list_services"},
		})

		require.NoError(t, err)
		require.False(t, services.IsError)
		require.Equal(t, "tea-selected", renderAPI.lastWorkspaceID())
		require.Equal(t, 1, renderAPI.servicesCallCount)
	})

	t.Run("explicit workspace overrides apply only to the current request", func(t *testing.T) {
		t.Setenv("RENDER_API_KEY", "test-token")
		configPath := filepath.Join(t.TempDir(), "mcp-server.yaml")
		require.NoError(t, os.WriteFile(configPath, []byte("version: 1\nworkspace: tea-selected\n"), 0600))
		t.Setenv("RENDER_CONFIG_PATH", configPath)
		apiClient, renderAPI := newTestRenderClient(t)
		mcpClient := newSessionlessStdioTestClient(t, apiClient)

		override, err := mcpClient.CallTool(t.Context(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "list_services", Arguments: map[string]any{"workspaceId": "tea-explicit"}},
		})
		require.NoError(t, err)
		require.False(t, override.IsError)
		require.Equal(t, "tea-explicit", renderAPI.lastWorkspaceID())
		require.Equal(t, 1, renderAPI.servicesCallCount)

		services, err := mcpClient.CallTool(t.Context(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "list_services"},
		})

		require.NoError(t, err)
		require.False(t, services.IsError)
		require.Equal(t, "tea-selected", renderAPI.lastWorkspaceID())
		require.Equal(t, 2, renderAPI.servicesCallCount)
	})
}

func TestWithMiddleware_Order(t *testing.T) {
	var calls []string
	recordMiddleware := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, name+":before")
				next.ServeHTTP(w, r)
				calls = append(calls, name+":after")
			})
		}
	}
	handler := withMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls = append(calls, "handler")
	}), recordMiddleware("first"), recordMiddleware("second"))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	require.Equal(t, []string{"first:before", "second:before", "handler", "second:after", "first:after"}, calls)
}

func TestRequestBodyLimitMiddleware(t *testing.T) {
	const wantLimitBytes = 256
	readBody := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})

	t.Run("at limit", func(t *testing.T) {
		var output bytes.Buffer
		logger := logging.New(&output, slog.LevelInfo)
		handler := requestBodyLimitMiddleware(wantLimitBytes)(readBody)
		body := strings.Repeat("x", wantLimitBytes)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req = req.WithContext(logging.ContextWithLogger(req.Context(), logger))
		// ensure max bytes is measured, not believed from content length
		req.ContentLength = -1
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, output.String())
	})

	t.Run("over limit propagates read error", func(t *testing.T) {
		var output bytes.Buffer
		logger := logging.New(&output, slog.LevelInfo).WithFields(logging.OneOffField("request", "body-limit"))
		handler := requestBodyLimitMiddleware(wantLimitBytes)(readBody)
		body := strings.Repeat("x", wantLimitBytes+64)
		reader := strings.NewReader(body)
		req := httptest.NewRequest(http.MethodPost, "/mcp", reader)
		req = req.WithContext(logging.ContextWithLogger(req.Context(), logger))
		// ensure max bytes is measured, not believed from content length
		req.ContentLength = -1
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		require.Contains(t, rec.Body.String(), "http: request body too large")
		require.LessOrEqual(t, len(body)-reader.Len(), wantLimitBytes+1)
		var record map[string]any
		require.NoError(t, json.Unmarshal(output.Bytes(), &record))
		require.Equal(t, "HTTP request body limit exceeded", record["msg"])
		require.Equal(t, "WARN", record["level"])
		require.Equal(t, "body-limit", record["request"])
	})

	t.Run("over limit SDK returns bad request", func(t *testing.T) {
		apiClient, _ := newTestRenderClient(t)
		_, httpTransport := newStreamableHTTPServer(apiClient, session.NewInMemoryStore())
		t.Cleanup(func() { require.NoError(t, httpTransport.Shutdown(t.Context())) })
		handler := requestBodyLimitMiddleware(wantLimitBytes)(httpTransport)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(strings.Repeat("x", wantLimitBytes+1)))
		req = req.WithContext(logging.ContextWithLogger(req.Context(), logging.New(io.Discard, slog.LevelInfo)))
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "read request body error: http: request body too large")
	})
}

func TestNewHTTPMux_OAuth(t *testing.T) {
	t.Run("disabled allows MCP requests without a challenge", func(t *testing.T) {
		mcp, called := recordingHandler()
		mux := newHTTPMux(mcp, oauth.Config{}, "")
		rec := httptest.NewRecorder()

		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))

		require.True(t, *called)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("WWW-Authenticate"))
	})

	t.Run("disabled does not advertise metadata", func(t *testing.T) {
		mcp, _ := recordingHandler()
		mux := newHTTPMux(mcp, oauth.Config{}, "")
		rec := httptest.NewRecorder()

		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil))

		require.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("enabled advertises path-specific metadata", func(t *testing.T) {
		cfg := oauth.Config{
			Enabled:                true,
			AuthorizationServerURL: "https://as.example.com",
			CanonicalResourceURI:   "https://mcp.example.com/mcp",
			APIKeyPassthrough:      true,
		}
		mcp, _ := recordingHandler()
		mux := newHTTPMux(mcp, cfg, "")
		rec := httptest.NewRecorder()

		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), cfg.CanonicalResourceURI)
	})

	t.Run("enabled challenges requests without credentials before reaching MCP", func(t *testing.T) {
		cfg := oauth.Config{
			Enabled:                true,
			AuthorizationServerURL: "https://as.example.com",
			CanonicalResourceURI:   "https://mcp.example.com/mcp",
			APIKeyPassthrough:      true,
		}
		mcp, called := recordingHandler()
		mux := newHTTPMux(mcp, cfg, "")
		body := strings.NewReader(strings.Repeat("x", 1024))
		rec := httptest.NewRecorder()

		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", body))

		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Contains(t, rec.Header().Get("WWW-Authenticate"), "resource_metadata=")
		require.False(t, *called)
		require.Equal(t, 1024, body.Len(), "authentication must reject the request without reading its body")
	})
}

func TestNewHTTPMux_OpenAIChallenge(t *testing.T) {
	t.Run("configured token is served", func(t *testing.T) {
		mcp, _ := recordingHandler()
		mux := newHTTPMux(mcp, oauth.Config{}, "verify-token")
		rec := httptest.NewRecorder()

		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/openai-apps-challenge", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "verify-token", rec.Body.String())
	})

	t.Run("route is absent without a token", func(t *testing.T) {
		mcp, _ := recordingHandler()
		mux := newHTTPMux(mcp, oauth.Config{}, "")
		rec := httptest.NewRecorder()

		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/openai-apps-challenge", nil))

		require.Equal(t, http.StatusNotFound, rec.Code)
	})
}

func TestHTTPQueryPostgresExplainsIPAllowList(t *testing.T) {
	tests := []struct {
		name                    string
		egressIPs               string
		ipAllowList             string
		wantMessage             string
		wantConnectionInfoCalls int
	}{
		{
			name:                    "empty allowlist skips the connection",
			ipAllowList:             `[]`,
			wantMessage:             "blocks all external connections because its IP allowlist is empty",
			wantConnectionInfoCalls: 0,
		},
		{
			name:                    "restricted allowlist explains a failed connection",
			ipAllowList:             `[{"cidrBlock":"203.0.113.0/24","description":"office"}]`,
			wantMessage:             "which may not include the address this MCP server connects from. To query it, add the IP address",
			wantConnectionInfoCalls: 1,
		},
		{
			name:                    "MCP_EGRESS_IPS addresses missing from the allowlist are named",
			egressIPs:               "192.0.2.1,192.0.2.2",
			ipAllowList:             `[{"cidrBlock":"192.0.2.2/32","description":"mcp"}]`,
			wantMessage:             "Render Dashboard: 192.0.2.1/32.",
			wantConnectionInfoCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(postgres.EgressIPsEnv, tt.egressIPs)
			// A port nothing listens on, so the connection is refused.
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			require.NoError(t, listener.Close())

			httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)
			renderAPI.postgres = `{"id":"dpg-test","ipAllowList":` + tt.ipAllowList + `}`
			renderAPI.connectionInfo = `{"externalConnectionString":"postgresql://user:pass@` + listener.Addr().String() + `/db?sslmode=disable&connect_timeout=5"}`

			sessionID := initializeHTTPSession(t, httpTransport)
			result := callHTTPTool(t, httpTransport, sessionID, "query_render_postgres", map[string]any{
				"postgresId": "dpg-test",
				"sql":        "SELECT 1",
			})

			require.True(t, result.IsError)
			text, ok := result.Content[0].(mcp.TextContent)
			require.True(t, ok)
			require.Contains(t, text.Text, tt.wantMessage)
			require.Equal(t, tt.wantConnectionInfoCalls, renderAPI.connectionInfoCallCount)
		})
	}
}

func createdBlueprintWithPlan(ownerID, repoURL string) blueprintclient.CreateBlueprintResponse {
	return blueprintclient.CreateBlueprintResponse{
		Blueprint: blueprintclient.Blueprint{
			Id: "exs-created", OwnerId: ownerID, Name: "my-app",
			Repo: repoURL, Branch: "main", Path: "render.yaml",
			AutoSync: true, Status: blueprintclient.StatusCreated,
		},
		PlanningOutcome: blueprintclient.PlanningOutcomePlanned,
		Sync: &blueprintclient.SyncWithPlan{
			Id: "exe-first", State: blueprintclient.SyncStateCreated,
			Commit:                blueprintclient.CommitRef{Id: "abc123"},
			DashboardUrl:          "https://dashboard.render.com/blueprints/exs-created/syncs/exe-first",
			RequiredManualEnvVars: []blueprintclient.RequiredManualEnvVar{},
		},
		Notices: []blueprintclient.BlueprintNotice{},
	}
}

func plannedBlueprintSync() blueprintclient.CreateBlueprintSyncResponse {
	return blueprintclient.CreateBlueprintSyncResponse{
		PlanningOutcome: blueprintclient.PlanningOutcomePlanned,
		Sync: &blueprintclient.SyncWithPlan{
			Id: "exe-planned", State: blueprintclient.SyncStateCreated,
			Commit:                blueprintclient.CommitRef{Id: "abc123"},
			DashboardUrl:          "https://dashboard.render.com/blueprints/exs-existing/syncs/exe-planned",
			RequiredManualEnvVars: []blueprintclient.RequiredManualEnvVar{},
		},
		Notices: []blueprintclient.BlueprintNotice{},
	}
}

func inSyncBlueprintWithResources(ownerID string) blueprintclient.BlueprintDetail {
	return blueprintclient.BlueprintDetail{
		Id: "exs-existing", OwnerId: ownerID, Name: "my-app",
		Repo: "https://github.com/example/my-app", Branch: "main", Path: "render.yaml",
		AutoSync: true, Status: blueprintclient.StatusInSync,
		Resources: []blueprintclient.ResourceRef{
			{Id: "srv-web", Name: "web", Type: blueprintclient.WebService},
		},
	}
}

func unapprovedBlueprintAndSync(ownerID string) (
	blueprintclient.BlueprintDetail, blueprintclient.ApprovedSync,
) {
	blueprint := blueprintclient.BlueprintDetail{
		Id: "exs-draft", OwnerId: ownerID, Name: "draft",
		Repo: "https://github.com/example/my-app", Branch: "main", Path: "render.yaml",
		Status:    blueprintclient.StatusCreated,
		Resources: []blueprintclient.ResourceRef{},
	}
	sync := blueprintclient.ApprovedSync{
		Id: "exe-queued", State: blueprintclient.SyncStatePending,
		Commit:       blueprintclient.CommitRef{Id: "commit-123"},
		DashboardUrl: "https://dashboard.render.com/blueprint/exs-draft/sync/exe-queued",
	}
	return blueprint, sync
}

func TestBlueprintToolRegistration(t *testing.T) {
	s := newMCPServer(nil)
	for _, name := range []string{"list_blueprints", "create_blueprint", "get_blueprint", "plan_blueprint", "approve_blueprint", "update_blueprint"} {
		t.Run(name, func(t *testing.T) {
			tool := s.GetTool(name)
			require.NotNil(t, tool)
			workspaceSchema, ok := tool.Tool.InputSchema.Properties["workspaceId"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "string", workspaceSchema["type"])
			require.Contains(t, workspaceSchema["description"], "list_workspaces")
			require.NotContains(t, tool.Tool.InputSchema.Required, "workspaceId")
		})
	}
}

// TestBlueprintToolsOverHTTP exercises the tool happy paths over a fully configured mcp server
func TestBlueprintToolsOverHTTP(t *testing.T) {
	t.Run("list scopes each page to the requested workspace", func(t *testing.T) {
		const workspaceID = "tea-blueprints"
		const cursor = "next/page+cursor="
		page := []client.BlueprintWithCursor{{
			Blueprint: blueprintclient.Blueprint{
				Id: "exs-app", OwnerId: workspaceID, Name: "my-app",
				Repo: "https://github.com/example/my-app", Branch: "main", Path: "render.yaml",
				AutoSync: true, Status: blueprintclient.StatusInSync,
			},
			Cursor: cursor,
		}}
		pageReply := jsonReply(t, http.StatusOK, page)
		emptyReply := jsonReply(t, http.StatusOK, []client.BlueprintWithCursor{})
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/owners/"+workspaceID, jsonReply(t, http.StatusOK, client.Owner{
			Id: workspaceID, Name: "Blueprints", Type: client.OwnerTypeTeam,
		}))
		var listCalls atomic.Int32
		mux.HandleFunc("GET /v1/blueprints", func(w http.ResponseWriter, r *http.Request) {
			listCalls.Add(1)
			assert.Equal(t, []string{workspaceID}, r.URL.Query()["ownerId"])
			assert.Equal(t, "1", r.URL.Query().Get("limit"))
			if r.URL.Query().Get("cursor") == "" {
				pageReply(w, r)
				return
			}
			assert.Equal(t, cursor, r.URL.Query().Get("cursor"))
			emptyReply(w, r)
		})
		httpTransport, sessionID := startSelectedWorkspaceSession(t, mux, "tea-selected")
		args := map[string]any{"workspaceId": workspaceID, "limit": 1}

		first := callHTTPTool(t, httpTransport, sessionID, "list_blueprints", args)

		require.False(t, first.IsError, "%+v", first.Content)
		require.Equal(t, int32(1), listCalls.Load())
		_, returnedCursor, found := strings.Cut(toolResultText(t, first), "\n\n cursor: ")
		require.True(t, found)
		assert.Equal(t, cursor, returnedCursor)
		args["cursor"] = returnedCursor

		last := callHTTPTool(t, httpTransport, sessionID, "list_blueprints", args)

		require.False(t, last.IsError, "%+v", last.Content)
		assert.Equal(t, int32(2), listCalls.Load())
		assert.Equal(t, "[]\n\n cursor: \"\"", toolResultText(t, last))
	})

	t.Run("create forwards its inputs and returns the Blueprint and first plan", func(t *testing.T) {
		workspaceID := "tea-blueprints"
		repoURL := "https://github.com/example/my-app"
		want := createdBlueprintWithPlan(workspaceID, repoURL)

		ownerLookupReply := jsonReply(t, http.StatusOK, client.Owner{
			Id: workspaceID, Name: "Blueprints", Type: client.OwnerTypeTeam,
		})
		createBlueprintReply := jsonReply(t, http.StatusCreated, want)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/owners/"+workspaceID, ownerLookupReply)
		mux.HandleFunc("POST /v1/blueprints", func(w http.ResponseWriter, r *http.Request) {
			var request client.CreateBlueprintJSONRequestBody
			if !decodeJSONRequest(t, w, r, &request) {
				return
			}
			assert.Equal(t, workspaceID, request.OwnerId)
			assert.Equal(t, repoURL, request.Source.Repo)
			createBlueprintReply(w, r)
		})
		httpTransport := newHTTPTransportWithAPIMux(t, mux)

		sessionID := initializeHTTPSession(t, httpTransport)
		result := callHTTPTool(t, httpTransport, sessionID, "create_blueprint", map[string]any{
			"repoUrl":     repoURL,
			"workspaceId": workspaceID,
		})

		require.False(t, result.IsError, "%+v", result.Content)
		var got blueprintclient.CreateBlueprintResponse
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &got))
		assert.Equal(t, want.Blueprint.Id, got.Blueprint.Id)
		assert.Equal(t, want.PlanningOutcome, got.PlanningOutcome)
		require.NotNil(t, got.Sync)
		assert.Equal(t, want.Sync.Id, got.Sync.Id)
	})

	t.Run("get returns owned Blueprint details", func(t *testing.T) {
		const workspaceID = "tea-selected"
		want := inSyncBlueprintWithResources(workspaceID)

		getBlueprintReply := jsonReply(t, http.StatusOK, want)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/blueprints/"+want.Id, getBlueprintReply)
		httpTransport := newHTTPTransportWithAPIMux(t, mux)

		sessionID := initializeHTTPSession(t, httpTransport)
		result := callHTTPTool(t, httpTransport, sessionID, "get_blueprint",
			map[string]any{"blueprintId": want.Id, "workspaceId": workspaceID})

		require.False(t, result.IsError, "%+v", result.Content)
		var got blueprintclient.BlueprintDetail
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &got))
		assert.Equal(t, want.Id, got.Id)
		assert.Equal(t, want.OwnerId, got.OwnerId)
		assert.Equal(t, want.Resources, got.Resources)
	})

	t.Run("plan returns a planned sync", func(t *testing.T) {
		const workspaceID = "tea-selected"
		blueprint := inSyncBlueprintWithResources(workspaceID)
		want := plannedBlueprintSync()

		getBlueprintReply := jsonReply(t, http.StatusOK, blueprint)
		planBlueprintReply := jsonReply(t, http.StatusCreated, want)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/blueprints/"+blueprint.Id, getBlueprintReply)
		mux.HandleFunc("POST /v1/blueprints/"+blueprint.Id+"/syncs", planBlueprintReply)
		httpTransport := newHTTPTransportWithAPIMux(t, mux)

		sessionID := initializeHTTPSession(t, httpTransport)
		result := callHTTPTool(t, httpTransport, sessionID, "plan_blueprint",
			map[string]any{"blueprintId": blueprint.Id, "workspaceId": workspaceID})

		require.False(t, result.IsError, "%+v", result.Content)
		var got blueprintclient.CreateBlueprintSyncResponse
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &got))
		assert.Equal(t, want.PlanningOutcome, got.PlanningOutcome)
		require.NotNil(t, got.Sync)
		assert.Equal(t, want.Sync.Id, got.Sync.Id)
	})

	t.Run("approve sends manual values and returns a queued sync", func(t *testing.T) {
		const workspaceID = "tea-selected"
		blueprint, want := unapprovedBlueprintAndSync(workspaceID)
		manualValue := "example-value"
		wantManualEnvVars := []blueprintclient.SuppliedManualEnvVar{{
			ServiceType: blueprintclient.ManualEnvVarTargetTypeWeb,
			ServiceName: "web", Key: "TOKEN", Value: &manualValue,
		}}

		getBlueprintReply := jsonReply(t, http.StatusOK, blueprint)
		approveBlueprintReply := jsonReply(t, http.StatusOK, want)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/blueprints/"+blueprint.Id, getBlueprintReply)
		mux.HandleFunc("POST /v1/blueprints/"+blueprint.Id+"/approve",
			func(w http.ResponseWriter, r *http.Request) {
				var request client.ApproveBlueprintJSONRequestBody
				if !decodeJSONRequest(t, w, r, &request) {
					return
				}
				assert.Equal(t, &wantManualEnvVars, request.ManualEnvVars)
				approveBlueprintReply(w, r)
			})
		httpTransport := newHTTPTransportWithAPIMux(t, mux)

		sessionID := initializeHTTPSession(t, httpTransport)
		result := callHTTPTool(t, httpTransport, sessionID, "approve_blueprint", map[string]any{
			"blueprintId": blueprint.Id,
			"workspaceId": workspaceID,
			"manualEnvVars": []any{map[string]any{
				"serviceType": "web", "serviceName": "web", "key": "TOKEN", "value": manualValue,
			}},
		})

		require.False(t, result.IsError, "%+v", result.Content)
		var got blueprintclient.ApprovedSync
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &got))
		assert.Equal(t, want.Id, got.Id)
		assert.Equal(t, want.State, got.State)
	})

	t.Run("update changes the branch and returns a plan", func(t *testing.T) {
		const workspaceID = "tea-selected"
		current := inSyncBlueprintWithResources(workspaceID)
		updated := blueprintclient.Blueprint{
			Id: current.Id, OwnerId: current.OwnerId, Name: current.Name,
			Repo: current.Repo, Branch: "preview", Path: current.Path,
			AutoSync: current.AutoSync, Status: current.Status,
		}
		plan := plannedBlueprintSync()

		getBlueprintReply := jsonReply(t, http.StatusOK, current)
		updateBlueprintReply := jsonReply(t, http.StatusOK, updated)
		planReply := jsonReply(t, http.StatusCreated, plan)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/blueprints/"+current.Id, getBlueprintReply)
		mux.HandleFunc("PATCH /v1/blueprints/"+current.Id,
			func(w http.ResponseWriter, r *http.Request) {
				var request client.UpdateBlueprintJSONRequestBody
				if !decodeJSONRequest(t, w, r, &request) {
					return
				}
				assert.Equal(t, &updated.Branch, request.Branch)
				updateBlueprintReply(w, r)
			})
		mux.HandleFunc("POST /v1/blueprints/"+current.Id+"/syncs", planReply)
		httpTransport := newHTTPTransportWithAPIMux(t, mux)

		sessionID := initializeHTTPSession(t, httpTransport)
		result := callHTTPTool(t, httpTransport, sessionID, "update_blueprint", map[string]any{
			"blueprintId": current.Id,
			"workspaceId": workspaceID,
			"branch":      updated.Branch,
		})

		require.False(t, result.IsError, "%+v", result.Content)
		var got struct {
			Blueprint       blueprintclient.Blueprint        `json:"blueprint"`
			PlanningOutcome *blueprintclient.PlanningOutcome `json:"planningOutcome"`
			Sync            *blueprintclient.SyncWithPlan    `json:"sync"`
		}
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &got))
		assert.Equal(t, updated.Branch, got.Blueprint.Branch)
		require.NotNil(t, got.PlanningOutcome)
		assert.Equal(t, plan.PlanningOutcome, *got.PlanningOutcome)
		require.NotNil(t, got.Sync)
		assert.Equal(t, plan.Sync.Id, got.Sync.Id)
	})
}

func TestBlueprintWorkspaceResolutionOverHTTP(t *testing.T) {
	t.Run("requires a workspace when none is selected or supplied", func(t *testing.T) {
		for _, tt := range []struct {
			name string
			args map[string]any
		}{
			{
				name: "create_blueprint",
				args: map[string]any{"repoUrl": "https://github.com/example/my-app"},
			},
			{
				name: "get_blueprint",
				args: map[string]any{"blueprintId": "exs-existing"},
			},
			{
				name: "plan_blueprint",
				args: map[string]any{"blueprintId": "exs-existing"},
			},
			{
				name: "approve_blueprint",
				args: map[string]any{"blueprintId": "exs-existing"},
			},
			{
				name: "update_blueprint",
				args: map[string]any{"blueprintId": "exs-existing", "branch": "preview"},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				existing := inSyncBlueprintWithResources("tea-blueprints")
				blueprintReply := jsonReply(t, http.StatusOK, existing)
				mux := http.NewServeMux()
				mux.HandleFunc("GET /v1/blueprints/"+existing.Id, blueprintReply)
				// With more than one reachable workspace there is no sole
				// workspace to fall back to, so the caller must choose.
				mux.HandleFunc("GET /v1/owners", jsonReply(t, http.StatusOK, []client.OwnerWithCursor{
					{Owner: &client.Owner{Id: "tea-blueprints"}},
					{Owner: &client.Owner{Id: "tea-other"}},
				}))
				httpTransport := newHTTPTransportWithAPIMux(t, mux)

				sessionID := initializeHTTPSession(t, httpTransport)
				result := callHTTPTool(t, httpTransport, sessionID, tt.name, tt.args)

				require.True(t, result.IsError)
				assert.Contains(t, toolResultText(t, result), config.ErrNoWorkspace.Error())
			})
		}
	})

	t.Run("uses the selected session workspace when omitted", func(t *testing.T) {
		const workspaceID = "tea-selected"
		want := inSyncBlueprintWithResources(workspaceID)
		blueprintReply := jsonReply(t, http.StatusOK, want)

		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/blueprints/"+want.Id, blueprintReply)
		httpTransport, sessionID := startSelectedWorkspaceSession(t, mux, workspaceID)

		result := callHTTPTool(t, httpTransport, sessionID, "get_blueprint",
			map[string]any{"blueprintId": want.Id})

		require.False(t, result.IsError, "%+v", result.Content)
		var got blueprintclient.BlueprintDetail
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &got))
		assert.Equal(t, want.Id, got.Id)
		assert.Equal(t, workspaceID, got.OwnerId)
	})

	t.Run("uses a per-call override without changing the session selection", func(t *testing.T) {
		const selectedWorkspaceID = "tea-selected"
		blueprint, wantSync := unapprovedBlueprintAndSync("tea-other")
		getBlueprintReply := jsonReply(t, http.StatusOK, blueprint)
		approveBlueprintReply := jsonReply(t, http.StatusOK, wantSync)

		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/blueprints/"+blueprint.Id, getBlueprintReply)
		var approvalCalls atomic.Int32
		mux.HandleFunc("POST /v1/blueprints/"+blueprint.Id+"/approve",
			func(w http.ResponseWriter, r *http.Request) {
				approvalCalls.Add(1)
				approveBlueprintReply(w, r)
			})
		httpTransport, sessionID := startSelectedWorkspaceSession(t, mux, selectedWorkspaceID)

		result := callHTTPTool(t, httpTransport, sessionID, "approve_blueprint", map[string]any{
			"blueprintId": blueprint.Id,
			"workspaceId": blueprint.OwnerId,
		})

		require.False(t, result.IsError, "%+v", result.Content)
		var got blueprintclient.ApprovedSync
		require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &got))
		assert.Equal(t, wantSync.Id, got.Id)
		assert.Equal(t, int32(1), approvalCalls.Load())

		selection := callHTTPTool(t, httpTransport, sessionID, "get_selected_workspace", nil)
		require.False(t, selection.IsError, "%+v", selection.Content)
		assert.Equal(t, "The currently selected workspace is: "+selectedWorkspaceID,
			toolResultText(t, selection))
	})
}

func TestBlueprintWorkspaceAccessOverHTTP(t *testing.T) {
	t.Run("create rejects an inaccessible workspace before the API request", func(t *testing.T) {
		workspaceID := "tea-inaccessible"
		ownerLookupReply := jsonReply(t, http.StatusForbidden, map[string]string{"message": "Forbidden"})

		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/owners/"+workspaceID, ownerLookupReply)
		httpTransport := newHTTPTransportWithAPIMux(t, mux)

		sessionID := initializeHTTPSession(t, httpTransport)
		result := callHTTPTool(t, httpTransport, sessionID, "create_blueprint", map[string]any{
			"repoUrl":     "https://github.com/example/my-app",
			"workspaceId": workspaceID,
		})

		require.True(t, result.IsError)
		assert.Contains(t, toolResultText(t, result),
			"cannot access workspace tea-inaccessible: forbidden")
	})

	t.Run("tools reject a Blueprint owned by another workspace", func(t *testing.T) {
		const selectedWorkspaceID = "tea-selected"
		foreign, _ := unapprovedBlueprintAndSync("tea-other")

		for _, tt := range []struct {
			name string
			args map[string]any
		}{
			{name: "get_blueprint", args: map[string]any{"blueprintId": foreign.Id}},
			{name: "plan_blueprint", args: map[string]any{"blueprintId": foreign.Id}},
			{name: "approve_blueprint", args: map[string]any{"blueprintId": foreign.Id}},
			{name: "update_blueprint", args: map[string]any{"blueprintId": foreign.Id, "branch": "preview"}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				blueprintReply := jsonReply(t, http.StatusOK, foreign)
				mux := http.NewServeMux()
				mux.HandleFunc("GET /v1/blueprints/"+foreign.Id, blueprintReply)
				httpTransport, sessionID := startSelectedWorkspaceSession(t, mux, selectedWorkspaceID)

				result := callHTTPTool(t, httpTransport, sessionID, tt.name, tt.args)

				require.True(t, result.IsError)
				text := toolResultText(t, result)
				assert.Contains(t, text, "belongs to workspace "+foreign.OwnerId)
				assert.Contains(t, text, "targets workspace "+selectedWorkspaceID)
			})
		}
	})
}

func TestWorkspaceScopedToolsAcceptOptionalWorkspaceID(t *testing.T) {
	tools := buildWorkspaceScopedTools(nil)
	require.NotEmpty(t, tools)

	for _, tool := range tools {
		workspaceSchema, ok := tool.Tool.InputSchema.Properties["workspaceId"].(map[string]interface{})
		require.True(t, ok, "%s does not define workspaceId", tool.Tool.Name)
		require.Equal(t, "string", workspaceSchema["type"], tool.Tool.Name)
		require.Contains(t, workspaceSchema["description"], "list_workspaces", tool.Tool.Name)
		require.NotContains(t, tool.Tool.InputSchema.Required, "workspaceId", tool.Tool.Name)
	}
}

// Workspace inference from a named resource applies only to read-only tools,
// so a write tool annotated read-only by mistake would skip the user's
// workspace confirmation. Adding a tool here should be a deliberate choice.
func TestOnlyReadOnlyToolsInferWorkspaceFromResources(t *testing.T) {
	t.Setenv(featuresEnabledEnv, featureServiceSuspend)
	var inferring []string
	for _, tool := range buildWorkspaceScopedTools(nil) {
		readOnly := tool.Tool.Annotations.ReadOnlyHint
		if readOnly == nil || !*readOnly {
			continue
		}
		for _, param := range []string{"serviceId", "postgresId", "keyValueId", "blueprintId", "workflowId", "resourceId", "resource"} {
			if _, ok := tool.Tool.InputSchema.Properties[param]; ok {
				inferring = append(inferring, tool.Tool.Name)
				break
			}
		}
	}

	require.ElementsMatch(t, []string{
		"get_blueprint", "get_deploy", "get_key_value", "get_metrics", "get_postgres", "get_service", "get_workflow",
		"list_deploys", "list_environment_variables", "list_events", "list_flow_runs", "list_flows",
		"list_log_label_values", "list_logs", "list_workflow_runs", "list_workflow_tasks", "list_workflow_versions",
		"query_render_postgres",
	}, inferring)
}

// Exercises list_events over the real HTTP transport, covering tool
// registration, workspace scoping, filter encoding, and event details reaching
// the caller.
func TestListEventsToolOverHTTP(t *testing.T) {
	httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)
	renderAPI.serviceOwnerID = "tea-events"

	sessionID := initializeHTTPSession(t, httpTransport)

	result := callHTTPTool(t, httpTransport, sessionID, "list_events", map[string]any{
		"serviceId":   "srv-123456",
		"workspaceId": "tea-events",
		"eventTypes":  []any{"server_failed", "deploy_ended"},
	})
	require.False(t, result.IsError, "%+v", result.Content)

	require.Len(t, renderAPI.eventQueries, 1)
	query := renderAPI.eventQueries[0]
	require.Equal(t, []string{"server_failed,deploy_ended"}, query["type"])
	require.Equal(t, "20", query.Get("limit"))
	require.NotEmpty(t, query.Get("startTime"))

	content, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	require.Contains(t, content.Text, "evt-abc")
	require.Contains(t, content.Text, "oomKilled")
	require.Contains(t, content.Text, "512MB")
	require.True(t, strings.HasSuffix(content.Text, "\n\n cursor: evt-abc-cursor"), content.Text)
}

// Paging over HTTP forwards the cursor to the API as a query param.
func TestListEventsToolForwardsCursorOverHTTP(t *testing.T) {
	httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)
	renderAPI.serviceOwnerID = "tea-events"

	sessionID := initializeHTTPSession(t, httpTransport)

	result := callHTTPTool(t, httpTransport, sessionID, "list_events", map[string]any{
		"serviceId":   "srv-123456",
		"workspaceId": "tea-events",
		"cursor":      "evt-abc-cursor",
	})
	require.False(t, result.IsError, "%+v", result.Content)

	require.Len(t, renderAPI.eventQueries, 1)
	require.Equal(t, "evt-abc-cursor", renderAPI.eventQueries[0].Get("cursor"))
}

// A service owned by another workspace must not return events.
func TestListEventsToolRejectsForeignWorkspace(t *testing.T) {
	httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)
	renderAPI.serviceOwnerID = "tea-owner"

	sessionID := initializeHTTPSession(t, httpTransport)

	result := callHTTPTool(t, httpTransport, sessionID, "list_events", map[string]any{
		"serviceId":   "srv-123456",
		"workspaceId": "tea-intruder",
	})
	require.True(t, result.IsError)
	require.Empty(t, renderAPI.eventQueries)
}

// Exercises suspend_service and resume_service over the real HTTP transport:
// registration behind the feature, workspace scoping, and the order of the
// ownership check and the write.
func TestSuspendAndResumeServiceOverHTTP(t *testing.T) {
	const (
		workspaceID = "tea-owner"
		serviceID   = "srv-123456"
	)
	service := func(suspended client.ServiceSuspended, suspenders ...client.SuspenderType) client.Service {
		return client.Service{
			Id: serviceID, Name: "storefront", OwnerId: workspaceID, Type: client.WebService,
			Suspended: suspended, Suspenders: suspenders,
		}
	}
	// newServer serves the service and counts the writes made against it.
	newServer := func(t *testing.T, svc client.Service) (*server.StreamableHTTPServer, *atomic.Int32, *atomic.Int32) {
		t.Helper()
		var suspends, resumes atomic.Int32
		mux := http.NewServeMux()
		for _, id := range []string{workspaceID, "tea-intruder"} {
			mux.HandleFunc("GET /v1/owners/"+id, jsonReply(t, http.StatusOK, client.Owner{
				Id: id, Name: "Workspace", Type: client.OwnerTypeTeam,
			}))
		}
		// Two reachable workspaces, so a call without one gets no sole
		// workspace fallback and must still choose.
		mux.HandleFunc("GET /v1/owners", jsonReply(t, http.StatusOK, []client.OwnerWithCursor{
			{Owner: &client.Owner{Id: workspaceID}},
			{Owner: &client.Owner{Id: "tea-intruder"}},
		}))
		mux.HandleFunc("GET /v1/services/"+serviceID, jsonReply(t, http.StatusOK, svc))
		mux.HandleFunc("POST /v1/services/"+serviceID+"/suspend", func(w http.ResponseWriter, _ *http.Request) {
			suspends.Add(1)
			w.WriteHeader(http.StatusAccepted)
		})
		mux.HandleFunc("POST /v1/services/"+serviceID+"/resume", func(w http.ResponseWriter, _ *http.Request) {
			resumes.Add(1)
			w.WriteHeader(http.StatusAccepted)
		})
		return newHTTPTransportWithAPIMux(t, mux), &suspends, &resumes
	}

	t.Run("the tools are not served unless the feature is enabled", func(t *testing.T) {
		t.Setenv(featuresEnabledEnv, "")
		httpTransport, suspends, resumes := newServer(t, service(client.ServiceSuspendedNotSuspended))
		sessionID := initializeHTTPSession(t, httpTransport)

		rec := postMCP(t, httpTransport, sessionID, string(mcp.MethodToolsList), mcp.PaginatedParams{})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), `"get_service"`)
		require.NotContains(t, rec.Body.String(), "suspend_service")
		require.NotContains(t, rec.Body.String(), "resume_service")

		for _, name := range []string{"suspend_service", "resume_service"} {
			rec := postMCP(t, httpTransport, sessionID, string(mcp.MethodToolsCall), mcp.CallToolParams{
				Name:      name,
				Arguments: map[string]any{"serviceId": serviceID, "workspaceId": workspaceID},
			})
			var response struct {
				Result *mcp.CallToolResult
				Error  *mcp.JSONRPCErrorDetails
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
			require.NotNil(t, response.Error, name)
			require.Nil(t, response.Result, name)
		}
		require.Zero(t, suspends.Load())
		require.Zero(t, resumes.Load())
	})

	t.Run("suspend then resume", func(t *testing.T) {
		t.Setenv(featuresEnabledEnv, featureServiceSuspend)
		args := map[string]any{"serviceId": serviceID, "workspaceId": workspaceID}

		httpTransport, suspends, resumes := newServer(t, service(client.ServiceSuspendedNotSuspended))
		sessionID := initializeHTTPSession(t, httpTransport)

		rec := postMCP(t, httpTransport, sessionID, string(mcp.MethodToolsList), mcp.PaginatedParams{})
		require.Contains(t, rec.Body.String(), `"suspend_service"`)
		require.Contains(t, rec.Body.String(), `"resume_service"`)

		result := callHTTPTool(t, httpTransport, sessionID, "suspend_service", args)
		require.False(t, result.IsError, "%+v", result.Content)
		require.JSONEq(t, `"suspended"`, statusOf(t, result))
		require.EqualValues(t, 1, suspends.Load())

		// A running service has nothing to resume, and the API is not asked.
		result = callHTTPTool(t, httpTransport, sessionID, "resume_service", args)
		require.False(t, result.IsError, "%+v", result.Content)
		require.JSONEq(t, `"not_suspended"`, statusOf(t, result))
		require.Zero(t, resumes.Load())

		httpTransport, suspends, resumes = newServer(t,
			service(client.ServiceSuspendedSuspended, client.SuspenderTypeUser))
		sessionID = initializeHTTPSession(t, httpTransport)

		result = callHTTPTool(t, httpTransport, sessionID, "resume_service", args)
		require.False(t, result.IsError, "%+v", result.Content)
		require.JSONEq(t, `"resume_started"`, statusOf(t, result))
		require.EqualValues(t, 1, resumes.Load())

		// A suspended service is not suspended a second time.
		result = callHTTPTool(t, httpTransport, sessionID, "suspend_service", args)
		require.False(t, result.IsError, "%+v", result.Content)
		require.JSONEq(t, `"already_suspended"`, statusOf(t, result))
		require.Zero(t, suspends.Load())
	})

	t.Run("a service in another workspace is not written to", func(t *testing.T) {
		t.Setenv(featuresEnabledEnv, featureServiceSuspend)
		args := map[string]any{"serviceId": serviceID, "workspaceId": "tea-intruder"}

		for name, svc := range map[string]client.Service{
			"suspend_service": service(client.ServiceSuspendedNotSuspended),
			"resume_service":  service(client.ServiceSuspendedSuspended, client.SuspenderTypeUser),
		} {
			httpTransport, suspends, resumes := newServer(t, svc)
			sessionID := initializeHTTPSession(t, httpTransport)

			result := callHTTPTool(t, httpTransport, sessionID, name, args)

			require.True(t, result.IsError, name)
			text := toolResultText(t, result)
			assert.Contains(t, text, "belongs to workspace "+workspaceID, name)
			assert.Contains(t, text, "targets workspace tea-intruder", name)
			require.Zero(t, suspends.Load(), name)
			require.Zero(t, resumes.Load(), name)
		}
	})

	t.Run("billing suspension is explained, not resumed", func(t *testing.T) {
		t.Setenv(featuresEnabledEnv, featureServiceSuspend)
		httpTransport, _, resumes := newServer(t,
			service(client.ServiceSuspendedSuspended, client.SuspenderTypeBilling))
		sessionID := initializeHTTPSession(t, httpTransport)

		result := callHTTPTool(t, httpTransport, sessionID, "resume_service",
			map[string]any{"serviceId": serviceID, "workspaceId": workspaceID})

		require.True(t, result.IsError)
		assert.Contains(t, toolResultText(t, result), "billing")
		require.Zero(t, resumes.Load())
	})

	t.Run("blank, padded, and datastore serviceIds work with workspaceId", func(t *testing.T) {
		t.Setenv(featuresEnabledEnv, featureServiceSuspend)
		httpTransport, suspends, resumes := newServer(t, service(client.ServiceSuspendedNotSuspended))
		sessionID := initializeHTTPSession(t, httpTransport)

		for _, blank := range []string{"", "   "} {
			result := callHTTPTool(t, httpTransport, sessionID, "suspend_service",
				map[string]any{"serviceId": blank, "workspaceId": workspaceID})
			require.True(t, result.IsError, "%q", blank)
			assert.Contains(t, toolResultText(t, result), "serviceId is empty")
		}
		for id, kind := range map[string]string{
			"dpg-123456": "Postgres database",
			"red-123456": "Key Value instance",
		} {
			result := callHTTPTool(t, httpTransport, sessionID, "suspend_service",
				map[string]any{"serviceId": id, "workspaceId": workspaceID})
			require.True(t, result.IsError, id)
			assert.Contains(t, toolResultText(t, result), kind)
		}
		require.Zero(t, suspends.Load())
		require.Zero(t, resumes.Load())

		result := callHTTPTool(t, httpTransport, sessionID, "suspend_service",
			map[string]any{"serviceId": " " + serviceID + "\n", "workspaceId": workspaceID})
		require.False(t, result.IsError, "%+v", result.Content)
		require.JSONEq(t, `"suspended"`, statusOf(t, result))
		require.EqualValues(t, 1, suspends.Load())
	})

	t.Run("requires a workspace and enforces session workspace ownership", func(t *testing.T) {
		t.Setenv(featuresEnabledEnv, featureServiceSuspend)
		httpTransport, suspends, _ := newServer(t, service(client.ServiceSuspendedNotSuspended))
		sessionID := initializeHTTPSession(t, httpTransport)

		// Neither workspaceId nor a selected session workspace -> ErrNoWorkspace.
		result := callHTTPTool(t, httpTransport, sessionID, "suspend_service",
			map[string]any{"serviceId": serviceID})
		require.True(t, result.IsError)
		assert.Contains(t, toolResultText(t, result), config.ErrNoWorkspace.Error())
		require.Zero(t, suspends.Load())

		// Selecting another workspace in the session exercises the repo-level
		// ownership check because workspaceId is omitted.
		selection := callHTTPTool(t, httpTransport, sessionID, "select_workspace",
			map[string]any{"ownerID": "tea-intruder"})
		require.False(t, selection.IsError, "%+v", selection.Content)

		result = callHTTPTool(t, httpTransport, sessionID, "suspend_service",
			map[string]any{"serviceId": serviceID})
		require.True(t, result.IsError)
		text := toolResultText(t, result)
		assert.Contains(t, text, "belongs to workspace "+workspaceID)
		assert.Contains(t, text, "targets workspace tea-intruder")
		require.Zero(t, suspends.Load())
	})
}

// statusOf returns the JSON-encoded status field of a suspension tool result.
func statusOf(t *testing.T, result mcp.CallToolResult) string {
	t.Helper()
	var body struct {
		Status json.RawMessage `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolResultText(t, result)), &body))
	return string(body.Status)
}

// Exercises list_projects over the real HTTP transport, covering tool
// registration and that the workspaceId argument scopes the API request.
func TestListProjectsToolOverHTTP(t *testing.T) {
	httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)

	sessionID := initializeHTTPSession(t, httpTransport)

	result := callHTTPTool(t, httpTransport, sessionID, "list_projects", map[string]any{
		"workspaceId": "tea-projects",
	})
	require.False(t, result.IsError, "%+v", result.Content)

	require.Len(t, renderAPI.projectQueries, 1)
	require.Equal(t, []string{"tea-projects"}, renderAPI.projectQueries[0]["ownerId"])
	require.Equal(t, "100", renderAPI.projectQueries[0].Get("limit"))
	require.False(t, renderAPI.projectQueries[0].Has("cursor"))

	require.JSONEq(t, `[{
		"id": "prj-abc",
		"name": "storefront",
		"ownerId": "tea-projects",
		"environmentIds": ["evm-prod", "evm-staging"],
		"createdAt": "2026-09-20T00:00:00Z",
		"updatedAt": "2026-09-21T00:00:00Z"
	}]`, toolResultText(t, result))
}

// Continuing a bounded list_projects response forwards the cursor to the API
// as a query param.
func TestListProjectsToolForwardsCursorOverHTTP(t *testing.T) {
	httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)

	sessionID := initializeHTTPSession(t, httpTransport)

	result := callHTTPTool(t, httpTransport, sessionID, "list_projects", map[string]any{
		"workspaceId": "tea-projects",
		"cursor":      "prj-abc-cursor",
	})
	require.False(t, result.IsError, "%+v", result.Content)

	require.Len(t, renderAPI.projectQueries, 1)
	require.Equal(t, "prj-abc-cursor", renderAPI.projectQueries[0].Get("cursor"))
	require.Equal(t, []string{"tea-projects"}, renderAPI.projectQueries[0]["ownerId"])
}

// A workspace with more projects than fit in one response comes back over
// several calls on the real transport: the cursor reaches the client in the
// tool's single text block, and following it returns every project once.
func TestListProjectsToolPagesLargeWorkspaceOverHTTP(t *testing.T) {
	httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)
	// About 1 KB per project, several times the 32 KiB response budget.
	var expected []string
	for i := range 120 {
		id := fmt.Sprintf("prj-%d", i)
		expected = append(expected, id)
		renderAPI.projects = append(renderAPI.projects, client.ProjectWithCursor{
			Cursor: fmt.Sprintf("cursor-%d", i),
			Project: client.Project{
				Id:             id,
				Name:           strings.Repeat("n", 1000),
				EnvironmentIds: []string{},
				Owner:          client.Owner{Id: "tea-projects", Type: client.OwnerTypeTeam},
			},
		})
	}

	sessionID := initializeHTTPSession(t, httpTransport)
	cursorInMessage := regexp.MustCompile(`cursor "([^"]+)"`)

	var seen []string
	arguments := map[string]any{"workspaceId": "tea-projects"}
	for calls := 1; ; calls++ {
		require.LessOrEqual(t, calls, len(expected), "list_projects did not finish")

		result := callHTTPTool(t, httpTransport, sessionID, "list_projects", arguments)
		require.False(t, result.IsError, "%+v", result.Content)

		body, message, truncated := strings.Cut(toolResultText(t, result), "\n\n")
		var projects []struct{ Id string }
		require.NoError(t, json.Unmarshal([]byte(body), &projects))
		require.NotEmpty(t, projects)
		for _, project := range projects {
			seen = append(seen, project.Id)
		}

		if !truncated {
			break
		}
		match := cursorInMessage.FindStringSubmatch(message)
		require.NotNil(t, match, "no cursor in %q", message)
		arguments = map[string]any{"workspaceId": "tea-projects", "cursor": match[1]}
	}

	require.Equal(t, expected, seen)
	require.Greater(t, len(renderAPI.projectQueries), 2, "expected several bounded calls")
	for _, query := range renderAPI.projectQueries {
		require.Equal(t, []string{"tea-projects"}, query["ownerId"])
	}
}

// With no workspaceId and none selected in the session, list_projects must
// not reach the API.
func TestListProjectsToolRequiresWorkspaceOverHTTP(t *testing.T) {
	httpTransport, renderAPI := newWorkspaceHTTPTestServer(t)

	sessionID := initializeHTTPSession(t, httpTransport)

	result := callHTTPTool(t, httpTransport, sessionID, "list_projects", map[string]any{})
	require.True(t, result.IsError)
	require.Contains(t, toolResultText(t, result), "list_workspaces")
	require.Empty(t, renderAPI.projectQueries)
}

func newSessionlessStdioTestClient(t *testing.T, apiClient *client.ClientWithResponses) *mcpclient.Client {
	t.Helper()
	_, stdioTransport := newStdioServer(apiClient)
	clientConn, serverConn := net.Pipe()
	ctx := logging.ContextWithDefaultLogger(t.Context())
	var serverTasks sync.WaitGroup
	serverTasks.Go(func() {
		err := stdioTransport.Listen(ctx, serverConn, serverConn)
		_ = serverConn.Close()
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("stdio server stopped unexpectedly: %v", err)
		}
	})

	mcpClient := mcpclient.NewClient(
		transport.NewIO(clientConn, clientConn, nil),
		mcpclient.WithProtocolVersion(mcp.ProtocolVersion20260728),
	)
	t.Cleanup(func() {
		closeErr := mcpClient.Close()
		serverTasks.Wait()
		require.NoError(t, closeErr)
	})
	require.NoError(t, mcpClient.Start(ctx))
	// For the sessionless protocol, Initialize uses server/discover rather than
	// the initialize handshake. Assert the version so fallback cannot mask a failure.
	initialized, err := mcpClient.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "test", Version: "1"}},
	})
	require.NoError(t, err)
	require.Equal(t, mcp.ProtocolVersion20260728, initialized.ProtocolVersion)
	return mcpClient
}

func newWorkspaceHTTPTestServer(t *testing.T) (*server.StreamableHTTPServer, *fakeRenderAPI) {
	t.Helper()
	apiClient, renderAPI := newTestRenderClient(t)
	_, httpTransport := newStreamableHTTPServer(apiClient, session.NewInMemoryStore())
	t.Cleanup(func() { require.NoError(t, httpTransport.Shutdown(t.Context())) })
	return httpTransport, renderAPI
}

func newTestRenderClient(t *testing.T) (*client.ClientWithResponses, *fakeRenderAPI) {
	t.Helper()
	renderAPI := &fakeRenderAPI{}
	apiClient, err := client.NewClientWithResponses(
		"https://api.example.com/v1",
		client.WithHTTPClient(renderAPI),
	)
	require.NoError(t, err)
	return apiClient, renderAPI
}

// fakeRenderAPI is a stub that records the workspace IDs, event filters, and project queries the mcp server sends
// to the render API, and serves the service and Postgres bodies tests set. This stub is not intended for concurrent use.
type fakeRenderAPI struct {
	workspaceIDs            []string
	servicesCallCount       int
	serviceOwnerID          string
	eventQueries            []url.Values
	projectQueries          []url.Values
	postgres                string
	connectionInfo          string
	connectionInfoCallCount int
	// projects, when set, replaces the single default project and is served
	// the way the API pages: up to limit items after the requested cursor.
	projects []client.ProjectWithCursor
}

func (f *fakeRenderAPI) Do(r *http.Request) (*http.Response, error) {
	var body string
	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/owners/"):
		// Return a successful workspace lookup so workspace access validation
		// does not prevent these tests from exercising workspace selection.
		id := strings.TrimPrefix(r.URL.Path, "/v1/owners/")
		body = `{"id":"` + id + `","name":"Workspace"}`
	case r.URL.Path == "/v1/services":
		f.servicesCallCount++
		// Record the requested workspace (ownerId) so tests can verify workspace
		// selection. Service contents are irrelevant, so return an empty list.
		f.workspaceIDs = append(f.workspaceIDs, r.URL.Query().Get("ownerId"))
		body = "[]"
	case r.URL.Path == "/v1/projects":
		// Record the query so tests can verify the list was scoped to a workspace.
		f.projectQueries = append(f.projectQueries, r.URL.Query())
		body = `[{"cursor":"prj-abc-cursor","project":{"id":"prj-abc","name":"storefront",` +
			`"createdAt":"2026-09-20T00:00:00Z","updatedAt":"2026-09-21T00:00:00Z",` +
			`"environmentIds":["evm-prod","evm-staging"],` +
			`"owner":{"id":"tea-projects","name":"Acme","email":"billing@acme.example","type":"team"}}}]`
		if f.projects != nil {
			page, err := f.projectsPage(r.URL.Query())
			if err != nil {
				return nil, err
			}
			body = page
		}
	case strings.HasSuffix(r.URL.Path, "/events"):
		// Record the query so tests can verify the filters the tool sent.
		f.eventQueries = append(f.eventQueries, r.URL.Query())
		body = `[{"cursor":"evt-abc-cursor","event":{"id":"evt-abc","serviceId":"srv-123456",` +
			`"type":"server_failed","timestamp":"2026-09-20T00:00:00Z",` +
			`"details":{"reason":{"evicted":false,"oomKilled":{"memoryLimit":"512MB"}}}}}]`
	case strings.HasPrefix(r.URL.Path, "/v1/services/"):
		// Service lookup used by the workspace-ownership check.
		id := strings.TrimPrefix(r.URL.Path, "/v1/services/")
		body = `{"id":"` + id + `","ownerId":"` + f.serviceOwnerID + `","type":"web_service"}`
	case strings.HasPrefix(r.URL.Path, "/v1/postgres/") && strings.HasSuffix(r.URL.Path, "/connection-info"):
		f.connectionInfoCallCount++
		body = f.connectionInfo
	case strings.HasPrefix(r.URL.Path, "/v1/postgres/"):
		body = f.postgres
	default:
		return nil, fmt.Errorf("unexpected API request: %s", r.URL.Path)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

// projectsPage returns the JSON for the page of f.projects that follows the
// query's cursor, at most limit long.
func (f *fakeRenderAPI) projectsPage(query url.Values) (string, error) {
	start := 0
	if cursor := query.Get("cursor"); cursor != "" {
		start = len(f.projects)
		for i, item := range f.projects {
			if item.Cursor == cursor {
				start = i + 1
				break
			}
		}
	}
	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil {
		return "", fmt.Errorf("projects request has no usable limit: %w", err)
	}
	end := min(start+limit, len(f.projects))

	page, err := json.Marshal(f.projects[start:end])
	if err != nil {
		return "", err
	}
	return string(page), nil
}

func (f *fakeRenderAPI) lastWorkspaceID() string {
	if len(f.workspaceIDs) <= 0 {
		return ""
	}
	return f.workspaceIDs[len(f.workspaceIDs)-1]
}

func jsonReply(t *testing.T, status int, value any) http.HandlerFunc {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err)

	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if _, err := w.Write(body); err != nil {
			t.Errorf("write API response: %v", err)
		}
	}
}

// decodeJSONRequest reports malformed fixture requests and writes a 400 response.
func decodeJSONRequest(t *testing.T, w http.ResponseWriter, r *http.Request, request any) bool {
	t.Helper()
	if err := json.NewDecoder(r.Body).Decode(request); err != nil {
		t.Errorf("decode API request %s %s: %v", r.Method, r.URL.Path, err)
		w.WriteHeader(http.StatusBadRequest)
		return false
	}
	return true
}

// newHTTPTransportWithAPIMux fails on any API request the test did not register.
func newHTTPTransportWithAPIMux(t *testing.T, mux *http.ServeMux) *server.StreamableHTTPServer {
	t.Helper()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})

	renderAPI := httptest.NewServer(mux)
	t.Cleanup(renderAPI.Close)
	apiClient, err := client.NewClientWithResponses(renderAPI.URL + "/v1")
	require.NoError(t, err)
	// use the same constructor as the actual http server
	_, httpTransport := newStreamableHTTPServer(apiClient, session.NewInMemoryStore())
	t.Cleanup(func() { require.NoError(t, httpTransport.Shutdown(t.Context())) })
	return httpTransport
}

func startSelectedWorkspaceSession(
	t *testing.T, mux *http.ServeMux, workspaceID string,
) (*server.StreamableHTTPServer, string) {
	t.Helper()
	mux.HandleFunc("GET /v1/owners/"+workspaceID, jsonReply(t, http.StatusOK, client.Owner{
		Id: workspaceID, Name: "Selected workspace", Type: client.OwnerTypeTeam,
	}))
	httpTransport := newHTTPTransportWithAPIMux(t, mux)
	sessionID := initializeHTTPSession(t, httpTransport)

	selection := callHTTPTool(t, httpTransport, sessionID, "select_workspace",
		map[string]any{"ownerID": workspaceID})
	require.False(t, selection.IsError, "%+v", selection.Content)
	return httpTransport, sessionID
}

func toolResultText(t *testing.T, result mcp.CallToolResult) string {
	t.Helper()
	require.Len(t, result.Content, 1)
	content, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	return content.Text
}

// initializeHTTPSession performs the MCP handshake and returns the ID clients
// send on subsequent HTTP requests.
func initializeHTTPSession(t *testing.T, handler http.Handler) string {
	t.Helper()
	rec := postMCP(t, handler, "", string(mcp.MethodInitialize), mcp.InitializeParams{
		ProtocolVersion: mcp.ProtocolVersion20250326,
		Capabilities:    mcp.ClientCapabilities{},
		ClientInfo:      mcp.Implementation{Name: "test", Version: "1"},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	sessionID := rec.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)
	return sessionID
}

// callHTTPTool checks transport and JSON-RPC success. The caller checks the
// tool result, which may report an error even when the request succeeds.
func callHTTPTool(t *testing.T, handler http.Handler, sessionID, toolName string, arguments map[string]any) mcp.CallToolResult {
	t.Helper()
	rec := postMCP(t, handler, sessionID, string(mcp.MethodToolsCall), mcp.CallToolParams{
		Name:      toolName,
		Arguments: arguments,
	})
	require.Equal(t, http.StatusOK, rec.Code)
	var response struct {
		Result *mcp.CallToolResult
		Error  *mcp.JSONRPCErrorDetails
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.Nil(t, response.Error)
	require.NotNil(t, response.Result)
	return *response.Result
}

func postMCP(t *testing.T, handler http.Handler, sessionID, method string, params any) *httptest.ResponseRecorder {
	t.Helper()
	return postMCPAs(t, handler, "", sessionID, method, params)
}

// postMCPAs is postMCP with an Authorization header, when token is set.
func postMCPAs(t *testing.T, handler http.Handler, token, sessionID, method string, params any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(mcp.JSONRPCRequest{
		JSONRPC: mcp.JSONRPC_VERSION,
		ID:      mcp.NewRequestId(1),
		Method:  method,
		Params:  params,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req = req.WithContext(logging.ContextWithDefaultLogger(req.Context()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", sessionID)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestServerInstructionsAdvertiseFeedbackOnlyWhenEnabled(t *testing.T) {
	initialize := func(t *testing.T, s *server.MCPServer) *mcp.InitializeResult {
		t.Helper()
		c, err := mcpclient.NewInProcessClient(s)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		require.NoError(t, c.Start(t.Context()))
		request := mcp.InitializeRequest{}
		request.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		request.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1"}
		result, err := c.Initialize(t.Context(), request)
		require.NoError(t, err)
		return result
	}

	t.Run("disabled", func(t *testing.T) {
		result := initialize(t, newMCPServer(nil))
		assert.Contains(t, result.Instructions, "create_workflow")
		assert.Contains(t, result.Instructions, "create_web_service")
		assert.Contains(t, result.Instructions, "create_cron_job")
		assert.NotContains(t, result.Instructions, feedback.ToolName)
	})

	t.Run("enabled", func(t *testing.T) {
		result := initialize(t, newMCPServer(nil, withInstructions(feedback.ServerInstructions)))
		assert.Contains(t, result.Instructions, "create_workflow")
		assert.Contains(t, result.Instructions, feedback.ToolName)
	})

	t.Run("enabled with workflows-feedback experiment", func(t *testing.T) {
		t.Setenv(feedback.WebhookURLEnvKey, "https://hooks.slack.com/services/x")
		t.Setenv(featuresEnabledEnv, featureWorkflowsFeedback)
		fb, err := feedback.FromEnv(nil, "", nil, feedbackOptions())
		require.NoError(t, err)
		result := initialize(t, newMCPServer(nil, withInstructions(fb.Instructions)))
		assert.Contains(t, result.Instructions, "create_workflow")
		assert.Contains(t, result.Instructions, feedback.ToolName)
		assert.Contains(t, result.Instructions, "decide against using Render Workflows")
	})

	t.Run("stdio includes resource instructions", func(t *testing.T) {
		mcpServer, _ := newStdioServer(nil)
		result := initialize(t, mcpServer)
		assert.Contains(t, result.Instructions, "create_workflow")
		assert.NotContains(t, result.Instructions, feedback.ToolName)
	})
}

type feedbackNotifier struct {
	mu  sync.Mutex
	got []feedback.Feedback
}

func (n *feedbackNotifier) Notify(_ context.Context, fb feedback.Feedback) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.got = append(n.got, fb)
	return nil
}

func (n *feedbackNotifier) last(t *testing.T) feedback.Feedback {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	require.NotEmpty(t, n.got)
	return n.got[len(n.got)-1]
}

// feedbackAPI accepts any credential as user usr-1, who can read workspace
// tea-mine only.
type feedbackAPI struct{}

func (feedbackAPI) GetUserWithResponse(context.Context, ...client.RequestEditorFn) (*client.GetUserResponse, error) {
	return &client.GetUserResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		JSON200:      &client.User{Id: "usr-1"},
	}, nil
}

func (feedbackAPI) RetrieveOwnerWithResponse(_ context.Context, ownerID string, _ ...client.RequestEditorFn) (*client.RetrieveOwnerResponse, error) {
	if ownerID != "tea-mine" {
		return &client.RetrieveOwnerResponse{HTTPResponse: &http.Response{StatusCode: http.StatusNotFound}}, nil
	}
	return &client.RetrieveOwnerResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		JSON200:      &client.Owner{Id: ownerID},
	}, nil
}

// The server accepts any well-formed session ID from a client, so feedback
// must report a session, and the workspace stored in it, only to the
// credential that initialized it.
func TestFeedbackReportsSessionOnlyToTheCredentialThatCreatedIt(t *testing.T) {
	notifier := &feedbackNotifier{}
	fb := feedback.New(feedback.Deps{
		Notifier: notifier,
		API:      feedbackAPI{},
		Sessions: feedback.NewMemorySessionBinder(),
	})
	store := session.NewInMemoryStore()
	mcpServer, handler := newStreamableHTTPServer(nil, store,
		withServerOptions(server.WithInstructions(fb.Instructions)), withHooks(fb.AddHooks))
	mcpServer.AddTools(fb.Tools...)

	initialize := func(token string) string {
		rec := postMCPAs(t, handler, token, "", string(mcp.MethodInitialize), mcp.InitializeParams{
			ProtocolVersion: mcp.ProtocolVersion20250326,
			ClientInfo:      mcp.Implementation{Name: "test", Version: "1"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Header().Get("Mcp-Session-Id")
	}
	submit := func(token, sessionID string) feedback.Metadata {
		rec := postMCPAs(t, handler, token, sessionID, string(mcp.MethodToolsCall), mcp.CallToolParams{
			Name:      feedback.ToolName,
			Arguments: map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "your feedback was sent")
		return notifier.last(t).Metadata
	}
	setWorkspace := func(sessionID, workspaceID string) {
		s, err := store.Get(t.Context(), sessionID)
		require.NoError(t, err)
		require.NoError(t, s.SetWorkspace(t.Context(), workspaceID))
	}

	sessionID := initialize("rnd_alice")
	require.NotEmpty(t, sessionID)

	t.Run("creator sees session and readable workspace", func(t *testing.T) {
		setWorkspace(sessionID, "tea-mine")
		md := submit("rnd_alice", sessionID)
		assert.Equal(t, "usr-1", md.UserID)
		assert.Equal(t, sessionID, md.SessionID)
		assert.Equal(t, "tea-mine", md.WorkspaceID)
	})

	t.Run("workspace the caller cannot read is left out", func(t *testing.T) {
		setWorkspace(sessionID, "tea-someone-else")
		md := submit("rnd_alice", sessionID)
		assert.Equal(t, sessionID, md.SessionID)
		assert.Empty(t, md.WorkspaceID)
	})

	t.Run("another credential cannot claim the session", func(t *testing.T) {
		setWorkspace(sessionID, "tea-mine")
		md := submit("rnd_mallory", sessionID)
		assert.Empty(t, md.SessionID)
		assert.Empty(t, md.WorkspaceID)
	})

	t.Run("a session ID the server never issued is left out", func(t *testing.T) {
		md := submit("rnd_alice", "mcp-session-00000000-0000-4000-8000-000000000000")
		assert.Empty(t, md.SessionID)
	})
}

// The hosted server runs several instances that share session bindings
// through Redis but not mcp-go's in-memory sessions. Feedback sent to an
// instance that did not handle initialize still names the client.
func TestFeedbackReportsClientInfoFromAnotherInstance(t *testing.T) {
	notifier := &feedbackNotifier{}
	sessions := feedback.NewMemorySessionBinder()
	store := session.NewInMemoryStore()
	newInstance := func() http.Handler {
		fb := feedback.New(feedback.Deps{Notifier: notifier, API: feedbackAPI{}, Sessions: sessions})
		mcpServer, handler := newStreamableHTTPServer(nil, store, withHooks(fb.AddHooks))
		mcpServer.AddTools(fb.Tools...)
		return handler
	}
	first, second := newInstance(), newInstance()

	rec := postMCPAs(t, first, "rnd_alice", "", string(mcp.MethodInitialize), mcp.InitializeParams{
		ProtocolVersion: mcp.ProtocolVersion20250326,
		ClientInfo:      mcp.Implementation{Name: "claude-code", Version: "2.1"},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	sessionID := rec.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	rec = postMCPAs(t, second, "rnd_alice", sessionID, string(mcp.MethodToolsCall), mcp.CallToolParams{
		Name:      feedback.ToolName,
		Arguments: map[string]any{"sentiment": "positive", "category": "general", "summary": "worked"},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	md := notifier.last(t).Metadata
	assert.Equal(t, sessionID, md.SessionID)
	assert.Equal(t, "claude-code", md.ClientName)
	assert.Equal(t, "2.1", md.ClientVersion)
}

func TestNewMCPServerRunsExtraHooks(t *testing.T) {
	var ran bool
	s := newMCPServer(nil, withHooks(func(h *server.Hooks) {
		h.AddAfterInitialize(func(context.Context, any, *mcp.InitializeRequest, *mcp.InitializeResult) { ran = true })
	}))
	c, err := mcpclient.NewInProcessClient(s)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	request := mcp.InitializeRequest{}
	// Session-based protocols send initialize; newer ones do not. HTTP only
	// allows session-based protocols.
	request.Params.ProtocolVersion = mcp.ProtocolVersion20250326
	_, err = c.Initialize(t.Context(), request)
	require.NoError(t, err)
	assert.True(t, ran, "extra AfterInitialize hook did not run")
}
