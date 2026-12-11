package workspace_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	blueprintclient "github.com/render-oss/render-mcp-server/pkg/client/blueprints"
	workflowclient "github.com/render-oss/render-mcp-server/pkg/client/workflows"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/logging"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/workspace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScopeToolsUsesExplicitWorkspaceIDAcrossTransportSessions(t *testing.T) {
	redisServer := miniredis.RunT(t)
	redisStore, err := session.NewRedisStore("redis://" + redisServer.Addr())
	require.NoError(t, err)

	tests := []struct {
		name  string
		store session.Store
	}{
		{name: "in-memory", store: session.NewInMemoryStore()},
		{name: "redis", store: redisStore},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const workspaceID = "tea-explicit"

			sessionA := contextWithHTTPSession(t, tt.store, "session-a")
			require.NoError(t, session.FromContext(sessionA).SetWorkspace(sessionA, workspaceID))

			sessionB := contextWithHTTPSession(t, tt.store, "session-b")
			_, err := session.FromContext(sessionB).GetWorkspace(sessionB)
			require.Error(t, err)

			ownerClient := &fakeOwnerClient{
				owners: map[string]*client.Owner{
					workspaceID: {Id: workspaceID, Name: "Explicit workspace"},
				},
			}

			var handledWorkspace string
			baseTool := server.ServerTool{
				Tool: mcp.NewTool("workspace_sensitive_tool"),
				Handler: func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					handledWorkspace, err = session.FromContext(ctx).GetWorkspace(ctx)
					if err != nil {
						return mcp.NewToolResultError(err.Error()), nil
					}
					return mcp.NewToolResultText("ok"), nil
				},
			}

			scopedTool := workspace.ScopeTools(
				workspace.NewResolver(ownerClient),
				workspace.AddWorkspaceIDParam(baseTool)...,
			)[0]
			assert.NotContains(t, baseTool.Tool.InputSchema.Properties, "workspaceId")
			request := toolRequest(map[string]interface{}{"workspaceId": workspaceID})
			result, err := scopedTool.Handler(sessionB, request)

			require.NoError(t, err)
			require.False(t, result.IsError)
			assert.Equal(t, workspaceID, handledWorkspace)
			assert.Equal(t, 1, ownerClient.totalCalls())
		})
	}
}

func TestScopeToolsFallsBackToTransportSessionWorkspace(t *testing.T) {
	const workspaceID = "tea-session"

	store := session.NewInMemoryStore()
	ctx := contextWithHTTPSession(t, store, "session-a")
	require.NoError(t, session.FromContext(ctx).SetWorkspace(ctx, workspaceID))

	ownerClient := &fakeOwnerClient{}
	var handledWorkspace string
	scopedTool := scopedTestTool(
		ownerClient,
		"workspace_sensitive_tool",
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var err error
			handledWorkspace, err = session.FromContext(ctx).GetWorkspace(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("ok"), nil
		},
	)
	result, err := scopedTool.Handler(ctx, toolRequest(nil))

	require.NoError(t, err)
	require.False(t, result.IsError)
	assert.Equal(t, workspaceID, handledWorkspace)
	assert.Equal(t, 0, ownerClient.totalCalls())
}

func TestScopeToolsExplainsHowToRecoverWithoutSessionState(t *testing.T) {
	scopedTool := scopedTestTool(
		&fakeOwnerClient{},
		"workspace_sensitive_tool",
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_, err := session.FromContext(ctx).GetWorkspace(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("ok"), nil
		},
	)
	result, err := scopedTool.Handler(
		contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session"),
		toolRequest(nil),
	)

	require.NoError(t, err)
	require.True(t, result.IsError)
	message := result.Content[0].(mcp.TextContent).Text
	assert.Contains(t, message, "retry")
	assert.Contains(t, message, "original tool")
	assert.Contains(t, message, "workspaceId")
}

func TestScopeToolsUsesSoleWorkspaceWhenNoneSelected(t *testing.T) {
	const workspaceID = "tea-only"

	ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session")
	ownerClient := &fakeOwnerClient{
		owners: map[string]*client.Owner{workspaceID: {Id: workspaceID}},
	}
	var handledWorkspace string
	scopedTool := soleWorkspaceTestTool(ownerClient, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var err error
		handledWorkspace, err = session.FromContext(ctx).GetWorkspace(ctx)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText("ok"), nil
	})

	result, err := scopedTool.Handler(ctx, toolRequest(nil))

	require.NoError(t, err)
	require.False(t, result.IsError)
	assert.Equal(t, workspaceID, handledWorkspace)
	// A limit of 1 would hide a second workspace and silently pick one of them.
	assert.Equal(t, []int{2}, ownerClient.listLimits)
	_, err = session.FromContext(ctx).GetWorkspace(ctx)
	assert.ErrorIs(t, err, config.ErrNoWorkspace)
}

func TestScopeToolsRequiresWorkspaceChoiceWithoutSoleWorkspace(t *testing.T) {
	tests := []struct {
		name        string
		ownerClient *fakeOwnerClient
		listCalls   int
	}{
		{
			name:        "no workspaces",
			ownerClient: &fakeOwnerClient{owners: map[string]*client.Owner{}},
			listCalls:   1,
		},
		{
			name: "two workspaces",
			ownerClient: &fakeOwnerClient{owners: map[string]*client.Owner{
				"tea-a": {Id: "tea-a"},
				"tea-b": {Id: "tea-b"},
			}},
			listCalls: 1,
		},
		{
			name:        "list fails",
			ownerClient: &fakeOwnerClient{listErr: errors.New("boom")},
			listCalls:   1,
		},
		{
			name:        "owner missing from response",
			ownerClient: &fakeOwnerClient{owners: map[string]*client.Owner{"tea-only": nil}},
			listCalls:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scopedTool := soleWorkspaceTestTool(tt.ownerClient, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				_, err := session.FromContext(ctx).GetWorkspace(ctx)
				if err != nil {
					return mcp.NewToolResultError(err.Error()), nil
				}
				return mcp.NewToolResultText("ok"), nil
			})

			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session"),
				toolRequest(nil),
			)

			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.Equal(t, config.ErrNoWorkspace.Error(), result.Content[0].(mcp.TextContent).Text)
			assert.Equal(t, tt.listCalls, tt.ownerClient.totalCalls())
		})
	}
}

