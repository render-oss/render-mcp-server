package postgres

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/render-oss/render-mcp-server/pkg/client"
	pgclient "github.com/render-oss/render-mcp-server/pkg/client/postgres"
	"github.com/render-oss/render-mcp-server/pkg/fakes"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/session"
	"github.com/render-oss/render-mcp-server/pkg/validate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreatePostgresToolSchemaDefault(t *testing.T) {
	fakeClient := &fakes.FakePostgresRepoClient{}
	repo := NewRepo(fakeClient)
	tool := createPostgres(repo)

	planProp := tool.Tool.InputSchema.Properties["plan"].(map[string]any)
	assert.Equal(t, "free", planProp["default"])
}

func TestCreatePostgresTool(t *testing.T) {
	ownerId := "own-123456"
	dbName := "test-database"

	tests := []struct {
		name         string
		plan         *string
		expectedPlan pgclient.PostgresPlans
	}{
		{
			name:         "Create postgres with no plan defaults to free",
			plan:         nil,
			expectedPlan: pgclient.Free,
		},
		{
			name:         "Create postgres with free plan",
			plan:         pointers.From("free"),
			expectedPlan: pgclient.Free,
		},
		{
			name:         "Create postgres with basic_256mb plan",
			plan:         pointers.From("basic_256mb"),
			expectedPlan: pgclient.Basic256mb,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakePostgresRepoClient{}
			repo := NewRepo(fakeClient)

			fakeClient.CreatePostgresWithResponseReturns(&client.CreatePostgresResponse{
				JSON201: &client.PostgresDetail{
					Id:   "pg-123",
					Name: dbName,
				},
				HTTPResponse: &http.Response{
					StatusCode: 201,
				},
			}, nil)

			ctx := createTestContext(t, ownerId)

			args := map[string]any{
				"name": dbName,
			}
			if tt.plan != nil {
				args["plan"] = *tt.plan
			}
			request := mcp.CallToolRequest{}
			request.Params.Arguments = args

			tool := createPostgres(repo)
			result, err := tool.Handler(ctx, request)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.IsError, "expected no error but got: %v", result.Content)

			assert.Equal(t, 1, fakeClient.CreatePostgresWithResponseCallCount())
			_, requestBody, _ := fakeClient.CreatePostgresWithResponseArgsForCall(0)
			assert.Equal(t, dbName, requestBody.Name)
			assert.Equal(t, ownerId, requestBody.OwnerId)
			assert.Equal(t, tt.expectedPlan, requestBody.Plan)
		})
	}
}

func TestQueryPostgresToolDoesNotFallBackToPlaintext(t *testing.T) {
	t.Setenv("PGSSLMODE", "")
	// sslnegotiation=direct sends a TLS ClientHello instead of an SSLRequest.
	t.Setenv("PGSSLNEGOTIATION", "postgres")
	for _, sslMode := range []string{"", "prefer", "allow", "disable"} {
		t.Run("sslmode="+sslMode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(createTestContext(t, "own-123"), 5*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()

			startupMessages := make(chan []pgproto3.FrontendMessage, 1)
			go func() {
				var messages []pgproto3.FrontendMessage
				defer func() { startupMessages <- messages }()
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					_ = conn.SetReadDeadline(deadline)
					message, _ := pgproto3.NewBackend(conn, conn).ReceiveStartupMessage()
					messages = append(messages, message)
					// Drop the connection before TLS negotiation can proceed.
					_ = conn.Close()
				}
			}()

			connectionURL := fmt.Sprintf("postgresql://user:pass@%s/db", listener.Addr())
			if sslMode != "" {
				connectionURL += "?sslmode=" + sslMode
			}
			fakeClient := &fakes.FakePostgresRepoClient{}
			fakeClient.RetrievePostgresWithResponseReturns(&client.RetrievePostgresResponse{
				JSON200: &client.PostgresDetail{
					Id:          "dpg-123",
					IpAllowList: []client.CidrBlockAndDescription{{CidrBlock: "0.0.0.0/0"}},
				},
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			}, nil)
			fakeClient.RetrievePostgresConnectionInfoWithResponseReturns(&client.RetrievePostgresConnectionInfoResponse{
				JSON200:      &client.PostgresConnectionInfo{ExternalConnectionString: connectionURL},
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			}, nil)

			request := mcp.CallToolRequest{}
			request.Params.Arguments = map[string]any{"postgresId": "dpg-123", "sql": "SELECT 1"}
			result, err := queryPostgres(NewRepo(fakeClient), unknownEgress{}).Handler(ctx, request)
			require.NoError(t, listener.Close())
			require.Equal(t, []pgproto3.FrontendMessage{&pgproto3.SSLRequest{}}, <-startupMessages)
			require.NoError(t, err)
			require.True(t, result.IsError)
		})
	}
}

