package blueprint

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	blueprintclient "github.com/render-oss/render-mcp-server/pkg/client/blueprints"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/mcpserver"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

const approvalGuidance = "Call approve_blueprint only after the user authorizes applying the reviewed plan. " +
	"Providing or allowing generation of manual environment values, or accepting costs, does not by itself authorize deployment."

const planningOutcomeGuidance = "Read planningOutcome to determine the next step. " +
	"If planningOutcome is \"failed\", inspect the errors in notices. Address the reported " +
	"issues and push any Blueprint file changes, then call plan_blueprint with the " +
	"Blueprint ID again. Do not approve a failed plan, even if sync is present. " +
	"If planningOutcome is \"no_changes\", this planning attempt found no infrastructure changes. " +
	"Do not call approve_blueprint for this result. " +
	"If planningOutcome is \"planned\", sync contains the proposed infrastructure changes. " +
	"Summarize them for the user or share sync.dashboardUrl for review. " +
	"To apply the changes, call approve_blueprint with the Blueprint ID and follow its " +
	"guidance for supplying any required environment variable values. " +
	approvalGuidance

func Tools(c *client.ClientWithResponses) []server.ServerTool {
	repo := NewRepo(c)
	return []server.ServerTool{
		listBlueprints(repo),
		getBlueprint(repo),
		planBlueprint(repo),
		approveBlueprint(repo),
		updateBlueprint(repo),
		createBlueprint(repo),
	}
}

func listBlueprints(repo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("list_blueprints",
			mcp.WithDescription("This tool is in public alpha (early access). Access to this tool and its contract are subject to change. "+
				"List one page of Blueprints in the workspace whose first sync has been approved. "+
				"Blueprints awaiting their first approval are excluded, even after create_blueprint or plan_blueprint succeeds. "+
				"Use get_blueprint with a known Blueprint ID to retrieve those Blueprints or inspect managed resource IDs. "+
				"The response contains a JSON array followed by a cursor. Pass that cursor to list_blueprints with the same workspace to continue. "+
				"A cursor does not guarantee another page has results; an empty page ends the list. "+
				"Blueprint status describes syncing, not service health or approval of the latest plan."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "List Blueprints",
				ReadOnlyHint:    new(true),
				DestructiveHint: new(false),
				IdempotentHint:  new(true),
				OpenWorldHint:   new(false),
			}),
			mcp.WithNumber("limit",
				mcp.Description("The maximum number of Blueprints to return in one page. Must be an integer from 1 to 100."),
				mcp.DefaultNumber(20), mcp.Min(1), mcp.Max(100),
			),
			mcp.WithString("cursor",
				mcp.Description("The cursor returned by the previous list_blueprints call. Omit it or use an empty string for the first page."),
				mcp.DefaultString(""),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			params, err := listBlueprintsParams(request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			blueprints, cursor, err := repo.ListBlueprints(ctx, params)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			responseJSON, err := json.Marshal(blueprints)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			responseText := string(responseJSON) + "\n\n cursor: "
			if cursor == nil {
				responseText += `""`
			} else {
				responseText += *cursor
			}
			return mcp.NewToolResultText(responseText), nil
		},
	}
}

func listBlueprintsParams(request mcp.CallToolRequest) (*client.ListBlueprintsParams, error) {
	params := &client.ListBlueprintsParams{Limit: new(20)}
	if limit, ok, err := validate.OptionalToolParam[float64](request, "limit"); err != nil {
		return nil, err
	} else if ok {
		if limit < 1 || limit > 100 || math.Trunc(limit) != limit {
			return nil, fmt.Errorf("limit must be an integer from 1 to 100")
		}
		params.Limit = new(int(limit))
	}
	if cursor, ok, err := validate.OptionalToolParam[string](request, "cursor"); err != nil {
		return nil, err
	} else if ok && cursor != "" {
		params.Cursor = &cursor
	}
	return params, nil
}