func soleWorkspaceTestTool(ownerClient *fakeOwnerClient, handler server.ToolHandlerFunc) server.ServerTool {
	resolver := workspace.NewResolver(ownerClient)
	baseTool := server.ServerTool{Tool: mcp.NewTool("workspace_sensitive_tool"), Handler: handler}
	return workspace.ScopeTools(resolver, workspace.AddWorkspaceIDParam(baseTool)...)[0]
}

func TestScopeToolsRejectsInaccessibleWorkspaceIDBeforeCallingTool(t *testing.T) {
	ownerClient := &fakeOwnerClient{owners: map[string]*client.Owner{}}
	handlerCalled := false
	scopedTool := scopedTestTool(
		ownerClient,
		"destructive_workspace_tool",
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			handlerCalled = true
			return mcp.NewToolResultText("mutated"), nil
		},
	)
	result, err := scopedTool.Handler(
		contextWithHTTPSession(t, session.NewInMemoryStore(), "session-b"),
		toolRequest(map[string]interface{}{"workspaceId": "tea-inaccessible"}),
	)

	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.False(t, handlerCalled)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "tea-inaccessible")
}

func TestScopeToolsRejectsResourcesFromAnotherWorkspaceBeforeCallingTool(t *testing.T) {
	const (
		selectedWorkspaceID = "tea-selected"
		otherWorkspaceID    = "tea-other"
	)

	tests := []struct {
		name      string
		parameter string
		resource  string
	}{
		{name: "service tools", parameter: "serviceId", resource: "srv-other"},
		{name: "postgres tools", parameter: "postgresId", resource: "dpg-other"},
		{name: "key value tools", parameter: "keyValueId", resource: "red-other"},
		{name: "blueprint tools", parameter: "blueprintId", resource: "exs-other"},
		{name: "metrics tools", parameter: "resourceId", resource: "srv-other"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownerClient := &fakeOwnerClient{
				services: map[string]*client.Service{
					"srv-other": {Id: "srv-other", OwnerId: otherWorkspaceID},
				},
				postgres: map[string]*client.PostgresDetail{
					"dpg-other": {Id: "dpg-other", Owner: client.Owner{Id: otherWorkspaceID}},
				},
				keyValues: map[string]*client.KeyValueDetail{
					"red-other": {Id: "red-other", Owner: client.Owner{Id: otherWorkspaceID}},
				},
				blueprints: map[string]*blueprintclient.BlueprintDetail{
					"exs-other": {Id: "exs-other", OwnerId: otherWorkspaceID},
				},
			}
			handlerCalled := false
			scopedTool := scopedTestTool(
				ownerClient,
				"workspace_sensitive_tool",
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					handlerCalled = true
					return mcp.NewToolResultText("read resource"), nil
				},
			)
			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "session-b"),
				toolRequest(map[string]interface{}{
					"workspaceId": selectedWorkspaceID,
					tt.parameter:  tt.resource,
				}),
			)

			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.False(t, handlerCalled)
			assert.Contains(t, result.Content[0].(mcp.TextContent).Text, otherWorkspaceID)
			assert.Contains(t, result.Content[0].(mcp.TextContent).Text, selectedWorkspaceID)
		})
	}
}

func TestScopeToolsAllowsResourcesFromExplicitWorkspace(t *testing.T) {
	const workspaceID = "tea-selected"

	ownerClient := &fakeOwnerClient{
		services: map[string]*client.Service{
			"srv-selected": {Id: "srv-selected", OwnerId: workspaceID},
		},
	}
	handlerCalled := false
	scopedTool := scopedTestTool(
		ownerClient,
		"get_service",
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			handlerCalled = true
			return mcp.NewToolResultText("read resource"), nil
		},
	)
	result, err := scopedTool.Handler(
		contextWithHTTPSession(t, session.NewInMemoryStore(), "session-b"),
		toolRequest(map[string]interface{}{
			"workspaceId": workspaceID,
			"serviceId":   "srv-selected",
		}),
	)

	require.NoError(t, err)
	require.False(t, result.IsError)
	assert.True(t, handlerCalled)
	assert.Equal(t, 0, ownerClient.totalCalls(), "resource ownership should avoid a redundant owner lookup")
}

