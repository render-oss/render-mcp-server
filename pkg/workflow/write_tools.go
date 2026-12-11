package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	envvar "github.com/render-oss/render-mcp-server/pkg/client/envvar"
	workflowclient "github.com/render-oss/render-mcp-server/pkg/client/workflows"
	"github.com/render-oss/render-mcp-server/pkg/mcpserver"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

// The generated workflowclient.Runtime enum includes runtimes that Workflows
// does not have SDK support for yet; restrict create_workflow to node and python.
var workflowRuntimes = mcpserver.EnumValuesFromClientType(workflowclient.Node, workflowclient.Python)

// workflowclient.AutoDeployTrigger has Valid but no Values helper yet; use its
// generated constants, as RegionEnumValues does, rather than raw API strings.
var workflowAutoDeploy = mcpserver.EnumValuesFromClientType(workflowclient.Commit, workflowclient.ChecksPass, workflowclient.Off)

func writeTool(spec toolSpec) server.ServerTool {
	options := append([]mcp.ToolOption{mcp.WithDescription(spec.Description), mcp.WithToolAnnotation(mcp.ToolAnnotation{
		Title: spec.Title, ReadOnlyHint: pointers.From(false), DestructiveHint: pointers.From(spec.Destructive),
		IdempotentHint: pointers.From(false), OpenWorldHint: pointers.From(true),
	})}, spec.Options...)
	tool := mcp.NewTool(spec.Name, options...)
	return server.ServerTool{Tool: tool, Handler: func(ctx context.Context, q mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for key := range q.GetArguments() {
			if key != "workspaceId" {
				if _, ok := tool.InputSchema.Properties[key]; !ok {
					return mcp.NewToolResultError("unsupported Workflows parameter: " + key + "; use the tool's declared inputs"), nil
				}
			}
		}
		value, err := spec.Handler(ctx, q)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		data, err := json.Marshal(value)
		if err != nil || len(data) > maxToolOutputBytes {
			return mcp.NewToolResultError("Workflows request was accepted, but its result could not be returned within the 256 KiB output limit. Inspect workflows or versions with the read tools; do not repeat the write"), nil
		}
		return mcp.NewToolResultText(string(data)), nil
	}}
}

func createWorkflow(r *Repo) server.ServerTool {
	// Match create_web_service: this creates a new resource, rather than replacing
	// an existing deployment. The separately exposed version tool is destructive.
	return writeTool(toolSpec{
		Name:  "create_workflow",
		Title: "Create workflow",
		Description: "Create a Render Workflow from a Git repository in the selected workspace. " +
			"Requires the Render SDK in the repo or deployment fails with registration_failed: " +
			"node uses @renderinc/sdk (@renderinc/sdk/workflows flow()/task()); " +
			"python (3.11+) uses the render package (Workflows(), @app.flow/@app.task, app.start()). " +
			"Scaffold with `render workflows init`; docs: https://render.com/docs/workflows-defining.md. " +
			"Push local commits first; private repos need Git Deployment Credentials (https://dashboard.render.com/u/settings#account-security). " +
			"Starts the initial build unless autoDeploy is off; check readiness with list_workflow_versions.",
		Handler: func(ctx context.Context, q mcp.CallToolRequest) (any, error) {
			body, err := createWorkflowInput(q)
			if err != nil {
				return nil, err
			}
			owners, err := workspaceOwner(ctx)
			if err != nil {
				return nil, err
			}
			body.OwnerId = (*owners)[0]
			return r.Create(ctx, body)
		},
		Options: []mcp.ToolOption{
			idOption("name", "Workflow name"),
			idOption("repo", "Git repository URL (https://..., without credentials or branch)"),
			mcp.WithString("runtime", mcp.Required(), mcp.Enum(workflowRuntimes...), mcp.Description("Language runtime: node or python")),
			idOption("buildCommand", "Build/install command (e.g. 'npm install && npm run build' or 'pip install -r requirements.txt')"),
			idOption("runCommand", "Entrypoint command that registers flows/tasks (e.g. 'npx tsx src/main.ts', 'node dist/index.js', or 'python main.py')"),
			filterOption("branch", "Git branch (defaults to repository default)"),
			filterOption("rootDir", "Repository subdirectory (defaults to root)"),
			mcp.WithString("region", mcp.Enum(mcpserver.RegionEnumValues()...), mcp.DefaultString(string(workflowclient.Oregon)), mcp.Description("Region (defaults to oregon)")),
			mcp.WithString("autoDeploy", mcp.Enum(workflowAutoDeploy...), mcp.Description("commit (default, deploys on push), checksPass, or off (manual). Sent as autoDeployTrigger")),
			mcp.WithArray("envVars", mcp.Description("Environment variables as key/value objects (empty values allowed; no fromDatabase/generateValue)"), mcp.Items(map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"key", "value"},
				"properties": map[string]any{"key": map[string]any{"type": "string"}, "value": map[string]any{"type": "string"}},
			})),
		},
	})
}