func getBlueprint(repo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("get_blueprint",
			mcp.WithDescription("This tool is in public alpha (early access). Access to this tool and its contract are subject to change. "+
				"Retrieve a Blueprint's settings and status, along with the IDs of the resources it manages. "+
				"The tool returns the Blueprint detail object from the REST API. "+
				"When autoSync is true, the Blueprint is configured to sync automatically on Git pushes "+
				"to its configured branch. Automatic syncing requires approval of the Blueprint's first sync. "+
				"When autoSync is false, syncing requires manual planning and approval. "+
				"The Blueprint's status remains \"created\" until its first sync has been approved. "+
				"After that approval, the status is \"paused\" whenever autoSync is false, regardless of "+
				"the state of any manual sync. You can still use plan_blueprint and approve_blueprint "+
				"while automatic syncing is paused. "+
				"When autoSync is true and the first sync has been approved, the status reflects the "+
				"latest sync. A status of \"syncing\" means that the sync is queued or running, and "+
				"\"error\" means that it failed. The status can be \"in_sync\" when the latest sync "+
				"has succeeded or when a plan is awaiting approval. "+
				"Do not use the status alone to determine whether services are healthy or whether the "+
				"infrastructure matches the current Blueprint file. To check for infrastructure changes, "+
				"use plan_blueprint and follow its guidance for reviewing the plan with the user before approval. "+
				"This tool does not create a plan or apply infrastructure changes."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Get Blueprint details",
				ReadOnlyHint:    new(true),
				DestructiveHint: new(false),
				IdempotentHint:  new(true),
				OpenWorldHint:   new(false),
			}),
			mcp.WithString("blueprintId",
				mcp.Required(),
				mcp.Description("This ID identifies the Blueprint to retrieve. Blueprint IDs start with exs-."),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			blueprintID, err := blueprintIDFromRequest(request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			response, err := repo.RetrieveBlueprintAndCheckWorkspace(ctx, blueprintID)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			responseJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(string(responseJSON)), nil
		},
	}
}

func updateBlueprint(repo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("update_blueprint",
			mcp.WithDescription("This tool is in public alpha (early access). Access to this tool and its contract are subject to change. "+
				"Update a Blueprint's name, Git branch, Blueprint file path, or auto-sync setting. "+
				"Provide the Blueprint ID and at least one setting. Omitted settings retain their current values. "+
				"Empty or whitespace-only names, branches, and paths are rejected. "+
				"If all supplied values match the Blueprint's current settings, the tool returns the Blueprint without updating it or creating a plan. "+
				"Changing the branch or path also creates a plan. Changing only the name or auto-sync setting does not create a plan. "+
				"Planning uses the Blueprint file in the remote Git repository. When changing the branch or path, ensure any local Blueprint file changes intended for the plan have been pushed. "+
				"The tool waits for planning to finish before returning. Changes to the Blueprint's settings take effect immediately. "+
				"Review any returned plan with the user before calling approve_blueprint, even when auto-sync is enabled. "+
				"To request a plan without updating the Blueprint, use plan_blueprint. "+
				"If an update request fails, changes may still have been applied to the Blueprint. Consider checking its current settings before retrying. "+
				"The response includes blueprint, planningOutcome, sync, notices, and error. "+
				"If planningOutcome and error are both null, planning was skipped. "+
				"Report the Blueprint update and the planning outcome separately to the user. "+
				"If error is non-null, explain that the Blueprint was updated but no planning result is available. "+
				"When planningOutcome is non-null, use it to determine the next step. "+
				planningOutcomeGuidance),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Update Blueprint",
				ReadOnlyHint:    new(false),
				DestructiveHint: new(true),
				IdempotentHint:  new(false),
				OpenWorldHint:   new(true),
			}),
			mcp.WithString("blueprintId", mcp.Required(),
				mcp.Description("This ID identifies the Blueprint to update. Blueprint IDs start with exs-. Use the Blueprint ID rather than a sync ID.")),
			mcp.WithString("name", mcp.Description("This value sets the Blueprint's new name. Omit this setting to keep the current name.")),
			mcp.WithString("branch", mcp.Description("This value sets the Git branch from which the Blueprint file is read. If it differs from the current branch, the tool also creates a plan. Omit this setting to keep the current branch.")),
			mcp.WithString("path", mcp.Description("This value sets the Blueprint file's new path relative to the repository root. If it differs from the current path, the tool also creates a plan. Omit this setting to keep the current path.")),
			mcp.WithBoolean("autoSync", mcp.Description("Set this to true to enable automatic syncing on later Git pushes, or false to disable it. Automatic syncing requires approval of the Blueprint's first sync. Omit this setting to keep its current value.")),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			blueprintID, input, err := validateUpdateBlueprintParams(request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			current, err := repo.RetrieveBlueprintAndCheckWorkspace(ctx, blueprintID)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("The Blueprint could not be retrieved: %v. This call did not update it or start planning.", err)), nil
			}
			branchChanged := input.Branch != nil && strings.TrimSpace(*input.Branch) != current.Branch
			pathChanged := input.Path != nil && *input.Path != current.Path
			changed := branchChanged || pathChanged ||
				(input.Name != nil && *input.Name != current.Name) ||
				(input.AutoSync != nil && *input.AutoSync != current.AutoSync)
			response := updateBlueprintResponse{Notices: []blueprintclient.BlueprintNotice{}}
			if changed {
				updated, err := repo.UpdateBlueprint(ctx, blueprintID, input)
				if err != nil {
					return mcp.NewToolResultError(fmt.Sprintf("The Blueprint update failed: %v. This call did not start planning.", err)), nil
				}
				response.Blueprint = *updated
			} else {
				response.Blueprint = blueprintclient.Blueprint{
					Id: current.Id, OwnerId: current.OwnerId, Name: current.Name, Branch: current.Branch, Path: current.Path,
					AutoSync: current.AutoSync, Repo: current.Repo, Status: current.Status, LastSync: current.LastSync,
				}
			}
			if branchChanged || pathChanged {
				planning, err := repo.PlanBlueprint(ctx, blueprintID)
				if err != nil {
					response.Error = &updateBlueprintError{
						Stage: "planning",
						Message: fmt.Sprintf("The Blueprint was updated, but no planning result is available: %v. "+
							"Review the error before calling plan_blueprint again. "+
							"Do not approve changes based on this response.", err),
					}
				} else {
					response.PlanningOutcome = &planning.PlanningOutcome
					response.Sync = planning.Sync
					response.Notices = planning.Notices
				}
			}
			responseJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			result := mcp.NewToolResultText(string(responseJSON))
			if !changed {
				result.Content = append(result.Content, mcp.NewTextContent("The Blueprint already has the supplied settings. No update was needed, and planning was skipped."))
			}
			return result, nil
		},
	}
}