func TestScopeToolsAllowsBlueprintFromExplicitWorkspace(t *testing.T) {
	const workspaceID = "tea-explicit"

	ownerClient := &fakeOwnerClient{
		owners: map[string]*client.Owner{
			workspaceID: {Id: workspaceID, Name: "Explicit workspace"},
		},
		blueprints: map[string]*blueprintclient.BlueprintDetail{
			"exs-draft": {
				Id:        "exs-draft",
				OwnerId:   workspaceID,
				Name:      "my-app",
				Repo:      "https://github.com/example/my-app",
				Branch:    "main",
				Path:      "render.yaml",
				Status:    blueprintclient.StatusCreated,
				Resources: []blueprintclient.ResourceRef{},
			},
		},
	}
	var handledWorkspace string
	scopedTool := scopedTestTool(
		ownerClient,
		"get_blueprint",
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var err error
			handledWorkspace, err = session.FromContext(ctx).GetWorkspace(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("read resource"), nil
		},
	)
	result, err := scopedTool.Handler(
		contextWithHTTPSession(t, session.NewInMemoryStore(), "session-b"),
		toolRequest(map[string]interface{}{
			"workspaceId": workspaceID,
			"blueprintId": "exs-draft",
		}),
	)

	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	assert.Equal(t, workspaceID, handledWorkspace)
	assert.Zero(t, ownerClient.totalCalls(), "resource ownership should avoid a redundant owner lookup")
}

func TestScopeToolsValidatesMetricsResourcesEfficiently(t *testing.T) {
	const workspaceID = "tea-selected"

	tests := []struct {
		name                  string
		resourceID            string
		services              map[string]*client.Service
		postgres              map[string]*client.PostgresDetail
		keyValues             map[string]*client.KeyValueDetail
		expectedResourceCalls int
	}{
		{
			name:       "service",
			resourceID: "srv-selected",
			services: map[string]*client.Service{
				"srv-selected": {Id: "srv-selected", OwnerId: workspaceID},
			},
			expectedResourceCalls: 1,
		},
		{
			name:       "postgres",
			resourceID: "dpg-selected",
			postgres: map[string]*client.PostgresDetail{
				"dpg-selected": {Id: "dpg-selected", Owner: client.Owner{Id: workspaceID}},
			},
			expectedResourceCalls: 1,
		},
		{
			name:       "key value",
			resourceID: "red-selected",
			keyValues: map[string]*client.KeyValueDetail{
				"red-selected": {Id: "red-selected", Owner: client.Owner{Id: workspaceID}},
			},
			expectedResourceCalls: 1,
		},
		{
			name:       "unknown prefix fallback",
			resourceID: "future-selected",
			keyValues: map[string]*client.KeyValueDetail{
				"future-selected": {Id: "future-selected", Owner: client.Owner{Id: workspaceID}},
			},
			expectedResourceCalls: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownerClient := &fakeOwnerClient{
				services:  tt.services,
				postgres:  tt.postgres,
				keyValues: tt.keyValues,
			}
			scopedTool := scopedTestTool(
				ownerClient,
				"get_metrics",
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText("read metrics"), nil
				},
			)
			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "session-b"),
				toolRequest(map[string]interface{}{
					"workspaceId": workspaceID,
					"resourceId":  tt.resourceID,
				}),
			)

			require.NoError(t, err)
			require.False(t, result.IsError)
			assert.Equal(t, tt.expectedResourceCalls, ownerClient.totalResourceCalls())
			assert.Equal(t, 0, ownerClient.totalCalls())
		})
	}
}

func TestScopeToolsKeepsConcurrentWorkspaceContextsIndependent(t *testing.T) {
	ownerClient := &fakeOwnerClient{
		owners: map[string]*client.Owner{
			"tea-a": {Id: "tea-a", Name: "Workspace A"},
			"tea-b": {Id: "tea-b", Name: "Workspace B"},
		},
	}

	results := make(chan string, 2)
	scopedTool := scopedTestTool(
		ownerClient,
		"workspace_sensitive_tool",
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			workspaceID, err := session.FromContext(ctx).GetWorkspace(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			results <- workspaceID
			return mcp.NewToolResultText("ok"), nil
		},
	)

	ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "shared-session")
	var waitGroup sync.WaitGroup
	for _, workspaceID := range []string{"tea-a", "tea-b"} {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			result, err := scopedTool.Handler(ctx, toolRequest(map[string]interface{}{"workspaceId": workspaceID}))
			assert.NoError(t, err)
			assert.False(t, result.IsError)
		}()
	}
	waitGroup.Wait()
	close(results)

	actual := make([]string, 0, 2)
	for workspaceID := range results {
		actual = append(actual, workspaceID)
	}
	assert.ElementsMatch(t, []string{"tea-a", "tea-b"}, actual)
}

func TestScopeToolsDoesNotPersistExplicitWorkspaceToSession(t *testing.T) {
	const workspaceID = "tea-explicit"

	ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a")
	ownerClient := &fakeOwnerClient{
		owners: map[string]*client.Owner{
			workspaceID: {Id: workspaceID, Name: "Explicit workspace"},
		},
	}
	scopedTool := scopedTestTool(
		ownerClient,
		"workspace_sensitive_tool",
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		},
	)
	result, err := scopedTool.Handler(ctx, toolRequest(map[string]interface{}{"workspaceId": workspaceID}))

	require.NoError(t, err)
	require.False(t, result.IsError)
	_, err = session.FromContext(ctx).GetWorkspace(ctx)
	require.Error(t, err, "explicit workspaceId must stay request-scoped, not select a session workspace")
}

func TestScopeToolsExplicitWorkspaceOverridesSessionSelection(t *testing.T) {
	const (
		sessionWorkspaceID  = "tea-session"
		explicitWorkspaceID = "tea-explicit"
	)

	ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a")
	require.NoError(t, session.FromContext(ctx).SetWorkspace(ctx, sessionWorkspaceID))

	ownerClient := &fakeOwnerClient{
		owners: map[string]*client.Owner{
			explicitWorkspaceID: {Id: explicitWorkspaceID, Name: "Explicit workspace"},
		},
	}
	var handledWorkspace string
	scopedTool := scopedTestTool(
		ownerClient,
		"workspace_sensitive_tool",
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var err error
			handledWorkspace, err = session.FromContext(ctx).GetWorkspace(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("ok"), nil
		},
	)
	result, err := scopedTool.Handler(ctx, toolRequest(map[string]interface{}{"workspaceId": explicitWorkspaceID}))

	require.NoError(t, err)
	require.False(t, result.IsError)
	assert.Equal(t, explicitWorkspaceID, handledWorkspace,
		"explicit workspaceId must win over the session selection")

	persisted, err := session.FromContext(ctx).GetWorkspace(ctx)
	require.NoError(t, err)
	assert.Equal(t, sessionWorkspaceID, persisted,
		"session selection must survive a call with an explicit workspaceId")
}