func createWorkflowInput(q mcp.CallToolRequest) (client.CreateWorkflowJSONRequestBody, error) {
	var body client.CreateWorkflowJSONRequestBody
	var err error
	if body.Name, err = requiredID(q, "name"); err != nil {
		return body, err
	}
	if body.BuildConfig.Repo, err = requiredID(q, "repo"); err != nil {
		return body, err
	}
	runtime, err := requiredID(q, "runtime")
	if err != nil {
		return body, err
	}
	body.BuildConfig.Runtime = workflowclient.Runtime(runtime)
	if !body.BuildConfig.Runtime.Valid() || !slices.Contains(workflowRuntimes, runtime) {
		return body, fmt.Errorf("runtime must be one of %s", strings.Join(workflowRuntimes, ", "))
	}
	if body.BuildConfig.BuildCommand, err = requiredID(q, "buildCommand"); err != nil {
		return body, err
	}
	if body.RunCommand, err = requiredID(q, "runCommand"); err != nil {
		return body, err
	}
	if body.BuildConfig.Branch, err = optionalString(q, "branch"); err != nil {
		return body, err
	}
	if body.BuildConfig.RootDir, err = optionalString(q, "rootDir"); err != nil {
		return body, err
	}
	region, err := optionalString(q, "region")
	if err != nil {
		return body, err
	}
	body.Region = workflowclient.Oregon
	if region != nil {
		body.Region = workflowclient.Region(*region)
	}
	if !body.Region.Valid() || !slices.Contains(mcpserver.RegionEnumValues(), string(body.Region)) {
		return body, fmt.Errorf("region must be one of %s", strings.Join(mcpserver.RegionEnumValues(), ", "))
	}
	trigger, err := optionalString(q, "autoDeploy")
	if err != nil {
		return body, err
	}
	if trigger != nil {
		value := workflowclient.AutoDeployTrigger(*trigger)
		if !value.Valid() || !slices.Contains(workflowAutoDeploy, *trigger) {
			return body, fmt.Errorf("autoDeploy must be one of %s", strings.Join(workflowAutoDeploy, ", "))
		}
		body.AutoDeployTrigger = &value
	}
	// The shared parser extracts key/value entries. Reject unsupported fields
	// before calling it so a misspelled or generated secret cannot be ignored.
	if raw, exists := q.GetArguments()["envVars"]; exists {
		items, ok := raw.([]any)
		if !ok {
			return body, errors.New("envVars must be an array of key/value objects")
		}
		seen := make(map[string]bool, len(items))
		for _, item := range items {
			fields, ok := item.(map[string]any)
			if !ok || len(fields) != 2 {
				return body, errors.New("each envVars entry must contain only key and value")
			}
			key, ok := fields["key"].(string)
			if !ok || strings.TrimSpace(key) == "" || strings.ContainsAny(key, "=\x00") || seen[key] {
				return body, errors.New("envVars keys must be nonblank, unique, and contain neither '=' nor NUL")
			}
			if _, ok := fields["value"].(string); !ok {
				return body, errors.New("envVars values must be strings")
			}
			seen[key] = true
		}
		envVars, _, err := validate.EnvVars(q)
		if err != nil {
			return body, err
		}
		if envVars == nil {
			envVars = make(envvar.EnvVarInputArray, 0)
		}
		body.EnvVars = &envVars
	}
	return body, nil
}