func planBlueprint(repo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("plan_blueprint",
			mcp.WithDescription("This tool is in public alpha (early access). Access to this tool and its contract are subject to change. "+
				"Preview infrastructure changes for an existing Blueprint using its configured Git branch and Blueprint file path. "+
				"Push any local Blueprint file changes before calling this tool so that the plan includes them. "+
				"Planning does not apply infrastructure changes. Review the plan with the user before calling approve_blueprint, "+
				"even when auto-sync is enabled. If another sync is pending or running, wait for it to finish before requesting a new plan. "+
				"The tool waits for planning to finish and returns planningOutcome, sync, and notices. "+
				"Use planningOutcome to determine whether planning succeeded and what to do next. "+
				planningOutcomeGuidance),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Plan Blueprint sync",
				ReadOnlyHint:    new(false),
				DestructiveHint: new(false),
				IdempotentHint:  new(false),
				OpenWorldHint:   new(true),
			}),
			mcp.WithString("blueprintId",
				mcp.Required(),
				mcp.Description("Specify the Blueprint ID, which starts with exs-. Use the Blueprint ID rather than a sync ID."),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			blueprintID, err := blueprintIDFromRequest(request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			if err := repo.CheckBlueprintWorkspace(ctx, blueprintID); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			response, err := repo.PlanBlueprint(ctx, blueprintID)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			responseJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(string(responseJSON)), nil
		},
	}
}

