package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/render-oss/render-mcp-server/pkg/client"
	workflowclient "github.com/render-oss/render-mcp-server/pkg/client/workflows"
	"github.com/render-oss/render-mcp-server/pkg/config"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

const (
	maxResponseBytes         = 16 << 20
	maxErrorBodyBytes        = 4 << 10
	maxSafeErrorMessageBytes = 512
)

// Run results are decoded from Body rather than JSON200: TaskRunResult's
// generated []interface{} would round large integers.
//
//go:generate go tool counterfeiter -o ../fakes/fakeworkflowrepoclient_gen.go . workflowRepoClient
type workflowRepoClient interface {
	CreateWorkflowWithResponse(context.Context, client.CreateWorkflowJSONRequestBody, ...client.RequestEditorFn) (*client.CreateWorkflowResponse, error)
	UpdateWorkflowWithResponse(context.Context, string, client.UpdateWorkflowJSONRequestBody, ...client.RequestEditorFn) (*client.UpdateWorkflowResponse, error)
	CreateWorkflowVersionWithResponse(context.Context, client.CreateWorkflowVersionJSONRequestBody, ...client.RequestEditorFn) (*client.CreateWorkflowVersionResponse, error)
	ListWorkflowsWithResponse(context.Context, *client.ListWorkflowsParams, ...client.RequestEditorFn) (*client.ListWorkflowsResponse, error)
	GetWorkflowWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.GetWorkflowResponse, error)
	ListWorkflowVersionsWithResponse(context.Context, *client.ListWorkflowVersionsParams, ...client.RequestEditorFn) (*client.ListWorkflowVersionsResponse, error)
	GetWorkflowVersionWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.GetWorkflowVersionResponse, error)
	ListTasksWithResponse(context.Context, *client.ListTasksParams, ...client.RequestEditorFn) (*client.ListTasksResponse, error)
	GetTaskWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.GetTaskResponse, error)
	ListTaskRunsWithResponse(context.Context, *client.ListTaskRunsParams, ...client.RequestEditorFn) (*client.ListTaskRunsResponse, error)
	GetTaskRunWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.GetTaskRunResponse, error)
	CreateTaskWithResponse(context.Context, client.CreateTaskJSONRequestBody, ...client.RequestEditorFn) (*client.CreateTaskResponse, error)
	CancelTaskRunWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.CancelTaskRunResponse, error)
	ListFlowsWithResponse(context.Context, *client.ListFlowsParams, ...client.RequestEditorFn) (*client.ListFlowsResponse, error)
	GetFlowWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.GetFlowResponse, error)
	ListFlowRunsWithResponse(context.Context, *client.ListFlowRunsParams, ...client.RequestEditorFn) (*client.ListFlowRunsResponse, error)
	GetFlowRunWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.GetFlowRunResponse, error)
	StartFlowRunWithResponse(context.Context, client.StartFlowRunJSONRequestBody, ...client.RequestEditorFn) (*client.StartFlowRunResponse, error)
	CancelFlowRunWithResponse(context.Context, string, ...client.RequestEditorFn) (*client.CancelFlowRunResponse, error)
	ListFlowRunStepsWithResponse(context.Context, string, *client.ListFlowRunStepsParams, ...client.RequestEditorFn) (*client.ListFlowRunStepsResponse, error)
	GetFlowRunStepWithResponse(context.Context, string, int, *client.GetFlowRunStepParams, ...client.RequestEditorFn) (*client.GetFlowRunStepResponse, error)
}

type Repo struct{ client workflowRepoClient }

func NewRepo(c workflowRepoClient) *Repo { return &Repo{client: c} }

// Run and Attempt retain typed metadata while leaving arbitrary results as JSON.
// Inputs are deliberately not returned by these debugging tools.
type Run struct {
	workflowclient.TaskRun
	WorkflowID        *string         `json:"workflowId,omitempty"`
	WorkflowVersionID *string         `json:"workflowVersionId,omitempty"`
	Attempts          []Attempt       `json:"attempts"`
	Error             *string         `json:"error,omitempty"`
	ErrorTruncated    bool            `json:"errorTruncated,omitempty"`
	Results           json.RawMessage `json:"results,omitempty"`
	ResultsTruncated  bool            `json:"resultsTruncated,omitempty"`
}
type Attempt struct {
	workflowclient.TaskAttempt
	Error          *string         `json:"error,omitempty"`
	ErrorTruncated bool            `json:"errorTruncated,omitempty"`
	Results        json.RawMessage `json:"-"`
}

