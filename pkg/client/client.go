package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/render-oss/render-mcp-server/pkg/authn"
	"github.com/render-oss/render-mcp-server/pkg/cfg"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/httpcontext"
	"github.com/render-oss/render-mcp-server/pkg/logging"
	"github.com/render-oss/render-mcp-server/pkg/oauth"
)

var ErrUnauthorized = errors.New("unauthorized")
var ErrForbidden = errors.New("forbidden")

const APIAuthHeader = "Render-MCP-Auth"

// The API returns these 400 messages when it cannot fetch a repository, without
// saying whether the cause is missing Git credentials, a missing branch, or a
// missing file. Most reports trace back to credentials, so name that fix.
var repoAccessErrorMessages = []string{
	"could not be accessed",
	"invalid or unfetchable",
}

const repoAccessHint = "If the repository is private, the user's Render account may not have Git deployment credentials " +
	"with access to it. Before retrying, confirm the branch and file exist, then ask the user to connect their Git provider " +
	"under Git Deployment Credentials in Account Settings (https://dashboard.render.com/u/settings#account-security) " +
	"and grant the Render app access to this repository."

func NewDefaultClient() (*ClientWithResponses, error) {
	apiCfg, err := config.DefaultAPIConfig()
	if err != nil {
		return nil, err
	}
	return clientWithAuth(&http.Client{}, apiCfg)
}

func AddHeaders(ctx context.Context, header http.Header, token string) http.Header {
	hc := httpcontext.FromContext(ctx)
	header = cfg.AddUserAgent(header, hc.UserAgent)
	header.Add("authorization", fmt.Sprintf("Bearer %s", token))
	if hc.ForwardedFor != "" {
		header.Add("X-Forwarded-For", hc.ForwardedFor)
	}
	if authToken := oauth.AuthToken(); authToken != "" {
		header.Set(APIAuthHeader, authToken)
	}
	return header
}

// BodyFromResponse returns the parsed success body from a generated client
// response. It returns an error if the API responded with an error status, or
// with a success status whose body the client did not parse (for example a
// 202 with an empty body where a 201 was expected). This keeps callers from
// silently passing a nil body along.
func BodyFromResponse[T any](ctx context.Context, body *T, resp interface{ StatusCode() int }) (*T, error) {
	if err := ErrorFromResponse(ctx, resp); err != nil {
		return nil, err
	}
	if body == nil {
		err := fmt.Errorf("received response code %d with an unexpected empty body", resp.StatusCode())
		logging.From(ctx).WithError(err).Error("render api: unexpected empty body")
		return nil, err
	}
	return body, nil
}

func ErrorFromResponse(ctx context.Context, v any) error {
	responseErr := firstNonNilErrorField(v)
	if responseErr == nil {
		return nil
	}

	if responseErr.Code == http.StatusUnauthorized {
		logging.From(ctx).Debug("render api: unauthorized", logging.OneOffField("status", http.StatusUnauthorized))
		return ErrUnauthorized
	}
	if responseErr.Code == http.StatusForbidden {
		logging.From(ctx).Debug("render api: forbidden", logging.OneOffField("status", http.StatusForbidden))
		return ErrForbidden
	}

	var err error
	if responseErr.Message != nil && *responseErr.Message != "" {
		err = fmt.Errorf("received response code %d: %s", responseErr.Code, *responseErr.Message)
		if responseErr.Code == http.StatusBadRequest && isRepoAccessError(*responseErr.Message) {
			err = fmt.Errorf("%w. %s", err, repoAccessHint)
		}
	} else {
		err = fmt.Errorf("received response code %d with empty message", responseErr.Code)
	}
	logging.From(ctx).WithError(err).Debug("render api: request failed")
	return err
}

func isRepoAccessError(message string) bool {
	for _, m := range repoAccessErrorMessages {
		if strings.Contains(message, m) {
			return true
		}
	}
	return false
}

type ErrorWithCode struct {
	Error
	Code int
}

func firstNonNilErrorField(response any) *ErrorWithCode {
	if reflect.TypeOf(response).Kind() == reflect.Ptr {
		return firstNonNilErrorField(reflect.ValueOf(response).Elem().Interface())
	}

	v := reflect.ValueOf(response)

	httpRespField := v.FieldByName("HTTPResponse")
	if !httpRespField.IsValid() {
		return nil
	}
	httpResponse, ok := httpRespField.Interface().(*http.Response)
	if !ok {
		couldNotReadResponse := "could not read HTTP response"
		return &ErrorWithCode{Error: Error{Message: &couldNotReadResponse}}
	}

	if httpResponse.StatusCode < 400 {
		return nil
	}

	body, ok := v.FieldByName("Body").Interface().([]byte)
	if !ok {
		couldNotReadBody := "could not read response body"
		return &ErrorWithCode{Error: Error{Message: &couldNotReadBody}}
	}

	var httpError Error
	if err := json.Unmarshal(body, &httpError); err != nil {
		stringBody := string(body)
		return &ErrorWithCode{Error: Error{Message: &stringBody}, Code: httpResponse.StatusCode}
	}

	return &ErrorWithCode{Error: httpError, Code: httpResponse.StatusCode}
}

func clientWithAuth(httpClient *http.Client, apiCfg config.APIConfig) (*ClientWithResponses, error) {
	insertAuth := func(ctx context.Context, req *http.Request) error {
		req.Header = AddHeaders(ctx, req.Header, authn.APITokenFromContext(ctx))
		return nil
	}

	return NewClientWithResponses(apiCfg.Host, WithRequestEditorFn(insertAuth), WithHTTPClient(httpClient))
}

type paginationParams interface {
	SetCursor(cursor *Cursor)
	SetLimit(int)
}

func ListAll[T any, P paginationParams](ctx context.Context, params P, listPage func(ctx context.Context, params P) ([]T, *Cursor, error)) ([]T, error) {
	limit := 100
	params.SetLimit(limit)

	res := make([]T, 0)
	for {
		page, cursor, err := listPage(ctx, params)
		if err != nil {
			return nil, err
		}

		if len(page) == 0 {
			return res, nil
		}

		res = append(res, page...)

		if len(page) < limit {
			return res, nil
		}
		params.SetCursor(cursor)
	}
}