func approveBlueprint(repo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("approve_blueprint",
			mcp.WithDescription("This tool is in public alpha (early access). Access to this tool and its contract are subject to change. "+
				"Approve and apply the Blueprint's newest planned sync after confirming that planning succeeded. "+
				"Approval can update existing resources. After the first approval, Git pushes apply changes automatically "+
				"when autoSync is enabled. Manually requested plans require approval even when autoSync is enabled. "+
				approvalGuidance+" "+
				"Supply a user-provided value in manualEnvVars for every entry in sync.requiredManualEnvVars. "+
				"Use values the user has already supplied and ask only for missing values. Never invent a value. "+
				"These values appear as plaintext in the agent context. If the user prefers to keep secrets outside "+
				"that context, explain that they can supply manualEnvVars directly through "+
				"POST /v1/blueprints/{blueprintId}/approve, or approve the sync at dashboardUrl and then set values "+
				"on each service's Environment page. For the Dashboard option, explain that initial deployments "+
				"may fail until the values are set. The tool returns before the sync and deployments finish. "+
				"Report the returned sync state and share dashboardUrl so the user can track progress in the Render Dashboard."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Approve Blueprint sync",
				ReadOnlyHint:    new(false),
				DestructiveHint: new(true),
				IdempotentHint:  new(false),
				OpenWorldHint:   new(true),
			}),
			mcp.WithString("blueprintId",
				mcp.Required(),
				mcp.Description("Specify the Blueprint ID, which starts with exs-. Use the Blueprint ID, not a sync ID."),
			),
			mcp.WithArray("manualEnvVars",
				mcp.Description("Provide values for the environment variables listed in sync.requiredManualEnvVars."),
				mcp.Items(map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"serviceType", "serviceName", "key", "value"},
					"properties": map[string]any{
						"serviceType": map[string]any{"type": "string", "enum": manualEnvVarServiceTypes(), "description": "Use the resource type from the corresponding requiredManualEnvVars entry."},
						"serviceName": map[string]any{"type": "string", "description": "Use the resource name from the corresponding requiredManualEnvVars entry."},
						"key":         map[string]any{"type": "string", "description": "Use the environment variable key from the corresponding requiredManualEnvVars entry."},
						"value":       map[string]any{"type": "string", "description": "Provide the exact environment variable value. An empty string is allowed."},
					},
				}),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			blueprintID, input, err := validateApproveBlueprintParams(request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			if err := repo.CheckBlueprintWorkspace(ctx, blueprintID); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			response, err := repo.ApproveBlueprint(ctx, blueprintID, input)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			responseJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(string(responseJSON)), nil
		},
	}
}

func createBlueprint(repo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("create_blueprint",
			mcp.WithDescription("This tool is in public alpha (early access). Access to this tool and its contract are subject to change. "+
				"Create a Render Blueprint from a Blueprint YAML file in a public repository or a "+
				"repository accessible through a connected Git provider, and plan its first sync. "+
				"For private repositories, the user's Render account must have Git deployment credentials with access to the repository. "+
				"If needed, guide the user to connect their Git provider under Git Deployment Credentials in Account Settings "+
				"(https://dashboard.render.com/u/settings#account-security). "+
				"By default, the plan creates separate resources and leaves existing resources "+
				"unchanged. Resource changes are applied only after approval with "+
				"approve_blueprint. After the first approval, later pushes deploy automatically "+
				"when autoSync is enabled. All Blueprint changes are read from the remote "+
				"repository. When working in a local checkout, push your changes first and pass "+
				"its origin URL as repoUrl and current branch as branch. The tool returns blueprint, "+
				"planningOutcome, sync, and notices. Use planningOutcome to determine whether planning succeeded and what to do next. "+
				planningOutcomeGuidance),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "Create Blueprint",
				ReadOnlyHint:    new(false),
				DestructiveHint: new(false),
				IdempotentHint:  new(false),
				OpenWorldHint:   new(true),
			}),
			mcp.WithString("repoUrl",
				mcp.Required(),
				mcp.Description("Repository URL starting with https:// or ssh://, without a query string or fragment. "+
					"SSH URLs are converted to HTTPS. SCP-style remotes (git@host:path) are not accepted. Specify the branch separately with branch."),
			),
			mcp.WithString("branch",
				mcp.Description("Branch containing the Blueprint file. Defaults to the repository's default branch."),
			),
			mcp.WithString("path",
				mcp.DefaultString("render.yaml"),
				mcp.Description("Blueprint file path relative to the repository root. Defaults to render.yaml."),
			),
			mcp.WithString("name",
				mcp.Description("Blueprint name. Defaults to the repository name without the .git suffix."),
			),
			mcp.WithBoolean("autoSync",
				mcp.DefaultBool(true),
				mcp.Description("Automatically apply later pushes to the branch after the first sync "+
					"is approved. Defaults to true."),
			),
			mcp.WithString("existingResources",
				mcp.DefaultString(string(blueprintclient.CreateNew)),
				mcp.Enum(mcpserver.EnumValuesFromClientType(blueprintclient.AdoptExisting, blueprintclient.CreateNew)...),
				mcp.Description("How Sync planning should handle existing resources. Defaults to create_new. "+
					"create_new creates a separate set of resources using a Blueprint-specific "+
					"random suffix, leaving existing resources unchanged. adopt brings matching "+
					"existing resources under this Blueprint's management and updates their "+
					"configuration to match the Blueprint file."),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			input, err := createBlueprintRequest(ctx, request)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			response, err := repo.CreateBlueprint(ctx, *input)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			responseJSON, err := json.Marshal(response)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(string(responseJSON)), nil
		},
	}
}