func TestParseExternalPostgresConfigPreservesTLSVerification(t *testing.T) {
	const connectionURL = "postgresql://user:pass@db.example.com/db?connect_timeout=5"
	t.Setenv("PGSSLMODE", "verify-full")

	config, err := parseExternalPostgresConfig(connectionURL)
	require.NoError(t, err)
	require.NotNil(t, config.TLSConfig)
	assert.False(t, config.TLSConfig.InsecureSkipVerify)
	assert.Equal(t, "db.example.com", config.TLSConfig.ServerName)
	assert.Equal(t, 5*time.Second, config.ConnectTimeout)

	config, err = parseExternalPostgresConfig(connectionURL + "&sslmode=verify-ca")
	require.NoError(t, err)
	require.NotNil(t, config.TLSConfig)
	assert.NotNil(t, config.TLSConfig.VerifyPeerCertificate)
}

func TestQueryPostgresToolIPAllowList(t *testing.T) {
	const (
		blocked    = "This database blocks all external connections because its IP allowlist is empty, so this tool can't reach it. "
		restricted = "This database only accepts external connections from IP addresses on its allowlist, " +
			"which may not include the address this MCP server connects from. "
	)
	office := client.CidrBlockAndDescription{CidrBlock: "203.0.113.0/24", Description: "office"}
	anyIP := client.CidrBlockAndDescription{CidrBlock: "0.0.0.0/0", Description: "everywhere"}
	three := egressFrom(t, "192.0.2.1", "192.0.2.2", "198.51.100.7")

	tests := []struct {
		name        string
		egress      Egress
		ipAllowList []client.CidrBlockAndDescription
		wantConnect bool
		// wantText is the whole result without a connection, and the text after the connection error with one.
		wantText string
	}{
		{
			name:        "empty allowlist skips the connection",
			egress:      unknownEgress{},
			ipAllowList: []client.CidrBlockAndDescription{},
			wantText:    blocked + unknownEgressAdvice,
		},
		{
			name:        "missing allowlist skips the connection",
			egress:      unknownEgress{},
			ipAllowList: nil,
			wantText:    blocked + unknownEgressAdvice,
		},
		{
			name:        "restricted allowlist explains a failed connection",
			egress:      unknownEgress{},
			ipAllowList: []client.CidrBlockAndDescription{office},
			wantConnect: true,
			wantText:    restricted + unknownEgressAdvice,
		},
		{
			name:        "nil egress falls back to unknown egress advice",
			egress:      nil,
			ipAllowList: []client.CidrBlockAndDescription{office},
			wantConnect: true,
			wantText:    restricted + unknownEgressAdvice,
		},
		{
			name:        "open allowlist reports the connection error alone",
			egress:      unknownEgress{},
			ipAllowList: []client.CidrBlockAndDescription{anyIP},
			wantConnect: true,
		},
		{
			name:        "open entry among others reports the connection error alone",
			egress:      unknownEgress{},
			ipAllowList: []client.CidrBlockAndDescription{office, anyIP},
			wantConnect: true,
		},
		{
			name:        "empty allowlist names every egress address and skips the connection",
			egress:      three,
			ipAllowList: []client.CidrBlockAndDescription{},
			wantText: blocked + fixedEgressAdvicePrefix +
				"192.0.2.1/32, 192.0.2.2/32, 198.51.100.7/32" + fixedEgressAdviceSuffix,
		},
		{
			name:        "allowlist covering no egress address names all of them",
			egress:      three,
			ipAllowList: []client.CidrBlockAndDescription{office},
			wantConnect: true,
			wantText: restricted + fixedEgressAdvicePrefix +
				"192.0.2.1/32, 192.0.2.2/32, 198.51.100.7/32" + fixedEgressAdviceSuffix,
		},
		{
			name:        "allowlist covering one egress address names the other two",
			egress:      three,
			ipAllowList: []client.CidrBlockAndDescription{office, {CidrBlock: "192.0.2.2/32"}},
			wantConnect: true,
			wantText: restricted + fixedEgressAdvicePrefix +
				"192.0.2.1/32, 198.51.100.7/32" + fixedEgressAdviceSuffix,
		},
		{
			name:        "allowlist covering every egress address reports the connection error alone",
			egress:      three,
			ipAllowList: []client.CidrBlockAndDescription{{CidrBlock: "192.0.2.0/24"}, {CidrBlock: "198.51.100.7/32"}},
			wantConnect: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakePostgresRepoClient{}
			fakeClient.RetrievePostgresWithResponseReturns(&client.RetrievePostgresResponse{
				JSON200:      &client.PostgresDetail{Id: "dpg-123", IpAllowList: tt.ipAllowList},
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			}, nil)
			fakeClient.RetrievePostgresConnectionInfoWithResponseReturns(&client.RetrievePostgresConnectionInfoResponse{
				JSON200:      &client.PostgresConnectionInfo{ExternalConnectionString: droppingPostgresURL(t)},
				HTTPResponse: &http.Response{StatusCode: http.StatusOK},
			}, nil)

			request := mcp.CallToolRequest{}
			request.Params.Arguments = map[string]any{"postgresId": "dpg-123", "sql": "SELECT 1"}

			result, err := queryPostgres(NewRepo(fakeClient), tt.egress).Handler(createTestContext(t, "own-123"), request)
			require.NoError(t, err)
			require.True(t, result.IsError)
			require.NotEmpty(t, result.Content)
			content, ok := result.Content[0].(mcp.TextContent)
			require.True(t, ok, "expected text content, got %T", result.Content[0])
			text := content.Text

			if !tt.wantConnect {
				assert.Equal(t, tt.wantText, text)
				assert.Zero(t, fakeClient.RetrievePostgresConnectionInfoWithResponseCallCount())
				return
			}
			assert.Equal(t, 1, fakeClient.RetrievePostgresConnectionInfoWithResponseCallCount())
			connectError, advice, hasAdvice := strings.Cut(text, "\n\n")
			assert.True(t, strings.HasPrefix(connectError, "Error connecting to database: "), connectError)
			assert.Equal(t, tt.wantText != "", hasAdvice)
			assert.Equal(t, tt.wantText, advice)
			if tt.wantText == "" {
				assert.NotContains(t, text, "allowlist")
			}
		})
	}
}