func updateWorkflow(r *Repo) server.ServerTool {
	return writeTool(toolSpec{
		Name:  "update_workflow",
		Title: "Update workflow",
		Description: "Partially update an existing Render Workflow's configuration (omitted fields stay unchanged; pass at least one field besides workflowId). " +
			"Build/run config changes apply on the next version deploy (call create_workflow_version to redeploy immediately).",
		Destructive: true,
		Handler: func(ctx context.Context, q mcp.CallToolRequest) (any, error) {
			id, err := requiredID(q, "workflowId")
			if err != nil {
				return nil, err
			}
			body, err := updateWorkflowInput(q)
			if err != nil {
				return nil, err
			}
			return r.Update(ctx, id, body)
		},
		Options: []mcp.ToolOption{
			idOption("workflowId", "Workflow ID"),
			filterOption("name", "New workflow name"),
			filterOption("repo", "New Git repository URL (https://...)"),
			filterOption("branch", "New Git branch (empty string resets to default)"),
			filterOption("rootDir", "New repository subdirectory (empty string clears to root)"),
			mcp.WithString("runtime", mcp.Enum(workflowRuntimes...), mcp.Description("New runtime: node or python")),
			filterOption("buildCommand", "New build/install command"),
			filterOption("runCommand", "New entrypoint command"),
			mcp.WithString("autoDeploy", mcp.Enum(workflowAutoDeploy...), mcp.Description("commit, checksPass, or off. Sent as autoDeployTrigger")),
		},
	})
}

func updateWorkflowInput(q mcp.CallToolRequest) (client.UpdateWorkflowJSONRequestBody, error) {
	var body client.UpdateWorkflowJSONRequestBody
	var err error
	changed := false

	if body.Name, err = optionalString(q, "name"); err != nil {
		return body, err
	}
	if body.Name != nil {
		changed = true
	}
	if body.RunCommand, err = optionalString(q, "runCommand"); err != nil {
		return body, err
	}
	if body.RunCommand != nil {
		changed = true
	}
	trigger, err := optionalString(q, "autoDeploy")
	if err != nil {
		return body, err
	}
	if trigger != nil {
		value := workflowclient.AutoDeployTrigger(*trigger)
		if !value.Valid() || !slices.Contains(workflowAutoDeploy, *trigger) {
			return body, fmt.Errorf("autoDeploy must be one of %s", strings.Join(workflowAutoDeploy, ", "))
		}
		body.AutoDeployTrigger = &value
		changed = true
	}

	var build workflowclient.BuildConfigUpdate
	buildChanged := false
	if build.Repo, err = optionalString(q, "repo"); err != nil {
		return body, err
	}
	if build.Repo != nil {
		buildChanged = true
	}
	if build.Branch, err = optionalClearableString(q, "branch"); err != nil {
		return body, err
	}
	if build.Branch != nil {
		buildChanged = true
	}
	if build.RootDir, err = optionalClearableString(q, "rootDir"); err != nil {
		return body, err
	}
	if build.RootDir != nil {
		buildChanged = true
	}
	if build.BuildCommand, err = optionalString(q, "buildCommand"); err != nil {
		return body, err
	}
	if build.BuildCommand != nil {
		buildChanged = true
	}
	runtime, err := optionalString(q, "runtime")
	if err != nil {
		return body, err
	}
	if runtime != nil {
		value := workflowclient.Runtime(*runtime)
		if !value.Valid() || !slices.Contains(workflowRuntimes, *runtime) {
			return body, fmt.Errorf("runtime must be one of %s", strings.Join(workflowRuntimes, ", "))
		}
		build.Runtime = &value
		buildChanged = true
	}
	if buildChanged {
		body.BuildConfig = &build
		changed = true
	}
	if !changed {
		return body, errors.New("provide at least one field to update (name, repo, branch, rootDir, runtime, buildCommand, runCommand, or autoDeploy)")
	}
	return body, nil
}