func TestScopeToolsRejectsInvalidWorkspaceIDParameter(t *testing.T) {
	tests := []struct {
		name        string
		workspaceID interface{}
	}{
		{name: "empty string", workspaceID: ""},
		{name: "wrong type", workspaceID: 123},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownerClient := &fakeOwnerClient{}
			handlerCalled := false
			scopedTool := scopedTestTool(
				ownerClient,
				"workspace_sensitive_tool",
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					handlerCalled = true
					return mcp.NewToolResultText("ok"), nil
				},
			)
			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
				toolRequest(map[string]interface{}{"workspaceId": tt.workspaceID}),
			)

			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.False(t, handlerCalled)
			assert.Equal(t, 0, ownerClient.totalCalls())
		})
	}
}

func TestScopeToolsSurfacesWorkspaceLookupFailure(t *testing.T) {
	ownerClient := &fakeOwnerClient{ownerErr: assert.AnError}
	handlerCalled := false
	scopedTool := scopedTestTool(
		ownerClient,
		"workspace_sensitive_tool",
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			handlerCalled = true
			return mcp.NewToolResultText("ok"), nil
		},
	)
	result, err := scopedTool.Handler(
		contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
		toolRequest(map[string]interface{}{"workspaceId": "tea-unreachable"}),
	)

	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.False(t, handlerCalled)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "failed to validate workspace tea-unreachable")
}

func TestScopeToolsSurfacesResourceLookupFailures(t *testing.T) {
	tests := []struct {
		name            string
		arguments       map[string]interface{}
		resourceErr     error
		forbidden       map[string]bool
		expectedMessage string
	}{
		{
			name:            "forbidden service names the resource",
			arguments:       map[string]interface{}{"workspaceId": "tea-mine", "serviceId": "srv-foreign"},
			forbidden:       map[string]bool{"srv-foreign": true},
			expectedMessage: "service srv-foreign: forbidden",
		},
		{
			name:            "forbidden postgres names the resource",
			arguments:       map[string]interface{}{"workspaceId": "tea-mine", "postgresId": "dpg-foreign"},
			forbidden:       map[string]bool{"dpg-foreign": true},
			expectedMessage: "postgres dpg-foreign: forbidden",
		},
		{
			name:            "forbidden key value store names the resource",
			arguments:       map[string]interface{}{"workspaceId": "tea-mine", "keyValueId": "red-foreign"},
			forbidden:       map[string]bool{"red-foreign": true},
			expectedMessage: "key value store red-foreign: forbidden",
		},
		{
			name:            "forbidden blueprint names the resource",
			arguments:       map[string]interface{}{"workspaceId": "tea-mine", "blueprintId": "exs-foreign"},
			forbidden:       map[string]bool{"exs-foreign": true},
			expectedMessage: "blueprint exs-foreign: forbidden",
		},
		{
			name:            "blueprint transport error preserves the cause and names the resource",
			arguments:       map[string]interface{}{"workspaceId": "tea-mine", "blueprintId": "exs-flaky"},
			resourceErr:     assert.AnError,
			expectedMessage: "blueprint exs-flaky: " + assert.AnError.Error(),
		},
		{
			name:            "service transport error preserves the cause and names the resource",
			arguments:       map[string]interface{}{"workspaceId": "tea-mine", "serviceId": "srv-flaky"},
			resourceErr:     assert.AnError,
			expectedMessage: "service srv-flaky: " + assert.AnError.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownerClient := &fakeOwnerClient{
				resourceErr: tt.resourceErr,
				forbidden:   tt.forbidden,
			}
			handlerCalled := false
			scopedTool := scopedTestTool(
				ownerClient,
				"workspace_sensitive_tool",
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					handlerCalled = true
					return mcp.NewToolResultText("ok"), nil
				},
			)
			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
				toolRequest(tt.arguments),
			)

			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.False(t, handlerCalled)
			assert.Contains(t, result.Content[0].(mcp.TextContent).Text, tt.expectedMessage)
		})
	}
}

func TestScopeToolsFallsBackToOwnerCheckWhenResourceMissing(t *testing.T) {
	const workspaceID = "tea-valid"

	tests := []struct {
		name      string
		parameter string
		resource  string
	}{
		{name: "service", parameter: "serviceId", resource: "srv-typo"},
		{name: "postgres", parameter: "postgresId", resource: "dpg-typo"},
		{name: "key value", parameter: "keyValueId", resource: "red-typo"},
		{name: "blueprint", parameter: "blueprintId", resource: "exs-typo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownerClient := &fakeOwnerClient{
				owners: map[string]*client.Owner{
					workspaceID: {Id: workspaceID, Name: "Valid workspace"},
				},
			}
			handlerCalled := false
			scopedTool := scopedTestTool(
				ownerClient,
				"workspace_sensitive_tool",
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					handlerCalled = true
					return mcp.NewToolResultText("ok"), nil
				},
			)
			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
				toolRequest(map[string]interface{}{
					"workspaceId": workspaceID,
					tt.parameter:  tt.resource,
				}),
			)

			require.NoError(t, err)
			require.False(t, result.IsError, "a missing resource must fall back to the owner check, not fail in the resolver")
			assert.True(t, handlerCalled)
			assert.Equal(t, 1, ownerClient.totalResourceCalls())
			assert.Equal(t, 1, ownerClient.totalCalls())
		})
	}
}

