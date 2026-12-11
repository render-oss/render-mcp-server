package workspace

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/logging"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

const workspaceIDDescription = "The ID of the Render workspace to use. Reuse the workspaceId the user confirmed " +
	"from list_workspaces."

const (
	serviceResourceIDPrefix  = "srv-"
	cronJobResourceIDPrefix  = "crn-"
	postgresResourceIDPrefix = "dpg-"
	keyValueResourceIDPrefix = "red-"
	workflowResourceIDPrefix = "wfl-"
)

type renderClient interface {
	ListOwnersWithResponse(
		ctx context.Context,
		params *client.ListOwnersParams,
		reqEditors ...client.RequestEditorFn,
	) (*client.ListOwnersResponse, error)
	RetrieveOwnerWithResponse(
		ctx context.Context,
		workspaceID string,
		reqEditors ...client.RequestEditorFn,
	) (*client.RetrieveOwnerResponse, error)
	RetrieveServiceWithResponse(
		ctx context.Context,
		serviceID string,
		reqEditors ...client.RequestEditorFn,
	) (*client.RetrieveServiceResponse, error)
	RetrievePostgresWithResponse(
		ctx context.Context,
		postgresID string,
		reqEditors ...client.RequestEditorFn,
	) (*client.RetrievePostgresResponse, error)
	RetrieveKeyValueWithResponse(
		ctx context.Context,
		keyValueID string,
		reqEditors ...client.RequestEditorFn,
	) (*client.RetrieveKeyValueResponse, error)
	RetrieveBlueprintWithResponse(
		ctx context.Context,
		blueprintID string,
		reqEditors ...client.RequestEditorFn,
	) (*client.RetrieveBlueprintResponse, error)
	GetWorkflowWithResponse(
		ctx context.Context,
		workflowID string,
		reqEditors ...client.RequestEditorFn,
	) (*client.GetWorkflowResponse, error)
}

type workflowGetter interface {
	GetWorkflowWithResponse(
		ctx context.Context,
		workflowID string,
		reqEditors ...client.RequestEditorFn,
	) (*client.GetWorkflowResponse, error)
}

type Resolver struct {
	client renderClient
	// WorkflowClient, when set, is used for GET /v1/workflows/{id} lookups so
	// they share pkg/workflow's bounded response reader and header/error
	// sanitization. Defaults to client when nil.
	WorkflowClient workflowGetter
	// UseResourceWorkspace lets read-only tools run in the workspace that owns
	// the resources they name.
	UseResourceWorkspace bool
}

func NewResolver(client renderClient) *Resolver {
	return &Resolver{client: client}
}

func (r *Resolver) Resolve(ctx context.Context, request mcp.CallToolRequest, readOnly bool) (context.Context, error) {
	workspaceID, ok, err := validate.OptionalToolParam[string](request, "workspaceId")
	if err != nil {
		return ctx, err
	}
	if !ok {
		selected, err := workspaceSelected(ctx)
		if err != nil {
			return ctx, err
		}
		if selected {
			return ctx, nil
		}
		if r.UseResourceWorkspace && readOnly {
			ownerID, err := r.inferredWorkspace(ctx, request)
			if err != nil {
				return ctx, err
			}
			if ownerID != "" {
				return session.ContextWithWorkspace(ctx, ownerID), nil
			}
		}
		return r.withSoleWorkspace(ctx), nil
	}
	if workspaceID == "" {
		return ctx, fmt.Errorf("workspaceId cannot be empty")
	}

	resolvedContext := session.ContextWithWorkspace(ctx, workspaceID)
	ownerID, found, err := r.resourceOwner(resolvedContext, request)
	if err != nil {
		return ctx, err
	}
	// The authenticated resource lookup and owner match prove workspace access
	// for this request, so a separate owner lookup would be redundant.
	if found {
		if err := validate.WorkspaceMatches(resolvedContext, ownerID); err != nil {
			return ctx, err
		}
		return resolvedContext, nil
	}

	response, err := r.client.RetrieveOwnerWithResponse(ctx, workspaceID)
	if err != nil {
		return ctx, fmt.Errorf("failed to validate workspace %s: %w", workspaceID, err)
	}
	if _, err := client.BodyFromResponse(ctx, response.JSON200, response); err != nil {
		return ctx, fmt.Errorf("cannot access workspace %s: %w", workspaceID, err)
	}

	return resolvedContext, nil
}

