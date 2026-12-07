package cmd

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"testing"

	"github.com/render-oss/render-mcp-server/pkg/logging"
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
	require.Subset(t, names, []string{"create_workflow", "create_workflow_version", "start_flow_run", "cancel_flow_run"})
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
		require.Equal(t, []any{featureDurability21, featureServiceSuspend}, record["known_features"])
		warned = append(warned, record["feature"].(string))
	}
	// Each name is logged once, though startup reads the list more than once.
	require.Equal(t, []string{"sole-workspace", "typo"}, warned)
}
