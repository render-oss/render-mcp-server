package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	envvar "github.com/render-oss/render-mcp-server/pkg/client/envvar"
	eventsclient "github.com/render-oss/render-mcp-server/pkg/client/events"
	eventstatuses "github.com/render-oss/render-mcp-server/pkg/client/eventstatuses"
	eventtypes "github.com/render-oss/render-mcp-server/pkg/client/eventtypes"
	"github.com/render-oss/render-mcp-server/pkg/deploy"
	"github.com/render-oss/render-mcp-server/pkg/fakes"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/validate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListServicesTool(t *testing.T) {
	t.Run("no services is an empty array", func(t *testing.T) {
		fakeClient := &fakes.FakeServiceRepoClient{}
		fakeClient.ListServicesWithResponseReturns(&client.ListServicesResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			JSON200:      &client.ServiceList{},
		}, nil)

		result, text := callListServices(t, fakeClient)

		assert.False(t, result.IsError)
		assert.Equal(t, "[]", text)
	})

	t.Run("a success response without a parsed body is an error, not an empty list", func(t *testing.T) {
		fakeClient := &fakes.FakeServiceRepoClient{}
		fakeClient.ListServicesWithResponseReturns(&client.ListServicesResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusOK},
		}, nil)

		result, text := callListServices(t, fakeClient)

		assert.True(t, result.IsError)
		assert.Contains(t, text, "empty body")
	})
}

func TestListServicesToolTypeFilter(t *testing.T) {
	t.Run("type is passed to the API", func(t *testing.T) {
		fakeClient := &fakes.FakeServiceRepoClient{}
		fakeClient.ListServicesWithResponseReturns(&client.ListServicesResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			JSON200:      &client.ServiceList{},
		}, nil)

		result, _ := callListServices(t, fakeClient, map[string]any{"type": "web_service"})

		require.False(t, result.IsError)
		require.Equal(t, 1, fakeClient.ListServicesWithResponseCallCount())
		_, params, _ := fakeClient.ListServicesWithResponseArgsForCall(0)
		assert.Equal(t, &[]client.ServiceType{client.WebService}, params.Type)
	})

	t.Run("an unknown type is rejected before calling the API", func(t *testing.T) {
		fakeClient := &fakes.FakeServiceRepoClient{}

		result, text := callListServices(t, fakeClient, map[string]any{"type": "worker"})

		assert.True(t, result.IsError)
		assert.Contains(t, text, "background_worker")
		assert.Equal(t, 0, fakeClient.ListServicesWithResponseCallCount())
	})
}

func TestListServicesToolCompactMode(t *testing.T) {
	newFake := func() *fakes.FakeServiceRepoClient {
		fakeClient := &fakes.FakeServiceRepoClient{}
		fakeClient.ListServicesWithResponseReturns(&client.ListServicesResponse{
			HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			JSON200: &client.ServiceList{
				{Cursor: "c1", Service: client.Service{Id: "srv-1", Name: "api", Type: client.WebService, OwnerId: "tea-test", Repo: pointers.From("https://github.com/acme/api")}},
			},
		}, nil)
		return fakeClient
	}

	t.Run("compact returns only id, name and type", func(t *testing.T) {
		result, text := callListServices(t, newFake(), map[string]any{"mode": "compact"})

		require.False(t, result.IsError)
		assert.JSONEq(t, `[{"id":"srv-1","name":"api","type":"web_service"}]`, text)
	})

	t.Run("full is the default and keeps the whole service", func(t *testing.T) {
		result, text := callListServices(t, newFake())

		require.False(t, result.IsError)
		assert.Contains(t, text, `"ownerId":"tea-test"`)
		assert.Contains(t, text, "github.com/acme/api")
	})

	t.Run("an unknown mode is rejected before calling the API", func(t *testing.T) {
		fakeClient := newFake()

		result, text := callListServices(t, fakeClient, map[string]any{"mode": "summary"})

		assert.True(t, result.IsError)
		assert.Contains(t, text, "full or compact")
		assert.Equal(t, 0, fakeClient.ListServicesWithResponseCallCount())
	})
}

func callListServices(t *testing.T, fakeClient *fakes.FakeServiceRepoClient, args ...map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	request := mcp.CallToolRequest{}
	if len(args) > 0 {
		request.Params.Arguments = args[0]
	}
	result, err := listServices(NewRepo(fakeClient)).Handler(createTestContext(t, "tea-test"), request)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	return result, text.Text
}

// ListAll requests the next page with this cursor, so it has to come from the
// last service on the page.
func TestListServicesPageReturnsCursorOfLastService(t *testing.T) {
	fakeClient := &fakes.FakeServiceRepoClient{}
	fakeClient.ListServicesWithResponseReturns(&client.ListServicesResponse{
		JSON200: &client.ServiceList{
			{Cursor: "cursor-first", Service: client.Service{Id: "srv-1"}},
			{Cursor: "cursor-last", Service: client.Service{Id: "srv-2"}},
		},
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)

	_, cursor, err := NewRepo(fakeClient).listPage(t.Context(), &client.ListServicesParams{})

	require.NoError(t, err)
	require.NotNil(t, cursor)
	assert.Equal(t, "cursor-last", *cursor)
}

func TestUpdateEnvVarsTool(t *testing.T) {
	ownerId := "own-123456"
	serviceId := "srv-123456"
	deployId := "dep-123456"
	existingEnvVars := []*client.EnvVar{
		{Key: "KEY1", Value: "old_value1"},
		{Key: "KEY2", Value: "old_value2"},
	}
	newEnvVars := []envvar.EnvVarInput{
		envVarInput("KEY1", "new_value1"),
		envVarInput("KEY3", "new_value3"),
	}
	sensitiveInfo := "sensitive information"

	tests := []struct {
		name             string
		replace          bool
		deploy           *bool
		expectedEnvVars  []envvar.EnvVarInput
		expectedResponse string
		expectedDeploys  int
	}{
		{
			name:             "Replace existing env vars, does not include sensitive info",
			replace:          true,
			expectedEnvVars:  newEnvVars,
			expectedResponse: "A new deploy has been triggered to pick up the changes.",
			expectedDeploys:  1,
		},
		{
			name:    "Merge with existing env vars, does not include sensitive info",
			replace: false,
			expectedEnvVars: []envvar.EnvVarInput{
				envVarInput("KEY1", "new_value1"),
				envVarInput("KEY2", "old_value2"),
				envVarInput("KEY3", "new_value3"),
			},
			expectedResponse: "A new deploy has been triggered to pick up the changes.",
			expectedDeploys:  1,
		},
		{
			name:             "deploy=true triggers a deploy",
			replace:          true,
			deploy:           pointers.From(true),
			expectedEnvVars:  newEnvVars,
			expectedResponse: "A new deploy has been triggered to pick up the changes.",
			expectedDeploys:  1,
		},
		{
			name:             "deploy=false saves without deploying",
			replace:          true,
			deploy:           pointers.From(false),
			expectedEnvVars:  newEnvVars,
			expectedResponse: "No deploy was triggered",
			expectedDeploys:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeServiceRepoClient{}
			repo := NewRepo(fakeClient)

			fakeDeployClient := &fakes.FakeDeployRepoClient{}
			deployRepo := deploy.NewRepo(fakeDeployClient)

			fakeClient.RetrieveServiceWithResponseReturns(&client.RetrieveServiceResponse{
				JSON200: &client.Service{Id: serviceId, OwnerId: ownerId},
				HTTPResponse: &http.Response{
					StatusCode: 200,
				},
			}, nil)

			fakeDeployClient.RetrieveServiceWithResponseReturns(&client.RetrieveServiceResponse{
				JSON200: &client.Service{Id: serviceId, OwnerId: ownerId},
				HTTPResponse: &http.Response{
					StatusCode: 200,
				},
			}, nil)

			if !tt.replace {
				fakeClient.GetEnvVarsForServiceWithResponseReturns(&client.GetEnvVarsForServiceResponse{
					JSON200: pointers.From(envVarsWithCursor(existingEnvVars)),
					HTTPResponse: &http.Response{
						StatusCode: 200,
					},
				}, nil)
			}

			fakeClient.UpdateEnvVarsForServiceWithResponseReturns(&client.UpdateEnvVarsForServiceResponse{
				HTTPResponse: &http.Response{
					StatusCode: 200,
				},
				Body: []byte(sensitiveInfo),
			}, nil)

			fakeDeployClient.CreateDeployWithResponseReturns(&client.CreateDeployResponse{
				JSON201: &client.Deploy{Id: deployId},
				HTTPResponse: &http.Response{
					StatusCode: 201,
				},
			}, nil)

			request := mcp.CallToolRequest{}
			request.Params.Arguments = map[string]interface{}{
				"serviceId": serviceId,
				"replace":   tt.replace,
				"envVars":   envVarInputsAsParams(newEnvVars),
			}
			if tt.deploy != nil {
				request.Params.Arguments.(map[string]interface{})["deploy"] = *tt.deploy
			}

			tool := updateEnvVars(repo, deployRepo)
			result, err := tool.Handler(createTestContext(t, ownerId), request)

			assert.NoError(t, err)
			assert.NotNil(t, result)

			for _, content := range result.Content {
				if textContent, ok := content.(mcp.TextContent); ok {
					assert.Contains(t, textContent.Text, "Environment variables updated.")
					assert.Contains(t, textContent.Text, tt.expectedResponse)
					if tt.expectedDeploys > 0 {
						assert.Contains(t, textContent.Text, deployId)
					}
					// Verify that we don't include sensitive info
					assert.NotContains(t, textContent.Text, sensitiveInfo)
				}
			}

			assert.Equal(t, 1, fakeClient.UpdateEnvVarsForServiceWithResponseCallCount())
			assert.Equal(t, tt.expectedDeploys, fakeDeployClient.CreateDeployWithResponseCallCount())

			_, _, updateEnvVarInput, _ := fakeClient.UpdateEnvVarsForServiceWithResponseArgsForCall(0)
			if tt.replace {
				assert.Equal(t, 0, fakeClient.GetEnvVarsForServiceWithResponseCallCount())
				assert.Equal(t, tt.expectedEnvVars, updateEnvVarInput)
			} else {
				// Verify that when we're not replacing, we get the existing env vars and set a
				// a merged list of env vars
				assert.Equal(t, 1, fakeClient.GetEnvVarsForServiceWithResponseCallCount())
				assert.ElementsMatch(t, tt.expectedEnvVars, updateEnvVarInput)
			}

		})
	}
}