func (a *Attempt) UnmarshalJSON(data []byte) error {
	type plain Attempt
	var v struct {
		*plain
		Results json.RawMessage `json:"results"`
	}
	v.plain = (*plain)(a)
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	a.Results = v.Results
	return nil
}

type runDetails struct {
	Run
	Results json.RawMessage `json:"results"`
}

var errResponseTooLarge = errors.New("Workflows API response exceeds 16 MiB; narrow list filters or retrieve this run directly through the API")

// LimitResponses bounds response bodies before the generated client reads them
// and strips unsafe upstream headers/bodies on non-2xx responses.
func LimitResponses(c *client.ClientWithResponses) *client.ClientWithResponses {
	if c == nil {
		return nil
	}
	raw, ok := c.ClientInterface.(*client.Client)
	if !ok {
		panic("workflow: cannot bound responses for this client type")
	}
	limited := *raw
	limited.Client = limitedDoer{raw.Client}
	return &client.ClientWithResponses{ClientInterface: &limited}
}

type limitedDoer struct{ client.HttpRequestDoer }

func (d limitedDoer) Do(req *http.Request) (*http.Response, error) {
	resp, err := d.HttpRequestDoer.Do(req)
	if resp == nil || resp.Body == nil {
		return resp, err
	}
	// Strip upstream headers on non-2xx responses so malformed headers (e.g.,
	// invalid RateLimit-Limit) or error schemas never hide the HTTP status.
	// Only preserve a sanitized JSON {"message":...} for safe 4xx statuses.
	if resp.StatusCode >= http.StatusMultipleChoices {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		resp.Body.Close()
		resp.Header = http.Header{}
		if msg := extractSafeErrorMessage(resp.StatusCode, raw); msg != "" {
			sanitized, marshalErr := json.Marshal(struct {
				Message string `json:"message"`
			}{Message: msg})
			if marshalErr == nil {
				resp.Body = io.NopCloser(bytes.NewReader(sanitized))
				return resp, err
			}
		}
		resp.Body = http.NoBody
		return resp, err
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, remaining: maxResponseBytes}
	return resp, err
}

type limitedBody struct {
	io.ReadCloser
	remaining int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if int64(len(p)) > b.remaining+1 {
		p = p[:b.remaining+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining < 0 {
		return 0, errResponseTooLarge
	}
	return n, err
}

type apiResponse interface {
	StatusCode() int
	GetBody() []byte
}

type apiStatusError struct {
	status  int
	message string
}

func (e *apiStatusError) Error() string {
	switch e.status {
	case http.StatusUnauthorized:
		return "Workflows API returned HTTP 401 (unauthorized): check that your Render API key or OAuth token is valid"
	case http.StatusForbidden:
		return "Workflows API returned HTTP 403 (forbidden): your credential does not have permission for this workflow or workspace"
	case http.StatusTooManyRequests:
		return "Workflows API returned HTTP 429 (rate limited): wait briefly before retrying"
	}
	if e.message != "" {
		return fmt.Sprintf("Workflows API returned HTTP %d: %s", e.status, e.message)
	}
	return fmt.Sprintf("Workflows API returned HTTP %d", e.status)
}

func isDeterministicClientError(err error) bool {
	var statusErr *apiStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	return statusErr.status >= http.StatusBadRequest &&
		statusErr.status < http.StatusInternalServerError &&
		statusErr.status != http.StatusRequestTimeout
}

func isSafeDetailStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// extractSafeErrorMessage extracts a bounded validation message from a JSON
// {"message": "..."} body for safe 4xx statuses only. Raw non-JSON bodies and
// 401/403/429/5xx bodies are never surfaced.
func extractSafeErrorMessage(status int, body []byte) string {
	if !isSafeDetailStatus(status) || len(body) == 0 || !utf8.Valid(body) {
		return ""
	}
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	var cleaned strings.Builder
	for _, r := range strings.TrimSpace(payload.Message) {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			cleaned.WriteByte(' ')
		case unicode.IsControl(r):
			continue
		default:
			cleaned.WriteRune(r)
		}
	}
	msg := strings.TrimSpace(cleaned.String())
	if len(msg) <= maxSafeErrorMessageBytes {
		return msg
	}
	end := maxSafeErrorMessageBytes
	for end > 0 && !utf8.RuneStart(msg[end]) {
		end--
	}
	return strings.TrimSpace(msg[:end])
}

func statusErrorFromResponse(resp apiResponse) error {
	status := resp.StatusCode()
	return &apiStatusError{
		status:  status,
		message: extractSafeErrorMessage(status, resp.GetBody()),
	}
}

// checkResponse surfaces bounded JSON validation messages on safe 4xx responses
// while never leaking raw bodies, auth/rate-limit bodies, or 5xx responses.
func checkResponse(resp apiResponse, err error) error {
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return context.Canceled
		case errors.Is(err, context.DeadlineExceeded):
			return context.DeadlineExceeded
		case errors.Is(err, errResponseTooLarge):
			return errResponseTooLarge
		case !isTransportError(err):
			return errors.New("Workflows API returned invalid JSON")
		}
		return errors.New("Workflows API request failed")
	}
	if resp.StatusCode() != http.StatusOK {
		return statusErrorFromResponse(resp)
	}
	return nil
}