func TestScopeToolsRejectsMissingMetricsResources(t *testing.T) {
	tests := []struct {
		name                  string
		resourceID            string
		expectedResourceCalls int
	}{
		{name: "known prefix", resourceID: "srv-missing", expectedResourceCalls: 1},
		{name: "known workflow prefix", resourceID: "wfl-missing", expectedResourceCalls: 1},
		{name: "unknown prefix exhausts all lookups", resourceID: "zzz-missing", expectedResourceCalls: 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownerClient := &fakeOwnerClient{}
			handlerCalled := false
			scopedTool := scopedTestTool(
				ownerClient,
				"get_metrics",
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					handlerCalled = true
					return mcp.NewToolResultText("read metrics"), nil
				},
			)
			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
				toolRequest(map[string]interface{}{
					"workspaceId": "tea-valid",
					"resourceId":  tt.resourceID,
				}),
			)

			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.False(t, handlerCalled)
			assert.Contains(t, result.Content[0].(mcp.TextContent).Text,
				"resource "+tt.resourceID+" was not found")
			assert.Equal(t, tt.expectedResourceCalls, ownerClient.totalResourceCalls())
		})
	}
}

func TestScopeToolsSkipsServiceLookupForBlankAndDatastoreIDs(t *testing.T) {
	const workspaceID = "tea-valid"

	for _, serviceID := range []string{"", "   ", "dpg-123456", "red-123456", " dpg-654321 ", "wfl-123456", " wfl-654321 "} {
		t.Run(fmt.Sprintf("%q", serviceID), func(t *testing.T) {
			ownerClient := &fakeOwnerClient{
				owners: map[string]*client.Owner{
					workspaceID: {Id: workspaceID, Name: "Valid workspace"},
				},
			}
			handlerCalled := false
			scopedTool := scopedTestTool(
				ownerClient,
				"suspend_service",
				func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					handlerCalled = true
					return mcp.NewToolResultText("ok"), nil
				},
			)
			result, err := scopedTool.Handler(
				contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
				toolRequest(map[string]interface{}{
					"workspaceId": workspaceID,
					"serviceId":   serviceID,
				}),
			)

			require.NoError(t, err)
			require.False(t, result.IsError, "%+v", result.Content)
			assert.True(t, handlerCalled)
			assert.Equal(t, 0, ownerClient.totalResourceCalls(), "blank and datastore IDs must not hit the service lookup")
			assert.Equal(t, 1, ownerClient.totalCalls(), "workspace access must still be checked via owner lookup")
		})
	}
}

func TestScopeToolsTrimsServiceIDForWorkspaceCheck(t *testing.T) {
	const (
		selectedWorkspaceID = "tea-selected"
		otherWorkspaceID    = "tea-other"
	)

	ownerClient := &fakeOwnerClient{
		owners: map[string]*client.Owner{
			selectedWorkspaceID: {Id: selectedWorkspaceID, Name: "Selected workspace"},
		},
		services: map[string]*client.Service{
			"srv-mine":  {Id: "srv-mine", OwnerId: selectedWorkspaceID},
			"srv-other": {Id: "srv-other", OwnerId: otherWorkspaceID},
		},
	}

	t.Run("matching workspace avoids fallback owner lookup", func(t *testing.T) {
		handlerCalled := false
		scopedTool := scopedTestTool(
			ownerClient,
			"suspend_service",
			func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				handlerCalled = true
				return mcp.NewToolResultText("ok"), nil
			},
		)
		result, err := scopedTool.Handler(
			contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
			toolRequest(map[string]interface{}{
				"workspaceId": selectedWorkspaceID,
				"serviceId":   " srv-mine\n",
			}),
		)

		require.NoError(t, err)
		require.False(t, result.IsError, "%+v", result.Content)
		assert.True(t, handlerCalled)
		assert.Zero(t, ownerClient.totalCalls())
	})

	t.Run("foreign workspace is rejected before calling tool", func(t *testing.T) {
		handlerCalled := false
		scopedTool := scopedTestTool(
			ownerClient,
			"suspend_service",
			func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				handlerCalled = true
				return mcp.NewToolResultText("ok"), nil
			},
		)
		result, err := scopedTool.Handler(
			contextWithHTTPSession(t, session.NewInMemoryStore(), "session-a"),
			toolRequest(map[string]interface{}{
				"workspaceId": selectedWorkspaceID,
				"serviceId":   " srv-other ",
			}),
		)

		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.False(t, handlerCalled)
		assert.Contains(t, result.Content[0].(mcp.TextContent).Text, otherWorkspaceID)
	})
}

func contextWithHTTPSession(t *testing.T, store session.Store, sessionID string) context.Context {
	t.Helper()

	ctx := (&server.MCPServer{}).WithContext(logging.ContextWithDefaultLogger(context.Background()), fakeMCPSession{sessionID: sessionID})
	return session.ContextWithHTTPSession(store)(ctx, nil)
}

func toolRequest(arguments map[string]interface{}) mcp.CallToolRequest {
	request := mcp.CallToolRequest{}
	request.Params.Arguments = arguments
	return request
}

