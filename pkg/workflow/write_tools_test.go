package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	workflowclient "github.com/render-oss/render-mcp-server/pkg/client/workflows"
	"github.com/render-oss/render-mcp-server/pkg/fakes"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/stretchr/testify/require"
)

func writeContext(t *testing.T) context.Context {
	t.Helper()
	t.Setenv("RENDER_CONFIG_PATH", filepath.Join(t.TempDir(), "mcp-server.yaml"))
	ctx := session.ContextWithStdioSession(t.Context())
	require.NoError(t, session.FromContext(ctx).SetWorkspace(ctx, "tea-a"))
	return ctx
}
func createArgs() map[string]any {
	return map[string]any{"name": "sample", "repo": "https://github.com/example/workflow", "runtime": "python", "buildCommand": "pip install -r requirements.txt", "runCommand": "python main.py"}
}
func writeResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

// parse runs a canned response through the same body limit and generated
// parser as the real client.
func parse[T any](parseResponse func(*http.Response) (*T, error), resp *http.Response, err error) (*T, error) {
	if err != nil || resp == nil {
		return nil, err
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, remaining: maxResponseBytes}
	return parseResponse(resp)
}
func callWrite(t *testing.T, ctx context.Context, tool server.ServerTool, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	result, err := WithLimits([]server.ServerTool{tool})[0].Handler(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: tool.Tool.Name, Arguments: args}})
	require.NoError(t, err)
	return result
}

func TestCreateWorkflowRequestEncoding(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprint(full), func(t *testing.T) {
			ctx := writeContext(t)
			calls := 0
			args := createArgs()
			if full {
				args["branch"] = "release"
				args["rootDir"] = "jobs"
				args["region"] = "frankfurt"
				args["autoDeploy"] = "checksPass"
				args["envVars"] = []any{map[string]any{"key": "MODE", "value": "test"}, map[string]any{"key": "EMPTY", "value": ""}}
			}
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				require.Equal(t, "POST", r.Method)
				require.Equal(t, "/workflows", r.URL.Path)
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				require.Equal(t, "tea-a", body["ownerId"])
				require.Equal(t, args["name"], body["name"])
				require.Equal(t, args["runCommand"], body["runCommand"])
				require.NotContains(t, body, "autoDeploy")
				require.NotContains(t, body, "runtime")
				require.NotContains(t, body, "plan")
				build := body["buildConfig"].(map[string]any)
				for _, key := range []string{"repo", "runtime", "buildCommand"} {
					require.Equal(t, args[key], build[key])
				}
				if full {
					require.Equal(t, "checksPass", body["autoDeployTrigger"])
					require.Equal(t, "frankfurt", body["region"])
					require.Equal(t, args["envVars"], body["envVars"])
					require.Equal(t, "release", build["branch"])
					require.Equal(t, "jobs", build["rootDir"])
				} else {
					require.Equal(t, "oregon", body["region"])
					for _, key := range []string{"autoDeployTrigger", "envVars"} {
						require.NotContains(t, body, key)
					}
					require.NotContains(t, build, "branch")
					require.NotContains(t, build, "rootDir")
				}
				w.WriteHeader(201)
				io.WriteString(w, `{"id":"wfl-created","ownerId":"tea-a","name":"sample"}`)
			})
			result := callWrite(t, ctx, createWorkflow(NewRepo(c)), args)
			value := decodeResult[workflowclient.Workflow](t, result)
			require.Equal(t, "wfl-created", value.Id)
			require.Equal(t, 1, calls, "creation must not trigger a second deployment")
		})
	}
}