func TestUpdateEnvVarsToolWorkspaceMismatch(t *testing.T) {
	fakeClient := &fakes.FakeServiceRepoClient{}
	repo := NewRepo(fakeClient)

	fakeDeployClient := &fakes.FakeDeployRepoClient{}
	deployRepo := deploy.NewRepo(fakeDeployClient)

	// The service belongs to a different workspace than the session's.
	fakeClient.RetrieveServiceWithResponseReturns(&client.RetrieveServiceResponse{
		JSON200: &client.Service{Id: "srv-123456", OwnerId: "own-123456"},
		HTTPResponse: &http.Response{
			StatusCode: 200,
		},
	}, nil)

	request := mcp.CallToolRequest{}
	request.Params.Arguments = map[string]interface{}{
		"serviceId": "srv-123456",
		"replace":   true,
		"envVars":   envVarInputsAsParams([]envvar.EnvVarInput{envVarInput("KEY1", "value1")}),
	}

	tool := updateEnvVars(repo, deployRepo)
	result, err := tool.Handler(createTestContext(t, "own-other"), request)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.IsError)
	// The env vars must not be mutated when the workspace check fails.
	assert.Equal(t, 0, fakeClient.UpdateEnvVarsForServiceWithResponseCallCount())
	assert.Equal(t, 0, fakeDeployClient.CreateDeployWithResponseCallCount())
}

