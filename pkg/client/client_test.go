package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/render-oss/render-mcp-server/pkg/logging"
	"github.com/render-oss/render-mcp-server/pkg/oauth"
)

func TestAddHeadersAPIAuthToken(t *testing.T) {
	enableOAuth := func(t *testing.T) {
		t.Setenv("OAUTH_ENABLED", "true")
		t.Setenv("OAUTH_AUTHORIZATION_SERVER_URL", "https://api.example.com")
		t.Setenv("OAUTH_CANONICAL_RESOURCE_URI", "https://mcp.example.com/mcp")
	}

	t.Run("send the API auth token when OAuth is enabled", func(t *testing.T) {
		enableOAuth(t)
		t.Setenv(oauth.AuthTokenEnv, "api-auth-token")

		h := client.AddHeaders(context.Background(), http.Header{}, "user-token")

		require.Equal(t, "api-auth-token", h.Get("Render-MCP-Auth"))
		require.Equal(t, "Bearer user-token", h.Get("Authorization"))
	})

	t.Run("doesn't send an API auth header when OAuth is disabled", func(t *testing.T) {
		t.Setenv("OAUTH_ENABLED", "false")
		t.Setenv(oauth.AuthTokenEnv, "api-auth-token")

		h := client.AddHeaders(context.Background(), http.Header{}, "user-token")

		require.Empty(t, h.Values("Render-MCP-Auth"))
	})

	t.Run("doesn't send an API auth header when the token is unset", func(t *testing.T) {
		enableOAuth(t)
		t.Setenv(oauth.AuthTokenEnv, "")

		h := client.AddHeaders(context.Background(), http.Header{}, "user-token")

		require.Empty(t, h.Values("Render-MCP-Auth"))
	})
}

func TestErrorFromResponse(t *testing.T) {
	ctx := logging.ContextWithDefaultLogger(t.Context())

	t.Run("status code 401", func(t *testing.T) {
		err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
			Body:         []byte("unauthorized"),
			HTTPResponse: &http.Response{StatusCode: 401},
		})

		require.ErrorIs(t, err, client.ErrUnauthorized)
	})
	t.Run("status code 403", func(t *testing.T) {
		err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
			Body:         []byte("forbidden"),
			HTTPResponse: &http.Response{StatusCode: 403},
		})

		require.ErrorIs(t, err, client.ErrForbidden)
	})

	t.Run("status code >= 400", func(t *testing.T) {
		t.Run("when body is an error type", func(t *testing.T) {
			err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
				Body:         []byte(`{"message":"failure"}`),
				HTTPResponse: &http.Response{StatusCode: 400},
			})

			require.ErrorContains(t, err, "received response code 400: failure")
		})

		t.Run("when body is not an error type", func(t *testing.T) {
			err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
				Body:         []byte(`unknown error`),
				HTTPResponse: &http.Response{StatusCode: 400},
			})

			require.ErrorContains(t, err, "received response code 400: unknown error")
		})

		t.Run("adds a Git credentials hint to repository access errors", func(t *testing.T) {
			for _, message := range []string{
				"the repository, branch, or Blueprint file could not be accessed",
				"passed in repository URL is invalid or unfetchable",
			} {
				body, _ := json.Marshal(map[string]string{"message": message})
				err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
					Body:         body,
					HTTPResponse: &http.Response{StatusCode: 400},
				})

				require.ErrorContains(t, err, "received response code 400: "+message)
				require.ErrorContains(t, err, "Git Deployment Credentials")
			}
		})

		t.Run("leaves other 400 errors unchanged", func(t *testing.T) {
			err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
				Body:         []byte(`{"message":"failure"}`),
				HTTPResponse: &http.Response{StatusCode: 400},
			})

			require.EqualError(t, err, "received response code 400: failure")
		})

		t.Run("when body has no message field", func(t *testing.T) {
			err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
				Body:         []byte(`{}`),
				HTTPResponse: &http.Response{StatusCode: 502},
			})

			require.ErrorContains(t, err, "received response code 502 with empty message")
		})
	})

	t.Run("status code < 400", func(t *testing.T) {
		err := client.ErrorFromResponse(ctx, &client.ListSnapshotsResponse{
			HTTPResponse: &http.Response{StatusCode: 200},
		})

		require.NoError(t, err)
	})
}

func TestErrorResponseLogging(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var output bytes.Buffer
			ctx := logging.ContextWithLogger(t.Context(), logging.New(&output, slog.LevelDebug))
			response := &client.ListSnapshotsResponse{
				Body:         []byte(`{"message":"request rejected"}`),
				HTTPResponse: &http.Response{StatusCode: status},
			}

			err := client.ErrorFromResponse(ctx, response)

			require.EqualError(t, err, fmt.Sprintf("received response code %d: request rejected", status))
			var record map[string]any
			require.NoError(t, json.Unmarshal(output.Bytes(), &record))
			require.Equal(t, "DEBUG", record["level"])
			require.Equal(t, "render api: request failed", record["msg"])
			require.Equal(t, err.Error(), record["error"])
		})
	}
}

func TestListAllWithNoResultsMarshalsAsEmptyArray(t *testing.T) {
	emptyPage := func(context.Context, *client.ListServicesParams) ([]*client.Service, *client.Cursor, error) {
		return nil, nil, nil
	}

	res, err := client.ListAll(t.Context(), &client.ListServicesParams{}, emptyPage)
	require.NoError(t, err)

	encoded, err := json.Marshal(res)
	require.NoError(t, err)
	require.Equal(t, "[]", string(encoded))
}

func TestBodyFromResponse(t *testing.T) {
	ctx := logging.ContextWithDefaultLogger(t.Context())

	t.Run("returns the parsed body on success", func(t *testing.T) {
		resp := &client.CreateDeployResponse{
			JSON201:      &client.Deploy{Id: "dep-123456"},
			HTTPResponse: &http.Response{StatusCode: 201},
		}

		body, err := client.BodyFromResponse(ctx, resp.JSON201, resp)

		require.NoError(t, err)
		require.Equal(t, "dep-123456", body.Id)
	})

	t.Run("returns the API error for error statuses", func(t *testing.T) {
		resp := &client.CreateDeployResponse{
			Body:         []byte(`{"message":"service not found"}`),
			HTTPResponse: &http.Response{StatusCode: 404},
		}

		_, err := client.BodyFromResponse(ctx, resp.JSON201, resp)

		require.ErrorContains(t, err, "received response code 404: service not found")
	})

	t.Run("returns an error for success statuses with no parsed body", func(t *testing.T) {
		resp := &client.CreateDeployResponse{
			HTTPResponse: &http.Response{StatusCode: 202},
		}

		_, err := client.BodyFromResponse(ctx, resp.JSON201, resp)

		require.ErrorContains(t, err, "received response code 202 with an unexpected empty body")
	})
}
