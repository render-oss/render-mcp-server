package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/render-oss/render-mcp-server/pkg/client"
	workflowclient "github.com/render-oss/render-mcp-server/pkg/client/workflows"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

const maxWriteRequestBytes = 256 << 10

// VersionCreation reports acceptance, not a completed build or registration.
// A documented 202 may have no body, so Version is optional.
type VersionCreation struct {
	WorkflowID string                          `json:"workflowId"`
	Accepted   bool                            `json:"accepted"`
	Version    *workflowclient.WorkflowVersion `json:"version,omitempty"`
	NextStep   string                          `json:"nextStep"`
}

// TaskRunCancellation reports that cancellation was requested, not that the
// run has stopped.
type TaskRunCancellation struct {
	TaskRunID string `json:"taskRunId"`
	Requested bool   `json:"requested"`
	NextStep  string `json:"nextStep"`
}

func checkWriteRequest(ctx context.Context, body any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := json.Marshal(body)
	if err != nil {
		return errors.New("cannot encode Workflows request")
	}
	if len(b) > maxWriteRequestBytes {
		return errors.New("Workflows request exceeds 256 KiB; reduce configuration size before retrying")
	}
	return nil
}

func (r *Repo) Create(ctx context.Context, body client.CreateWorkflowJSONRequestBody) (*workflowclient.Workflow, error) {
	if _, err := workspaceOwner(ctx); err != nil {
		return nil, err
	}
	if err := validate.WorkspaceMatches(ctx, body.OwnerId); err != nil {
		return nil, err
	}
	if err := checkWriteRequest(ctx, body); err != nil {
		return nil, err
	}
	resp, err := r.client.CreateWorkflowWithResponse(ctx, body)
	if err = checkWriteResponse(resp, err, http.StatusCreated); err != nil {
		return nil, createOutcomeError(err)
	}
	value, err := json200(resp.JSON201, resp.Body)
	if err != nil || value.Id == "" || value.OwnerId != body.OwnerId {
		return nil, createOutcomeError(errors.New("Workflows API returned invalid workflow identity or JSON"))
	}
	return &value, nil
}