func TestWorkflowWritesRejectInvalidInputsBeforeClientCalls(t *testing.T) {
	cases := []struct {
		name, key string
		value     any
		remove    bool
	}{
		{"blank repo", "repo", " ", false}, {"docker runtime", "runtime", "docker", false}, {"rust runtime", "runtime", "rust", false},
		{"go runtime", "runtime", "go", false}, {"ruby runtime", "runtime", "ruby", false}, {"elixir runtime", "runtime", "elixir", false},
		{"invalid runtime type", "runtime", 1, false}, {"invalid region", "region", "moon", false}, {"old autodeploy enum", "autoDeploy", "yes", false},
		{"invalid branch", "branch", 3, false}, {"blank root", "rootDir", " ", false}, {"unknown input", "plan", "starter", false},
		{"owner cannot be supplied", "ownerId", "tea-other", false}, {"null env", "envVars", nil, false},
		{"env object not array", "envVars", map[string]any{}, false},
		{"env unknown field", "envVars", []any{map[string]any{"key": "KEY", "value": "secret", "fromDatabase": "db"}}, false},
		{"env generated unsupported", "envVars", []any{map[string]any{"key": "KEY", "generateValue": true}}, false},
		{"env wrong value", "envVars", []any{map[string]any{"key": "KEY", "value": 123}}, false},
		{"env blank key", "envVars", []any{map[string]any{"key": " ", "value": "secret"}}, false},
		{"env duplicate", "envVars", []any{map[string]any{"key": "KEY", "value": "a"}, map[string]any{"key": "KEY", "value": "b"}}, false},
		{"oversize", "buildCommand", strings.Repeat("x", maxWriteRequestBytes), false},
	}
	for _, key := range []string{"name", "repo", "runtime", "buildCommand", "runCommand"} {
		cases = append(cases, struct {
			name, key string
			value     any
			remove    bool
		}{"missing " + key, key, nil, true})
		cases = append(cases, struct {
			name, key string
			value     any
			remove    bool
		}{"blank " + key, key, " ", false})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := writeContext(t)
			fake := &fakes.FakeWorkflowRepoClient{}
			args := createArgs()
			if tc.remove {
				delete(args, tc.key)
			} else {
				args[tc.key] = tc.value
			}
			result := callWrite(t, ctx, createWorkflow(NewRepo(fake)), args)
			require.True(t, result.IsError, resultText(t, result))
			require.Zero(t, fake.CreateWorkflowWithResponseCallCount())
			require.Zero(t, fake.GetWorkflowWithResponseCallCount())
			require.NotContains(t, resultText(t, result), "secret")
			if tc.key == "runtime" && !tc.remove {
				if s, ok := tc.value.(string); ok && strings.TrimSpace(s) != "" {
					require.Equal(t, "runtime must be one of node, python", resultText(t, result))
				}
			}
			if tc.key == "plan" || tc.key == "ownerId" {
				require.Contains(t, resultText(t, result), tc.key)
			}
		})
	}
	for _, args := range []map[string]any{{}, {"workflowId": " "}, {"workflowId": "wfl-a", "commit": " "}, {"workflowId": "wfl-a", "commit": false}, {"workflowId": "wfl-a", "clearCache": true}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			fake := &fakes.FakeWorkflowRepoClient{}
			result := callWrite(t, writeContext(t), createWorkflowVersion(NewRepo(fake)), args)
			require.True(t, result.IsError)
			require.Zero(t, fake.GetWorkflowWithResponseCallCount())
			require.Zero(t, fake.CreateWorkflowVersionWithResponseCallCount())
		})
	}
}