// workspaceSelected reports whether the session has a workspace. Errors other
// than config.ErrNoWorkspace, such as an unreachable session store, are
// returned so no workspace is inferred or guessed while the session is unknown.
func workspaceSelected(ctx context.Context) (bool, error) {
	_, err := session.FromContext(ctx).GetWorkspace(ctx)
	if errors.Is(err, config.ErrNoWorkspace) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("could not read the session's selected workspace: %w. "+
			"Retry the call, or pass the `workspaceId` the user confirmed", err)
	}
	return true, nil
}

// withSoleWorkspace uses the credential's only workspace when the session has
// none selected, because there is no choice for the user to confirm.
//
// The fallback is best effort. If the owner lookup fails, the call continues
// without a workspace and the tool returns config.ErrNoWorkspace, which tells
// the model to pick one with list_workspaces. That is the same result as
// before the fallback existed, so a lookup failure never makes a call worse.
// The failure is logged so that it stays visible.
func (r *Resolver) withSoleWorkspace(ctx context.Context) context.Context {
	response, err := r.client.ListOwnersWithResponse(ctx, &client.ListOwnersParams{Limit: pointers.From(2)})
	if err != nil {
		logging.From(ctx).WithError(err).Warn("sole workspace fallback: listing workspaces failed")
		return ctx
	}
	owners, err := client.BodyFromResponse(ctx, response.JSON200, response)
	if err != nil {
		logging.From(ctx).WithError(err).Warn("sole workspace fallback: listing workspaces failed")
		return ctx
	}
	if len(*owners) != 1 || (*owners)[0].Owner == nil {
		return ctx
	}
	return session.ContextWithWorkspace(ctx, (*owners)[0].Owner.Id)
}

const maxInferredResources = 10

type ownerLookup func(context.Context, string) (string, bool, error)

// inferredWorkspace returns the one workspace that owns every resource the
// request names, "" if there is nothing it can infer from, or an error
// telling the agent what is wrong with the IDs it passed.
func (r *Resolver) inferredWorkspace(ctx context.Context, request mcp.CallToolRequest) (string, error) {
	type namedResource struct {
		id     string
		lookup ownerLookup
	}
	var named []namedResource
	for _, param := range []struct {
		name   string
		lookup ownerLookup
	}{
		{"serviceId", r.serviceOwner},
		{"postgresId", r.postgresOwner},
		{"keyValueId", r.keyValueOwner},
		{"blueprintId", r.blueprintOwner},
		{"workflowId", r.workflowOwner},
	} {
		id, ok, err := validate.OptionalToolParam[string](request, param.name)
		if err != nil {
			return "", err
		}
		if ok && param.name == "serviceId" && !isServiceLookupID(id) {
			return "", nil
		}
		if ok && param.name == "workflowId" && strings.TrimSpace(id) == "" {
			return "", nil
		}
		if ok {
			named = append(named, namedResource{strings.TrimSpace(id), param.lookup})
		}
	}
	ids, _, err := validate.OptionalToolArrayParam[string](request, "resource")
	if err != nil {
		return "", err
	}
	if id, ok, err := validate.OptionalToolParam[string](request, "resourceId"); err != nil {
		return "", err
	} else if ok {
		ids = append(ids, id)
	}
	for _, id := range ids {
		lookup := r.prefixOwnerLookup(id)
		if lookup == nil {
			return "", nil
		}
		named = append(named, namedResource{id, lookup})
	}
	if len(named) > maxInferredResources {
		return "", fmt.Errorf("this call names %d resources, but the workspace can only be inferred from at most %d. "+
			"Split the call into smaller batches, or pass the `workspaceId` the user confirmed",
			len(named), maxInferredResources)
	}

	var workspaceID, firstID string
	for _, resource := range named {
		ownerID, found, err := resource.lookup(ctx, resource.id)
		if err != nil {
			return "", fmt.Errorf("could not look up %s to infer its workspace: %w. "+
				"Check that the ID is correct and that the user's account can access it", resource.id, err)
		}
		if !found || ownerID == "" {
			return "", fmt.Errorf("resource %s was not found, so its workspace cannot be inferred. "+
				"The ID is probably wrong: look it up again with the matching list tool (for example "+
				"`list_services`) instead of reusing or guessing an ID", resource.id)
		}
		if workspaceID != "" && ownerID != workspaceID {
			return "", fmt.Errorf("the resources in this call belong to different workspaces: %s is in %s, "+
				"but %s is in %s. One tool call can only act on one workspace. Check that every ID is the "+
				"resource you meant, then make a separate call per workspace", firstID, workspaceID, resource.id, ownerID)
		}
		workspaceID, firstID = ownerID, resource.id
	}
	return workspaceID, nil
}

