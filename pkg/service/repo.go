package service

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/render-oss/render-mcp-server/pkg/client"
	envvar "github.com/render-oss/render-mcp-server/pkg/client/envvar"
	eventtypes "github.com/render-oss/render-mcp-server/pkg/client/eventtypes"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

//go:generate go tool counterfeiter -o ../fakes/fakeservicerepoclient_gen.go . serviceRepoClient
type serviceRepoClient interface {
	ListServicesWithResponse(ctx context.Context, params *client.ListServicesParams, reqEditors ...client.RequestEditorFn) (*client.ListServicesResponse, error)
	GetEnvVarsForServiceWithResponse(ctx context.Context, serviceId string, params *client.GetEnvVarsForServiceParams, reqEditors ...client.RequestEditorFn) (*client.GetEnvVarsForServiceResponse, error)
	UpdateEnvVarsForServiceWithResponse(ctx context.Context, serviceId string, body []envvar.EnvVarInput, reqEditors ...client.RequestEditorFn) (*client.UpdateEnvVarsForServiceResponse, error)
	CreateServiceWithResponse(ctx context.Context, data client.CreateServiceJSONRequestBody, reqEditors ...client.RequestEditorFn) (*client.CreateServiceResponse, error)
	RetrieveServiceWithResponse(ctx context.Context, id string, reqEditors ...client.RequestEditorFn) (*client.RetrieveServiceResponse, error)
	RunCronJobWithResponse(ctx context.Context, cronJobId client.CronJobIdParam, reqEditors ...client.RequestEditorFn) (*client.RunCronJobResponse, error)
	CancelCronJobRunWithResponse(ctx context.Context, cronJobId client.CronJobIdParam, reqEditors ...client.RequestEditorFn) (*client.CancelCronJobRunResponse, error)
	ListEventsWithResponse(ctx context.Context, serviceId client.ServiceIdParam, params *client.ListEventsParams, reqEditors ...client.RequestEditorFn) (*client.ListEventsResponse, error)
	SuspendServiceWithResponse(ctx context.Context, serviceId client.ServiceIdParam, reqEditors ...client.RequestEditorFn) (*client.SuspendServiceResponse, error)
	ResumeServiceWithResponse(ctx context.Context, serviceId client.ServiceIdParam, reqEditors ...client.RequestEditorFn) (*client.ResumeServiceResponse, error)
}

type Repo struct {
	client serviceRepoClient

	// runRecordedTimeout and runRecordedPollInterval bound how long
	// RunCronJob waits for a new run to show up in the events API.
	runRecordedTimeout      time.Duration
	runRecordedPollInterval time.Duration
}

func NewRepo(c serviceRepoClient) *Repo {
	return &Repo{
		client:                  c,
		runRecordedTimeout:      runRecordedTimeout,
		runRecordedPollInterval: runRecordedPollInterval,
	}
}

func (s *Repo) ListServices(ctx context.Context, params *client.ListServicesParams) ([]*client.Service, error) {
	workspace, err := session.FromContext(ctx).GetWorkspace(ctx)
	if err != nil {
		return nil, err
	}
	if workspace != "" {
		params.OwnerId = pointers.From([]string{workspace})
	}

	return client.ListAll(ctx, params, s.listPage)
}

func (s *Repo) listPage(ctx context.Context, params *client.ListServicesParams) ([]*client.Service, *client.Cursor, error) {
	resp, err := s.client.ListServicesWithResponse(ctx, params)
	if err != nil {
		return nil, nil, err
	}

	body, err := client.BodyFromResponse(ctx, resp.JSON200, resp)
	if err != nil {
		return nil, nil, err
	}

	res := *body
	services := make([]*client.Service, 0, len(res))
	for _, serviceWithCursor := range res {
		services = append(services, &serviceWithCursor.Service)
	}

	var cursor *client.Cursor
	if len(res) > 0 {
		cursor = &res[len(res)-1].Cursor
	}

	return services, cursor, nil
}