func TestAdvertisedWorkflowValuesAreAccepted(t *testing.T) {
	tool := createWorkflow(NewRepo(nil)).Tool
	for _, field := range []string{"runtime", "region", "autoDeploy"} {
		schema := tool.InputSchema.Properties[field].(map[string]any)
		data, err := json.Marshal(schema["enum"])
		require.NoError(t, err)
		var values []string
		require.NoError(t, json.Unmarshal(data, &values))
		require.NotEmpty(t, values)
		if field == "runtime" {
			require.Equal(t, []string{"node", "python"}, values)
		}
		for _, value := range values {
			args := createArgs()
			args[field] = value
			_, err := createWorkflowInput(mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
			require.NoError(t, err)
		}
	}
	args := createArgs()
	args["envVars"] = []any{}
	body, err := createWorkflowInput(mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
	require.NoError(t, err)
	data, err := json.Marshal(body)
	require.NoError(t, err)
	require.Contains(t, string(data), `"envVars":[]`)
}

func TestWriteRepoChecksWorkspaceBeforeMutation(t *testing.T) {
	ctx := writeContext(t)
	fake := &fakes.FakeWorkflowRepoClient{}
	_, err := NewRepo(fake).Create(ctx, client.CreateWorkflowJSONRequestBody{OwnerId: "tea-other"})
	require.Error(t, err)
	require.Zero(t, fake.CreateWorkflowWithResponseCallCount())
	for _, body := range []string{`{"id":"wfl-a","ownerId":"tea-other"}`, `{"id":"wfl-wrong","ownerId":"tea-a"}`, `null`} {
		fake := &fakes.FakeWorkflowRepoClient{}
		fake.GetWorkflowWithResponseReturns(parse(client.ParseGetWorkflowResponse, writeResponse(200, body), nil))
		_, err := NewRepo(fake).CreateVersion(ctx, client.CreateWorkflowVersionJSONRequestBody{WorkflowId: "wfl-a"})
		require.Error(t, err)
		require.Equal(t, 1, fake.GetWorkflowWithResponseCallCount())
		require.Zero(t, fake.CreateWorkflowVersionWithResponseCallCount())
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	fake = &fakes.FakeWorkflowRepoClient{}
	_, err = NewRepo(fake).Create(canceled, client.CreateWorkflowJSONRequestBody{OwnerId: "tea-a"})
	require.Error(t, err)
	require.Zero(t, fake.CreateWorkflowWithResponseCallCount())
}

func TestCreateVersionRequestsAndAcceptedResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		commit bool
	}{
		{"backend created", 201, `{"id":"wfv-a","workflowId":"wfl-a","status":"building"}`, false},
		{"chosen commit", 201, `{"id":"wfv-a","workflowId":"wfl-a","status":"created"}`, true},
		{"documented accepted empty", 202, "", false},
		{"accepted version", 202, `{"id":"wfv-a","workflowId":"wfl-a","status":"registering"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := writeContext(t)
			var calls []string
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				if r.Method == "GET" {
					require.Equal(t, "/workflows/wfl-a", r.URL.Path)
					io.WriteString(w, `{"id":"wfl-a","ownerId":"tea-a"}`)
					return
				}
				require.Equal(t, "/workflowversions", r.URL.Path)
				require.Equal(t, []string{"GET /workflows/wfl-a", "POST /workflowversions"}, calls)
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				require.Equal(t, "wfl-a", body["workflowId"])
				if tc.commit {
					require.Equal(t, "abc123", body["commit"])
				} else {
					require.NotContains(t, body, "commit")
				}
				require.NotContains(t, body, "clearCache")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			args := map[string]any{"workflowId": "wfl-a"}
			if tc.commit {
				args["commit"] = "abc123"
			}
			value := decodeResult[VersionCreation](t, callWrite(t, ctx, createWorkflowVersion(NewRepo(c)), args))
			require.True(t, value.Accepted)
			require.Equal(t, "wfl-a", value.WorkflowID)
			require.NotEmpty(t, value.NextStep)
			if tc.body == "" {
				require.Nil(t, value.Version)
			} else {
				require.Equal(t, "wfv-a", value.Version.Id)
				require.NotEqual(t, workflowclient.Ready, value.Version.Status)
			}
			require.Len(t, calls, 2)
		})
	}
}

func TestWriteFailuresAreBoundedRedactedAndNeverRetried(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		err    error
	}{
		{"unauthorized", 401, `secret-env-value`, nil}, {"forbidden", 403, `secret-env-value`, nil},
		{"rate limited", 429, `secret-env-value`, nil}, {"server failure", 500, `secret-env-value`, nil},
		{"wrong success status", 200, `secret-env-value`, nil}, {"empty created", 201, "", nil},
		{"malformed", 201, `secret-env-value`, nil}, {"null", 201, `null`, nil},
		{"wrong identity", 201, `{"id":"wfv-other","workflowId":"wfl-other","ownerId":"tea-other"}`, nil},
		{"oversized", 201, strings.Repeat("x", maxResponseBytes+1), nil},
		{"lost response", 0, "", errors.New("transport leaked secret-env-value")},
		{"canceled", 0, "", context.Canceled}, {"deadline", 0, "", context.DeadlineExceeded},
	}
	for _, tc := range cases {
		for _, version := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/version=%t", tc.name, version), func(t *testing.T) {
				ctx := writeContext(t)
				fake := &fakes.FakeWorkflowRepoClient{}
				var response *http.Response
				if tc.status != 0 {
					response = writeResponse(tc.status, tc.body)
				}
				var result *mcp.CallToolResult
				if version {
					fake.GetWorkflowWithResponseReturns(parse(client.ParseGetWorkflowResponse, writeResponse(200, `{"id":"wfl-a","ownerId":"tea-a"}`), nil))
					fake.CreateWorkflowVersionWithResponseReturns(parse(client.ParseCreateWorkflowVersionResponse, response, tc.err))
					result = callWrite(t, ctx, createWorkflowVersion(NewRepo(fake)), map[string]any{"workflowId": "wfl-a"})
					require.Equal(t, 1, fake.CreateWorkflowVersionWithResponseCallCount())
					require.Contains(t, resultText(t, result), "list_workflow_versions")
				} else {
					fake.CreateWorkflowWithResponseReturns(parse(client.ParseCreateWorkflowResponse, response, tc.err))
					result = callWrite(t, ctx, createWorkflow(NewRepo(fake)), createArgs())
					require.Equal(t, 1, fake.CreateWorkflowWithResponseCallCount())
					require.Contains(t, resultText(t, result), "list_workflows")
				}
				require.True(t, result.IsError)
				require.NotContains(t, resultText(t, result), "secret-env-value")
				require.Contains(t, resultText(t, result), "do not automatically repeat")
			})
		}
	}
}

func TestWritesRetainDeadlineWithoutReplaying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := writeContext(t)
		fake := &fakes.FakeWorkflowRepoClient{}
		fake.CreateWorkflowWithResponseStub = func(ctx context.Context, _ client.CreateWorkflowJSONRequestBody, _ ...client.RequestEditorFn) (*client.CreateWorkflowResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		started := time.Now()
		result := callWrite(t, ctx, createWorkflow(NewRepo(fake)), createArgs())
		require.True(t, result.IsError)
		require.Equal(t, requestTimeout, time.Since(started))
		require.Equal(t, 1, fake.CreateWorkflowWithResponseCallCount())
		require.Contains(t, resultText(t, result), "outcome unknown")
	})
}

func TestControlPlaneErrorsSurfaceSafe4xxAndReserveReconcileForUnknownOutcomes(t *testing.T) {
	t.Run("safe 4xx surfaces validation message without misattribution", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			want   string
			noLeak string
		}{
			{"400 JSON message", http.StatusBadRequest, `{"message":"repo URL must use https"}`, "repo URL must use https", ""},
			{"404 JSON message", http.StatusNotFound, `{"message":"repository not found or inaccessible"}`, "repository not found or inaccessible", ""},
			{"409 JSON message", http.StatusConflict, `{"message":"workflow name already exists"}`, "workflow name already exists", ""},
			{"422 JSON message", http.StatusUnprocessableEntity, `{"message":"invalid buildCommand"}`, "invalid buildCommand", ""},
			{"400 raw non-JSON does not leak", http.StatusBadRequest, `secret-env-value`, "HTTP 400", "secret-env-value"},
			{"401 hides body", http.StatusUnauthorized, `{"message":"secret-env-value"}`, "HTTP 401", "secret-env-value"},
			{"403 hides body", http.StatusForbidden, `{"message":"secret-env-value"}`, "HTTP 403", "secret-env-value"},
			{"429 hides body", http.StatusTooManyRequests, `{"message":"secret-env-value"}`, "HTTP 429", "secret-env-value"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
				})
				result := invoke(t, c, "create_workflow", createArgs())
				require.True(t, result.IsError)
				text := resultText(t, result)
				require.Contains(t, text, tc.want)
				require.NotContains(t, text, "may already exist")
				require.NotContains(t, text, "do not automatically repeat")
				if tc.noLeak != "" {
					require.NotContains(t, text, tc.noLeak)
				}
			})
		}
	})

	t.Run("5xx hides body and includes reconciliation guidance", func(t *testing.T) {
		c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"message":"secret-env-value"}`)
		})
		result := invoke(t, c, "create_workflow", createArgs())
		require.True(t, result.IsError)
		text := resultText(t, result)
		require.Contains(t, text, "HTTP 500")
		require.Contains(t, text, "may already exist")
		require.Contains(t, text, "list_workflows")
		require.NotContains(t, text, "secret-env-value")
	})
}

