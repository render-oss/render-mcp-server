package project

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/fakes"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListProjectsTool(t *testing.T) {
	ownerId := "tea-123456"
	createdAt := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 4, 2, 8, 30, 0, 0, time.UTC)
	owner := client.Owner{Id: ownerId, Name: "Acme", Email: "billing@acme.example", Type: client.OwnerTypeTeam}

	fakeClient := &fakes.FakeProjectRepoClient{}
	fakeClient.ListProjectsWithResponseReturns(&client.ListProjectsResponse{
		JSON200: &[]client.ProjectWithCursor{
			{Cursor: "cursor-1", Project: client.Project{
				Id:             "prj-1",
				Name:           "storefront",
				Owner:          owner,
				EnvironmentIds: []string{"evm-prod", "evm-staging"},
				CreatedAt:      createdAt,
				UpdatedAt:      updatedAt,
			}},
			{Cursor: "cursor-2", Project: client.Project{
				Id:             "prj-2",
				Name:           "internal-tools",
				Owner:          owner,
				EnvironmentIds: []string{},
				CreatedAt:      createdAt,
				UpdatedAt:      updatedAt,
			}},
		},
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)

	tool := listProjects(NewRepo(fakeClient))
	result, err := tool.Handler(createTestContext(t, ownerId), mcp.CallToolRequest{})

	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.IsError, "%+v", result.Content)

	// The list must be scoped to the session's workspace: without ownerId the
	// API returns projects from every workspace the credential can access.
	require.Equal(t, 1, fakeClient.ListProjectsWithResponseCallCount())
	_, params, _ := fakeClient.ListProjectsWithResponseArgsForCall(0)
	require.NotNil(t, params.OwnerId)
	assert.Equal(t, []string{ownerId}, *params.OwnerId)
	require.NotNil(t, params.Limit)
	assert.Equal(t, listPageSize, *params.Limit)
	assert.Nil(t, params.Cursor)

	// Everything fit, so there is no continuation message.
	require.Len(t, result.Content, 1)
	assert.JSONEq(t, `[
		{
			"id": "prj-1",
			"name": "storefront",
			"ownerId": "tea-123456",
			"environmentIds": ["evm-prod", "evm-staging"],
			"createdAt": "2026-03-01T12:00:00Z",
			"updatedAt": "2026-04-02T08:30:00Z"
		},
		{
			"id": "prj-2",
			"name": "internal-tools",
			"ownerId": "tea-123456",
			"environmentIds": [],
			"createdAt": "2026-03-01T12:00:00Z",
			"updatedAt": "2026-04-02T08:30:00Z"
		}
	]`, textContent(t, result))
}

// More projects than one API page holds, but still within the byte budget,
// come back in one call: the second API page is requested from the last
// cursor of the first.
func TestListProjectsToolFollowsAPIPages(t *testing.T) {
	fakeClient, calls := newPagingFakeClient(t, makeProjects(listPageSize+1, ""))

	tool := listProjects(NewRepo(fakeClient))
	result, err := tool.Handler(createTestContext(t, "tea-123456"), mcp.CallToolRequest{})

	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	assert.Equal(t, []string{"", "cursor-99"}, *calls)
	require.Len(t, result.Content, 1)

	var projects []projectSummary
	require.NoError(t, json.Unmarshal([]byte(textContent(t, result)), &projects))
	require.Len(t, projects, listPageSize+1)
	assert.Equal(t, "prj-0", projects[0].Id)
	assert.Equal(t, "prj-100", projects[listPageSize].Id)
}