// isServiceLookupID reports whether a serviceId is worth looking up. Blank,
// Postgres, Key Value, and Workflow IDs are left for the tool, which explains
// the mistake better than the service lookup's bare 404.
func isServiceLookupID(serviceID string) bool {
	serviceID = strings.TrimSpace(serviceID)
	return serviceID != "" &&
		!strings.HasPrefix(serviceID, postgresResourceIDPrefix) &&
		!strings.HasPrefix(serviceID, keyValueResourceIDPrefix) &&
		!strings.HasPrefix(serviceID, workflowResourceIDPrefix)
}

// prefixOwnerLookup returns the owner lookup for a service, Postgres, Key
// Value, or Workflow ID, or nil for any other format.
func (r *Resolver) prefixOwnerLookup(resourceID string) ownerLookup {
	switch {
	case strings.HasPrefix(resourceID, serviceResourceIDPrefix),
		strings.HasPrefix(resourceID, cronJobResourceIDPrefix):
		return r.serviceOwner
	case strings.HasPrefix(resourceID, postgresResourceIDPrefix):
		return r.postgresOwner
	case strings.HasPrefix(resourceID, keyValueResourceIDPrefix):
		return r.keyValueOwner
	case strings.HasPrefix(resourceID, workflowResourceIDPrefix):
		return r.workflowOwner
	}
	return nil
}

// resourceOwner does not cover the logs tools' `resource` array; the logs API
// authorizes each resource individually rather than against the supplied
// owner, so those entries are not pinned to the workspace here.
func (r *Resolver) resourceOwner(ctx context.Context, request mcp.CallToolRequest) (string, bool, error) {
	if serviceID, ok, err := validate.OptionalToolParam[string](request, "serviceId"); err != nil {
		return "", false, err
	} else if ok {
		return r.serviceOwner(ctx, serviceID)
	}

	if postgresID, ok, err := validate.OptionalToolParam[string](request, "postgresId"); err != nil {
		return "", false, err
	} else if ok {
		return r.postgresOwner(ctx, postgresID)
	}

	if keyValueID, ok, err := validate.OptionalToolParam[string](request, "keyValueId"); err != nil {
		return "", false, err
	} else if ok {
		return r.keyValueOwner(ctx, keyValueID)
	}

	if blueprintID, ok, err := validate.OptionalToolParam[string](request, "blueprintId"); err != nil {
		return "", false, err
	} else if ok {
		return r.blueprintOwner(ctx, strings.TrimSpace(blueprintID))
	}

	if workflowID, ok, err := validate.OptionalToolParam[string](request, "workflowId"); err != nil {
		return "", false, err
	} else if ok && strings.TrimSpace(workflowID) != "" {
		return r.workflowOwner(ctx, strings.TrimSpace(workflowID))
	}

	if resourceID, ok, err := validate.OptionalToolParam[string](request, "resourceId"); err != nil {
		return "", false, err
	} else if ok {
		ownerID, err := r.anyResourceOwner(ctx, resourceID)
		return ownerID, err == nil, err
	}

	return "", false, nil
}

func (r *Resolver) serviceOwner(ctx context.Context, serviceID string) (string, bool, error) {
	if !isServiceLookupID(serviceID) {
		return "", false, nil
	}
	serviceID = strings.TrimSpace(serviceID)
	response, err := r.client.RetrieveServiceWithResponse(ctx, serviceID)
	if err != nil {
		return "", false, fmt.Errorf("service %s: %w", serviceID, err)
	}
	if response.StatusCode() == 404 {
		return "", false, nil
	}
	service, err := client.BodyFromResponse(ctx, response.JSON200, response)
	if err != nil {
		return "", false, fmt.Errorf("service %s: %w", serviceID, err)
	}
	return service.OwnerId, true, nil
}