func TestListEnvVarsTool(t *testing.T) {
	ownedService := &client.RetrieveServiceResponse{
		JSON200:      &client.Service{Id: "srv-123", OwnerId: "own-123"},
		HTTPResponse: &http.Response{StatusCode: 200},
	}
	tests := []struct {
		name          string
		serviceId     string
		workspace     string
		envVarsStatus int
		wantError     string
		wantKeys      []string
		wantEnvCalls  int
	}{
		{
			name:          "returns sorted names without values",
			serviceId:     " srv-123 ",
			workspace:     "own-123",
			envVarsStatus: 200,
			wantKeys:      []string{"API_KEY", "DATABASE_URL"},
			wantEnvCalls:  1,
		},
		{
			name:      "refuses a service in another workspace before reading env vars",
			serviceId: "srv-123",
			workspace: "own-other",
			wantError: "own-123",
		},
		{
			name:      "rejects a Postgres ID",
			serviceId: "dpg-123",
			workspace: "own-123",
			wantError: "not a service",
		},
		{
			name:          "reports an API error",
			serviceId:     "srv-123",
			workspace:     "own-123",
			envVarsStatus: 500,
			wantError:     "500",
			wantEnvCalls:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeServiceRepoClient{}
			fakeClient.RetrieveServiceWithResponseReturns(ownedService, nil)
			fakeClient.GetEnvVarsForServiceWithResponseReturns(&client.GetEnvVarsForServiceResponse{
				JSON200: &[]client.EnvVarWithCursor{
					{EnvVar: client.EnvVar{Key: "DATABASE_URL", Value: "secret-db"}, Cursor: "c1"},
					{EnvVar: client.EnvVar{Key: "API_KEY", Value: "secret-key"}, Cursor: "c2"},
				},
				HTTPResponse: &http.Response{StatusCode: tt.envVarsStatus},
			}, nil)

			request := mcp.CallToolRequest{}
			request.Params.Arguments = map[string]any{"serviceId": tt.serviceId}
			result, err := listEnvVars(NewRepo(fakeClient)).Handler(createTestContext(t, tt.workspace), request)

			require.NoError(t, err)
			text := result.Content[0].(mcp.TextContent).Text
			assert.Equal(t, tt.wantEnvCalls, fakeClient.GetEnvVarsForServiceWithResponseCallCount())
			assert.NotContains(t, text, "secret")
			if tt.wantError != "" {
				assert.True(t, result.IsError)
				assert.Contains(t, text, tt.wantError)
				return
			}
			require.False(t, result.IsError, text)
			var got struct {
				ServiceId string   `json:"serviceId"`
				Keys      []string `json:"keys"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &got))
			assert.Equal(t, tt.wantKeys, got.Keys)
			assert.Equal(t, "srv-123", got.ServiceId)
			_, gotServiceId, _, _ := fakeClient.GetEnvVarsForServiceWithResponseArgsForCall(0)
			assert.Equal(t, "srv-123", gotServiceId)
		})
	}
}

func envVarInput(key, value string) envvar.EnvVarInput {
	var input envvar.EnvVarInput
	input.FromEnvVarKeyValue(envvar.EnvVarKeyValue{
		Key:   key,
		Value: value,
	})
	return input
}

func envVarsWithCursor(envVars []*client.EnvVar) []client.EnvVarWithCursor {
	envVarsWithCursor := make([]client.EnvVarWithCursor, 0, len(envVars))
	for i, envVar := range envVars {
		envVarsWithCursor = append(envVarsWithCursor, client.EnvVarWithCursor{
			EnvVar: *envVar,
			Cursor: client.Cursor(fmt.Sprintf("%d", i)),
		})
	}
	return envVarsWithCursor
}

func envVarInputsAsParams(envVars []envvar.EnvVarInput) []interface{} {
	envVarsAsParams := make([]interface{}, 0, len(envVars))
	for _, envVar := range envVars {
		kv, _ := envVar.AsEnvVarKeyValue()
		envVarsAsParams = append(envVarsAsParams, map[string]interface{}{
			"key":   kv.Key,
			"value": kv.Value,
		})
	}
	return envVarsAsParams
}

func TestCreateWebServiceTool(t *testing.T) {
	ownerId := "own-123456"
	serviceName := "test-web-service"
	runtime := "node"
	buildCommand := "npm install"
	startCommand := "npm start"

	tests := []struct {
		name         string
		plan         *string
		expectedPlan *client.Plan
	}{
		{
			name:         "Create web service with no plan defaults to free",
			plan:         nil,
			expectedPlan: pointers.From(client.Plan("free")),
		},
		{
			name:         "Create web service with free plan",
			plan:         pointers.From("free"),
			expectedPlan: pointers.From(client.Plan("free")),
		},
		{
			name:         "Create web service with starter plan",
			plan:         pointers.From("starter"),
			expectedPlan: pointers.From(client.PlanStarter),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeServiceRepoClient{}
			repo := NewRepo(fakeClient)

			fakeClient.CreateServiceWithResponseReturns(&client.CreateServiceResponse{
				JSON201: &client.ServiceAndDeploy{
					Service: &client.Service{
						Id:   "srv-web-123",
						Name: serviceName,
						Type: client.WebService,
					},
				},
				HTTPResponse: &http.Response{
					StatusCode: 201,
				},
			}, nil)

			ctx := createTestContext(t, ownerId)

			args := map[string]any{
				"name":         serviceName,
				"runtime":      runtime,
				"buildCommand": buildCommand,
				"startCommand": startCommand,
			}
			if tt.plan != nil {
				args["plan"] = *tt.plan
			}
			request := mcp.CallToolRequest{}
			request.Params.Arguments = args

			tool := createWebService(repo)
			result, err := tool.Handler(ctx, request)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.IsError, "expected no error but got: %v", result.Content)

			assert.Equal(t, 1, fakeClient.CreateServiceWithResponseCallCount())
			_, requestBody, _ := fakeClient.CreateServiceWithResponseArgsForCall(0)
			assert.Equal(t, serviceName, requestBody.Name)
			assert.Equal(t, ownerId, requestBody.OwnerId)
			assert.Equal(t, client.WebService, requestBody.Type)

			webServiceDetails, err := requestBody.ServiceDetails.AsWebServiceDetailsPOST()
			assert.NoError(t, err)
			assert.Equal(t, client.ServiceRuntime(runtime), webServiceDetails.Runtime)
			assert.Equal(t, tt.expectedPlan, webServiceDetails.Plan)
		})
	}
}

func TestCreateServiceRuntimeSchema(t *testing.T) {
	for _, tool := range []mcp.Tool{createWebService(nil).Tool, createCronJob(nil).Tool} {
		t.Run(tool.Name, func(t *testing.T) {
			for _, param := range []string{"buildCommand", "startCommand", "dockerfilePath", "dockerContext", "dockerCommand"} {
				assert.NotContains(t, tool.InputSchema.Required, param)
			}
			for param, wantDefault := range map[string]string{
				"dockerfilePath": "./Dockerfile",
				"dockerContext":  ".",
				"dockerCommand":  "",
			} {
				property, ok := tool.InputSchema.Properties[param].(map[string]any)
				require.True(t, ok, "missing property %s", param)
				assert.Equal(t, wantDefault, property["default"], "default for %s", param)
			}
		})
	}
}

func TestCreateServiceRuntimeDetails(t *testing.T) {
	tests := []struct {
		name        string
		runtime     string
		params      map[string]any
		wantDetails string
	}{
		{
			name:        "native commands",
			runtime:     "node",
			params:      map[string]any{"buildCommand": "npm install", "startCommand": "npm start"},
			wantDetails: `{"buildCommand":"npm install","startCommand":"npm start"}`,
		},
		{
			name:        "Docker without overrides",
			runtime:     "docker",
			wantDetails: `{"dockerfilePath":"./Dockerfile","dockerContext":".","dockerCommand":""}`,
		},
		{
			name:        "Dockerfile path only",
			runtime:     "docker",
			params:      map[string]any{"dockerfilePath": "deploy/Dockerfile"},
			wantDetails: `{"dockerfilePath":"deploy/Dockerfile","dockerContext":".","dockerCommand":""}`,
		},
		{
			name:        "Docker context only",
			runtime:     "docker",
			params:      map[string]any{"dockerContext": "app"},
			wantDetails: `{"dockerfilePath":"./Dockerfile","dockerContext":"app","dockerCommand":""}`,
		},
		{
			name:        "Docker command only",
			runtime:     "docker",
			params:      map[string]any{"dockerCommand": "./run"},
			wantDetails: `{"dockerfilePath":"./Dockerfile","dockerContext":".","dockerCommand":"./run"}`,
		},
		{
			name:        "all Docker overrides",
			runtime:     "docker",
			params:      map[string]any{"dockerfilePath": "deploy/Dockerfile", "dockerContext": "app", "dockerCommand": "./run"},
			wantDetails: `{"dockerfilePath":"deploy/Dockerfile","dockerContext":"app","dockerCommand":"./run"}`,
		},
	}

	for name, buildRequest := range map[string]func(context.Context, mcp.CallToolRequest) (*client.CreateServiceJSONRequestBody, error){
		"web service": createValidatedWebServiceRequest,
		"cron job":    createValidatedCronJobRequest,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := createTestContext(t, "own-123")
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					args := map[string]any{"name": "test-service", "runtime": tt.runtime}
					if name == "cron job" {
						args["schedule"] = "0 * * * *"
					}
					for key, value := range tt.params {
						args[key] = value
					}
					request := mcp.CallToolRequest{}
					request.Params.Arguments = args

					body, err := buildRequest(ctx, request)
					require.NoError(t, err)
					data, err := json.Marshal(body.ServiceDetails)
					require.NoError(t, err)
					var decoded struct {
						Runtime            string          `json:"runtime"`
						EnvSpecificDetails json.RawMessage `json:"envSpecificDetails"`
					}
					require.NoError(t, json.Unmarshal(data, &decoded))
					assert.Equal(t, tt.runtime, decoded.Runtime)
					assert.JSONEq(t, tt.wantDetails, string(decoded.EnvSpecificDetails))
				})
			}
		})
	}
}

func TestCreateServiceRuntimeValidation(t *testing.T) {
	tests := []struct {
		name      string
		args      map[string]any
		wantError string
	}{
		{
			name:      "missing build command",
			args:      map[string]any{"runtime": "node", "startCommand": "npm start"},
			wantError: "required parameter not present: buildCommand",
		},
		{
			name:      "missing start command",
			args:      map[string]any{"runtime": "node", "buildCommand": "npm install"},
			wantError: "required parameter not present: startCommand",
		},
	}

	for name, buildRequest := range map[string]func(context.Context, mcp.CallToolRequest) (*client.CreateServiceJSONRequestBody, error){
		"web service": createValidatedWebServiceRequest,
		"cron job":    createValidatedCronJobRequest,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := createTestContext(t, "own-123")
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					args := map[string]any{"name": "test-service"}
					if name == "cron job" {
						args["schedule"] = "0 * * * *"
					}
					for key, value := range tt.args {
						args[key] = value
					}
					request := mcp.CallToolRequest{}
					request.Params.Arguments = args

					_, err := buildRequest(ctx, request)
					require.EqualError(t, err, tt.wantError)
				})
			}
		})
	}
}

func TestCreateServiceSchemaAdvertisesRootDirAndHealthCheckPath(t *testing.T) {
	for _, tool := range []mcp.Tool{createWebService(nil).Tool, createStaticSite(nil).Tool, createCronJob(nil).Tool} {
		assert.Contains(t, tool.InputSchema.Properties, "rootDir", tool.Name)
	}
	assert.Contains(t, createWebService(nil).Tool.InputSchema.Properties, "healthCheckPath")
}

func TestCreateServiceRootDir(t *testing.T) {
	tests := []struct {
		name      string
		rootDir   *string
		want      *string
		wantError string
	}{
		{name: "omitted", rootDir: nil, want: nil},
		{name: "subdirectory", rootDir: pointers.From("backend"), want: pointers.From("backend")},
		{name: "padded subdirectory is trimmed", rootDir: pointers.From(" backend "), want: pointers.From("backend")},
		{name: "absolute path", rootDir: pointers.From("/backend"), wantError: "rootDir must be a subdirectory path"},
		{name: "padded absolute path", rootDir: pointers.From(" /backend"), wantError: "rootDir must be a subdirectory path"},
		{name: "blank", rootDir: pointers.From("  "), wantError: "rootDir must be a subdirectory path"},
	}

	ctx := createTestContext(t, "own-123")
	for name, buildRequest := range map[string]func(context.Context, mcp.CallToolRequest) (*client.CreateServiceJSONRequestBody, error){
		"web service": createValidatedWebServiceRequest,
		"static site": createValidatedStaticSiteRequest,
		"cron job":    createValidatedCronJobRequest,
	} {
		for _, tt := range tests {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				args := map[string]any{
					"name":         "test-service",
					"runtime":      "node",
					"buildCommand": "npm install",
					"startCommand": "npm start",
					"schedule":     "0 * * * *",
				}
				if tt.rootDir != nil {
					args["rootDir"] = *tt.rootDir
				}
				request := mcp.CallToolRequest{}
				request.Params.Arguments = args

				body, err := buildRequest(ctx, request)
				if tt.wantError != "" {
					require.ErrorContains(t, err, tt.wantError)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.want, body.RootDir)
			})
		}
	}
}

func TestCreateWebServiceHealthCheckPath(t *testing.T) {
	tests := []struct {
		name      string
		path      *string
		want      *string
		wantError string
	}{
		{name: "omitted", path: nil, want: nil},
		{name: "absolute path", path: pointers.From("/healthz"), want: pointers.From("/healthz")},
		{name: "missing leading slash", path: pointers.From("healthz"), wantError: "healthCheckPath must start with '/'"},
		{name: "empty", path: pointers.From(""), wantError: "Omit it to create the service without a health check"},
	}

	ctx := createTestContext(t, "own-123")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := map[string]any{
				"name":         "test-service",
				"runtime":      "node",
				"buildCommand": "npm install",
				"startCommand": "npm start",
			}
			if tt.path != nil {
				args["healthCheckPath"] = *tt.path
			}
			request := mcp.CallToolRequest{}
			request.Params.Arguments = args

			body, err := createValidatedWebServiceRequest(ctx, request)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			details, err := body.ServiceDetails.AsWebServiceDetailsPOST()
			require.NoError(t, err)
			assert.Equal(t, tt.want, details.HealthCheckPath)
		})
	}
}

func TestCreateCronJobToolRejectsInvalidSchedule(t *testing.T) {
	ctx := createTestContext(t, "own-123")

	for _, schedule := range []string{"every day", "99 99 * * *", "0 0 * *", "*/0 * * * *"} {
		t.Run(schedule, func(t *testing.T) {
			fakeClient := &fakes.FakeServiceRepoClient{}
			request := mcp.CallToolRequest{}
			request.Params.Arguments = map[string]any{
				"name":         "test-service",
				"runtime":      "node",
				"buildCommand": "npm install",
				"startCommand": "npm start",
				"schedule":     schedule,
			}

			result, err := createCronJob(NewRepo(fakeClient)).Handler(ctx, request)

			require.NoError(t, err)
			require.True(t, result.IsError)
			assert.Contains(t, result.Content[0].(mcp.TextContent).Text, "invalid schedule expression")
			assert.Zero(t, fakeClient.CreateServiceWithResponseCallCount())
		})
	}
}

func TestCreateCronJobTool(t *testing.T) {
	ownerId := "own-123456"
	cronJobName := "test-cron-job"
	schedule := "0 0 * * *"
	runtime := "node"
	buildCommand := "npm install"
	startCommand := "node scripts/cleanup.js"
	repo := "https://github.com/test/repo.git"
	branch := "main"
	plan := "starter"
	region := "oregon"
	autoDeploy := "yes"
	envVars := []interface{}{
		map[string]interface{}{
			"key":   "NODE_ENV",
			"value": "production",
		},
	}

	tests := []struct {
		name                 string
		params               map[string]interface{}
		expectedServiceType  client.ServiceType
		expectedResponseCode int
		expectError          bool
		validateRequestBody  func(*testing.T, client.CreateServiceJSONRequestBody)
	}{
		{
			name: "Create cron job with all required params",
			params: map[string]interface{}{
				"name":         cronJobName,
				"schedule":     schedule,
				"runtime":      runtime,
				"buildCommand": buildCommand,
				"startCommand": startCommand,
			},
			expectedServiceType:  client.CronJob,
			expectedResponseCode: 201,
			expectError:          false,
			validateRequestBody: func(t *testing.T, body client.CreateServiceJSONRequestBody) {
				assert.Equal(t, cronJobName, body.Name)
				assert.Equal(t, ownerId, body.OwnerId)
				assert.Equal(t, client.CronJob, body.Type)

				cronJobDetails, err := body.ServiceDetails.AsCronJobDetailsPOST()
				assert.NoError(t, err)
				assert.Equal(t, client.ServiceRuntime(runtime), cronJobDetails.Runtime)
				assert.Equal(t, schedule, cronJobDetails.Schedule)
				assert.NotNil(t, cronJobDetails.EnvSpecificDetails)

				envDetails, err := cronJobDetails.EnvSpecificDetails.AsNativeEnvironmentDetails()
				assert.NoError(t, err)
				assert.Equal(t, buildCommand, envDetails.BuildCommand)
				assert.Equal(t, startCommand, envDetails.StartCommand)
			},
		},
		{
			name: "Create cron job with all optional params",
			params: map[string]interface{}{
				"name":         cronJobName,
				"schedule":     schedule,
				"runtime":      runtime,
				"buildCommand": buildCommand,
				"startCommand": startCommand,
				"repo":         repo,
				"branch":       branch,
				"plan":         plan,
				"region":       region,
				"autoDeploy":   autoDeploy,
				"envVars":      envVars,
			},
			expectedServiceType:  client.CronJob,
			expectedResponseCode: 201,
			expectError:          false,
			validateRequestBody: func(t *testing.T, body client.CreateServiceJSONRequestBody) {
				assert.Equal(t, cronJobName, body.Name)
				assert.Equal(t, ownerId, body.OwnerId)
				assert.Equal(t, client.CronJob, body.Type)
				assert.NotNil(t, body.Repo)
				assert.Equal(t, repo, *body.Repo)
				assert.NotNil(t, body.Branch)
				assert.Equal(t, branch, *body.Branch)
				assert.NotNil(t, body.AutoDeploy)
				assert.Equal(t, client.AutoDeploy(autoDeploy), *body.AutoDeploy)
				assert.NotNil(t, body.EnvVars)

				cronJobDetails, err := body.ServiceDetails.AsCronJobDetailsPOST()
				assert.NoError(t, err)
				assert.Equal(t, client.ServiceRuntime(runtime), cronJobDetails.Runtime)
				assert.Equal(t, schedule, cronJobDetails.Schedule)
				assert.NotNil(t, cronJobDetails.Plan)
				assert.Equal(t, client.PaidPlanStarter, *cronJobDetails.Plan)
				assert.NotNil(t, cronJobDetails.Region)
				assert.Equal(t, client.Region(region), *cronJobDetails.Region)
			},
		},
		{
			name: "Create cron job with different schedule - every 15 minutes",
			params: map[string]interface{}{
				"name":         cronJobName,
				"schedule":     "*/15 * * * *",
				"runtime":      "python",
				"buildCommand": "pip install -r requirements.txt",
				"startCommand": "python scripts/process.py",
			},
			expectedServiceType:  client.CronJob,
			expectedResponseCode: 201,
			expectError:          false,
			validateRequestBody: func(t *testing.T, body client.CreateServiceJSONRequestBody) {
				cronJobDetails, err := body.ServiceDetails.AsCronJobDetailsPOST()
				assert.NoError(t, err)
				assert.Equal(t, "*/15 * * * *", cronJobDetails.Schedule)
				assert.Equal(t, client.ServiceRuntime("python"), cronJobDetails.Runtime)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeServiceRepoClient{}
			repo := NewRepo(fakeClient)

			// Mock the CreateService response
			fakeClient.CreateServiceWithResponseReturns(&client.CreateServiceResponse{
				JSON201: &client.ServiceAndDeploy{
					Service: &client.Service{
						Id:   "srv-cron-123",
						Name: cronJobName,
						Type: client.CronJob,
					},
				},
				HTTPResponse: &http.Response{
					StatusCode: tt.expectedResponseCode,
				},
			}, nil)

			// Create a test context with a session
			ctx := createTestContext(t, ownerId)

			// Build the request
			request := mcp.CallToolRequest{}
			request.Params.Arguments = tt.params

			// Call the tool
			tool := createCronJob(repo)
			result, err := tool.Handler(ctx, request)

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.NotNil(t, result)

			// Verify CreateService was called
			assert.Equal(t, 1, fakeClient.CreateServiceWithResponseCallCount())

			// Get the request body and validate it
			_, requestBody, _ := fakeClient.CreateServiceWithResponseArgsForCall(0)
			tt.validateRequestBody(t, requestBody)

			// Verify the response contains the service ID
			for _, content := range result.Content {
				if textContent, ok := content.(mcp.TextContent); ok {
					assert.Contains(t, textContent.Text, "srv-cron-123")
					assert.Contains(t, textContent.Text, cronJobName)
				}
			}
		})
	}
}

// createTestContext creates a test context with a session that has the given workspace ID
func createTestContext(t *testing.T, workspaceID string) context.Context {
	t.Helper()
	t.Setenv("RENDER_CONFIG_PATH", filepath.Join(t.TempDir(), "mcp-server.yaml"))
	ctx := session.ContextWithStdioSession(context.Background())
	sess := session.FromContext(ctx)
	sess.SetWorkspace(ctx, workspaceID)
	return ctx
}

func TestMergeEnvVars(t *testing.T) {
	tests := []struct {
		name          string
		oldEnvVars    []*client.EnvVar
		newEnvVars    []envvar.EnvVarInput
		expected      []envvar.EnvVarInput
		expectedError string
	}{
		{
			name:       "Empty old env vars, non-empty new env vars",
			oldEnvVars: []*client.EnvVar{},
			newEnvVars: []envvar.EnvVarInput{
				envVarInput("KEY1", "value1"),
				envVarInput("KEY2", "value2"),
			},
			expected: []envvar.EnvVarInput{
				envVarInput("KEY1", "value1"),
				envVarInput("KEY2", "value2"),
			},
		},
		{
			name: "Non-empty old env vars, empty new env vars",
			oldEnvVars: []*client.EnvVar{
				{Key: "KEY1", Value: "value1"},
				{Key: "KEY2", Value: "value2"},
			},
			newEnvVars: []envvar.EnvVarInput{},
			expected: []envvar.EnvVarInput{
				envVarInput("KEY1", "value1"),
				envVarInput("KEY2", "value2"),
			},
		},
		{
			name: "No overlapping keys",
			oldEnvVars: []*client.EnvVar{
				{Key: "KEY1", Value: "value1"},
				{Key: "KEY2", Value: "value2"},
			},
			newEnvVars: []envvar.EnvVarInput{
				envVarInput("KEY3", "value3"),
				envVarInput("KEY4", "value4"),
			},
			expected: []envvar.EnvVarInput{
				envVarInput("KEY1", "value1"),
				envVarInput("KEY2", "value2"),
				envVarInput("KEY3", "value3"),
				envVarInput("KEY4", "value4"),
			},
		},
		{
			name: "Some overlapping keys",
			oldEnvVars: []*client.EnvVar{
				{Key: "KEY1", Value: "old_value1"},
				{Key: "KEY2", Value: "old_value2"},
				{Key: "KEY3", Value: "value3"},
			},
			newEnvVars: []envvar.EnvVarInput{
				envVarInput("KEY1", "new_value1"),
				envVarInput("KEY2", "new_value2"),
				envVarInput("KEY4", "value4"),
			},
			expected: []envvar.EnvVarInput{
				envVarInput("KEY1", "new_value1"),
				envVarInput("KEY2", "new_value2"),
				envVarInput("KEY3", "value3"),
				envVarInput("KEY4", "value4"),
			},
		},
		{
			name: "All overlapping keys",
			oldEnvVars: []*client.EnvVar{
				{Key: "KEY1", Value: "old_value1"},
				{Key: "KEY2", Value: "old_value2"},
			},
			newEnvVars: []envvar.EnvVarInput{
				envVarInput("KEY1", "new_value1"),
				envVarInput("KEY2", "new_value2"),
			},
			expected: []envvar.EnvVarInput{
				envVarInput("KEY1", "new_value1"),
				envVarInput("KEY2", "new_value2"),
			},
		},
		{
			name:       "Empty both old and new env vars",
			oldEnvVars: []*client.EnvVar{},
			newEnvVars: []envvar.EnvVarInput{},
			expected:   []envvar.EnvVarInput{},
		},
		{
			name: "Case sensitivity in keys",
			oldEnvVars: []*client.EnvVar{
				{Key: "key", Value: "value"},
				{Key: "KEY", Value: "VALUE"},
			},
			newEnvVars: []envvar.EnvVarInput{
				envVarInput("Key", "newValue"),
			},
			expected: []envvar.EnvVarInput{
				envVarInput("KEY", "VALUE"),
				envVarInput("Key", "newValue"),
				envVarInput("key", "value"),
			},
		},
		{
			name: "Special characters in keys",
			oldEnvVars: []*client.EnvVar{
				{Key: "DATABASE_URL", Value: "postgres://user:pass@localhost:5432/db"},
			},
			newEnvVars: []envvar.EnvVarInput{
				envVarInput("API_KEY", "abcd1234"),
			},
			expected: []envvar.EnvVarInput{
				envVarInput("API_KEY", "abcd1234"),
				envVarInput("DATABASE_URL", "postgres://user:pass@localhost:5432/db"),
			},
		},
		{
			name: "Empty values",
			oldEnvVars: []*client.EnvVar{
				{Key: "EMPTY_KEY", Value: ""},
			},
			newEnvVars: []envvar.EnvVarInput{
				envVarInput("ANOTHER_EMPTY", ""),
			},
			expected: []envvar.EnvVarInput{
				envVarInput("ANOTHER_EMPTY", ""),
				envVarInput("EMPTY_KEY", ""),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mergedEnvVars, err := mergeEnvVars(tt.oldEnvVars, tt.newEnvVars)

			assert.NoError(t, err, "Expected no error but got one")
			assert.ElementsMatch(t, tt.expected, mergedEnvVars, "Environment variables don't match expected values")
		})
	}
}

// specBasedPlanPattern matches the spec-based compute plan names introduced by
// the plan rename (e.g. "0.5c-512mb", "12c-96g").
var specBasedPlanPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?c-[0-9]+(mb|g)$`)

// planEnumFromTool reads the advertised enum for a tool's "plan" parameter.
func planEnumFromTool(t *testing.T, tool server.ServerTool) []string {
	t.Helper()

	planProp, ok := tool.Tool.InputSchema.Properties["plan"].(map[string]any)
	require.True(t, ok, "tool %q has no plan property", tool.Tool.Name)

	values, ok := planProp["enum"].([]string)
	require.True(t, ok, "tool %q plan property has no string enum", tool.Tool.Name)

	return values
}

// TestServiceToolPlanEnumsAreAccepted pins both service-creating tools' plan
// parameters to the generated enum. Advertising a plan validate.ServicePlan
// rejects is an error the MCP client only discovers by calling the tool, and
// requiring a spec-based name catches a schema that has been pinned to a
// hardcoded list and so no longer picks up newly added plans.
func TestServiceToolPlanEnumsAreAccepted(t *testing.T) {
	repo := NewRepo(&fakes.FakeServiceRepoClient{})

	for _, tool := range []server.ServerTool{createWebService(repo), createCronJob(repo)} {
		t.Run(tool.Tool.Name, func(t *testing.T) {
			plans := planEnumFromTool(t, tool)

			for _, plan := range plans {
				_, err := validate.ServicePlan(plan)
				assert.NoError(t, err, "advertised plan %q is rejected by validate.ServicePlan", plan)
			}

			assert.True(t, slices.ContainsFunc(plans, specBasedPlanPattern.MatchString),
				"no spec-based plan name advertised, got %v", plans)
		})
	}
}

const (
	testOwnerId   = "own-123456"
	testCronJobId = "crn-123456"
)

func newCronJobTestClient(t *testing.T, service client.Service) (*fakes.FakeServiceRepoClient, *Repo) {
	t.Helper()
	fakeClient := &fakes.FakeServiceRepoClient{}
	fakeClient.RetrieveServiceWithResponseReturns(&client.RetrieveServiceResponse{
		JSON200:      &service,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)
	fakeClient.RunCronJobWithResponseReturns(&client.RunCronJobResponse{
		JSON200:      &client.CronJobRun{Id: "crnrun-new", Status: client.CronJobRunStatusPending},
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)
	fakeClient.CancelCronJobRunWithResponseReturns(&client.CancelCronJobRunResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusNoContent},
	}, nil)
	// By default no run is in progress, and the triggered run shows up on the
	// first poll.
	stubRunEvents(fakeClient,
		eventsReply{resp: cronRunEvents(t)},
		eventsReply{resp: cronRunEvents(t, cronRunEvent{runId: "crnrun-new"})},
	)

	repo := NewRepo(fakeClient)
	repo.runRecordedTimeout = 200 * time.Millisecond
	repo.runRecordedPollInterval = time.Millisecond
	return fakeClient, repo
}

type eventsReply struct {
	resp *client.ListEventsResponse
	err  error
}

// stubRunEvents answers the nth ListEvents call with replies[n], repeating
// the last reply once they run out.
func stubRunEvents(fakeClient *fakes.FakeServiceRepoClient, replies ...eventsReply) {
	var mu sync.Mutex
	call := 0
	fakeClient.ListEventsWithResponseStub = func(context.Context, client.ServiceIdParam, *client.ListEventsParams, ...client.RequestEditorFn) (*client.ListEventsResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		reply := replies[min(call, len(replies)-1)]
		call++
		return reply.resp, reply.err
	}
}

func cronJob() client.Service {
	return client.Service{
		Id:        testCronJobId,
		OwnerId:   testOwnerId,
		Type:      client.CronJob,
		Suspended: client.ServiceSuspendedNotSuspended,
	}
}

type cronRunEvent struct {
	ended bool
	runId string
	at    time.Time
}

// cronRunEvents builds a list_events response from events given newest first,
// matching the API's order.
func cronRunEvents(t *testing.T, events ...cronRunEvent) *client.ListEventsResponse {
	t.Helper()
	body := make([]client.ServiceEventWithCursor, 0, len(events))
	for i, e := range events {
		var details eventsclient.ServiceEventDetails
		eventType := eventtypes.ServiceEventTypeCronJobRunStarted
		if e.ended {
			eventType = eventtypes.ServiceEventTypeCronJobRunEnded
			require.NoError(t, details.FromCronJobRunEndedEvent(eventsclient.CronJobRunEndedEvent{
				CronJobRunId: e.runId,
				Status:       eventstatuses.CronJobRunStatusSuccessful,
			}))
		} else {
			require.NoError(t, details.FromCronJobRunStartedEvent(eventsclient.CronJobRunStartedEvent{
				CronJobRunId: e.runId,
			}))
		}
		body = append(body, client.ServiceEventWithCursor{
			Cursor: client.Cursor(fmt.Sprintf("%d", i)),
			Event: eventsclient.ServiceEvent{
				Id:        fmt.Sprintf("evt-%d", i),
				ServiceId: testCronJobId,
				Timestamp: e.at,
				Type:      eventType,
				Details:   details,
			},
		})
	}
	return &client.ListEventsResponse{
		JSON200:      &body,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}
}

func callCronJobTool(t *testing.T, tool server.ServerTool, workspace string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	request := mcp.CallToolRequest{}
	request.Params.Arguments = args
	result, err := tool.Handler(createTestContext(t, workspace), request)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	return result, text.Text
}

func TestRunCronJobTool(t *testing.T) {
	startedAt := time.Date(2026, 11, 13, 17, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		events          []cronRunEvent
		eventsErr       error
		cancelActiveRun bool
		wantRun         bool
		wantText        []string
	}{
		{
			name:     "no recent runs",
			wantRun:  true,
			wantText: []string{`{"run":{"id":"crnrun-new","status":"pending"}}`},
		},
		{
			name: "latest run has ended",
			events: []cronRunEvent{
				{ended: true, runId: "crnrun-1"},
				{runId: "crnrun-1"},
			},
			wantRun:  true,
			wantText: []string{`{"run":{"id":"crnrun-new","status":"pending"}}`},
		},
		{
			name: "refuses while a run is in progress",
			events: []cronRunEvent{
				{runId: "crnrun-2", at: startedAt},
				{ended: true, runId: "crnrun-1"},
				{runId: "crnrun-1"},
			},
			wantRun:  false,
			wantText: []string{"crnrun-2", "2026-11-13T17:00:00Z", "cancelActiveRun"},
		},
		{
			name: "cancels an in-progress run when asked and reports it",
			events: []cronRunEvent{
				{runId: "crnrun-2", at: startedAt},
			},
			cancelActiveRun: true,
			wantRun:         true,
			wantText:        []string{`"canceledRun":{"id":"crnrun-2","startedAt":"2026-11-13T17:00:00Z"}`},
		},
		{
			name:      "refuses when it cannot check for an in-progress run",
			eventsErr: errors.New("connection reset"),
			wantRun:   false,
			wantText:  []string{"connection reset", "cancelActiveRun"},
		},
		{
			name:            "runs anyway when the check fails but canceling was approved",
			eventsErr:       errors.New("connection reset"),
			cancelActiveRun: true,
			wantRun:         true,
			wantText:        []string{`{"run":{"id":"crnrun-new","status":"pending"}}`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient, repo := newCronJobTestClient(t, cronJob())
			// The first call is the in-progress check; later calls are the
			// wait for the new run, which shows up right away.
			recorded := append([]cronRunEvent{{runId: "crnrun-new"}}, tt.events...)
			stubRunEvents(fakeClient,
				eventsReply{resp: cronRunEvents(t, tt.events...), err: tt.eventsErr},
				eventsReply{resp: cronRunEvents(t, recorded...)},
			)

			result, text := callCronJobTool(t, runCronJob(repo), testOwnerId, map[string]any{
				"serviceId":       testCronJobId,
				"cancelActiveRun": tt.cancelActiveRun,
			})

			assert.Equal(t, !tt.wantRun, result.IsError, text)
			for _, want := range tt.wantText {
				assert.Contains(t, text, want)
			}
			if !tt.wantRun {
				assert.Equal(t, 0, fakeClient.RunCronJobWithResponseCallCount())
				return
			}
			require.Equal(t, 1, fakeClient.RunCronJobWithResponseCallCount())
			_, gotId, _ := fakeClient.RunCronJobWithResponseArgsForCall(0)
			assert.Equal(t, testCronJobId, gotId)
			assert.NotContains(t, text, "warning")
		})
	}
}

// The API returns from a trigger before the run's started event exists. Until
// it does, the in-progress check cannot see the run, so run_cron_job waits for
// it and warns the model if it never shows up.
func TestRunCronJobToolWaitsForRunToBeRecorded(t *testing.T) {
	noRuns := eventsReply{resp: cronRunEvents(t)}

	tests := []struct {
		name        string
		polls       []eventsReply
		wantWarning bool
	}{
		{
			name: "started event appears after a few polls",
			polls: []eventsReply{
				noRuns,
				noRuns,
				{resp: cronRunEvents(t, cronRunEvent{runId: "crnrun-new"})},
			},
		},
		{
			name: "only an ended event appears because the run finished fast",
			polls: []eventsReply{
				{resp: cronRunEvents(t, cronRunEvent{ended: true, runId: "crnrun-new"})},
			},
		},
		{
			name: "a failed poll is retried",
			polls: []eventsReply{
				{err: errors.New("connection reset")},
				{resp: cronRunEvents(t, cronRunEvent{runId: "crnrun-new"})},
			},
		},
		{
			name: "another run's event does not count",
			polls: []eventsReply{
				{resp: cronRunEvents(t, cronRunEvent{runId: "crnrun-other"})},
			},
			wantWarning: true,
		},
		{
			name:        "never appears",
			polls:       []eventsReply{noRuns},
			wantWarning: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient, repo := newCronJobTestClient(t, cronJob())
			stubRunEvents(fakeClient, append([]eventsReply{noRuns}, tt.polls...)...)

			result, text := callCronJobTool(t, runCronJob(repo), testOwnerId, map[string]any{"serviceId": testCronJobId})

			// The run was triggered either way, so this is never an error.
			require.False(t, result.IsError, text)
			assert.Contains(t, text, `"run":{"id":"crnrun-new","status":"pending"}`)
			if !tt.wantWarning {
				assert.NotContains(t, text, "warning")
				// One in-progress check, then one poll per reply until found.
				assert.Equal(t, 1+len(tt.polls), fakeClient.ListEventsWithResponseCallCount())
				return
			}
			assert.Contains(t, text, `"warning":"Run crnrun-new was triggered but has not been recorded`)
			assert.Contains(t, text, "would cancel it")
		})
	}
}

// The in-progress check relies on the API accepting several event types
// joined by commas in its one `type` param, and on a lookback long enough to
// cover the 12-hour run limit. Pin both so a change shows up here instead of
// as a silently missed active run.
func TestRunCronJobToolEventQuery(t *testing.T) {
	fakeClient, repo := newCronJobTestClient(t, cronJob())

	before := time.Now().UTC()
	result, text := callCronJobTool(t, runCronJob(repo), testOwnerId, map[string]any{"serviceId": testCronJobId})
	require.False(t, result.IsError, text)

	// Call 0 is the in-progress check and call 1 the wait for the new run;
	// both use the same query.
	require.Equal(t, 2, fakeClient.ListEventsWithResponseCallCount())
	_, gotId, params, _ := fakeClient.ListEventsWithResponseArgsForCall(0)
	assert.Equal(t, testCronJobId, gotId)

	req, err := client.NewListEventsRequest("https://api.render.com/v1", gotId, params)
	require.NoError(t, err)
	assert.Equal(t, []string{"cron_job_run_started,cron_job_run_ended"}, req.URL.Query()["type"])

	require.NotNil(t, params.StartTime)
	assert.True(t, params.StartTime.Before(before.Add(-12*time.Hour)),
		"lookback %s must exceed the 12-hour run limit", before.Sub(*params.StartTime))
}

// Every guard must reject before anything is triggered or canceled.
func TestCronJobToolsRejectBeforeCallingAPI(t *testing.T) {
	webService := cronJob()
	webService.Type = client.WebService
	suspended := cronJob()
	suspended.Suspended = client.ServiceSuspendedSuspended

	tests := []struct {
		name      string
		service   client.Service
		workspace string
		wantText  string
	}{
		{name: "not a cron job", service: webService, workspace: testOwnerId, wantText: "not a cron job"},
		{name: "suspended", service: suspended, workspace: testOwnerId, wantText: "resume_service"},
		{name: "another workspace", service: cronJob(), workspace: "own-other"},
	}

	for _, tt := range tests {
		for _, tool := range []func(*Repo) server.ServerTool{runCronJob, cancelCronJobRun} {
			fakeClient, repo := newCronJobTestClient(t, tt.service)
			st := tool(repo)
			t.Run(st.Tool.Name+"/"+tt.name, func(t *testing.T) {
				result, text := callCronJobTool(t, st, tt.workspace, map[string]any{
					"serviceId":       testCronJobId,
					"cancelActiveRun": true,
				})

				assert.True(t, result.IsError)
				assert.Contains(t, text, tt.wantText)
				assert.Equal(t, 0, fakeClient.RunCronJobWithResponseCallCount())
				assert.Equal(t, 0, fakeClient.CancelCronJobRunWithResponseCallCount())
			})
		}
	}
}

func TestCancelCronJobRunTool(t *testing.T) {
	t.Run("cancels the run", func(t *testing.T) {
		fakeClient, repo := newCronJobTestClient(t, cronJob())

		result, text := callCronJobTool(t, cancelCronJobRun(repo), testOwnerId, map[string]any{"serviceId": testCronJobId})

		require.False(t, result.IsError, text)
		assert.JSONEq(t, `{"serviceId":"crn-123456","canceled":true}`, text)
		require.Equal(t, 1, fakeClient.CancelCronJobRunWithResponseCallCount())
		_, gotId, _ := fakeClient.CancelCronJobRunWithResponseArgsForCall(0)
		assert.Equal(t, testCronJobId, gotId)
	})

	t.Run("surfaces an API error", func(t *testing.T) {
		fakeClient, repo := newCronJobTestClient(t, cronJob())
		fakeClient.CancelCronJobRunWithResponseReturns(&client.CancelCronJobRunResponse{
			Body:         []byte(`{"message":"boom"}`),
			HTTPResponse: &http.Response{StatusCode: http.StatusInternalServerError},
		}, nil)

		result, text := callCronJobTool(t, cancelCronJobRun(repo), testOwnerId, map[string]any{"serviceId": testCronJobId})

		assert.True(t, result.IsError)
		assert.Contains(t, text, "boom")
	})
}

const testServiceId = "srv-123456"

// newSuspensionTestClient returns a fake API that serves the given service and
// accepts suspend and resume calls.
func newSuspensionTestClient(service client.Service) (*fakes.FakeServiceRepoClient, *Repo) {
	fakeClient := &fakes.FakeServiceRepoClient{}
	fakeClient.RetrieveServiceWithResponseReturns(&client.RetrieveServiceResponse{
		JSON200:      &service,
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)
	fakeClient.SuspendServiceWithResponseReturns(&client.SuspendServiceResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusAccepted},
	}, nil)
	fakeClient.ResumeServiceWithResponseReturns(&client.ResumeServiceResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusAccepted},
	}, nil)
	return fakeClient, NewRepo(fakeClient)
}

