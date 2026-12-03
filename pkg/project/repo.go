package project

import (
	"context"

	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/session"
)

// listPageSize is the largest page the API returns.
const listPageSize = 100

//go:generate go tool counterfeiter -o ../fakes/fakeprojectrepoclient_gen.go . projectRepoClient
type projectRepoClient interface {
	ListProjectsWithResponse(ctx context.Context, params *client.ListProjectsParams, reqEditors ...client.RequestEditorFn) (*client.ListProjectsResponse, error)
}

type Repo struct {
	client projectRepoClient
}

func NewRepo(c projectRepoClient) *Repo {
	return &Repo{
		client: c,
	}
}

// Workspace returns the workspace of the current session. Callers that page
// through projects read it once and pass it to every ListProjectsPage call, so
// a workspace selected mid-call cannot change which projects later pages hold.
func (r *Repo) Workspace(ctx context.Context) (string, error) {
	return session.FromContext(ctx).GetWorkspace(ctx)
}

// ListProjectsPage returns one API page of projects in the given workspace,
// starting after cursor. An empty cursor starts from the first project. Each
// returned project carries the cursor that continues after it, and a page
// shorter than listPageSize is the last one.
func (r *Repo) ListProjectsPage(ctx context.Context, workspaceID string, cursor string) ([]client.ProjectWithCursor, error) {
	params := &client.ListProjectsParams{
		OwnerId: &client.OwnerIdParam{workspaceID},
		Limit:   pointers.From(listPageSize),
	}
	if cursor != "" {
		params.Cursor = &cursor
	}

	resp, err := r.client.ListProjectsWithResponse(ctx, params)
	if err != nil {
		return nil, err
	}

	body, err := client.BodyFromResponse(ctx, resp.JSON200, resp)
	if err != nil {
		return nil, err
	}

	return *body, nil
}