func createBlueprintRequest(ctx context.Context, request mcp.CallToolRequest) (*client.CreateBlueprintJSONRequestBody, error) {
	params, err := validateCreateBlueprintParams(request)
	if err != nil {
		return nil, err
	}

	ownerID, err := session.FromContext(ctx).GetWorkspace(ctx)
	if err != nil {
		return nil, err
	}
	if ownerID == "" {
		return nil, config.ErrNoWorkspace
	}

	return &client.CreateBlueprintJSONRequestBody{
		OwnerId: ownerID,
		Name:    params.name,
		Source: blueprintclient.BlueprintSource{
			Repo:   params.repoURL,
			Branch: params.branch,
			Path:   &params.path,
		},
		AutoSync:          &params.autoSync,
		ExistingResources: &params.existingResources,
	}, nil
}

type createBlueprintParams struct {
	repoURL           string
	branch            *string
	path              string
	name              string
	autoSync          bool
	existingResources blueprintclient.ExistingResourceMode
}

func validateCreateBlueprintParams(request mcp.CallToolRequest) (*createBlueprintParams, error) {
	repo, err := validate.RequiredToolParam[string](request, "repoUrl")
	if err != nil {
		return nil, err
	}
	repoURL, err := parseRepoURL(repo)
	if err != nil {
		return nil, err
	}

	input := &createBlueprintParams{
		repoURL:           repoURL.String(),
		name:              strings.TrimSuffix(path.Base(repoURL.Path), ".git"),
		path:              "render.yaml",
		autoSync:          true,
		existingResources: blueprintclient.CreateNew,
	}
	if name, ok, err := validate.OptionalToolParam[string](request, "name"); err != nil {
		return nil, err
	} else if ok {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("name cannot be empty; omit it to use the repository name")
		}
		input.name = name
	}
	if branch, ok, err := validate.OptionalToolParam[string](request, "branch"); err != nil {
		return nil, err
	} else if ok {
		if strings.TrimSpace(branch) == "" {
			return nil, fmt.Errorf("branch cannot be empty; omit it to use the repository's default branch")
		}
		input.branch = &branch
	}
	if filePath, ok, err := validate.OptionalToolParam[string](request, "path"); err != nil {
		return nil, err
	} else if ok {
		if strings.TrimSpace(filePath) == "" {
			return nil, fmt.Errorf("path cannot be empty; omit it to use render.yaml")
		}
		input.path = filePath
	}
	if autoSync, ok, err := validate.OptionalToolParam[bool](request, "autoSync"); err != nil {
		return nil, err
	} else if ok {
		input.autoSync = autoSync
	}
	if mode, ok, err := validate.OptionalToolParam[string](request, "existingResources"); err != nil {
		return nil, err
	} else if ok {
		existingResources := blueprintclient.ExistingResourceMode(mode)
		if !existingResources.Valid() {
			return nil, fmt.Errorf("existingResources must be %s or %s", blueprintclient.AdoptExisting, blueprintclient.CreateNew)
		}
		input.existingResources = existingResources
	}
	return input, nil
}