func runningService(serviceType client.ServiceType) client.Service {
	return client.Service{
		Id:         testServiceId,
		Name:       "storefront",
		OwnerId:    testOwnerId,
		Type:       serviceType,
		Suspended:  client.ServiceSuspendedNotSuspended,
		Suspenders: []client.SuspenderType{},
	}
}

func suspendedService(suspenders ...client.SuspenderType) client.Service {
	service := runningService(client.WebService)
	service.Suspended = client.ServiceSuspendedSuspended
	service.Suspenders = suspenders
	return service
}

func callSuspensionTool(t *testing.T, tool server.ServerTool, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	return callCronJobTool(t, tool, testOwnerId, args)
}

func decodeSuspensionResult(t *testing.T, text string) SuspensionResult {
	t.Helper()
	var result SuspensionResult
	require.NoError(t, json.Unmarshal([]byte(text), &result), text)
	return result
}

func TestSuspendServiceTool(t *testing.T) {
	// The API suspends every service type, so the tool must not turn any away.
	for _, serviceType := range []client.ServiceType{
		client.WebService, client.PrivateService, client.BackgroundWorker, client.StaticSite, client.CronJob,
	} {
		t.Run("suspends a running "+string(serviceType), func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(runningService(serviceType))

			result, text := callSuspensionTool(t, suspendService(repo), map[string]any{"serviceId": testServiceId})

			require.False(t, result.IsError, text)
			got := decodeSuspensionResult(t, text)
			assert.Equal(t, testServiceId, got.ServiceId)
			assert.Equal(t, "storefront", got.Name)
			assert.Equal(t, serviceType, got.Type)
			assert.Equal(t, SuspensionStatusSuspended, got.Status)
			assert.Contains(t, got.Message, "resume_service")
			assert.NotContains(t, text, "suspenders")

			require.Equal(t, 1, fakeClient.SuspendServiceWithResponseCallCount())
			_, gotId, _ := fakeClient.SuspendServiceWithResponseArgsForCall(0)
			assert.Equal(t, testServiceId, gotId)
			assert.Equal(t, 0, fakeClient.ResumeServiceWithResponseCallCount())
		})
	}

	// The API answers 200 rather than 202 when a user is already one of the
	// suspenders, and changes nothing. The tool reads the service again to
	// confirm that instead of assuming it.
	confirmed := []struct {
		name       string
		suspenders []client.SuspenderType
		wantText   []string
	}{
		{
			name:       "by a user",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser},
			wantText:   []string{"while this request was in progress", "nothing was changed", "Call resume_service"},
		},
		{
			name:       "by a user and for billing",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser, client.SuspenderTypeBilling},
			wantText:   []string{"while this request was in progress", "billing", "cannot bring it back"},
		},
	}
	for _, tt := range confirmed {
		t.Run("a 200 confirmed as a suspension "+tt.name+" is reported as already suspended", func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(runningService(client.WebService))
			fakeClient.SuspendServiceWithResponseReturns(&client.SuspendServiceResponse{
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			}, nil)
			after := suspendedService(tt.suspenders...)
			fakeClient.RetrieveServiceWithResponseReturnsOnCall(1, &client.RetrieveServiceResponse{
				JSON200:      &after,
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			}, nil)

			result, text := callSuspensionTool(t, suspendService(repo), map[string]any{"serviceId": testServiceId})

			require.False(t, result.IsError, text)
			got := decodeSuspensionResult(t, text)
			assert.Equal(t, SuspensionStatusAlreadySuspended, got.Status)
			assert.ElementsMatch(t, tt.suspenders, got.Suspenders)
			for _, want := range tt.wantText {
				assert.Contains(t, got.Message, want)
			}
			assert.Equal(t, 2, fakeClient.RetrieveServiceWithResponseCallCount())
			assert.Equal(t, 1, fakeClient.SuspendServiceWithResponseCallCount())
		})
	}

	unconfirmed := []struct {
		name     string
		after    *client.RetrieveServiceResponse
		wantText []string
	}{
		{
			name: "the service still running",
			after: &client.RetrieveServiceResponse{
				JSON200:      pointers.From(runningService(client.WebService)),
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			},
			wantText: []string{"could not be confirmed", "suspended=not_suspended", "suspend_service again"},
		},
		{
			name: "a suspension not by a user",
			after: &client.RetrieveServiceResponse{
				JSON200:      pointers.From(suspendedService(client.SuspenderTypeBilling)),
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			},
			wantText: []string{"could not be confirmed", "[billing]"},
		},
		{
			name: "a failed lookup",
			after: &client.RetrieveServiceResponse{
				Body:         []byte(`{"message":"boom"}`),
				HTTPResponse: &http.Response{StatusCode: http.StatusInternalServerError},
			},
			wantText: []string{"Reading the service again to confirm failed", "boom", "get_service"},
		},
	}
	for _, tt := range unconfirmed {
		t.Run("a 200 followed by "+tt.name+" is an error", func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(runningService(client.WebService))
			fakeClient.SuspendServiceWithResponseReturns(&client.SuspendServiceResponse{
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			}, nil)
			fakeClient.RetrieveServiceWithResponseReturnsOnCall(1, tt.after, nil)

			result, text := callSuspensionTool(t, suspendService(repo), map[string]any{"serviceId": testServiceId})

			require.True(t, result.IsError, text)
			assert.Contains(t, text, "200")
			for _, want := range tt.wantText {
				assert.Contains(t, text, want)
			}
			assert.Equal(t, 2, fakeClient.RetrieveServiceWithResponseCallCount())
		})
	}

	t.Run("a padded serviceId is trimmed", func(t *testing.T) {
		fakeClient, repo := newSuspensionTestClient(runningService(client.WebService))

		result, text := callSuspensionTool(t, suspendService(repo), map[string]any{"serviceId": " " + testServiceId + "\n"})

		require.False(t, result.IsError, text)
		_, lookedUp, _ := fakeClient.RetrieveServiceWithResponseArgsForCall(0)
		assert.Equal(t, testServiceId, lookedUp)
		_, suspended, _ := fakeClient.SuspendServiceWithResponseArgsForCall(0)
		assert.Equal(t, testServiceId, suspended)
	})

	// The message may point at resume_service only when resume_service would
	// go through.
	const canResume, cannotResume = "Call resume_service to bring it back", "resume_service cannot bring it back"
	alreadySuspended := []struct {
		name       string
		suspenders []client.SuspenderType
		wantText   []string
		notWant    string
	}{
		{
			name:       "by a user",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser},
			wantText:   []string{"nothing was changed", "a user suspended it", canResume},
			notWant:    cannotResume,
		},
		{
			name:       "by billing",
			suspenders: []client.SuspenderType{client.SuspenderTypeBilling},
			wantText:   []string{"nothing was changed", "billing", cannotResume},
			notWant:    canResume,
		},
		{
			name:       "by a user and billing",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser, client.SuspenderTypeBilling},
			wantText:   []string{"a user suspended it", "billing", cannotResume},
			notWant:    canResume,
		},
		{
			name:       "by nobody the API names",
			suspenders: []client.SuspenderType{},
			wantText:   []string{"does not report who suspended it", cannotResume},
			notWant:    canResume,
		},
	}
	for _, tt := range alreadySuspended {
		t.Run("reports a service already suspended "+tt.name+" without writing", func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(suspendedService(tt.suspenders...))

			result, text := callSuspensionTool(t, suspendService(repo), map[string]any{"serviceId": testServiceId})

			require.False(t, result.IsError, text)
			got := decodeSuspensionResult(t, text)
			assert.Equal(t, SuspensionStatusAlreadySuspended, got.Status)
			assert.ElementsMatch(t, tt.suspenders, got.Suspenders)
			for _, want := range tt.wantText {
				assert.Contains(t, got.Message, want)
			}
			assert.NotContains(t, got.Message, tt.notWant)
			assert.Equal(t, 0, fakeClient.SuspendServiceWithResponseCallCount())
		})
	}

	t.Run("surfaces an API error", func(t *testing.T) {
		fakeClient, repo := newSuspensionTestClient(runningService(client.WebService))
		fakeClient.SuspendServiceWithResponseReturns(&client.SuspendServiceResponse{
			Body:         []byte(`{"message":"boom"}`),
			HTTPResponse: &http.Response{StatusCode: http.StatusInternalServerError},
		}, nil)

		result, text := callSuspensionTool(t, suspendService(repo), map[string]any{"serviceId": testServiceId})

		assert.True(t, result.IsError)
		assert.Contains(t, text, "boom")
	})

	t.Run("surfaces a failed request", func(t *testing.T) {
		fakeClient, repo := newSuspensionTestClient(runningService(client.WebService))
		fakeClient.SuspendServiceWithResponseReturns(nil, errors.New("connection reset"))

		result, text := callSuspensionTool(t, suspendService(repo), map[string]any{"serviceId": testServiceId})

		assert.True(t, result.IsError)
		assert.Contains(t, text, "connection reset")
	})
}

