package project

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

const noProjectsMessage = "No projects found in this workspace. Services and datastores can exist " +
	"outside a project, so use list_services, list_postgres_instances, or list_key_value to find them."

const noMoreProjectsMessage = "No more projects after this cursor."

// maxListProjectsBytes bounds the JSON that one list_projects call builds and
// returns. The hosted server shares memory across users, so a workspace with
// many projects must not grow the response without limit, and MCP clients
// reject tool output far smaller than what the server could hold. 32 KiB
// matches the page size of the workflow result tools.
const maxListProjectsBytes = 32 << 10

func Tools(c *client.ClientWithResponses) []server.ServerTool {
	projectRepo := NewRepo(c)

	return []server.ServerTool{
		listProjects(projectRepo),
	}
}

// projectSummary is the project as returned to the model. The API also returns
// the full owner on every project (email, workspace IP allowlist). The list is
// already scoped to one workspace, so that repeats the same data per project.
type projectSummary struct {
	Id             string    `json:"id"`
	Name           string    `json:"name"`
	OwnerId        string    `json:"ownerId"`
	EnvironmentIds []string  `json:"environmentIds"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

func listProjects(projectRepo *Repo) server.ServerTool {
	return server.ServerTool{
		Tool: mcp.NewTool("list_projects",
			mcp.WithDescription("List the projects in the workspace. A project groups related services "+
				"and datastores into environments, such as production and staging. Each project "+
				"returns its environmentIds. Services, Workflows, Postgres instances, and Key Value instances "+
				"report the environment they belong to as environmentId, so match those IDs against "+
				"list_services, list_workflows, list_postgres_instances, and list_key_value to see what a project "+
				"contains. A resource with no environmentId is not in any project. This tool "+
				"returns environment IDs only, not environment names. One call returns at most "+
				"32 KB of projects. When more exist, the response ends with a cursor: call "+
				"list_projects again with that cursor to get the next ones."),
			mcp.WithToolAnnotation(mcp.ToolAnnotation{
				Title:           "List projects",
				ReadOnlyHint:    pointers.From(true),
				DestructiveHint: pointers.From(false),
				IdempotentHint:  pointers.From(true),
				OpenWorldHint:   pointers.From(false),
			}),
			mcp.WithString("cursor",
				mcp.Description("Where to continue a previous list_projects call that reported more "+
					"projects. Pass the cursor from that response, with the same workspaceId. "+
					"Omit it to start from the first project."),
			),
		),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			cursor, _, err := validate.OptionalToolParam[string](request, "cursor")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			respJSON, count, nextCursor, err := collectProjects(ctx, projectRepo, cursor, maxListProjectsBytes)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			if count == 0 {
				if cursor != "" {
					return mcp.NewToolResultText(noMoreProjectsMessage), nil
				}
				return mcp.NewToolResultText(noProjectsMessage), nil
			}

			// The continuation goes in the same text block as the projects, as
			// list_deploys and list_events do. A consumer that reads only the
			// first content block must not mistake a partial list for all of it.
			respText := string(respJSON)
			if nextCursor != "" {
				respText += "\n\n" + moreProjectsMessage(count, nextCursor)
			}
			return mcp.NewToolResultText(respText), nil
		},
	}
}

// collectProjects encodes projects as a JSON array, starting after cursor and
// fetching API pages until the workspace has no more or the array would exceed
// maxBytes bytes. It holds one API page and the output in memory, never the
// whole workspace. nextCursor is empty when every remaining project was
// returned; otherwise it continues after the last project in out. The
// workspace is read once, so every page comes from the same one.
//
// The first project is always kept, even if it alone exceeds maxBytes, so
// that a call with a cursor always makes progress.
func collectProjects(ctx context.Context, projectRepo *Repo, cursor string, maxBytes int) (out []byte, count int, nextCursor string, err error) {
	workspaceID, err := projectRepo.Workspace(ctx)
	if err != nil {
		return nil, 0, "", err
	}

	out = []byte{'['}
	for {
		page, err := projectRepo.ListProjectsPage(ctx, workspaceID, cursor)
		if err != nil {
			return nil, 0, "", err
		}

		for _, item := range page {
			summaryJSON, err := json.Marshal(projectSummary{
				Id:             item.Project.Id,
				Name:           item.Project.Name,
				OwnerId:        item.Project.Owner.Id,
				EnvironmentIds: item.Project.EnvironmentIds,
				CreatedAt:      item.Project.CreatedAt,
				UpdatedAt:      item.Project.UpdatedAt,
			})
			if err != nil {
				return nil, 0, "", err
			}

			// One byte for the separating comma, one for the closing bracket.
			if count > 0 && len(out)+len(summaryJSON)+2 > maxBytes {
				return append(out, ']'), count, cursor, nil
			}
			if count > 0 {
				out = append(out, ',')
			}
			out = append(out, summaryJSON...)
			count++
			cursor = item.Cursor
		}

		if len(page) < listPageSize {
			return append(out, ']'), count, "", nil
		}
	}
}

func moreProjectsMessage(count int, nextCursor string) string {
	return fmt.Sprintf("More projects exist: this response holds %d of them. "+
		"To get the next ones, call list_projects again with the same workspaceId and cursor %q.",
		count, nextCursor)
}