// isTransportError reports whether err came from sending the request rather
// than from parsing a response that arrived.
func isTransportError(err error) bool {
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// json200 falls back to Body when the response had no JSON content type.
func json200[T any](v *T, body []byte) (T, error) {
	if v != nil {
		return *v, nil
	}
	return decodeBody[T](body)
}

func decodeBody[T any](body []byte) (T, error) {
	var result T
	if len(body) == 0 {
		return result, errors.New("Workflows API returned an empty response")
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return result, errors.New("Workflows API returned invalid JSON")
	}
	return result, nil
}

func workspaceOwner(ctx context.Context) (*[]string, error) {
	id, err := session.FromContext(ctx).GetWorkspace(ctx)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, config.ErrNoWorkspace
	}
	return &[]string{id}, nil
}

func (r *Repo) GetWorkflow(ctx context.Context, id string) (*workflowclient.Workflow, error) {
	resp, err := r.client.GetWorkflowWithResponse(ctx, id)
	if err = checkResponse(resp, err); err != nil {
		return nil, err
	}
	v, err := json200(resp.JSON200, resp.Body)
	if err != nil {
		return nil, err
	}
	if v.Id != id || v.OwnerId == "" {
		return nil, errors.New("Workflows API returned invalid workflow identity")
	}
	if _, err = workspaceOwner(ctx); err != nil {
		return nil, err
	}
	if err = validate.WorkspaceMatches(ctx, v.OwnerId); err != nil {
		return nil, err
	}
	return &v, nil
}
func (r *Repo) GetVersion(ctx context.Context, id string) (*workflowclient.WorkflowVersion, error) {
	resp, err := r.client.GetWorkflowVersionWithResponse(ctx, id)
	if err = checkResponse(resp, err); err != nil {
		return nil, err
	}
	v, err := json200(resp.JSON200, resp.Body)
	if err != nil {
		return nil, err
	}
	if v.Id != id || v.WorkflowId == "" {
		return nil, errors.New("Workflows API returned invalid version identity")
	}
	if _, err = r.GetWorkflow(ctx, v.WorkflowId); err != nil {
		return nil, err
	}
	return &v, nil
}
func (r *Repo) GetTask(ctx context.Context, id string) (*workflowclient.Task, error) {
	resp, err := r.client.GetTaskWithResponse(ctx, id)
	if err = checkResponse(resp, err); err != nil {
		return nil, err
	}
	v, err := json200(resp.JSON200, resp.Body)
	if err != nil {
		return nil, err
	}
	if v.Id != id || v.WorkflowId == nil || *v.WorkflowId == "" {
		return nil, errors.New("Workflows API returned invalid task identity")
	}
	if _, err = r.GetWorkflow(ctx, *v.WorkflowId); err != nil {
		return nil, err
	}
	return &v, nil
}

var taskIDPattern = regexp.MustCompile(`^tsk-[a-z0-9]+$`)