func TestResumeServiceTool(t *testing.T) {
	// A resume also lifts these suspenders, so they must not block it.
	resumable := [][]client.SuspenderType{
		{client.SuspenderTypeUser},
		{client.SuspenderTypeUser, client.SuspenderTypeParentService},
		{client.SuspenderTypeUser, client.SuspenderTypeStuckCrashlooping, client.SuspenderTypeHipaaEnablement},
	}
	for _, suspenders := range resumable {
		t.Run(fmt.Sprintf("resumes a service suspended by %v", suspenders), func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(suspendedService(suspenders...))

			result, text := callSuspensionTool(t, resumeService(repo), map[string]any{"serviceId": testServiceId})

			require.False(t, result.IsError, text)
			got := decodeSuspensionResult(t, text)
			assert.Equal(t, testServiceId, got.ServiceId)
			assert.Equal(t, SuspensionStatusResumeStarted, got.Status)
			assert.Contains(t, got.Message, "list_deploys")
			// A free service resumes with no deploy to follow.
			assert.Contains(t, got.Message, "free plan resumes without a new deploy")
			assert.Contains(t, got.Message, "get_service")

			require.Equal(t, 1, fakeClient.ResumeServiceWithResponseCallCount())
			_, gotId, _ := fakeClient.ResumeServiceWithResponseArgsForCall(0)
			assert.Equal(t, testServiceId, gotId)
			assert.Equal(t, 0, fakeClient.SuspendServiceWithResponseCallCount())
		})
	}

	t.Run("reports a service that is not suspended without writing", func(t *testing.T) {
		// The API answers this case with a 400 that reads as a failure.
		fakeClient, repo := newSuspensionTestClient(runningService(client.WebService))

		result, text := callSuspensionTool(t, resumeService(repo), map[string]any{"serviceId": testServiceId})

		require.False(t, result.IsError, text)
		got := decodeSuspensionResult(t, text)
		assert.Equal(t, SuspensionStatusNotSuspended, got.Status)
		assert.Contains(t, got.Message, "nothing was changed")
		assert.Equal(t, 0, fakeClient.ResumeServiceWithResponseCallCount())
	})

	refused := []struct {
		name       string
		suspenders []client.SuspenderType
		wantText   []string
	}{
		{
			name:       "billing",
			suspenders: []client.SuspenderType{client.SuspenderTypeBilling},
			wantText:   []string{"not by a user", "nothing was changed", "billing", "Render Dashboard"},
		},
		{
			// The API accepts this resume and leaves the service suspended.
			name:       "a user and billing",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser, client.SuspenderTypeBilling},
			wantText:   []string{"would not bring it back", "billing", "call resume_service again"},
		},
		{
			name:       "a user and Render staff",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser, client.SuspenderTypeAdmin},
			wantText:   []string{"would not bring it back", "Render support"},
		},
		{
			name:       "a user and an unknown suspender",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser, client.SuspenderTypeUnknown},
			wantText:   []string{"would not bring it back", "does not say why"},
		},
		{
			// A type the API adds later is refused until this code handles it.
			name:       "a user and a suspender this server does not know",
			suspenders: []client.SuspenderType{client.SuspenderTypeUser, "abuse"},
			wantText:   []string{"would not bring it back", "abuse", "does not know this kind of suspension"},
		},
		{
			name:       "crash looping",
			suspenders: []client.SuspenderType{client.SuspenderTypeStuckCrashlooping},
			wantText:   []string{"not by a user", "list_logs", "Render Dashboard"},
		},
		{
			name:       "HIPAA enablement",
			suspenders: []client.SuspenderType{client.SuspenderTypeHipaaEnablement},
			wantText:   []string{"not by a user", "HIPAA", "Render Dashboard"},
		},
		{
			name:       "a suspended parent service",
			suspenders: []client.SuspenderType{client.SuspenderTypeParentService},
			wantText:   []string{"not by a user", "Resume that service instead"},
		},
		{
			name:       "nobody the API names",
			suspenders: nil,
			wantText:   []string{"not by a user", "does not report who suspended it"},
		},
	}
	for _, tt := range refused {
		t.Run("refuses a service suspended by "+tt.name+" without writing", func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(suspendedService(tt.suspenders...))

			result, text := callSuspensionTool(t, resumeService(repo), map[string]any{"serviceId": testServiceId})

			require.True(t, result.IsError, text)
			for _, want := range tt.wantText {
				assert.Contains(t, text, want)
			}
			assert.Equal(t, 0, fakeClient.ResumeServiceWithResponseCallCount())
		})
	}

	t.Run("surfaces an API error", func(t *testing.T) {
		fakeClient, repo := newSuspensionTestClient(suspendedService(client.SuspenderTypeUser))
		fakeClient.ResumeServiceWithResponseReturns(&client.ResumeServiceResponse{
			Body:         []byte(`{"message":"boom"}`),
			HTTPResponse: &http.Response{StatusCode: http.StatusInternalServerError},
		}, nil)

		result, text := callSuspensionTool(t, resumeService(repo), map[string]any{"serviceId": testServiceId})

		assert.True(t, result.IsError)
		assert.Contains(t, text, "boom")
	})

	t.Run("surfaces a failed request", func(t *testing.T) {
		fakeClient, repo := newSuspensionTestClient(suspendedService(client.SuspenderTypeUser))
		fakeClient.ResumeServiceWithResponseReturns(nil, errors.New("connection reset"))

		result, text := callSuspensionTool(t, resumeService(repo), map[string]any{"serviceId": testServiceId})

		assert.True(t, result.IsError)
		assert.Contains(t, text, "connection reset")
	})
}