func scopedTestTool(
	ownerClient *fakeOwnerClient,
	name string,
	handler server.ToolHandlerFunc,
) server.ServerTool {
	baseTool := server.ServerTool{
		Tool:    mcp.NewTool(name),
		Handler: handler,
	}
	return workspace.ScopeTools(
		workspace.NewResolver(ownerClient),
		workspace.AddWorkspaceIDParam(baseTool)...,
	)[0]
}

type fakeOwnerClient struct {
	mu            sync.Mutex
	owners        map[string]*client.Owner
	services      map[string]*client.Service
	postgres      map[string]*client.PostgresDetail
	keyValues     map[string]*client.KeyValueDetail
	blueprints    map[string]*blueprintclient.BlueprintDetail
	workflows     map[string]*workflowclient.Workflow
	ownerErr      error
	listErr       error
	listLimits    []int
	resourceErr   error
	forbidden     map[string]bool
	calls         int
	resourceCalls int
}

func (f *fakeOwnerClient) ListOwnersWithResponse(
	_ context.Context,
	params *client.ListOwnersParams,
	_ ...client.RequestEditorFn,
) (*client.ListOwnersResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	f.listLimits = append(f.listLimits, *params.Limit)

	if f.listErr != nil {
		return nil, f.listErr
	}
	owners := []client.OwnerWithCursor{}
	for _, owner := range f.owners {
		owners = append(owners, client.OwnerWithCursor{Owner: owner})
	}
	return &client.ListOwnersResponse{
		JSON200:      &owners,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil
}

func (f *fakeOwnerClient) RetrieveOwnerWithResponse(
	_ context.Context,
	workspaceID string,
	_ ...client.RequestEditorFn,
) (*client.RetrieveOwnerResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++

	if f.ownerErr != nil {
		return nil, f.ownerErr
	}
	owner, ok := f.owners[workspaceID]
	if !ok {
		return &client.RetrieveOwnerResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusNotFound},
		}, nil
	}
	return &client.RetrieveOwnerResponse{
		JSON200:      owner,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil
}

func (f *fakeOwnerClient) RetrieveServiceWithResponse(
	_ context.Context,
	serviceID string,
	_ ...client.RequestEditorFn,
) (*client.RetrieveServiceResponse, error) {
	f.recordResourceCall()
	if f.resourceErr != nil {
		return nil, f.resourceErr
	}
	if f.forbidden[serviceID] {
		return &client.RetrieveServiceResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusForbidden},
		}, nil
	}
	service, ok := f.services[serviceID]
	if !ok {
		return &client.RetrieveServiceResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusNotFound},
		}, nil
	}
	return &client.RetrieveServiceResponse{
		JSON200:      service,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil
}

func (f *fakeOwnerClient) RetrievePostgresWithResponse(
	_ context.Context,
	postgresID string,
	_ ...client.RequestEditorFn,
) (*client.RetrievePostgresResponse, error) {
	f.recordResourceCall()
	if f.resourceErr != nil {
		return nil, f.resourceErr
	}
	if f.forbidden[postgresID] {
		return &client.RetrievePostgresResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusForbidden},
		}, nil
	}
	postgres, ok := f.postgres[postgresID]
	if !ok {
		return &client.RetrievePostgresResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusNotFound},
		}, nil
	}
	return &client.RetrievePostgresResponse{
		JSON200:      postgres,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil
}

func (f *fakeOwnerClient) RetrieveKeyValueWithResponse(
	_ context.Context,
	keyValueID string,
	_ ...client.RequestEditorFn,
) (*client.RetrieveKeyValueResponse, error) {
	f.recordResourceCall()
	if f.resourceErr != nil {
		return nil, f.resourceErr
	}
	if f.forbidden[keyValueID] {
		return &client.RetrieveKeyValueResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusForbidden},
		}, nil
	}
	keyValue, ok := f.keyValues[keyValueID]
	if !ok {
		return &client.RetrieveKeyValueResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusNotFound},
		}, nil
	}
	return &client.RetrieveKeyValueResponse{
		JSON200:      keyValue,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil
}

func (f *fakeOwnerClient) RetrieveBlueprintWithResponse(
	_ context.Context,
	blueprintID string,
	_ ...client.RequestEditorFn,
) (*client.RetrieveBlueprintResponse, error) {
	f.recordResourceCall()
	if f.resourceErr != nil {
		return nil, f.resourceErr
	}
	if f.forbidden[blueprintID] {
		return &client.RetrieveBlueprintResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusForbidden},
		}, nil
	}
	blueprint, ok := f.blueprints[blueprintID]
	if !ok {
		return &client.RetrieveBlueprintResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusNotFound},
		}, nil
	}
	return &client.RetrieveBlueprintResponse{
		JSON200:      blueprint,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil
}

func (f *fakeOwnerClient) GetWorkflowWithResponse(
	_ context.Context,
	workflowID string,
	_ ...client.RequestEditorFn,
) (*client.GetWorkflowResponse, error) {
	f.recordResourceCall()
	if f.resourceErr != nil {
		return nil, f.resourceErr
	}
	if f.forbidden[workflowID] {
		return &client.GetWorkflowResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusForbidden},
		}, nil
	}
	wf, ok := f.workflows[workflowID]
	if !ok {
		return &client.GetWorkflowResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusNotFound},
		}, nil
	}
	return &client.GetWorkflowResponse{
		JSON200:      wf,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil
}

func (f *fakeOwnerClient) totalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

func (f *fakeOwnerClient) recordResourceCall() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.resourceCalls++
}

func (f *fakeOwnerClient) totalResourceCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.resourceCalls
}

type fakeMCPSession struct {
	sessionID string
}