func createWorkflowVersion(r *Repo) server.ServerTool {
	return writeTool(toolSpec{
		Name:        "create_workflow_version",
		Title:       "Create workflow version",
		Description: "Deploy a new version of an existing workflow (does not start a task run). Skip after create_workflow or a push when autoDeploy already triggers a build; use for autoDeploy=off, a manual redeploy, or a specific commit. Returns acceptance; poll get_workflow_version for readiness.",
		Destructive: true,
		Handler: func(ctx context.Context, q mcp.CallToolRequest) (any, error) {
			id, err := requiredID(q, "workflowId")
			if err != nil {
				return nil, err
			}
			commit, err := optionalString(q, "commit")
			if err != nil {
				return nil, err
			}
			return r.CreateVersion(ctx, client.CreateWorkflowVersionJSONRequestBody{WorkflowId: id, Commit: commit})
		},
		Options: []mcp.ToolOption{
			idOption("workflowId", "Workflow ID"),
			filterOption("commit", "Git commit to deploy (defaults to linked branch HEAD)"),
		},
	})
}

func startTaskRun(r *Repo) server.ServerTool {
	return writeTool(toolSpec{
		Name:  "start_task_run",
		Title: "Start task run",
		Description: "Start a task run by task ID (tsk-...) from list_workflow_tasks or slug (workflow-slug/task-name[:version]); runs user code, so only invoke when asked. " +
			"Unversioned slugs use the latest ready version (wait for get_workflow_version=ready after deploys). " +
			"Returns a pending run; poll get_workflow_run until terminal.",
		Handler: func(ctx context.Context, q mcp.CallToolRequest) (any, error) {
			id, err := requiredID(q, "task")
			if err != nil {
				return nil, err
			}
			body := client.CreateTaskJSONRequestBody{Task: id}
			if body.IdempotencyKey, err = optionalString(q, "idempotencyKey"); err != nil {
				return nil, err
			}
			if err = taskInput(q, &body.Input); err != nil {
				return nil, err
			}
			return r.StartTaskRun(ctx, body)
		},
		Options: []mcp.ToolOption{
			idOption("task", "Task ID (tsk-...) or slug (workflow-slug/task-name[:version]); use ID or :version to pin a version"),
			mcp.WithAny("input", mcp.Description("Positional args (array) or named args (object); omit if none")),
			filterOption("idempotencyKey", "Recommended: fresh UUID; retry timeouts with the same key (24h dedup, workflow-scoped)"),
		},
	})
}

func taskInput(q mcp.CallToolRequest, input *workflowclient.TaskData) error {
	raw, ok := q.GetArguments()["input"]
	if !ok || raw == nil {
		return input.FromTaskData0(workflowclient.TaskData0{})
	}
	switch v := raw.(type) {
	case []any:
		return input.FromTaskData0(v)
	case map[string]any:
		return input.FromTaskData1(v)
	}
	return errors.New("input must be an array of positional arguments or an object of named arguments")
}

func cancelTaskRun(r *Repo) server.ServerTool {
	return writeTool(toolSpec{
		Name:        "cancel_task_run",
		Title:       "Cancel task run",
		Description: "Request cancellation of an in-progress task run in the selected workspace. Cancellation stops the task run and cannot be undone. Returns once the request is accepted; poll get_workflow_run until the status is canceled.",
		Destructive: true,
		Handler: func(ctx context.Context, q mcp.CallToolRequest) (any, error) {
			id, err := requiredID(q, "taskRunId")
			if err != nil {
				return nil, err
			}
			return r.CancelTaskRun(ctx, id)
		},
		Options: []mcp.ToolOption{
			idOption("taskRunId", "Task run ID"),
		},
	})
}