// droppingPostgresURL returns a connection string for a local server that closes every connection it accepts.
func droppingPostgresURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return fmt.Sprintf("postgresql://user:pass@%s/db?sslmode=disable", listener.Addr())
}

func TestListPostgresInstancesToolNoInstances(t *testing.T) {
	fakeClient := &fakes.FakePostgresRepoClient{}
	fakeClient.ListPostgresWithResponseReturns(&client.ListPostgresResponse{
		JSON200:      &[]client.PostgresWithCursor{},
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)

	tool := listPostgresInstances(NewRepo(fakeClient))
	result, err := tool.Handler(createTestContext(t, "own-123456"), mcp.CallToolRequest{})

	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Len(t, result.Content, 1)
	content, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, content.Text, "No Postgres instances")
}

func TestListPostgresInstancesToolMissingBodyIsAnError(t *testing.T) {
	fakeClient := &fakes.FakePostgresRepoClient{}
	fakeClient.ListPostgresWithResponseReturns(&client.ListPostgresResponse{
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)

	tool := listPostgresInstances(NewRepo(fakeClient))
	result, err := tool.Handler(createTestContext(t, "own-123456"), mcp.CallToolRequest{})

	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Len(t, result.Content, 1)
	content, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, content.Text, "empty body")
}

// ListAll requests the next page with this cursor, so it has to come from the
// last instance on the page.
func TestListPostgresPageReturnsCursorOfLastInstance(t *testing.T) {
	fakeClient := &fakes.FakePostgresRepoClient{}
	fakeClient.ListPostgresWithResponseReturns(&client.ListPostgresResponse{
		JSON200: &[]client.PostgresWithCursor{
			{Cursor: "cursor-first", Postgres: client.Postgres{Id: "dpg-1"}},
			{Cursor: "cursor-last", Postgres: client.Postgres{Id: "dpg-2"}},
		},
		HTTPResponse: &http.Response{StatusCode: http.StatusOK},
	}, nil)

	_, cursor, err := NewRepo(fakeClient).listPage(t.Context(), &client.ListPostgresParams{})

	require.NoError(t, err)
	require.NotNil(t, cursor)
	assert.Equal(t, "cursor-last", *cursor)
}

func createTestContext(t *testing.T, workspaceID string) context.Context {
	t.Helper()
	t.Setenv("RENDER_CONFIG_PATH", filepath.Join(t.TempDir(), "mcp-server.yaml"))
	ctx := session.ContextWithStdioSession(context.Background())
	sess := session.FromContext(ctx)
	sess.SetWorkspace(ctx, workspaceID)
	return ctx
}