func (f fakeMCPSession) SessionID() string {
	return f.sessionID
}

func (fakeMCPSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return nil
}

func (fakeMCPSession) Initialize() {}

func (fakeMCPSession) Initialized() bool {
	return true
}

func TestScopeToolsUsesNamedResourceWorkspaceWhenNoneSelected(t *testing.T) {
	ownerClient := &fakeOwnerClient{
		services: map[string]*client.Service{"srv-a": {OwnerId: "tea-a"}, "crn-a": {OwnerId: "tea-a"}},
		postgres: map[string]*client.PostgresDetail{
			"dpg-a": {Owner: client.Owner{Id: "tea-a"}},
			"dpg-b": {Owner: client.Owner{Id: "tea-b"}},
		},
		workflows: map[string]*workflowclient.Workflow{
			"wfl-a": {Id: "wfl-a", OwnerId: "tea-a"},
			"wfl-b": {Id: "wfl-b", OwnerId: "tea-b"},
		},
	}
	tests := []struct {
		name      string
		args      map[string]interface{}
		workspace string
	}{
		{name: "serviceId", args: map[string]interface{}{"serviceId": "srv-a"}, workspace: "tea-a"},
		{name: "workflowId", args: map[string]interface{}{"workflowId": "wfl-a"}, workspace: "tea-a"},
		{name: "metrics resourceId", args: map[string]interface{}{"resourceId": "dpg-b"}, workspace: "tea-b"},
		{name: "workflow metrics resourceId", args: map[string]interface{}{"resourceId": "wfl-b"}, workspace: "tea-b"},
		{name: "logs resources in one workspace", args: map[string]interface{}{"resource": []interface{}{"dpg-a", "srv-a"}}, workspace: "tea-a"},
		{name: "workflow and service in logs resources", args: map[string]interface{}{"resource": []interface{}{"srv-a", "wfl-a"}}, workspace: "tea-a"},
		{name: "cron job metrics resourceId", args: map[string]interface{}{"resourceId": "crn-a"}, workspace: "tea-a"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session")
			result, handledWorkspace := callResourceWorkspaceTool(t, ownerClient, true, true, ctx, tt.args)

			require.False(t, result.IsError)
			assert.Equal(t, tt.workspace, handledWorkspace)
			_, err := session.FromContext(ctx).GetWorkspace(ctx)
			assert.ErrorIs(t, err, config.ErrNoWorkspace)
		})
	}
}

func TestScopeToolsRefusesAmbiguousResourceWorkspace(t *testing.T) {
	tests := []struct {
		name     string
		enabled  bool
		selected string
		args     map[string]interface{}
		wantErr  string
		lookups  int
		write    bool
	}{
		{name: "write tool", enabled: true, write: true, args: map[string]interface{}{"serviceId": "srv-a"}, wantErr: "no workspace selected"},
		{name: "workflow write tool", enabled: true, write: true, args: map[string]interface{}{"workflowId": "wfl-a"}, wantErr: "no workspace selected"},
		{name: "feature disabled", args: map[string]interface{}{"serviceId": "srv-a"}, wantErr: "no workspace selected"},
		{name: "resource missing", enabled: true, args: map[string]interface{}{"serviceId": "srv-missing"}, wantErr: "srv-missing was not found", lookups: 1},
		{name: "workflow missing", enabled: true, args: map[string]interface{}{"workflowId": "wfl-missing"}, wantErr: "wfl-missing was not found", lookups: 1},
		{name: "no resource named", enabled: true, wantErr: "no workspace selected"},
		{name: "resource forbidden", enabled: true, args: map[string]interface{}{"serviceId": "srv-forbidden"}, wantErr: "could not look up srv-forbidden", lookups: 1},
		{name: "unknown resource prefix after service in logs resources", enabled: true, args: map[string]interface{}{"resource": []interface{}{"srv-a", "xyz-a"}}, wantErr: "no workspace selected"},
		{name: "logs resources in two workspaces", enabled: true, args: map[string]interface{}{"resource": []interface{}{"srv-a", "dpg-b"}}, wantErr: "srv-a is in tea-a, but dpg-b is in tea-b", lookups: 2},
		{name: "workflow and service in two workspaces", enabled: true, args: map[string]interface{}{"resource": []interface{}{"srv-a", "wfl-b"}}, wantErr: "srv-a is in tea-a, but wfl-b is in tea-b", lookups: 2},
		{name: "datastore ID as serviceId", enabled: true, args: map[string]interface{}{"serviceId": "dpg-b"}, wantErr: "no workspace selected"},
		{name: "workflow ID as serviceId", enabled: true, args: map[string]interface{}{"serviceId": "wfl-b"}, wantErr: "no workspace selected"},
		{name: "unknown metrics resource format", enabled: true, args: map[string]interface{}{"resourceId": "xyz-a"}, wantErr: "no workspace selected"},
		{
			name:    "too many logs resources",
			enabled: true,
			args: map[string]interface{}{"resource": []interface{}{
				"srv-a", "srv-a", "srv-a", "srv-a", "srv-a", "srv-a", "srv-a", "srv-a", "srv-a", "srv-a", "srv-a",
			}},
			wantErr: "names 11 resources",
		},
		{
			name:     "session workspace differs",
			enabled:  true,
			selected: "tea-session",
			args:     map[string]interface{}{"serviceId": "srv-a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownerClient := &fakeOwnerClient{
				services:  map[string]*client.Service{"srv-a": {OwnerId: "tea-a"}},
				postgres:  map[string]*client.PostgresDetail{"dpg-b": {Owner: client.Owner{Id: "tea-b"}}},
				workflows: map[string]*workflowclient.Workflow{"wfl-a": {Id: "wfl-a", OwnerId: "tea-a"}, "wfl-b": {Id: "wfl-b", OwnerId: "tea-b"}},
				forbidden: map[string]bool{"srv-forbidden": true},
			}
			ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session")
			if tt.selected != "" {
				require.NoError(t, session.FromContext(ctx).SetWorkspace(ctx, tt.selected))
			}
			result, handledWorkspace := callResourceWorkspaceTool(t, ownerClient, tt.enabled, !tt.write, ctx, tt.args)

			if tt.wantErr != "" {
				require.True(t, result.IsError)
				assert.Equal(t, tt.lookups, ownerClient.totalResourceCalls())
				assert.Contains(t, result.Content[0].(mcp.TextContent).Text, tt.wantErr)
				return
			}
			assert.Equal(t, tt.selected, handledWorkspace)
			assert.Equal(t, 0, ownerClient.totalResourceCalls())
		})
	}
}