func TestCreateWorkflowDescriptionAndSchemaGuidance(t *testing.T) {
	tool := createWorkflow(NewRepo(nil)).Tool
	for _, want := range []string{
		"Render SDK",
		"@renderinc/sdk/workflows",
		"registration_failed",
		"app.start()",
		"render workflows init",
		"https://render.com/docs/workflows-defining.md",
		"https://dashboard.render.com/u/settings#account-security",
	} {
		require.Contains(t, tool.Description, want)
	}
	repoSchema := tool.InputSchema.Properties["repo"].(map[string]any)
	require.NotContains(t, repoSchema["description"], "account-security", "settings URL should not be duplicated in repo param")
	runCmdSchema := tool.InputSchema.Properties["runCommand"].(map[string]any)
	require.Contains(t, runCmdSchema["description"], "flows/tasks")
	buildCmdSchema := tool.InputSchema.Properties["buildCommand"].(map[string]any)
	require.Contains(t, buildCmdSchema["description"], "pip install")
	require.Contains(t, buildCmdSchema["description"], "npm install")
}

func TestUpdateWorkflow(t *testing.T) {
	t.Run("partial and full PATCH encoding", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args map[string]any
			want string
		}{
			{
				name: "name and autoDeploy only",
				args: map[string]any{"workflowId": "wfl-a", "name": "renamed", "autoDeploy": "off"},
				want: `{"name":"renamed","autoDeployTrigger":"off"}`,
			},
			{
				name: "buildConfig and runCommand",
				args: map[string]any{
					"workflowId": "wfl-a", "repo": "https://github.com/example/new", "branch": "main",
					"rootDir": "wf", "runtime": "node", "buildCommand": "npm install", "runCommand": "npx tsx src/main.ts",
				},
				want: `{"runCommand":"npx tsx src/main.ts","buildConfig":{"repo":"https://github.com/example/new","branch":"main","rootDir":"wf","runtime":"node","buildCommand":"npm install"}}`,
			},
			{
				name: "clears branch and rootDir with empty string",
				args: map[string]any{"workflowId": "wfl-a", "branch": "", "rootDir": ""},
				want: `{"buildConfig":{"branch":"","rootDir":""}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls []string
				var gotBody string
				c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
					calls = append(calls, r.Method+" "+r.URL.Path)
					if r.Method == http.MethodGet && r.URL.Path == "/workflows/wfl-a" {
						io.WriteString(w, `{"id":"wfl-a","ownerId":"tea-a","name":"old"}`)
						return
					}
					require.Equal(t, http.MethodPatch, r.Method)
					require.Equal(t, "/workflows/wfl-a", r.URL.Path)
					b, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					gotBody = string(b)
					io.WriteString(w, `{"id":"wfl-a","ownerId":"tea-a","name":"renamed"}`)
				})
				wf := decodeResult[workflowclient.Workflow](t, invoke(t, c, "update_workflow", tc.args))
				require.Equal(t, "wfl-a", wf.Id)
				require.Equal(t, []string{"GET /workflows/wfl-a", "PATCH /workflows/wfl-a"}, calls)
				require.JSONEq(t, tc.want, gotBody)
			})
		}
	})

	t.Run("rejects invalid inputs before API call", func(t *testing.T) {
		for _, args := range []map[string]any{
			{},
			{"workflowId": " "},
			{"workflowId": "wfl-a"},
			{"workflowId": "wfl-a", "name": " "},
			{"workflowId": "wfl-a", "repo": ""},
			{"workflowId": "wfl-a", "buildCommand": ""},
			{"workflowId": "wfl-a", "runCommand": ""},
			{"workflowId": "wfl-a", "branch": " "},
			{"workflowId": "wfl-a", "rootDir": " "},
			{"workflowId": "wfl-a", "runtime": "docker"},
			{"workflowId": "wfl-a", "autoDeploy": "yes"},
			{"workflowId": "wfl-a", "unknownField": "x"},
		} {
			fake := &fakes.FakeWorkflowRepoClient{}
			result := callWrite(t, writeContext(t), updateWorkflow(NewRepo(fake)), args)
			require.True(t, result.IsError, fmt.Sprint(args))
			require.Zero(t, fake.GetWorkflowWithResponseCallCount())
			require.Zero(t, fake.UpdateWorkflowWithResponseCallCount())
		}
	})

	t.Run("checks workspace before PATCH", func(t *testing.T) {
		fake := &fakes.FakeWorkflowRepoClient{}
		fake.GetWorkflowWithResponseReturns(parse(client.ParseGetWorkflowResponse, writeResponse(200, `{"id":"wfl-a","ownerId":"tea-other"}`), nil))
		result := callWrite(t, writeContext(t), updateWorkflow(NewRepo(fake)), map[string]any{"workflowId": "wfl-a", "name": "renamed"})
		require.True(t, result.IsError)
		require.Equal(t, 1, fake.GetWorkflowWithResponseCallCount())
		require.Zero(t, fake.UpdateWorkflowWithResponseCallCount())
	})

	t.Run("surfaces 400 message without misattribution and reconciles on 500", func(t *testing.T) {
		for _, tc := range []struct {
			status        int
			body          string
			wantContains  string
			wantReconcile bool
		}{
			{http.StatusBadRequest, `{"message":"invalid repo URL"}`, "invalid repo URL", false},
			{http.StatusInternalServerError, `{"message":"secret"}`, "HTTP 500", true},
		} {
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					io.WriteString(w, `{"id":"wfl-a","ownerId":"tea-a"}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			result := invoke(t, c, "update_workflow", map[string]any{"workflowId": "wfl-a", "name": "renamed"})
			require.True(t, result.IsError)
			text := resultText(t, result)
			require.Contains(t, text, tc.wantContains)
			require.Equal(t, tc.wantReconcile, strings.Contains(text, "may already have been applied"))
			require.NotContains(t, text, "secret")
		}
	})
}