// TestCreatePostgresToolPlanEnumIsAccepted pins the create_postgres plan
// parameter to the generated enum. Advertising a plan validate.PostgresPlan
// rejects is an error an MCP client only discovers by calling the tool, and
// requiring a spec-based name catches a schema that has been pinned to a
// hardcoded list and so no longer picks up newly added plans.
func TestCreatePostgresToolPlanEnumIsAccepted(t *testing.T) {
	repo := NewRepo(&fakes.FakePostgresRepoClient{})
	tool := createPostgres(repo)

	planProp, ok := tool.Tool.InputSchema.Properties["plan"].(map[string]any)
	require.True(t, ok, "create_postgres has no plan property")
	plans, ok := planProp["enum"].([]string)
	require.True(t, ok, "create_postgres plan property has no string enum")

	for _, plan := range plans {
		_, err := validate.PostgresPlan(plan)
		assert.NoError(t, err, "advertised plan %q is rejected by validate.PostgresPlan", plan)
	}

	specBased := regexp.MustCompile(`^[0-9]+(\.[0-9]+)?c-[0-9]+(mb|g)$`)
	assert.True(t, slices.ContainsFunc(plans, specBased.MatchString),
		"no spec-based plan name advertised, got %v", plans)
}

// fakeRows is a rowSource over fixed values.
type fakeRows struct {
	values  [][]any
	next    int
	valsErr error
	iterErr error
}

func (f *fakeRows) Next() bool {
	if f.next >= len(f.values) {
		return false
	}
	f.next++
	return true
}

func (f *fakeRows) Values() ([]any, error) {
	if f.valsErr != nil {
		return nil, f.valsErr
	}
	return f.values[f.next-1], nil
}

func (f *fakeRows) Err() error { return f.iterErr }

func idRows(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{i}
	}
	return rows
}

func TestCollectRows(t *testing.T) {
	// `{"id":N}` for one digit N is 8 bytes.
	tests := []struct {
		name          string
		rows          [][]any
		maxBytes      int
		wantJSON      string
		wantCount     int
		wantTruncated bool
	}{
		{
			name:     "empty result is an empty array",
			maxBytes: 1 << 20,
			wantJSON: `[]`,
		},
		{
			name:      "rows within the limit are all returned",
			rows:      idRows(3),
			maxBytes:  1 << 20,
			wantJSON:  `[{"id":0},{"id":1},{"id":2}]`,
			wantCount: 3,
		},
		{
			name:      "row count alone does not truncate",
			rows:      idRows(5000),
			maxBytes:  1 << 20,
			wantCount: 5000,
		},
		{
			name:      "result of exactly maxBytes fits",
			rows:      idRows(2),
			maxBytes:  len(`[{"id":0},{"id":1}]`),
			wantJSON:  `[{"id":0},{"id":1}]`,
			wantCount: 2,
		},
		{
			name:          "byte limit stops before the row that would exceed it",
			rows:          idRows(3),
			maxBytes:      len(`[{"id":0},{"id":1}]`),
			wantJSON:      `[{"id":0},{"id":1}]`,
			wantCount:     2,
			wantTruncated: true,
		},
		{
			name:          "one row over the byte limit returns no rows",
			rows:          [][]any{{"a long value"}},
			maxBytes:      8,
			wantJSON:      `[]`,
			wantTruncated: true,
		},
		{
			name:      "byte slices become strings",
			rows:      [][]any{{[]byte("abc")}},
			maxBytes:  1 << 20,
			wantJSON:  `[{"id":"abc"}]`,
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, count, truncated, err := collectRows(&fakeRows{values: tt.rows}, []string{"id"}, tt.maxBytes)
			require.NoError(t, err)
			if tt.wantJSON != "" {
				assert.Equal(t, tt.wantJSON, string(out))
			}
			assert.LessOrEqual(t, len(out), tt.maxBytes)
			assert.Equal(t, tt.wantCount, count)
			assert.Equal(t, tt.wantTruncated, truncated)
		})
	}
}

func TestCollectRowsErrors(t *testing.T) {
	t.Run("row values error", func(t *testing.T) {
		_, _, _, err := collectRows(&fakeRows{values: idRows(1), valsErr: fmt.Errorf("bad row")}, []string{"id"}, 1<<20)
		require.ErrorContains(t, err, "bad row")
	})
	t.Run("iteration error", func(t *testing.T) {
		_, _, _, err := collectRows(&fakeRows{values: idRows(1), iterErr: fmt.Errorf("conn lost")}, []string{"id"}, 1<<20)
		require.ErrorContains(t, err, "conn lost")
	})
}

func TestTruncatedResultMessage(t *testing.T) {
	t.Run("rows shown asks for an ordered rerun", func(t *testing.T) {
		msg := truncatedResultMessage(23)
		assert.Contains(t, msg, "first 23 rows")
		assert.Contains(t, msg, "ORDER BY plus LIMIT and OFFSET")
	})
	t.Run("no rows shown explains the first row is too large", func(t *testing.T) {
		msg := truncatedResultMessage(0)
		assert.Contains(t, msg, "first row alone is over 5 MB")
		assert.Contains(t, msg, "left(column, 1000)")
		assert.NotContains(t, msg, "OFFSET", "paging can't help when one row is over the limit")
	})
}