type ListEnvParams struct {
	*client.GetEnvVarsForServiceParams
	serviceId string
}

func (s *Repo) ListEnvVars(ctx context.Context, serviceId string, params *client.GetEnvVarsForServiceParams) ([]*client.EnvVar, error) {
	listEnvParams := &ListEnvParams{
		GetEnvVarsForServiceParams: params,
		serviceId:                  serviceId,
	}
	return client.ListAll(ctx, listEnvParams, s.listEnvVarsPage)
}

// ListEnvVarKeys returns the sorted names of a service's own environment
// variables. Values are dropped here so they never reach a tool result.
func (s *Repo) ListEnvVarKeys(ctx context.Context, serviceId string) ([]string, error) {
	if strings.HasPrefix(serviceId, "dpg-") || strings.HasPrefix(serviceId, "red-") {
		return nil, fmt.Errorf("%s is a Postgres database or Key Value instance, not a service. "+
			"Pass the ID of a service from list_services", serviceId)
	}
	if _, err := s.getOwnedService(ctx, serviceId); err != nil {
		return nil, err
	}
	envVars, err := s.ListEnvVars(ctx, serviceId, &client.GetEnvVarsForServiceParams{})
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(envVars))
	for _, envVar := range envVars {
		keys = append(keys, envVar.Key)
	}
	slices.Sort(keys)
	return keys, nil
}

func (s *Repo) listEnvVarsPage(ctx context.Context, params *ListEnvParams) ([]*client.EnvVar, *client.Cursor, error) {
	resp, err := s.client.GetEnvVarsForServiceWithResponse(ctx, params.serviceId, params.GetEnvVarsForServiceParams)
	if err != nil {
		return nil, nil, err
	}

	if err := client.ErrorFromResponse(ctx, resp); err != nil {
		return nil, nil, err
	}
	if resp.JSON200 == nil || len(*resp.JSON200) == 0 {
		return nil, nil, nil
	}

	res := *resp.JSON200
	envVars := make([]*client.EnvVar, 0, len(res))
	for _, envVarsWithCursor := range res {
		envVars = append(envVars, &envVarsWithCursor.EnvVar)
	}

	return envVars, &res[len(res)-1].Cursor, nil
}

func (s *Repo) UpdateEnvVars(ctx context.Context, serviceId string, envVars []envvar.EnvVarInput) (*client.UpdateEnvVarsForServiceResponse, error) {
	// Validate that the service belongs to the workspace in the current
	// session before mutating it.
	service, err := s.GetService(ctx, serviceId)
	if err != nil {
		return nil, err
	}
	if err := validate.WorkspaceMatches(ctx, service.OwnerId); err != nil {
		return nil, err
	}

	resp, err := s.client.UpdateEnvVarsForServiceWithResponse(ctx, serviceId, envVars)
	if err != nil {
		return nil, err
	}

	if err := client.ErrorFromResponse(ctx, resp); err != nil {
		return nil, err
	}

	return resp, nil
}

func (s *Repo) CreateService(ctx context.Context, data client.CreateServiceJSONRequestBody) (*client.ServiceAndDeploy, error) {
	if err := validate.WorkspaceMatches(ctx, data.OwnerId); err != nil {
		return nil, err
	}

	resp, err := s.client.CreateServiceWithResponse(ctx, data)
	if err != nil {
		return nil, err
	}

	return client.BodyFromResponse(ctx, resp.JSON201, resp)
}

func (s *Repo) GetService(ctx context.Context, id string) (*client.Service, error) {
	resp, err := s.client.RetrieveServiceWithResponse(ctx, id)
	if err != nil {
		return nil, err
	}

	return client.BodyFromResponse(ctx, resp.JSON200, resp)
}