func (r *Repo) Update(ctx context.Context, workflowID string, body client.UpdateWorkflowJSONRequestBody) (*workflowclient.Workflow, error) {
	if err := checkWriteRequest(ctx, body); err != nil {
		return nil, err
	}
	// GetWorkflow verifies the exact ID and workspace owner before PATCH.
	existing, err := r.GetWorkflow(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := r.client.UpdateWorkflowWithResponse(ctx, workflowID, body)
	if err = checkWriteResponse(resp, err, http.StatusOK); err != nil {
		return nil, updateOutcomeError(err)
	}
	value, err := json200(resp.JSON200, resp.Body)
	if err != nil || value.Id != workflowID || value.OwnerId != existing.OwnerId {
		return nil, updateOutcomeError(errors.New("Workflows API returned invalid workflow identity or JSON"))
	}
	return &value, nil
}

func (r *Repo) CreateVersion(ctx context.Context, body client.CreateWorkflowVersionJSONRequestBody) (*VersionCreation, error) {
	if err := checkWriteRequest(ctx, body); err != nil {
		return nil, err
	}
	// GetWorkflow verifies the exact ID and owner before the deployment POST.
	if _, err := r.GetWorkflow(ctx, body.WorkflowId); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := r.client.CreateWorkflowVersionWithResponse(ctx, body)
	if err = checkWriteResponse(resp, err, http.StatusCreated, http.StatusAccepted); err != nil {
		return nil, versionOutcomeError(err)
	}
	data := resp.Body
	if len(bytes.TrimSpace(data)) == 0 && resp.StatusCode() != http.StatusAccepted {
		return nil, versionOutcomeError(errors.New("Workflows API returned an unexpected empty creation response"))
	}
	result := &VersionCreation{WorkflowID: body.WorkflowId, Accepted: true,
		NextStep: "Use list_workflow_versions with workflowId, then get_workflow_version to check build and registration status. Do not request another deployment just because this one is not ready yet."}
	if len(bytes.TrimSpace(data)) == 0 {
		return result, nil
	}
	var version workflowclient.WorkflowVersion
	if err := json.Unmarshal(data, &version); err != nil || version.Id == "" || version.WorkflowId != body.WorkflowId {
		return nil, versionOutcomeError(errors.New("Workflows API returned invalid version identity or JSON"))
	}
	result.Version = &version
	result.NextStep = "Use get_workflow_version with the returned version ID to check build and registration status. Acceptance alone does not mean the version is ready."
	return result, nil
}

func (r *Repo) StartTaskRun(ctx context.Context, body client.CreateTaskJSONRequestBody) (*workflowclient.TaskRun, error) {
	if err := checkWriteRequest(ctx, body); err != nil {
		return nil, err
	}
	task, err := r.resolveTask(ctx, body.Task)
	if err != nil {
		return nil, err
	}
	body.Task = task.Id
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := r.client.CreateTaskWithResponse(ctx, body)
	if err = checkWriteResponse(resp, err, http.StatusAccepted, http.StatusCreated); err != nil {
		return nil, startTaskOutcomeError(err)
	}
	run, err := json200(resp.JSON202, resp.Body)
	if err != nil || run.Id == "" {
		return nil, startTaskOutcomeError(errors.New("Workflows API returned invalid task run identity or JSON"))
	}
	return &run, nil
}

func (r *Repo) CancelTaskRun(ctx context.Context, id string) (*TaskRunCancellation, error) {
	run, err := r.getTaskRunSummary(ctx, id)
	if err != nil {
		return nil, err
	}
	if terminal(run.Status) {
		return nil, fmt.Errorf("task run is already %s; there is nothing to cancel", run.Status)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := r.client.CancelTaskRunWithResponse(ctx, id)
	if err != nil {
		return nil, errors.New("Workflows cancel request failed; outcome unknown. Use get_workflow_run to check the status")
	}
	if resp.StatusCode() != http.StatusNoContent {
		return nil, statusErrorFromResponse(resp)
	}
	return &TaskRunCancellation{TaskRunID: id, Requested: true,
		NextStep: "Use get_workflow_run to confirm the status becomes canceled. Cancellation is not instant."}, nil
}

func createOutcomeError(err error) error {
	if isDeterministicClientError(err) {
		return err
	}
	return fmt.Errorf("%w; a workflow may already exist. Use list_workflows in this workspace to reconcile before retrying; do not automatically repeat creation", err)
}
func updateOutcomeError(err error) error {
	if isDeterministicClientError(err) {
		return err
	}
	return fmt.Errorf("%w; the update may already have been applied. Use get_workflow to inspect current settings before retrying", err)
}
func versionOutcomeError(err error) error {
	if isDeterministicClientError(err) {
		return err
	}
	return fmt.Errorf("%w; a deployment may already have started. Use list_workflow_versions for this workflow to reconcile before retrying; do not automatically repeat deployment", err)
}
func startTaskOutcomeError(err error) error {
	if isDeterministicClientError(err) {
		return err
	}
	return fmt.Errorf("%w; the task run may already have started. Retry with the same idempotencyKey to get that run instead of a second one, or use list_workflow_runs to reconcile", err)
}

// checkWriteResponse maps write failures without leaking secrets or arbitrary
// bodies, while surfacing bounded JSON validation messages on safe 4xx errors.
func checkWriteResponse(resp apiResponse, requestErr error, allowedStatuses ...int) error {
	if requestErr != nil {
		switch {
		case errors.Is(requestErr, context.Canceled):
			return errors.New("Workflows write canceled; outcome unknown")
		case errors.Is(requestErr, context.DeadlineExceeded):
			return errors.New("Workflows write timed out; outcome unknown")
		case errors.Is(requestErr, errResponseTooLarge):
			return errors.New("Workflows write response exceeds 16 MiB")
		case !isTransportError(requestErr):
			return errors.New("Workflows API returned invalid JSON; outcome unknown")
		}
		return errors.New("Workflows write response unavailable; outcome unknown")
	}
	if !slices.Contains(allowedStatuses, resp.StatusCode()) {
		return statusErrorFromResponse(resp)
	}
	return nil
}
