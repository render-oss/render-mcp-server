package cmd

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"testing"

	"github.com/render-oss/render-mcp-server/pkg/feedback"
	"github.com/render-oss/render-mcp-server/pkg/logging"
	"github.com/render-oss/render-mcp-server/pkg/postgres"
	"github.com/stretchr/testify/require"
)

func TestEnabledFeatures(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		enabled     bool
	}{
		{"unset", "", false}, {"empty", "", false}, {"blank entries", " , ", false},
		{"enabled", "durability-2.1", true}, {"case and spacing", " Durability-2.1 ,", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(featuresEnabledEnv, tc.value)
			if tc.name == "unset" {
				require.NoError(t, os.Unsetenv(featuresEnabledEnv))
			}
			require.Equal(t, tc.enabled, enabledFeatures()[featureDurability21])
			require.Equal(t, tc.enabled, workflowOptions().Durability21)
		})
	}
}

func TestWorkflowWritesAreAlwaysRegistered(t *testing.T) {
	t.Setenv(featuresEnabledEnv, "")
	var names []string
	for _, tool := range buildWorkspaceScopedTools(nil) {
		names = append(names, tool.Tool.Name)
		require.Contains(t, tool.Tool.InputSchema.Properties, "workspaceId")
	}
	require.Subset(t, names, []string{
		"create_workflow", "update_workflow", "create_workflow_version",
		"start_task_run", "cancel_task_run", "start_flow_run", "cancel_flow_run",
	})
}

func TestDurability21FeatureReachesFlowTools(t *testing.T) {
	cancelDescription := func() string {
		for _, tool := range buildWorkspaceScopedTools(nil) {
			if tool.Tool.Name == "cancel_flow_run" {
				return tool.Tool.Description
			}
		}
		t.Fatal("cancel_flow_run was not registered")
		return ""
	}
	t.Setenv(featuresEnabledEnv, "")
	require.NotContains(t, cancelDescription(), "paused")
	t.Setenv(featuresEnabledEnv, featureDurability21)
	require.Contains(t, cancelDescription(), "paused")
}

// suspend_service takes a running service offline, so it and resume_service
// stay unregistered until the feature is named.
func TestServiceSuspendFeatureGatesTools(t *testing.T) {
	registered := func() map[string]bool {
		names := map[string]bool{}
		for _, tool := range buildWorkspaceScopedTools(nil) {
			names[tool.Tool.Name] = true
		}
		return names
	}

	for _, value := range []string{"", featureDurability21} {
		t.Setenv(featuresEnabledEnv, value)
		require.False(t, serviceOptions().SuspendResume, value)
		names := registered()
		require.NotContains(t, names, "suspend_service", value)
		require.NotContains(t, names, "resume_service", value)
	}

	withoutFeature := registered()
	t.Setenv(featuresEnabledEnv, featureServiceSuspend)
	require.True(t, serviceOptions().SuspendResume)
	withFeature := registered()
	// The check that every scoped tool takes workspaceId runs with the feature
	// off, so it never sees these two.
	for _, tool := range buildWorkspaceScopedTools(nil) {
		if name := tool.Tool.Name; name == "suspend_service" || name == "resume_service" {
			require.Contains(t, tool.Tool.InputSchema.Properties, "workspaceId", name)
			require.NotContains(t, tool.Tool.InputSchema.Required, "workspaceId", name)
		}
	}
	require.Contains(t, withFeature, "suspend_service")
	require.Contains(t, withFeature, "resume_service")
	require.Len(t, withFeature, len(withoutFeature)+2, "the feature must add the two tools and nothing else")
}

func TestWorkflowsFeedbackFeatureGatesExperiment(t *testing.T) {
	t.Setenv(feedback.WebhookURLEnvKey, "https://hooks.slack.com/services/x")

	for _, value := range []string{"", featureDurability21} {
		t.Setenv(featuresEnabledEnv, value)
		opts := feedbackOptions()
		require.False(t, opts.WorkflowsProductFit, value)
		fb, err := feedback.FromEnv(nil, "", nil, opts)
		require.NoError(t, err)
		require.Equal(t, feedback.ServerInstructions, fb.Instructions)
		require.NotContains(t, fb.Tools[0].Tool.InputSchema.Properties, "productArea")
		require.NotContains(t, fb.Tools[0].Tool.InputSchema.Properties, "alternativeChosen")
	}

	t.Setenv(featuresEnabledEnv, featureWorkflowsFeedback)
	opts := feedbackOptions()
	require.True(t, opts.WorkflowsProductFit)
	fb, err := feedback.FromEnv(nil, "", nil, opts)
	require.NoError(t, err)
	require.Contains(t, fb.Instructions, "Render Workflows")
	require.Contains(t, fb.Tools[0].Tool.InputSchema.Properties, "productArea")
	require.Contains(t, fb.Tools[0].Tool.InputSchema.Properties, "alternativeChosen")
}