// cronJobRunLookback bounds the event query that looks for an in-progress
// run. Render kills a cron job run 12 hours after its pod starts, so a run
// that started earlier than this cannot still be active. The started event is
// stamped with the pod's creation time, which can precede the start of that
// 12-hour clock by however long the pod waits to be scheduled; the extra hour
// covers that and clock skew.
//
// The bound also limits the damage when a run's ended event is never
// persisted, which has happened: such a run looks active, and the tool
// refuses without cancelActiveRun, but only until the window passes it.
const cronJobRunLookback = 13 * time.Hour

// runRecordedTimeout is how long RunCronJob waits for a run it triggered to
// appear in the events API, polling every runRecordedPollInterval. The gap is
// normally a few seconds: pod creation plus the event watcher's queue.
const (
	runRecordedTimeout      = 20 * time.Second
	runRecordedPollInterval = 2 * time.Second
)

// cronJobRunEventLimit bounds the run event query. Only the latest start and any end
// event for it matter, and both are among the newest events.
const cronJobRunEventLimit = 20

// ActiveCronJobRun identifies a run that has started and not yet ended.
type ActiveCronJobRun struct {
	Id        string    `json:"id"`
	StartedAt time.Time `json:"startedAt"`
}

// ActiveCronJobRunError is returned by RunCronJob when a run is in progress
// and the caller did not agree to cancel it.
type ActiveCronJobRunError struct {
	ServiceId string
	Run       ActiveCronJobRun
}

func (e *ActiveCronJobRunError) Error() string {
	return fmt.Sprintf("cron job %s already has a run in progress (run %s, started %s). "+
		"Starting a new run cancels it. Wait for it to finish (list_events with eventTypes "+
		"cron_job_run_ended shows when it does), or, if the user agrees to cancel it, call "+
		"run_cron_job again with cancelActiveRun set to true.",
		e.ServiceId, e.Run.Id, e.Run.StartedAt.UTC().Format(time.RFC3339))
}

// CronJobRunResult is what RunCronJob reports back: the new run, and the run
// it replaced when one was in progress.
type CronJobRunResult struct {
	Run         *client.CronJobRun `json:"run"`
	CanceledRun *ActiveCronJobRun  `json:"canceledRun,omitempty"`
	// Warning is set when the new run had not yet appeared in the events API
	// by the time RunCronJob returned.
	Warning string `json:"warning,omitempty"`
}

// RunCronJob triggers a manual run of a cron job. The API cancels any active
// run when it starts a new one, so unless cancelActiveRun is set, RunCronJob
// refuses with an *ActiveCronJobRunError while a run is in progress.
//
// It fetches the service first so it can check the workspace, the service
// type, and suspension before triggering anything: the API's errors for those
// cases are opaque to the model.
func (s *Repo) RunCronJob(ctx context.Context, serviceId string, cancelActiveRun bool) (*CronJobRunResult, error) {
	if _, err := s.getCronJob(ctx, serviceId); err != nil {
		return nil, err
	}

	active, err := s.activeCronJobRun(ctx, serviceId)
	if err != nil && !cancelActiveRun {
		return nil, fmt.Errorf("could not check whether cron job %s has a run in progress, "+
			"and starting a new run would cancel one: %w. Retry, or, if the user agrees to "+
			"cancel any in-progress run, call run_cron_job again with cancelActiveRun set to true",
			serviceId, err)
	}
	if active != nil && !cancelActiveRun {
		return nil, &ActiveCronJobRunError{ServiceId: serviceId, Run: *active}
	}

	resp, err := s.client.RunCronJobWithResponse(ctx, client.CronJobIdParam(serviceId))
	if err != nil {
		return nil, err
	}
	run, err := client.BodyFromResponse(ctx, resp.JSON200, resp)
	if err != nil {
		return nil, err
	}

	result := &CronJobRunResult{Run: run, CanceledRun: active}
	if !s.waitForRunRecorded(ctx, serviceId, run.Id) {
		result.Warning = fmt.Sprintf("Run %s was triggered but has not been recorded as started "+
			"yet, so run_cron_job cannot see it. Calling run_cron_job for %s again now would "+
			"cancel it. Before starting another run, wait until list_events with eventTypes "+
			"cron_job_run_started shows run %s.", run.Id, serviceId, run.Id)
	}
	return result, nil
}