func TestStartTaskRun(t *testing.T) {
	t.Run("encodes ID, slug, positional, named, and idempotencyKey", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args map[string]any
			want string
		}{
			{"by ID no input", map[string]any{"task": "tsk-a"}, `{"task":"tsk-a","input":[]}`},
			{"by ID positional", map[string]any{"task": "tsk-a", "input": []any{1.0, "x"}}, `{"task":"tsk-a","input":[1,"x"]}`},
			{"by ID named with key", map[string]any{"task": "tsk-a", "input": map[string]any{"k": "v"}, "idempotencyKey": "key-1"}, `{"task":"tsk-a","input":{"k":"v"},"idempotencyKey":"key-1"}`},
			{"by unversioned slug", map[string]any{"task": "my-wf/my-task", "input": []any{2.0}}, `{"task":"tsk-a","input":[2]}`},
			{"by versioned slug", map[string]any{"task": "my-wf/my-task:v1"}, `{"task":"tsk-a","input":[]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var lastBody string
				c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "GET /workflows/wfl-a":
						io.WriteString(w, `{"id":"wfl-a","ownerId":"tea-a","slug":"my-wf"}`)
					case "GET /workflowversions/wfv-a":
						io.WriteString(w, `{"id":"wfv-a","workflowId":"wfl-a","name":"v1","status":"ready"}`)
					case "GET /tasks/tsk-a":
						io.WriteString(w, `{"id":"tsk-a","name":"my-task","workflowId":"wfl-a","workflowVersionId":"wfv-a"}`)
					case "GET /tasks":
						require.Equal(t, "tea-a", r.URL.Query().Get("ownerId"))
						io.WriteString(w, `[{"task":{"id":"tsk-a","name":"my-task","workflowId":"wfl-a","workflowVersionId":"wfv-a"},"cursor":"next"}]`)
					case "POST /task-runs":
						b, err := io.ReadAll(r.Body)
						require.NoError(t, err)
						lastBody = string(b)
						w.WriteHeader(http.StatusAccepted)
						io.WriteString(w, `{"id":"trn-new","taskId":"tsk-a","status":"pending"}`)
					default:
						t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				})
				run := decodeResult[workflowclient.TaskRun](t, invoke(t, c, "start_task_run", tc.args))
				require.Equal(t, "trn-new", run.Id)
				require.JSONEq(t, tc.want, lastBody)
			})
		}

		tool := startTaskRun(NewRepo(nil)).Tool
		inputSchema := tool.InputSchema.Properties["input"].(map[string]any)
		require.NotContains(t, inputSchema, "oneOf", "avoid oneOf/typeless array schemas rejected by OpenAI and Gemini MCP clients")
		require.NotContains(t, inputSchema, "type")
	})

	t.Run("rejects invalid inputs and foreign workspace before POST", func(t *testing.T) {
		multiTaskFallback := `[{"task":{"id":"tsk-a","name":"my-task","workflowId":"wfl-a","workflowVersionId":"wfv-a"}},{"task":{"id":"tsk-b","name":"other","workflowId":"wfl-b","workflowVersionId":"wfv-b"}}]`
		for _, tc := range []struct {
			name          string
			owner         string
			tasks         string
			versionStatus string
			args          map[string]any
			want          string
		}{
			{"missing task", "tea-a", "", "", map[string]any{}, "task"},
			{"bad task ref", "tea-a", "", "", map[string]any{"task": "flw-a"}, "task ID"},
			{"string input", "tea-a", "", "", map[string]any{"task": "tsk-a", "input": "bad"}, "input must be"},
			{"missing slug", "tea-a", "[]", "", map[string]any{"task": "my-wf/missing"}, "was not found"},
			{"mismatched workflow slug fallback (WOR-2261)", "tea-a", "", "", map[string]any{"task": "other-wf/my-task"}, "was not found"},
			{"mismatched task name fallback (WOR-2261)", "tea-a", "", "", map[string]any{"task": "my-wf/typo"}, "was not found"},
			{"mismatched version fallback (WOR-2261)", "tea-a", "", "", map[string]any{"task": "my-wf/my-task:v99"}, "was not found"},
			{"multi-row unfiltered fallback (WOR-2261)", "tea-a", multiTaskFallback, "", map[string]any{"task": "my-wf/my-task"}, "was not found"},
			{"unready version fallback for unversioned slug", "tea-a", "", "building", map[string]any{"task": "my-wf/my-task"}, "was not found"},
			{"foreign ID", "tea-other", "", "", map[string]any{"task": "tsk-a"}, "tea-a"},
			{"foreign slug", "tea-other", "", "", map[string]any{"task": "my-wf/my-task"}, "tea-a"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				writes := 0
				versionStatus := tc.versionStatus
				if versionStatus == "" {
					versionStatus = "ready"
				}
				c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "GET /workflows/wfl-a":
						fmt.Fprintf(w, `{"id":"wfl-a","ownerId":%q,"slug":"my-wf"}`, tc.owner)
					case "GET /workflowversions/wfv-a":
						fmt.Fprintf(w, `{"id":"wfv-a","workflowId":"wfl-a","name":"v1","status":%q}`, versionStatus)
					case "GET /tasks/tsk-a":
						io.WriteString(w, `{"id":"tsk-a","name":"my-task","workflowId":"wfl-a","workflowVersionId":"wfv-a"}`)
					case "GET /tasks":
						if tc.tasks != "" {
							io.WriteString(w, tc.tasks)
						} else {
							io.WriteString(w, `[{"task":{"id":"tsk-a","name":"my-task","workflowId":"wfl-a","workflowVersionId":"wfv-a"},"cursor":"next"}]`)
						}
					case "POST /task-runs":
						writes++
						w.WriteHeader(http.StatusAccepted)
					}
				})
				result := invoke(t, c, "start_task_run", tc.args)
				require.True(t, result.IsError)
				require.Contains(t, resultText(t, result), tc.want)
				require.Zero(t, writes)
			})
		}
	})

	t.Run("400 surfaces message without misattribution and 500 names idempotencyKey", func(t *testing.T) {
		for _, tc := range []struct {
			status        int
			body          string
			wantContains  string
			wantReconcile bool
		}{
			{http.StatusBadRequest, `{"message":"invalid task arguments"}`, "invalid task arguments", false},
			{http.StatusInternalServerError, `{"message":"secret input"}`, "same idempotencyKey", true},
		} {
			c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /workflows/wfl-a":
					io.WriteString(w, `{"id":"wfl-a","ownerId":"tea-a"}`)
				case "GET /tasks/tsk-a":
					io.WriteString(w, `{"id":"tsk-a","name":"my-task","workflowId":"wfl-a"}`)
				case "POST /task-runs":
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
				}
			})
			result := invoke(t, c, "start_task_run", map[string]any{"task": "tsk-a", "idempotencyKey": "key-1"})
			require.True(t, result.IsError)
			text := resultText(t, result)
			require.Contains(t, text, tc.wantContains)
			require.Equal(t, tc.wantReconcile, strings.Contains(text, "may already have started"))
			require.NotContains(t, text, "secret")
		}
	})
}

func TestCancelTaskRun(t *testing.T) {
	t.Run("cancels running task run and rejects terminal statuses", func(t *testing.T) {
		status := "running"
		deletes := 0
		c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "GET /workflows/wfl-a":
				io.WriteString(w, `{"id":"wfl-a","ownerId":"tea-a"}`)
			case "GET /tasks/tsk-a":
				io.WriteString(w, `{"id":"tsk-a","name":"my-task","workflowId":"wfl-a"}`)
			case "GET /task-runs/trn-a":
				fmt.Fprintf(w, `{"id":"trn-a","taskId":"tsk-a","status":%q}`, status)
			case "DELETE /task-runs/trn-a":
				deletes++
				w.WriteHeader(http.StatusNoContent)
			}
		})
		got := decodeResult[TaskRunCancellation](t, invoke(t, c, "cancel_task_run", map[string]any{"taskRunId": "trn-a"}))
		require.Equal(t, "trn-a", got.TaskRunID)
		require.True(t, got.Requested)
		require.Contains(t, got.NextStep, "get_workflow_run")
		require.Equal(t, 1, deletes)

		for _, terminalStatus := range []string{"completed", "succeeded", "failed", "canceled"} {
			status = terminalStatus
			result := invoke(t, c, "cancel_task_run", map[string]any{"taskRunId": "trn-a"})
			require.True(t, result.IsError, terminalStatus)
			require.Contains(t, resultText(t, result), "already "+terminalStatus)
		}
		require.Equal(t, 1, deletes)
	})

	t.Run("survives oversized detail response via scanTaskRuns and checks workspace", func(t *testing.T) {
		for _, owner := range []string{"tea-a", "tea-other"} {
			t.Run(owner, func(t *testing.T) {
				deletes := 0
				c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.Method + " " + r.URL.Path {
					case "GET /workflows/wfl-a":
						fmt.Fprintf(w, `{"id":"wfl-a","ownerId":%q}`, owner)
					case "GET /tasks/tsk-a":
						io.WriteString(w, `{"id":"tsk-a","name":"my-task","workflowId":"wfl-a"}`)
					case "GET /task-runs/trn-a":
						fmt.Fprintf(w, `{"id":"trn-a","taskId":"tsk-a","status":"running","results":["%s"]}`, strings.Repeat("x", maxResponseBytes))
					case "GET /task-runs":
						io.WriteString(w, `[{"taskRun":{"id":"trn-a","taskId":"tsk-a","status":"running"},"cursor":"end"}]`)
					case "DELETE /task-runs/trn-a":
						deletes++
						w.WriteHeader(http.StatusNoContent)
					}
				})
				result := invoke(t, c, "cancel_task_run", map[string]any{"taskRunId": "trn-a"})
				require.Equal(t, owner != "tea-a", result.IsError)
				if owner == "tea-a" {
					require.Equal(t, 1, deletes)
				} else {
					require.Zero(t, deletes)
				}
			})
		}
	})
}
