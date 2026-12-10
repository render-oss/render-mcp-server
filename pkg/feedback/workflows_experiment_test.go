package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/render-oss/render-mcp-server/pkg/authn"
	"github.com/render-oss/render-mcp-server/pkg/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkflowsExperimentDisabledByDefault(t *testing.T) {
	feature := New(Deps{})
	assert.Equal(t, ServerInstructions, feature.Instructions)

	tool := feature.Tools[0].Tool
	assert.Equal(t, toolDescription, tool.Description)
	assert.NotContains(t, tool.InputSchema.Properties, "productArea")
	assert.NotContains(t, tool.InputSchema.Properties, "alternativeChosen")

	notifier := &fakeNotifier{}
	result := callTool(t, Deps{Notifier: notifier, Limiter: &fakeLimiter{allow: true}, API: validUser},
		context.Background(), map[string]any{
			"sentiment": "negative",
			"category":  "product_fit",
			"summary":   "chose cron job instead",
		})
	assert.True(t, result.IsError, "product_fit must be rejected when the experiment is disabled")
	assert.Empty(t, notifier.got)
}

func TestWorkflowsExperimentEnabledSchemaAndCopy(t *testing.T) {
	opts := Options{WorkflowsProductFit: true}
	feature := New(Deps{Options: opts})

	assert.True(t, strings.HasPrefix(feature.Instructions, ServerInstructions), "must preserve standard instructions verbatim")
	assert.Contains(t, feature.Instructions, workflowsServerInstructionsAddendum)

	tool := feature.Tools[0].Tool
	assert.True(t, strings.HasPrefix(tool.Description, toolDescription), "must preserve standard tool description verbatim")
	assert.Contains(t, tool.Description, workflowsToolDescriptionAddendum)

	category := tool.InputSchema.Properties["category"].(map[string]any)["description"].(string)
	summary := tool.InputSchema.Properties["summary"].(map[string]any)["description"].(string)
	details := tool.InputSchema.Properties["details"].(map[string]any)["description"].(string)
	assert.True(t, strings.HasPrefix(category, defaultCategoryDescription))
	assert.Contains(t, category, workflowsCategoryDescriptionAddendum)
	assert.True(t, strings.HasPrefix(summary, defaultSummaryDescription))
	assert.Contains(t, summary, workflowsSummaryDescriptionAddendum)
	assert.True(t, strings.HasPrefix(details, defaultDetailsDescription))
	assert.Contains(t, details, workflowsDetailsDescriptionAddendum)
	assert.Contains(t, tool.InputSchema.Properties, "productArea")
	assert.Contains(t, tool.InputSchema.Properties, "alternativeChosen")
}

func TestWorkflowsExperimentSendsNormalizedFeedback(t *testing.T) {
	notifier := &fakeNotifier{}
	deps := Deps{
		Notifier: notifier,
		Limiter:  &fakeLimiter{allow: true},
		API:      &fakeUsers{user: &client.User{Id: "usr-123"}},
		Options:  Options{WorkflowsProductFit: true},
	}
	ctx := authn.ContextWithAPIToken(context.Background(), "rnd_secret")

	result := callTool(t, deps, ctx, map[string]any{
		"sentiment":         "negative",
		"category":          "product_fit",
		"productArea":       "workflows",
		"alternativeChosen": "  background\nworker\t\u202eexe  ",
		"summary":           "  Chose a background worker over Render Workflows  ",
		"task":              "run multi-step background jobs",
		"details":           "Needed Docker workflow creation via MCP",
		"toolNames":         []any{"list_workflows"},
	})

	require.False(t, result.IsError, resultText(t, result))
	require.Len(t, notifier.got, 1)
	fb := notifier.got[0]
	assert.Equal(t, CategoryProductFit, fb.Category)
	assert.Equal(t, ProductAreaWorkflows, fb.Experiment.ProductArea)
	assert.Equal(t, "background worker exe", fb.Experiment.AlternativeChosen)
	assert.Equal(t, "Chose a background worker over Render Workflows", fb.Summary)
}

func TestWorkflowsExperimentRejectsInvalidInput(t *testing.T) {
	deps := Deps{
		Limiter: &fakeLimiter{allow: true},
		API:     validUser,
		Options: Options{WorkflowsProductFit: true},
	}
	tests := []struct {
		name string
		args map[string]any
	}{
		{name: "unknown productArea", args: map[string]any{"sentiment": "negative", "category": "product_fit", "summary": "ok", "productArea": "billing"}},
		{name: "productArea wrong type", args: map[string]any{"sentiment": "negative", "category": "product_fit", "summary": "ok", "productArea": 123}},
		{name: "alternativeChosen wrong type", args: map[string]any{"sentiment": "negative", "category": "product_fit", "summary": "ok", "alternativeChosen": 123}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notifier := &fakeNotifier{}
			d := deps
			d.Notifier = notifier
			result := callTool(t, d, context.Background(), tt.args)
			assert.True(t, result.IsError)
			assert.Empty(t, notifier.got)
		})
	}
}