func callResourceWorkspaceTool(
	t *testing.T,
	ownerClient *fakeOwnerClient,
	enabled bool,
	readOnly bool,
	ctx context.Context,
	args map[string]interface{},
) (*mcp.CallToolResult, string) {
	t.Helper()
	resolver := workspace.NewResolver(ownerClient)
	resolver.UseResourceWorkspace = enabled
	var handledWorkspace string
	baseTool := server.ServerTool{
		Tool: mcp.NewTool("workspace_sensitive_tool", mcp.WithReadOnlyHintAnnotation(readOnly)),
		Handler: func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var err error
			handledWorkspace, err = session.FromContext(ctx).GetWorkspace(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("ok"), nil
		},
	}
	scopedTool := workspace.ScopeTools(resolver, workspace.AddWorkspaceIDParam(baseTool)...)[0]
	result, err := scopedTool.Handler(ctx, toolRequest(args))
	require.NoError(t, err)
	return result, handledWorkspace
}

// A wrong resource ID fails even when the credential's only workspace would
// otherwise be used, so the agent learns it passed a bad ID.
func TestScopeToolsRefusesMissingResourceBeforeSoleWorkspace(t *testing.T) {
	ownerClient := &fakeOwnerClient{owners: map[string]*client.Owner{"tea-only": {Id: "tea-only"}}}
	ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session")

	result, _ := callResourceWorkspaceTool(t, ownerClient, true, true, ctx,
		map[string]interface{}{"serviceId": "srv-missing"})

	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "srv-missing was not found")
}

func TestScopeToolsValidatesExplicitWorkspaceAgainstWorkflowOwner(t *testing.T) {
	ownerClient := &fakeOwnerClient{
		workflows: map[string]*workflowclient.Workflow{
			"wfl-a": {Id: "wfl-a", OwnerId: "tea-a"},
		},
	}
	ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session")

	result, handledWorkspace := callResourceWorkspaceTool(t, ownerClient, false, true, ctx,
		map[string]interface{}{"workspaceId": "tea-a", "workflowId": "wfl-a"})
	require.False(t, result.IsError)
	assert.Equal(t, "tea-a", handledWorkspace)
	assert.Equal(t, 0, ownerClient.totalCalls(), "workflow lookup should avoid redundant RetrieveOwner")
	assert.Equal(t, 1, ownerClient.totalResourceCalls())

	result, _ = callResourceWorkspaceTool(t, ownerClient, false, true, ctx,
		map[string]interface{}{"workspaceId": "tea-b", "workflowId": "wfl-a"})
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "tea-b")
}

func TestResolverUsesWorkflowClientOverride(t *testing.T) {
	mainClient := &fakeOwnerClient{}
	workflowClient := &fakeOwnerClient{
		workflows: map[string]*workflowclient.Workflow{
			"wfl-a": {Id: "wfl-a", OwnerId: "tea-a"},
		},
	}
	resolver := workspace.NewResolver(mainClient)
	resolver.WorkflowClient = workflowClient
	resolver.UseResourceWorkspace = true

	ctx := contextWithHTTPSession(t, session.NewInMemoryStore(), "fresh-session")
	resolvedCtx, err := resolver.Resolve(ctx, toolRequest(map[string]interface{}{"workflowId": "wfl-a"}), true)
	require.NoError(t, err)
	ws, err := session.FromContext(resolvedCtx).GetWorkspace(resolvedCtx)
	require.NoError(t, err)
	assert.Equal(t, "tea-a", ws)
	assert.Equal(t, 0, mainClient.totalResourceCalls())
	assert.Equal(t, 1, workflowClient.totalResourceCalls())
}

// A session store failure is not "no workspace selected": the resolver fails
// the call instead of inferring or guessing a workspace.
func TestScopeToolsFailsOnSessionStoreErrors(t *testing.T) {
	redisServer := miniredis.RunT(t)
	store, err := session.NewRedisStore("redis://" + redisServer.Addr() + "?max_retries=-1&dial_timeout=100ms")
	require.NoError(t, err)
	ctx := contextWithHTTPSession(t, store, "session-a")
	redisServer.Close()
	ownerClient := &fakeOwnerClient{
		owners:   map[string]*client.Owner{"tea-a": {Id: "tea-a"}},
		services: map[string]*client.Service{"srv-a": {OwnerId: "tea-a"}},
	}

	result, _ := callResourceWorkspaceTool(t, ownerClient, true, true, ctx,
		map[string]interface{}{"serviceId": "srv-a"})

	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "could not read the session's selected workspace")
	assert.Equal(t, 0, ownerClient.totalCalls()+ownerClient.totalResourceCalls())
}