func (r *Resolver) postgresOwner(ctx context.Context, postgresID string) (string, bool, error) {
	response, err := r.client.RetrievePostgresWithResponse(ctx, postgresID)
	if err != nil {
		return "", false, fmt.Errorf("postgres %s: %w", postgresID, err)
	}
	if response.StatusCode() == 404 {
		return "", false, nil
	}
	postgres, err := client.BodyFromResponse(ctx, response.JSON200, response)
	if err != nil {
		return "", false, fmt.Errorf("postgres %s: %w", postgresID, err)
	}
	return postgres.Owner.Id, true, nil
}

func (r *Resolver) keyValueOwner(ctx context.Context, keyValueID string) (string, bool, error) {
	response, err := r.client.RetrieveKeyValueWithResponse(ctx, keyValueID)
	if err != nil {
		return "", false, fmt.Errorf("key value store %s: %w", keyValueID, err)
	}
	if response.StatusCode() == 404 {
		return "", false, nil
	}
	keyValue, err := client.BodyFromResponse(ctx, response.JSON200, response)
	if err != nil {
		return "", false, fmt.Errorf("key value store %s: %w", keyValueID, err)
	}
	return keyValue.Owner.Id, true, nil
}

func (r *Resolver) blueprintOwner(ctx context.Context, blueprintID string) (string, bool, error) {
	response, err := r.client.RetrieveBlueprintWithResponse(ctx, blueprintID)
	if err != nil {
		return "", false, fmt.Errorf("blueprint %s: %w", blueprintID, err)
	}
	if response.StatusCode() == 404 {
		return "", false, nil
	}
	blueprint, err := client.BodyFromResponse(ctx, response.JSON200, response)
	if err != nil {
		return "", false, fmt.Errorf("blueprint %s: %w", blueprintID, err)
	}
	return blueprint.OwnerId, true, nil
}

func (r *Resolver) workflowOwner(ctx context.Context, workflowID string) (string, bool, error) {
	wc := r.WorkflowClient
	if wc == nil {
		wc = r.client
	}
	response, err := wc.GetWorkflowWithResponse(ctx, workflowID)
	if err != nil {
		return "", false, fmt.Errorf("workflow %s: %w", workflowID, err)
	}
	if response.StatusCode() == 404 {
		return "", false, nil
	}
	workflow, err := client.BodyFromResponse(ctx, response.JSON200, response)
	if err != nil {
		return "", false, fmt.Errorf("workflow %s: %w", workflowID, err)
	}
	return workflow.OwnerId, true, nil
}

// anyResourceOwner looks up a service, Postgres, Key Value, or Workflow resource
// by ID and fails if none exists.
func (r *Resolver) anyResourceOwner(ctx context.Context, resourceID string) (string, error) {
	lookups := []ownerLookup{r.prefixOwnerLookup(resourceID)}
	if lookups[0] == nil {
		// Fall back to discovery for resource ID formats introduced after this
		// server version.
		lookups = []ownerLookup{r.serviceOwner, r.postgresOwner, r.keyValueOwner, r.workflowOwner}
	}
	for _, lookup := range lookups {
		if ownerID, found, err := lookup(ctx, resourceID); found || err != nil {
			return ownerID, err
		}
	}
	return "", fmt.Errorf("resource %s was not found", resourceID)
}

// AddWorkspaceIDParam declares the shared workspaceId parameter on each tool.
func AddWorkspaceIDParam(tools ...server.ServerTool) []server.ServerTool {
	withWorkspaceID := mcp.WithString("workspaceId", mcp.Description(workspaceIDDescription))
	out := make([]server.ServerTool, len(tools))
	for i, tool := range tools {
		tool.Tool.InputSchema.Properties = maps.Clone(tool.Tool.InputSchema.Properties)
		withWorkspaceID(&tool.Tool)
		out[i] = tool
	}
	return out
}

// ScopeTools wraps each tool's handler so it runs with the workspace context
// the resolver derives from the request.
func ScopeTools(resolver *Resolver, tools ...server.ServerTool) []server.ServerTool {
	scopedTools := make([]server.ServerTool, len(tools))

	for i, tool := range tools {
		handler := tool.Handler
		readOnly := tool.Tool.Annotations.ReadOnlyHint != nil && *tool.Tool.Annotations.ReadOnlyHint
		tool.Handler = func(
			ctx context.Context,
			request mcp.CallToolRequest,
		) (*mcp.CallToolResult, error) {
			resolvedContext, err := resolver.Resolve(ctx, request, readOnly)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return handler(resolvedContext, request)
		}
		scopedTools[i] = tool
	}

	return scopedTools
}