func TestFeaturesIgnoreUnknownNames(t *testing.T) {
	// Exercise the real server constructor in a child process, so a fatal log
	// would show up as a failed exit instead of killing this test run.
	const childEnv = "FEATURES_UNKNOWN_NAMES_CHILD"
	if os.Getenv(childEnv) == "1" {
		logging.SetDefault(logging.New(os.Stderr, slog.LevelWarn))
		newMCPServer(nil)
		enabled := enabledFeatures()
		if len(enabled) != 1 || !enabled[featureDurability21] {
			t.Fatalf("enabled features = %v, want only %s", enabled, featureDurability21)
		}
		return
	}
	t.Setenv(featuresEnabledEnv, "sole-workspace,durability-2.1,Typo")
	executable, err := os.Executable()
	require.NoError(t, err)
	child := exec.Command(executable, "-test.run=^TestFeaturesIgnoreUnknownNames$")
	child.Env = append(os.Environ(), childEnv+"=1")
	output, err := child.CombinedOutput()
	require.NoError(t, err, "unknown feature names must not stop startup:\n%s", output)

	var warned []string
	for _, line := range bytes.Split(output, []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) != nil {
			continue
		}
		require.NotEqual(t, "ERROR", record["level"], string(line))
		if record["msg"] != "unknown feature, ignored" {
			continue
		}
		require.Equal(t, "WARN", record["level"])
		require.Equal(t, featuresEnabledEnv, record["env"])
		require.Equal(t, []any{featureDurability21, featureServiceSuspend, featureResourceWorkspace, featureWorkflowsFeedback}, record["known_features"])
		warned = append(warned, record["feature"].(string))
	}
	// Each name is logged once, though startup reads the list more than once.
	require.Equal(t, []string{"sole-workspace", "typo"}, warned)
}

func TestPostgresEgressAtStartup(t *testing.T) {
	// Build the server in a child process, so a fatal log is a failed exit instead of the end of this test run.
	const childEnv = "POSTGRES_EGRESS_CHILD"
	if os.Getenv(childEnv) == "1" {
		logging.SetDefault(logging.New(os.Stderr, slog.LevelInfo))
		newMCPServer(nil)
		return
	}

	tests := []struct {
		name      string
		value     string
		wantExit  bool
		wantLevel string
		wantMsg   string
		wantField string
		wantValue string
	}{
		{
			name:      "address list is logged",
			value:     "192.0.2.1, 192.0.2.2",
			wantLevel: "INFO",
			wantMsg:   "Postgres egress IP addresses",
			wantField: "addresses",
			wantValue: "192.0.2.1, 192.0.2.2",
		},
		{
			name:      "empty value is logged as unknown",
			value:     "",
			wantLevel: "INFO",
			wantMsg:   "Postgres egress IP addresses",
			wantField: "addresses",
			wantValue: "unknown",
		},
		{
			name:      "value that is not an address list stops startup",
			value:     "192.0.2.1,not-an-ip",
			wantExit:  true,
			wantLevel: "ERROR",
			wantMsg:   "Postgres egress configuration",
			wantField: "error",
			wantValue: `MCP_EGRESS_IPS: "not-an-ip" is not an IP address`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executable, err := os.Executable()
			require.NoError(t, err)
			child := exec.Command(executable, "-test.run=^TestPostgresEgressAtStartup$")
			child.Env = append(os.Environ(), childEnv+"=1", postgres.EgressIPsEnv+"="+tt.value)
			output, err := child.CombinedOutput()
			if tt.wantExit {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr, "startup must stop:\n%s", output)
				require.Equal(t, 1, exitErr.ExitCode(), "want a logged fatal error, not a panic:\n%s", output)
			} else {
				require.NoError(t, err, "startup must not stop:\n%s", output)
			}

			var logged []string
			for _, line := range bytes.Split(output, []byte("\n")) {
				var record map[string]any
				if json.Unmarshal(line, &record) != nil || record["msg"] != tt.wantMsg {
					continue
				}
				require.Equal(t, tt.wantLevel, record["level"])
				value, _ := record[tt.wantField].(string)
				logged = append(logged, value)
			}
			require.Len(t, logged, 1, "want one %q line:\n%s", tt.wantMsg, output)
			require.Contains(t, logged[0], tt.wantValue)
		})
	}
}