// Each tool is paired with a service it would otherwise write to, so a check
// that stops running shows up as a write.
func TestSuspensionToolsRejectBeforeCallingAPI(t *testing.T) {
	tools := []struct {
		tool    func(*Repo) server.ServerTool
		service client.Service
	}{
		{tool: suspendService, service: runningService(client.WebService)},
		{tool: resumeService, service: suspendedService(client.SuspenderTypeUser)},
	}

	for _, tc := range tools {
		name := tc.tool(nil).Tool.Name
		call := func(t *testing.T, fakeClient *fakes.FakeServiceRepoClient, repo *Repo, workspace string, args map[string]any) string {
			t.Helper()
			result, text := callCronJobTool(t, tc.tool(repo), workspace, args)
			assert.True(t, result.IsError, text)
			assert.Equal(t, 0, fakeClient.SuspendServiceWithResponseCallCount())
			assert.Equal(t, 0, fakeClient.ResumeServiceWithResponseCallCount())
			return text
		}

		t.Run(name+"/another workspace", func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(tc.service)

			text := call(t, fakeClient, repo, "own-other", map[string]any{"serviceId": testServiceId})

			assert.Contains(t, text, "belongs to workspace "+testOwnerId)
			assert.Contains(t, text, "targets workspace own-other")
		})

		t.Run(name+"/missing serviceId", func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(tc.service)

			text := call(t, fakeClient, repo, testOwnerId, map[string]any{})

			assert.Contains(t, text, "serviceId")
			assert.Equal(t, 0, fakeClient.RetrieveServiceWithResponseCallCount())
		})

		for _, blank := range []string{"", "   "} {
			t.Run(fmt.Sprintf("%s/blank serviceId %q", name, blank), func(t *testing.T) {
				fakeClient, repo := newSuspensionTestClient(tc.service)

				text := call(t, fakeClient, repo, testOwnerId, map[string]any{"serviceId": blank})

				assert.Contains(t, text, "serviceId is empty")
				assert.Contains(t, text, "list_services")
				assert.Equal(t, 0, fakeClient.RetrieveServiceWithResponseCallCount())
			})
		}

		t.Run(name+"/service not found", func(t *testing.T) {
			fakeClient, repo := newSuspensionTestClient(tc.service)
			fakeClient.RetrieveServiceWithResponseReturns(&client.RetrieveServiceResponse{
				Body:         []byte(`{"message":"not found"}`),
				HTTPResponse: &http.Response{StatusCode: http.StatusNotFound},
			}, nil)

			text := call(t, fakeClient, repo, testOwnerId, map[string]any{"serviceId": testServiceId})

			assert.Contains(t, text, "404")
		})

		for id, kind := range map[string]string{
			"dpg-123456": "Postgres database", "red-123456": "Key Value instance", " dpg-654321 ": "Postgres database",
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				fakeClient, repo := newSuspensionTestClient(tc.service)

				text := call(t, fakeClient, repo, testOwnerId, map[string]any{"serviceId": id})

				assert.Contains(t, text, kind)
				assert.Contains(t, text, "no tool to suspend or resume a datastore")
				assert.Equal(t, 0, fakeClient.RetrieveServiceWithResponseCallCount())
			})
		}
	}
}