// parseWorkflowResourceSlug parses workflow-slug/name or
// workflow-slug/name:version without whitespace or extra slashes.
func parseWorkflowResourceSlug(ref string) (wfSlug, name, version string, ok bool) {
	if strings.ContainsAny(ref, " \t\r\n") {
		return "", "", "", false
	}
	wfSlug, rest, ok := strings.Cut(ref, "/")
	if !ok || wfSlug == "" || rest == "" || strings.Contains(rest, "/") {
		return "", "", "", false
	}
	if strings.HasPrefix(wfSlug, "flw-") || strings.HasPrefix(wfSlug, "tsk-") {
		return "", "", "", false
	}
	name, version, hasVersion := strings.Cut(rest, ":")
	if name == "" || (hasVersion && (version == "" || strings.Contains(version, ":"))) {
		return "", "", "", false
	}
	return wfSlug, name, version, true
}

// matchesSlugRef verifies workspace ownership and confirms that a list result
// actually matches the requested workflow slug, resource name, and optional
// :version. This guards against WOR-2261, where an unmatched slug filter causes
// the list endpoint to return unfiltered workspace items instead of an empty
// list.
func (r *Repo) matchesSlugRef(ctx context.Context, workflowID string, versionID *string, actualName, wantWfSlug, wantName, wantVersion string) (bool, error) {
	wf, err := r.GetWorkflow(ctx, workflowID)
	if err != nil {
		return false, err
	}
	if actualName != wantName || wf.Slug == nil || *wf.Slug != wantWfSlug {
		return false, nil
	}
	if versionID == nil || *versionID == "" {
		return false, nil
	}
	ver, err := r.GetVersion(ctx, *versionID)
	if err != nil {
		return false, err
	}
	if wantVersion == "" {
		return ver.Status == workflowclient.Ready, nil
	}
	return ver.Name == wantVersion || ver.Id == wantVersion, nil
}

func (r *Repo) resolveTask(ctx context.Context, ref string) (*workflowclient.Task, error) {
	if taskIDPattern.MatchString(ref) {
		return r.GetTask(ctx, ref)
	}
	wfSlug, taskName, version, ok := parseWorkflowResourceSlug(ref)
	if !ok {
		return nil, errors.New("task must be a task ID (tsk-...) from list_workflow_tasks or a task slug (workflow-slug/task-name or workflow-slug/task-name:version)")
	}
	// A matching single slug returns at most 1 row (the workflow's default
	// version for unversioned slugs, or the unique version_name for :version).
	// Requesting 2 rows lets us detect unfiltered WOR-2261 fallbacks immediately.
	tasks, _, err := r.ListTasks(ctx, &client.ListTasksParams{TaskSlug: &[]string{ref}, Limit: new(2)})
	if err != nil {
		return nil, err
	}
	if len(tasks) != 1 {
		return nil, fmt.Errorf("task %q was not found in the selected workspace; use list_workflow_tasks to find available tasks", ref)
	}
	task := tasks[0]
	if task.Id == "" || task.WorkflowId == nil || *task.WorkflowId == "" {
		return nil, errors.New("Workflows API returned invalid task identity")
	}
	matched, err := r.matchesSlugRef(ctx, *task.WorkflowId, task.WorkflowVersionId, task.Name, wfSlug, taskName, version)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, fmt.Errorf("task %q was not found in the selected workspace; use list_workflow_tasks to find available tasks", ref)
	}
	return &task, nil
}

func (r *Repo) getRun(ctx context.Context, id string) (*runDetails, error) {
	resp, err := r.client.GetTaskRunWithResponse(ctx, id)
	if err = checkResponse(resp, err); err != nil {
		return nil, err
	}
	v, err := decodeBody[runDetails](resp.Body)
	if err != nil {
		return nil, err
	}
	if v.Id != id || v.TaskId == "" {
		return nil, errors.New("Workflows API returned invalid run identity")
	}
	task, err := r.GetTask(ctx, v.TaskId)
	if err != nil {
		return nil, err
	}
	v.WorkflowID = task.WorkflowId
	v.WorkflowVersionID = task.WorkflowVersionId
	return &v, nil
}

// getTaskRunSummary mirrors getFlowRunSummary: it falls back to scanning the
// workspace's task runs only when the run's detail response exceeds 16 MiB.
func (r *Repo) getTaskRunSummary(ctx context.Context, id string) (*workflowclient.TaskRun, error) {
	run, err := r.getRun(ctx, id)
	if err == nil {
		return &run.Run.TaskRun, nil
	}
	if !errors.Is(err, errResponseTooLarge) {
		return nil, err
	}
	return r.scanTaskRuns(ctx, id)
}