// The workspace is read once per call. If the session's workspace changes
// while a call is paging, every page must still come from the workspace the
// call started with; otherwise one response mixes two workspaces.
func TestListProjectsToolKeepsWorkspaceAcrossAPIPages(t *testing.T) {
	all := makeProjects(listPageSize+1, "")
	ctx := createTestContext(t, "tea-first")

	var ownerIDs []string
	fakeClient := &fakes.FakeProjectRepoClient{}
	fakeClient.ListProjectsWithResponseCalls(func(
		callCtx context.Context, params *client.ListProjectsParams, _ ...client.RequestEditorFn,
	) (*client.ListProjectsResponse, error) {
		require.NotNil(t, params.OwnerId)
		ownerIDs = append(ownerIDs, (*params.OwnerId)...)

		page := all[listPageSize:]
		if params.Cursor == nil {
			page = all[:listPageSize]
			// Another request selects a different workspace mid-call.
			require.NoError(t, session.FromContext(callCtx).SetWorkspace(callCtx, "tea-second"))
		}
		return &client.ListProjectsResponse{
			JSON200:      &page,
			HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		}, nil
	})

	tool := listProjects(NewRepo(fakeClient))
	result, err := tool.Handler(ctx, mcp.CallToolRequest{})

	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	assert.Equal(t, []string{"tea-first", "tea-first"}, ownerIDs)
}

// A workspace whose projects exceed the byte budget is returned over several
// calls. Each response stays within the budget, and following the cursors
// yields every project exactly once, in order.
func TestListProjectsToolBoundsResponseAndContinuesFromCursor(t *testing.T) {
	// About 1 KB per project, so 250 projects are roughly eight times the budget.
	all := makeProjects(250, strings.Repeat("n", 1000))
	fakeClient, _ := newPagingFakeClient(t, all)
	tool := listProjects(NewRepo(fakeClient))
	ctx := createTestContext(t, "tea-123456")

	cursorInMessage := regexp.MustCompile(`cursor "([^"]+)"`)

	var seen []string
	cursor := ""
	for calls := 1; ; calls++ {
		require.LessOrEqual(t, calls, len(all), "list_projects did not finish")

		request := mcp.CallToolRequest{}
		if cursor != "" {
			request.Params.Arguments = map[string]any{"cursor": cursor}
		}
		result, err := tool.Handler(ctx, request)
		require.NoError(t, err)
		require.False(t, result.IsError, "%+v", result.Content)

		// The projects and the continuation share one text block, so a
		// consumer that reads only the first block still sees the cursor.
		require.Len(t, result.Content, 1)
		body, message, truncated := strings.Cut(textContent(t, result), "\n\n")
		assert.LessOrEqual(t, len(body), maxListProjectsBytes)

		var projects []projectSummary
		require.NoError(t, json.Unmarshal([]byte(body), &projects))
		require.NotEmpty(t, projects)
		for _, project := range projects {
			seen = append(seen, project.Id)
		}

		if !truncated {
			break
		}
		assert.Contains(t, message, "list_projects")
		match := cursorInMessage.FindStringSubmatch(message)
		require.NotNil(t, match, "no cursor in %q", message)
		// The cursor must be the one the API issued for the last project shown.
		require.Equal(t, strings.Replace(seen[len(seen)-1], "prj-", "cursor-", 1), match[1])
		cursor = match[1]
	}

	expected := make([]string, 0, len(all))
	for _, item := range all {
		expected = append(expected, item.Project.Id)
	}
	assert.Equal(t, expected, seen)
	assert.Greater(t, fakeClient.ListProjectsWithResponseCallCount(), 3, "expected several bounded calls")
}