func TestSuspensionToolAnnotations(t *testing.T) {
	for _, tool := range []server.ServerTool{suspendService(nil), resumeService(nil)} {
		t.Run(tool.Tool.Name, func(t *testing.T) {
			annotations := tool.Tool.Annotations
			require.NotNil(t, annotations.ReadOnlyHint)
			require.NotNil(t, annotations.DestructiveHint)
			require.NotNil(t, annotations.IdempotentHint)
			require.NotNil(t, annotations.OpenWorldHint)
			assert.False(t, *annotations.ReadOnlyHint)
			// Suspending takes the service offline, and resuming starts a deploy.
			assert.True(t, *annotations.DestructiveHint)
			assert.True(t, *annotations.IdempotentHint)
			assert.True(t, *annotations.OpenWorldHint)
			assert.Equal(t, []string{"serviceId"}, tool.Tool.InputSchema.Required)
		})
	}
}

func TestSuspensionToolsAreRegisteredOnlyWhenEnabled(t *testing.T) {
	names := func(opts Options) []string {
		var names []string
		for _, tool := range Tools(nil, opts) {
			names = append(names, tool.Tool.Name)
		}
		return names
	}

	disabled := names(Options{})
	assert.NotContains(t, disabled, "suspend_service")
	assert.NotContains(t, disabled, "resume_service")

	enabled := names(Options{SuspendResume: true})
	assert.Subset(t, enabled, []string{"suspend_service", "resume_service"})
	// Enabling the tools adds them and changes nothing else.
	assert.Equal(t, disabled, enabled[:len(disabled)])
	assert.Len(t, enabled, len(disabled)+2)
}