func (r *Repo) scanTaskRuns(ctx context.Context, id string) (*workflowclient.TaskRun, error) {
	p := &client.ListTaskRunsParams{Limit: new(100)}
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		runs, cursor, err := r.ListRuns(ctx, p)
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			if run.Id != id {
				continue
			}
			if run.TaskId == "" {
				return nil, errors.New("Workflows API returned invalid run identity")
			}
			if _, err := r.GetTask(ctx, run.TaskId); err != nil {
				return nil, err
			}
			return &run, nil
		}
		if len(runs) == 0 || cursor == nil || *cursor == "" {
			return nil, errors.New("task run not found in the selected workspace")
		}
		if seen[*cursor] {
			return nil, errors.New("Workflows API returned a repeated task run cursor")
		}
		seen[*cursor] = true
		p.Cursor = cursor
	}
}

// Lists always include the selected workspace. Filters and cursor are passed
// through to the API; a call fetches one page, never an unbounded history.
func (r *Repo) ListWorkflows(ctx context.Context, p *client.ListWorkflowsParams) ([]workflowclient.Workflow, *string, error) {
	owner, err := workspaceOwner(ctx)
	if err != nil {
		return nil, nil, err
	}
	p.OwnerId = owner
	resp, err := r.client.ListWorkflowsWithResponse(ctx, p)
	if err = checkResponse(resp, err); err != nil {
		return nil, nil, err
	}
	rows, err := json200(resp.JSON200, resp.Body)
	if err != nil {
		return nil, nil, err
	}
	out := make([]workflowclient.Workflow, 0, len(rows))
	var cursor *string
	for _, row := range rows {
		if row.Workflow.Id == "" || row.Workflow.OwnerId == "" {
			return nil, nil, errors.New("Workflows API returned invalid workflow identity")
		}
		if err = validate.WorkspaceMatches(ctx, row.Workflow.OwnerId); err != nil {
			return nil, nil, err
		}
		out = append(out, row.Workflow)
		c := row.Cursor
		cursor = &c
	}
	return out, cursor, nil
}
func (r *Repo) ListVersions(ctx context.Context, p *client.ListWorkflowVersionsParams) ([]workflowclient.WorkflowVersion, *string, error) {
	owner, err := workspaceOwner(ctx)
	if err != nil {
		return nil, nil, err
	}
	p.OwnerId = owner
	resp, err := r.client.ListWorkflowVersionsWithResponse(ctx, p)
	if err = checkResponse(resp, err); err != nil {
		return nil, nil, err
	}
	rows, err := json200(resp.JSON200, resp.Body)
	if err != nil {
		return nil, nil, err
	}
	out := make([]workflowclient.WorkflowVersion, 0, len(rows))
	var cursor *string
	for _, row := range rows {
		out = append(out, row.WorkflowVersion)
		c := row.Cursor
		cursor = &c
	}
	return out, cursor, nil
}
func (r *Repo) ListTasks(ctx context.Context, p *client.ListTasksParams) ([]workflowclient.Task, *string, error) {
	owner, err := workspaceOwner(ctx)
	if err != nil {
		return nil, nil, err
	}
	p.OwnerId = owner
	resp, err := r.client.ListTasksWithResponse(ctx, p)
	if err = checkResponse(resp, err); err != nil {
		return nil, nil, err
	}
	rows, err := json200(resp.JSON200, resp.Body)
	if err != nil {
		return nil, nil, err
	}
	out := make([]workflowclient.Task, 0, len(rows))
	var cursor *string
	for _, row := range rows {
		out = append(out, row.Task)
		c := row.Cursor
		cursor = &c
	}
	return out, cursor, nil
}
func (r *Repo) ListRuns(ctx context.Context, p *client.ListTaskRunsParams) ([]workflowclient.TaskRun, *string, error) {
	owner, err := workspaceOwner(ctx)
	if err != nil {
		return nil, nil, err
	}
	p.OwnerId = owner
	resp, err := r.client.ListTaskRunsWithResponse(ctx, p)
	if err = checkResponse(resp, err); err != nil {
		return nil, nil, err
	}
	rows, err := json200(resp.JSON200, resp.Body)
	if err != nil {
		return nil, nil, err
	}
	out := make([]workflowclient.TaskRun, 0, len(rows))
	var cursor *string
	for _, row := range rows {
		out = append(out, row.TaskRun)
		c := row.Cursor
		cursor = &c
	}
	return out, cursor, nil
}