func TestCollectProjects(t *testing.T) {
	// JSON size of one project built by makeProjects(n, ""), for n below 10.
	oneSummary, err := json.Marshal(projectSummary{Id: "prj-0"})
	require.NoError(t, err)
	summaryBytes := len(oneSummary)

	tests := []struct {
		name          string
		projects      int
		maxBytes      int
		expectedCount int
		expectedNext  string
	}{
		{name: "everything fits", projects: 3, maxBytes: 1 << 20, expectedCount: 3, expectedNext: ""},
		// "[" + 2 summaries + "," + "]" is exactly the budget.
		{name: "exactly at the budget", projects: 3, maxBytes: 2*summaryBytes + 3, expectedCount: 2, expectedNext: "cursor-1"},
		{name: "one byte short of a second project", projects: 3, maxBytes: 2*summaryBytes + 2, expectedCount: 1, expectedNext: "cursor-0"},
		// A budget smaller than one project still returns one, so a caller
		// following cursors always advances.
		{name: "budget below one project", projects: 3, maxBytes: 1, expectedCount: 1, expectedNext: "cursor-0"},
		{name: "no projects", projects: 0, maxBytes: 1 << 20, expectedCount: 0, expectedNext: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient, _ := newPagingFakeClient(t, makeProjects(tt.projects, ""))

			out, count, next, err := collectProjects(createTestContext(t, "tea-123456"), NewRepo(fakeClient), "", tt.maxBytes)

			require.NoError(t, err)
			assert.Equal(t, tt.expectedCount, count)
			assert.Equal(t, tt.expectedNext, next)
			if tt.expectedCount > 1 {
				assert.LessOrEqual(t, len(out), tt.maxBytes)
			}

			var projects []projectSummary
			require.NoError(t, json.Unmarshal(out, &projects))
			assert.Len(t, projects, tt.expectedCount)
		})
	}
}

func TestListProjectsToolNoProjects(t *testing.T) {
	fakeClient, _ := newPagingFakeClient(t, nil)

	tool := listProjects(NewRepo(fakeClient))
	result, err := tool.Handler(createTestContext(t, "tea-123456"), mcp.CallToolRequest{})

	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	text := textContent(t, result)
	assert.Contains(t, text, "No projects found")
	// Resources can live outside a project, so point at the tools that find them.
	assert.Contains(t, text, "list_services")
}

// A cursor at the end of the list is not the same as an empty workspace.
func TestListProjectsToolNothingAfterCursor(t *testing.T) {
	fakeClient, calls := newPagingFakeClient(t, makeProjects(2, ""))

	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]any{"cursor": "cursor-1"}

	tool := listProjects(NewRepo(fakeClient))
	result, err := tool.Handler(createTestContext(t, "tea-123456"), request)

	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	assert.Equal(t, []string{"cursor-1"}, *calls)
	assert.Equal(t, noMoreProjectsMessage, textContent(t, result))
}

func TestListProjectsToolRejectsNonStringCursor(t *testing.T) {
	fakeClient := &fakes.FakeProjectRepoClient{}

	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]any{"cursor": 42}

	tool := listProjects(NewRepo(fakeClient))
	result, err := tool.Handler(createTestContext(t, "tea-123456"), request)

	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, textContent(t, result), "cursor")
	assert.Equal(t, 0, fakeClient.ListProjectsWithResponseCallCount())
}

func TestListProjectsToolErrors(t *testing.T) {
	tests := []struct {
		name     string
		response *client.ListProjectsResponse
		expected string
	}{
		{
			name: "API error message is passed through",
			response: &client.ListProjectsResponse{
				Body:         []byte(`{"message":"rate limit exceeded"}`),
				HTTPResponse: &http.Response{StatusCode: http.StatusTooManyRequests},
			},
			expected: "rate limit exceeded",
		},
		{
			name: "unauthorized",
			response: &client.ListProjectsResponse{
				Body:         []byte(`{"message":"unauthorized"}`),
				HTTPResponse: &http.Response{StatusCode: http.StatusUnauthorized},
			},
			expected: client.ErrUnauthorized.Error(),
		},
		{
			name: "success status with no parsed body",
			response: &client.ListProjectsResponse{
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			},
			expected: "empty body",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeProjectRepoClient{}
			fakeClient.ListProjectsWithResponseReturns(tt.response, nil)

			tool := listProjects(NewRepo(fakeClient))
			result, err := tool.Handler(createTestContext(t, "tea-123456"), mcp.CallToolRequest{})

			require.NoError(t, err)
			require.NotNil(t, result)
			require.True(t, result.IsError)
			assert.Contains(t, textContent(t, result), tt.expected)
		})
	}
}