// waitForRunRecorded polls the events API until a started or ended event for
// runId appears, and reports whether it did before runRecordedTimeout.
//
// The API returns from a trigger once it has created the run's Kubernetes Job,
// but the cron_job_run_started event is only written when the run's pod is
// first seen. Until then activeCronJobRun cannot see the run, and a second
// run_cron_job call would cancel it without asking. Returning only after the
// run is visible closes that gap for the caller's next call.
func (s *Repo) waitForRunRecorded(ctx context.Context, serviceId, runId string) bool {
	ctx, cancel := context.WithTimeout(ctx, s.runRecordedTimeout)
	defer cancel()

	ticker := time.NewTicker(s.runRecordedPollInterval)
	defer ticker.Stop()
	for {
		// A failed poll is retried like an empty one: the run has already
		// been triggered, so the only question left is whether to warn.
		events, err := s.cronJobRunEvents(ctx, serviceId)
		if err == nil {
			for _, e := range events {
				if e.runId == runId {
					return true
				}
			}
		}

		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// CancelCronJobRun cancels the in-progress run of a cron job.
func (s *Repo) CancelCronJobRun(ctx context.Context, serviceId string) error {
	if _, err := s.getCronJob(ctx, serviceId); err != nil {
		return err
	}

	resp, err := s.client.CancelCronJobRunWithResponse(ctx, client.CronJobIdParam(serviceId))
	if err != nil {
		return err
	}
	return client.ErrorFromResponse(ctx, resp)
}

// getCronJob fetches a service and checks that it is a cron job in the
// session's workspace that is able to run.
func (s *Repo) getCronJob(ctx context.Context, serviceId string) (*client.Service, error) {
	service, err := s.GetService(ctx, serviceId)
	if err != nil {
		return nil, err
	}
	if err := validate.WorkspaceMatches(ctx, service.OwnerId); err != nil {
		return nil, err
	}
	if service.Type != client.CronJob {
		return nil, fmt.Errorf("service %s is a %s, not a cron job. Cron job runs only apply "+
			"to cron jobs; use trigger_deploy to redeploy other service types", serviceId, service.Type)
	}
	if service.Suspended == client.ServiceSuspendedSuspended {
		return nil, fmt.Errorf("cron job %s is suspended and cannot run. Resume it first: "+
			"with resume_service if this server offers that tool, otherwise in the Render "+
			"Dashboard", serviceId)
	}
	return service, nil
}

// activeCronJobRun returns the cron job's in-progress run, or nil if there is
// none. The API cancels any active run when it starts a new one, so at most
// one run is active, and it is the most recently started one. That run is
// active if no cron_job_run_ended event for it has arrived.
func (s *Repo) activeCronJobRun(ctx context.Context, serviceId string) (*ActiveCronJobRun, error) {
	events, err := s.cronJobRunEvents(ctx, serviceId)
	if err != nil {
		return nil, err
	}

	// Events arrive newest first. Ended events for the latest run are newer
	// than its start, so they are seen before it.
	ended := map[string]bool{}
	for _, e := range events {
		if e.ended {
			ended[e.runId] = true
			continue
		}
		if ended[e.runId] {
			return nil, nil
		}
		return &ActiveCronJobRun{Id: e.runId, StartedAt: e.at}, nil
	}
	return nil, nil
}

type cronJobRunEvent struct {
	runId string
	ended bool
	at    time.Time
}

// cronJobRunEvents lists the cron job's run started and ended events from the
// lookback window, newest first.
func (s *Repo) cronJobRunEvents(ctx context.Context, serviceId string) ([]cronJobRunEvent, error) {
	// The API accepts several event types joined by commas in its one `type`
	// param. pkg/event relies on the same encoding, and a test pins it.
	var typeParam client.EventTypeParam
	if err := typeParam.FromExternalRef8ServiceEventType(eventtypes.ServiceEventType(
		string(eventtypes.ServiceEventTypeCronJobRunStarted) + "," +
			string(eventtypes.ServiceEventTypeCronJobRunEnded),
	)); err != nil {
		return nil, err
	}
	params := &client.ListEventsParams{
		Type:      &typeParam,
		StartTime: pointers.From(time.Now().UTC().Add(-cronJobRunLookback)),
		Limit:     pointers.From(cronJobRunEventLimit),
	}

	resp, err := s.client.ListEventsWithResponse(ctx, serviceId, params)
	if err != nil {
		return nil, err
	}
	body, err := client.BodyFromResponse(ctx, resp.JSON200, resp)
	if err != nil {
		return nil, err
	}

	events := make([]cronJobRunEvent, 0, len(*body))
	for _, e := range *body {
		switch e.Event.Type {
		case eventtypes.ServiceEventTypeCronJobRunEnded:
			details, err := e.Event.Details.AsCronJobRunEndedEvent()
			if err != nil {
				return nil, err
			}
			events = append(events, cronJobRunEvent{runId: details.CronJobRunId, ended: true, at: e.Event.Timestamp})
		case eventtypes.ServiceEventTypeCronJobRunStarted:
			details, err := e.Event.Details.AsCronJobRunStartedEvent()
			if err != nil {
				return nil, err
			}
			events = append(events, cronJobRunEvent{runId: details.CronJobRunId, at: e.Event.Timestamp})
		}
	}
	return events, nil
}

// Outcomes reported in SuspensionResult.Status.
const (
	SuspensionStatusSuspended        = "suspended"
	SuspensionStatusAlreadySuspended = "already_suspended"
	SuspensionStatusResumeStarted    = "resume_started"
	SuspensionStatusNotSuspended     = "not_suspended"
)

// SuspensionResult is what SuspendService and ResumeService report back.
type SuspensionResult struct {
	ServiceId string             `json:"serviceId"`
	Name      string             `json:"name"`
	Type      client.ServiceType `json:"type"`
	Status    string             `json:"status"`
	// Suspenders lists who holds an existing suspension. It is set only when
	// the service was already suspended.
	Suspenders []client.SuspenderType `json:"suspenders,omitempty"`
	Message    string                 `json:"message"`
}

func newSuspensionResult(service *client.Service, status, message string) *SuspensionResult {
	return &SuspensionResult{
		ServiceId: service.Id,
		Name:      service.Name,
		Type:      service.Type,
		Status:    status,
		Message:   message,
	}
}

// SuspendService suspends a service on behalf of the user. The API accepts
// every service type: web services, private services, background workers,
// static sites, and cron jobs.
//
// A service that is already suspended is reported as such and not written to.
// That includes one Render suspended (for billing, say): the API would accept
// the call and add a user suspension on top, which would keep the service down
// after Render lifts its own. Asking to suspend a service that is already down
// is not a request for that.
func (s *Repo) SuspendService(ctx context.Context, serviceId string) (*SuspensionResult, error) {
	if err := rejectDatastoreID(serviceId); err != nil {
		return nil, err
	}
	service, err := s.getOwnedService(ctx, serviceId)
	if err != nil {
		return nil, err
	}

	if service.Suspended == client.ServiceSuspendedSuspended {
		return alreadySuspendedResult(service, "The service was already suspended"), nil
	}

	resp, err := s.client.SuspendServiceWithResponse(ctx, client.ServiceIdParam(serviceId))
	if err != nil {
		return nil, err
	}
	if err := client.ErrorFromResponse(ctx, resp); err != nil {
		return nil, err
	}
	if resp.StatusCode() == http.StatusOK {
		return s.confirmUserSuspension(ctx, serviceId)
	}

	return newSuspensionResult(service, SuspensionStatusSuspended,
		"The service is suspended and no longer runs or serves traffic. The service, its "+
			"settings, environment variables, and disk are kept. Call "+
			"resume_service to bring it back."), nil
}

// confirmUserSuspension handles a 200 from the suspend endpoint. The API sends
// 200 instead of 202 in one case only: a user is already one of the service's
// suspenders, so it changes nothing. The lookup before the call showed the
// service running, so someone suspended it in between. Read the service again
// to confirm that rather than assume it.
func (s *Repo) confirmUserSuspension(ctx context.Context, serviceId string) (*SuspensionResult, error) {
	const answered = "Render answered the suspend request with 200, which it sends only when a " +
		"user has already suspended the service, and changed nothing."

	service, err := s.getOwnedService(ctx, serviceId)
	if err != nil {
		return nil, fmt.Errorf("%s Reading the service again to confirm failed: %w. Call "+
			"get_service to check whether it is suspended", answered, err)
	}
	if service.Suspended != client.ServiceSuspendedSuspended ||
		!slices.Contains(service.Suspenders, client.SuspenderTypeUser) {
		return nil, fmt.Errorf("%s But the service now reports suspended=%s with suspenders %v, "+
			"so the suspension could not be confirmed. Call get_service, and if the service "+
			"is still running, call suspend_service again", answered, service.Suspended,
			service.Suspenders)
	}
	return alreadySuspendedResult(service,
		"A user suspended the service while this request was in progress"), nil
}

// alreadySuspendedResult reports a service that was suspended before this
// call, with who suspended it. lead says how that was found out.
func alreadySuspendedResult(service *client.Service, lead string) *SuspensionResult {
	// Promise resume_service only when it would be let through.
	next := "Call resume_service to bring it back."
	if resumeBlocked(service) != nil {
		next = "resume_service cannot bring it back as things stand."
	}
	result := newSuspensionResult(service, SuspensionStatusAlreadySuspended,
		lead+", so nothing was changed. "+explainSuspenders(service.Suspenders)+" "+next)
	result.Suspenders = service.Suspenders
	return result
}

// ResumeService resumes a service that a user suspended.
//
// The API resumes a service only when a user is one of its suspenders, and
// answers anything else, including a service that is not suspended, with an
// opaque 400. So ResumeService reads the suspension first: a service that is
// not suspended is reported as such, and one that a resume would not bring
// back is refused with the reason.
func (s *Repo) ResumeService(ctx context.Context, serviceId string) (*SuspensionResult, error) {
	if err := rejectDatastoreID(serviceId); err != nil {
		return nil, err
	}
	service, err := s.getOwnedService(ctx, serviceId)
	if err != nil {
		return nil, err
	}

	if service.Suspended != client.ServiceSuspendedSuspended {
		return newSuspensionResult(service, SuspensionStatusNotSuspended,
			"The service is not suspended, so there was nothing to resume and nothing was "+
				"changed. If it is not working, check list_deploys and list_logs."), nil
	}
	if err := resumeBlocked(service); err != nil {
		return nil, err
	}

	resp, err := s.client.ResumeServiceWithResponse(ctx, client.ServiceIdParam(serviceId))
	if err != nil {
		return nil, err
	}
	if err := client.ErrorFromResponse(ctx, resp); err != nil {
		return nil, err
	}

	return newSuspensionResult(service, SuspensionStatusResumeStarted,
		"Render accepted the resume. Most services come back through a new deploy, which "+
			"for a service built from a Git repo builds the latest commit on its branch: "+
			"follow it with list_deploys, and the service is back once that deploy is live. "+
			"A service on the free plan resumes without a new deploy. In both cases "+
			"get_service reports suspended as not_suspended once the resume has taken "+
			"effect."), nil
}

// rejectDatastoreID turns down Postgres and Key Value IDs before the service
// lookup, which would answer them with a bare 404.
func rejectDatastoreID(id string) error {
	var kind string
	switch {
	case strings.HasPrefix(id, "dpg-"):
		kind = "a Postgres database"
	case strings.HasPrefix(id, "red-"):
		kind = "a Key Value instance"
	default:
		return nil
	}
	return fmt.Errorf("%s is %s, not a service. suspend_service and resume_service work on "+
		"web services, private services, background workers, static sites, and cron jobs. "+
		"This server has no tool to suspend or resume a datastore; the user can do that in "+
		"the Render Dashboard", id, kind)
}

// getOwnedService fetches a service and checks that it belongs to the
// session's workspace.
func (s *Repo) getOwnedService(ctx context.Context, serviceId string) (*client.Service, error) {
	service, err := s.GetService(ctx, serviceId)
	if err != nil {
		return nil, err
	}
	if err := validate.WorkspaceMatches(ctx, service.OwnerId); err != nil {
		return nil, err
	}
	return service, nil
}

// resumeBlocked returns an error when resuming a suspended service would not
// bring it back, and nil when it would.
//
// A resume lifts a user's suspension, and with it stuck_crashlooping,
// hipaa_enablement, and parent_service. It does not lift billing, admin, or
// unknown: with one of those present the API accepts the call and the service
// stays suspended, so that case is refused rather than reported as a success.
// A suspender this code does not know is treated the same way, so a type the
// API adds later is refused until someone decides how a resume handles it.
func resumeBlocked(service *client.Service) error {
	var held []client.SuspenderType
	for _, suspender := range service.Suspenders {
		switch suspender {
		case client.SuspenderTypeUser, client.SuspenderTypeStuckCrashlooping,
			client.SuspenderTypeHipaaEnablement, client.SuspenderTypeParentService:
		default:
			held = append(held, suspender)
		}
	}

	if !slices.Contains(service.Suspenders, client.SuspenderTypeUser) {
		return fmt.Errorf("service %s is suspended, but not by a user. resume_service only "+
			"resumes a service that a user suspended, so nothing was changed. %s",
			service.Id, explainSuspenders(service.Suspenders))
	}
	if len(held) > 0 {
		return fmt.Errorf("service %s was suspended by a user and also by Render. "+
			"resume_service would not bring it back while Render's suspension is in place, "+
			"so nothing was changed. %s Once that is resolved, call resume_service again.",
			service.Id, explainSuspenders(held))
	}
	return nil
}

// explainSuspenders says, for each suspender, why the service is suspended and
// what lifts it.
func explainSuspenders(suspenders []client.SuspenderType) string {
	if len(suspenders) == 0 {
		return "The API does not report who suspended it. Check the service in the Render Dashboard."
	}

	explanations := make([]string, 0, len(suspenders))
	for _, suspender := range suspenders {
		var explanation string
		switch suspender {
		case client.SuspenderTypeUser:
			explanation = "a user suspended it."
		case client.SuspenderTypeBilling:
			explanation = "Render suspended it for a billing reason, such as an unpaid " +
				"invoice or a usage limit. The user has to fix the workspace's billing in " +
				"the Render Dashboard."
		case client.SuspenderTypeAdmin:
			explanation = "Render staff suspended it. The user has to contact Render support."
		case client.SuspenderTypeParentService:
			explanation = "it is a preview of another service that is suspended. Resume " +
				"that service instead."
		case client.SuspenderTypeStuckCrashlooping:
			explanation = "Render suspended it because it kept crashing. Find the crash " +
				"with list_logs, then the user can resume it from the Render Dashboard."
		case client.SuspenderTypeHipaaEnablement:
			explanation = "Render suspended it when HIPAA was enabled for the workspace. " +
				"The user can resume it from the Render Dashboard."
		case client.SuspenderTypeUnknown:
			explanation = "the API does not say why. Check the service in the Render Dashboard."
		default:
			explanation = "this server does not know this kind of suspension. Check the " +
				"service in the Render Dashboard."
		}
		explanations = append(explanations, fmt.Sprintf("%s: %s", suspender, explanation))
	}
	return "Suspended by " + strings.Join(explanations, " ")
}
