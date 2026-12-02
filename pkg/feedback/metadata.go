package feedback

import (
	"context"
	"errors"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/authn"
	"github.com/render-oss/render-mcp-server/pkg/cfg"
	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/render-oss/render-mcp-server/pkg/session"
)

// Metadata is collected by the server, never supplied by the agent.
type Metadata struct {
	ClientName    string
	ClientVersion string
	ServerVersion string
	SessionID     string
	WorkspaceID   string
	UserID        string
}

const (
	// Client name and version come from the client's initialize request, so
	// they are as untrusted as the agent's text.
	maxClientInfoRunes = 100

	// apiLookupTimeout bounds each Render API call the handler makes.
	apiLookupTimeout = 2 * time.Second
)

// renderAPI is the part of the Render API the handler uses, always with the
// caller's own credential.
type renderAPI interface {
	GetUserWithResponse(ctx context.Context, reqEditors ...client.RequestEditorFn) (*client.GetUserResponse, error)
	RetrieveOwnerWithResponse(ctx context.Context, ownerId string, reqEditors ...client.RequestEditorFn) (*client.RetrieveOwnerResponse, error)
}

// collectMetadata gathers what the server knows about the caller. Only the
// client name and version are client-reported. The user ID is verified by the
// API, and the session and workspace are reported only once proven to belong
// to the caller.
func collectMetadata(ctx context.Context, deps Deps, userID string) Metadata {
	m := Metadata{ServerVersion: cfg.Version, UserID: userID}

	cs := server.ClientSessionFromContext(ctx)
	if cs == nil {
		return m
	}
	if withInfo, ok := cs.(server.SessionWithClientInfo); ok {
		info := withInfo.GetClientInfo()
		m.ClientName = cleanLine(info.Name, maxClientInfoRunes)
		m.ClientVersion = cleanLine(info.Version, maxClientInfoRunes)
	}

	binding, ok := callerBinding(ctx, deps.Sessions, cs.SessionID())
	if !ok {
		return m
	}
	m.SessionID = cs.SessionID()
	// Another instance may have handled initialize, so this one may not know
	// the client. The binding recorded it then.
	if m.ClientName == "" && m.ClientVersion == "" {
		m.ClientName = binding.ClientName
		m.ClientVersion = binding.ClientVersion
	}

	// The workspace comes from session state, which select_workspace sets.
	// Report it only if the caller's own credential can read it.
	if s, ok := session.TryFromContext(ctx); ok {
		if workspaceID, err := s.GetWorkspace(ctx); err == nil && workspaceID != "" &&
			canReadWorkspace(ctx, deps.API, workspaceID) {
			m.WorkspaceID = workspaceID
		}
	}
	return m
}

// callerBinding returns the binding for sessionID only if the session was
// initialized with the credential on this request. See sessions.go for why
// this is needed.
func callerBinding(ctx context.Context, sessions SessionBinder, sessionID string) (SessionBinding, bool) {
	token := authn.APITokenFromContext(ctx)
	if sessions == nil || sessionID == "" || token == "" {
		return SessionBinding{}, false
	}
	binding, ok, err := sessions.Bound(ctx, sessionID)
	if err != nil || !ok || binding.CredentialHash != credentialHash(token) {
		return SessionBinding{}, false
	}
	return binding, true
}

func canReadWorkspace(ctx context.Context, api renderAPI, workspaceID string) bool {
	lookupCtx, cancel := context.WithTimeout(ctx, apiLookupTimeout)
	defer cancel()

	resp, err := api.RetrieveOwnerWithResponse(lookupCtx, workspaceID)
	if err != nil {
		return false
	}
	owner, err := client.BodyFromResponse(lookupCtx, resp.JSON200, resp)
	return err == nil && owner.Id == workspaceID
}

// verifyUser resolves the caller's credential to a Render user ID, which
// proves the credential is valid.
func verifyUser(ctx context.Context, users renderAPI) (string, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, apiLookupTimeout)
	defer cancel()

	resp, err := users.GetUserWithResponse(lookupCtx)
	if err != nil {
		return "", err
	}
	user, err := client.BodyFromResponse(lookupCtx, resp.JSON200, resp)
	if err != nil {
		return "", err
	}
	if user.Id == "" {
		return "", errors.New("user lookup returned no ID")
	}
	return user.Id, nil
}
