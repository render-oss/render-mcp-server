package blueprint

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/render-oss/render-mcp-server/pkg/client"
	blueprintclient "github.com/render-oss/render-mcp-server/pkg/client/blueprints"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/fakes"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListBlueprintsReturnsPageWithLastItemCursor(t *testing.T) {
	fakeClient := &fakes.FakeBlueprintRepoClient{}
	fakeClient.ListBlueprintsWithResponseReturns(&client.ListBlueprintsResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		JSON200: &[]client.BlueprintWithCursor{
			{
				Blueprint: blueprintclient.Blueprint{Id: "exs-first", Name: "web-app"},
				Cursor:    "first-cursor",
			},
			{
				Blueprint: blueprintclient.Blueprint{Id: "exs-last", Name: "background-jobs"},
				Cursor:    "last-cursor",
			},
		},
	}, nil)

	result := callListBlueprints(t, NewRepo(fakeClient), nil)

	require.False(t, result.IsError, textContent(t, result))
	array, cursor, found := strings.Cut(textContent(t, result), "\n\n cursor: ")
	require.True(t, found)
	var got []blueprintclient.Blueprint
	require.NoError(t, json.Unmarshal([]byte(array), &got))
	require.Len(t, got, 2)
	assert.Equal(t, "exs-first", got[0].Id)
	assert.Equal(t, "web-app", got[0].Name)
	assert.Equal(t, "exs-last", got[1].Id)
	assert.Equal(t, "background-jobs", got[1].Name)
	assert.Equal(t, "last-cursor", cursor)
}

func TestListBlueprintsDefaults(t *testing.T) {
	fakeClient := &fakes.FakeBlueprintRepoClient{}
	fakeClient.ListBlueprintsWithResponseReturns(&client.ListBlueprintsResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		JSON200:      &[]client.BlueprintWithCursor{},
	}, nil)

	result := callListBlueprints(t, NewRepo(fakeClient), nil)

	require.False(t, result.IsError, textContent(t, result))
	require.Equal(t, 1, fakeClient.ListBlueprintsWithResponseCallCount())
	_, params, _ := fakeClient.ListBlueprintsWithResponseArgsForCall(0)
	assert.Equal(t, new([]string{"tea-test"}), params.OwnerId)
	assert.Equal(t, new(20), params.Limit)
	assert.Nil(t, params.Cursor)
}

func TestListBlueprintsAcceptsMaximumLimit(t *testing.T) {
	fakeClient := &fakes.FakeBlueprintRepoClient{}
	fakeClient.ListBlueprintsWithResponseReturns(&client.ListBlueprintsResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		JSON200:      &[]client.BlueprintWithCursor{},
	}, nil)

	result := callListBlueprints(t, NewRepo(fakeClient), map[string]any{"limit": float64(100)})

	require.False(t, result.IsError, textContent(t, result))
	_, params, _ := fakeClient.ListBlueprintsWithResponseArgsForCall(0)
	assert.Equal(t, new(100), params.Limit)
}

func TestListBlueprintsValidation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    map[string]any
		message string
	}{
		{
			name:    "zero would disable the REST page limit",
			args:    map[string]any{"limit": float64(0)},
			message: "limit must be an integer from 1 to 100",
		},
		{
			name:    "negative limit",
			args:    map[string]any{"limit": float64(-1)},
			message: "limit must be an integer from 1 to 100",
		},
		{
			name:    "limit above maximum",
			args:    map[string]any{"limit": float64(101)},
			message: "limit must be an integer from 1 to 100",
		},
		{
			name:    "fractional limit",
			args:    map[string]any{"limit": 1.5},
			message: "limit must be an integer from 1 to 100",
		},
		{
			name:    "non-numeric limit",
			args:    map[string]any{"limit": "20"},
			message: "parameter limit is not of expected type",
		},
		{
			name:    "non-string cursor",
			args:    map[string]any{"cursor": float64(1)},
			message: "parameter cursor is not of expected type",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeBlueprintRepoClient{}

			result := callListBlueprints(t, NewRepo(fakeClient), tt.args)

			assert.True(t, result.IsError)
			assert.Contains(t, textContent(t, result), tt.message)
			assert.Zero(t, fakeClient.ListBlueprintsWithResponseCallCount())
		})
	}
}

func TestListBlueprintsRequiresWorkspace(t *testing.T) {
	fakeClient := &fakes.FakeBlueprintRepoClient{}

	result, err := listBlueprints(NewRepo(fakeClient)).Handler(sessionContextWithoutWorkspace(t), mcp.CallToolRequest{})

	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, textContent(t, result), config.ErrNoWorkspace.Error())
	assert.Zero(t, fakeClient.ListBlueprintsWithResponseCallCount())
}

func TestListBlueprintsClientErrors(t *testing.T) {
	for _, tt := range []struct {
		name     string
		response *client.ListBlueprintsResponse
		err      error
		message  string
	}{
		{
			name: "preserves the REST error message",
			response: &client.ListBlueprintsResponse{
				HTTPResponse: &http.Response{StatusCode: http.StatusBadRequest},
				Body:         []byte(`{"message":"invalid cursor"}`),
			},
			message: "invalid cursor",
		},
		{
			name: "missing success body is a tool error",
			response: &client.ListBlueprintsResponse{
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			},
			message: "unexpected empty body",
		},
		{
			name:    "transport failure is a tool error",
			err:     assert.AnError,
			message: assert.AnError.Error(),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeBlueprintRepoClient{}
			fakeClient.ListBlueprintsWithResponseReturns(tt.response, tt.err)

			result := callListBlueprints(t, NewRepo(fakeClient), nil)

			assert.True(t, result.IsError)
			assert.Contains(t, textContent(t, result), tt.message)
		})
	}
}

func callListBlueprints(t *testing.T, repo *Repo, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	request := mcp.CallToolRequest{}
	request.Params.Arguments = args
	result, err := listBlueprints(repo).Handler(session.ContextWithWorkspace(t.Context(), "tea-test"), request)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}