// Without a workspace the tool must not call the API at all: an unscoped
// request would list projects across every workspace the credential can see.
func TestListProjectsToolRequiresWorkspace(t *testing.T) {
	fakeClient := &fakes.FakeProjectRepoClient{}

	t.Setenv("RENDER_CONFIG_PATH", filepath.Join(t.TempDir(), "mcp-server.yaml"))
	t.Setenv("RENDER_WORKSPACE", "")
	ctx := session.ContextWithStdioSession(context.Background())

	tool := listProjects(NewRepo(fakeClient))
	result, err := tool.Handler(ctx, mcp.CallToolRequest{})

	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.IsError)
	assert.Equal(t, config.ErrNoWorkspace.Error(), textContent(t, result))
	assert.Equal(t, 0, fakeClient.ListProjectsWithResponseCallCount())
}

func TestListProjectsToolAnnotations(t *testing.T) {
	tool := listProjects(NewRepo(&fakes.FakeProjectRepoClient{})).Tool

	assert.Equal(t, "list_projects", tool.Name)
	require.NotNil(t, tool.Annotations.ReadOnlyHint)
	assert.True(t, *tool.Annotations.ReadOnlyHint)
	require.NotNil(t, tool.Annotations.DestructiveHint)
	assert.False(t, *tool.Annotations.DestructiveHint)
	require.NotNil(t, tool.Annotations.IdempotentHint)
	assert.True(t, *tool.Annotations.IdempotentHint)
	require.NotNil(t, tool.Annotations.OpenWorldHint)
	assert.False(t, *tool.Annotations.OpenWorldHint)

	assert.Contains(t, tool.InputSchema.Properties, "cursor")
	assert.NotContains(t, tool.InputSchema.Required, "cursor")
}

// makeProjects builds n projects named prj-0..prj-(n-1). Project i carries
// cursor-i, the cursor that continues after it.
func makeProjects(n int, name string) []client.ProjectWithCursor {
	projects := make([]client.ProjectWithCursor, 0, n)
	for i := range n {
		projects = append(projects, client.ProjectWithCursor{
			Cursor:  fmt.Sprintf("cursor-%d", i),
			Project: client.Project{Id: fmt.Sprintf("prj-%d", i), Name: name},
		})
	}
	return projects
}

// newPagingFakeClient serves all the way the API does: up to limit projects
// after the requested cursor. It records the cursor of each request, with ""
// for a request that had none.
func newPagingFakeClient(t *testing.T, all []client.ProjectWithCursor) (*fakes.FakeProjectRepoClient, *[]string) {
	t.Helper()
	calls := &[]string{}
	fakeClient := &fakes.FakeProjectRepoClient{}
	fakeClient.ListProjectsWithResponseCalls(func(
		_ context.Context, params *client.ListProjectsParams, _ ...client.RequestEditorFn,
	) (*client.ListProjectsResponse, error) {
		cursor := ""
		if params.Cursor != nil {
			cursor = *params.Cursor
		}
		*calls = append(*calls, cursor)

		start := 0
		if cursor != "" {
			start = len(all)
			for i, item := range all {
				if item.Cursor == cursor {
					start = i + 1
					break
				}
			}
		}
		require.NotNil(t, params.Limit)
		end := min(start+*params.Limit, len(all))

		page := append([]client.ProjectWithCursor{}, all[start:end]...)
		return &client.ListProjectsResponse{
			JSON200:      &page,
			HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		}, nil
	})
	return fakeClient, calls
}

func textContent(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.NotEmpty(t, result.Content)
	content, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	return content.Text
}

func createTestContext(t *testing.T, workspaceID string) context.Context {
	t.Helper()
	t.Setenv("RENDER_CONFIG_PATH", filepath.Join(t.TempDir(), "mcp-server.yaml"))
	ctx := session.ContextWithStdioSession(context.Background())
	sess := session.FromContext(ctx)
	sess.SetWorkspace(ctx, workspaceID)
	return ctx
}