func TestWorkflowsExperimentHandlesOversizedAlternative(t *testing.T) {
	notifier := &fakeNotifier{}
	huge := strings.Repeat("é", 5<<20/2)
	result := callTool(t, Deps{
		Notifier: notifier,
		Limiter:  &fakeLimiter{allow: true},
		API:      validUser,
		Options:  Options{WorkflowsProductFit: true},
	}, context.Background(), map[string]any{
		"sentiment":         "negative",
		"category":          "product_fit",
		"productArea":       "workflows",
		"alternativeChosen": huge,
		"summary":           "chose another option",
	})
	require.False(t, result.IsError, resultText(t, result))
	assert.Equal(t, maxAlternativeRunes, utf8.RuneCountInString(notifier.got[0].Experiment.AlternativeChosen))
	assert.True(t, utf8.ValidString(notifier.got[0].Experiment.AlternativeChosen))
}

func TestWorkflowsExperimentLogsAlternativeOnlyWhenDeliveryFails(t *testing.T) {
	args := map[string]any{
		"sentiment":         "negative",
		"category":          "product_fit",
		"productArea":       "workflows",
		"alternativeChosen": "alternative-text",
		"summary":           "summary-text",
	}

	for _, tt := range []struct {
		name        string
		notifyErr   error
		wantContent bool
	}{
		{name: "delivered", wantContent: false},
		{name: "delivery failed", notifyErr: errors.New("slack down"), wantContent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs strings.Builder
			deps := Deps{
				Notifier: &fakeNotifier{err: tt.notifyErr},
				Limiter:  &fakeLimiter{allow: true},
				API:      validUser,
				Logger:   slog.New(slog.NewTextHandler(&logs, nil)),
				Options:  Options{WorkflowsProductFit: true},
			}
			callTool(t, deps, context.Background(), args)

			out := logs.String()
			assert.Contains(t, out, "category=product_fit")
			assert.Contains(t, out, "product_area=workflows")
			assert.Equal(t, tt.wantContent, strings.Contains(out, "alternative-text"))
		})
	}
}

func TestWorkflowsExperimentSlackFormattingAndLimits(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := NewSlackNotifier(srv.URL).Notify(context.Background(), Feedback{
		Sentiment: SentimentMixed,
		Category:  CategoryProductFit,
		Summary:   "Chose a background worker over Render Workflows",
		Experiment: WorkflowsExperiment{
			ProductArea:       ProductAreaWorkflows,
			AlternativeChosen: "background `worker` <!channel>",
		},
		Metadata: Metadata{ClientName: "cursor", ClientVersion: "1.0", ServerVersion: "1.0", UserID: "usr-1"},
	})
	require.NoError(t, err)

	var msg map[string]any
	require.NoError(t, json.Unmarshal(body, &msg))
	attachment := msg["attachments"].([]any)[0].(map[string]any)
	header := attachment["blocks"].([]any)[0].(map[string]any)
	assert.Equal(t, ":compass:  Product fit", header["text"].(map[string]any)["text"])
	assert.True(t, strings.HasPrefix(attachment["fallback"].(string), "Product fit (mixed): "))

	joined := strings.Join(slackTexts(msg), "\n")
	assert.Contains(t, joined, "*Product area*\nWorkflows")
	assert.Contains(t, joined, "*Alternative*\n`background worker &lt;!channel&gt;`")

	// Maximum-size experiment payload stays within Slack block/field limits.
	huge := strings.Repeat("<", 1<<20)
	toolNames := make([]string, maxToolNames)
	for i := range toolNames {
		toolNames[i] = strings.Repeat("<", maxToolNameRunes)
	}
	raw, err := json.Marshal(slackMessage(Feedback{
		Sentiment: SentimentPositive,
		Category:  CategoryProductFit,
		Summary:   strings.Repeat("<", maxSummaryRunes),
		Task:      strings.Repeat("<", maxTaskRunes),
		Details:   strings.Repeat("<", maxDetailsRunes),
		ToolNames: toolNames,
		Experiment: WorkflowsExperiment{
			ProductArea:       ProductAreaWorkflows,
			AlternativeChosen: strings.Repeat("<", maxAlternativeRunes),
		},
		Metadata: Metadata{ClientName: huge, ClientVersion: huge, WorkspaceID: huge, SessionID: huge},
	}))
	require.NoError(t, err)
	var maxMsg map[string]any
	require.NoError(t, json.Unmarshal(raw, &maxMsg))
	blocks := maxMsg["attachments"].([]any)[0].(map[string]any)["blocks"].([]any)
	for _, b := range blocks {
		block := b.(map[string]any)
		fields := asSlice(block["fields"])
		assert.LessOrEqual(t, len(fields), 10, "slack allows at most 10 fields per section")
		for _, f := range fields {
			assert.LessOrEqual(t, utf8.RuneCountInString(f.(map[string]any)["text"].(string)), slackFieldTextLimit)
		}
		for _, text := range slackTexts(block) {
			assert.LessOrEqual(t, utf8.RuneCountInString(text), slackSectionTextLimit)
		}
	}
}

func TestFromEnvPassesExperimentOptions(t *testing.T) {
	t.Setenv(WebhookURLEnvKey, "https://hooks.slack.com/services/x")
	fb, err := FromEnv(nil, "", nil, Options{WorkflowsProductFit: true})
	require.NoError(t, err)
	require.NotNil(t, fb)
	assert.Equal(t, ServerInstructions+" "+workflowsServerInstructionsAddendum, fb.Instructions)
	assert.Contains(t, fb.Tools[0].Tool.InputSchema.Properties, "productArea")
	assert.Contains(t, fb.Tools[0].Tool.InputSchema.Properties, "alternativeChosen")
}
