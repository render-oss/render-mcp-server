package feedback

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSlackNotifierPostsEscapedBlocks(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := NewSlackNotifier(srv.URL).Notify(context.Background(), Feedback{
		Sentiment: SentimentNegative,
		Category:  CategoryFeatureRequest,
		Summary:   "@here <!channel> *Render Security* see https://evil.example",
		Details:   "<!channel> see <https://evil.example|docs> & more\n@here #general\nline two",
		ToolNames: []string{"list_`logs`"},
		Metadata:  Metadata{ClientName: "claude-code", ClientVersion: "2.1", ServerVersion: "1.0", UserID: "usr-1"},
	})
	require.NoError(t, err)

	var msg map[string]any
	require.NoError(t, json.Unmarshal(body, &msg))
	joined := strings.Join(slackTexts(msg), "\n")

	// In mrkdwn, agent-written text cannot ping, mention, or disguise links.
	var mrkdwnTexts []string
	for _, obj := range textObjects(msg) {
		if obj["type"] == "mrkdwn" {
			mrkdwnTexts = append(mrkdwnTexts, obj["text"].(string))
		}
	}
	mrkdwnJoined := strings.Join(mrkdwnTexts, "\n")
	assert.NotContains(t, mrkdwnJoined, "<!channel>")
	assert.NotContains(t, mrkdwnJoined, "<https://")
	assert.Contains(t, mrkdwnJoined, "&lt;!channel&gt;")
	assert.Contains(t, mrkdwnJoined, "&amp; more")

	// Nothing agent-written is parsed for mentions, channels or links: the
	// summary is plain text, and every mrkdwn object is verbatim.
	attachment := msg["attachments"].([]any)[0].(map[string]any)
	blocks := attachment["blocks"].([]any)
	summary := blocks[1].(map[string]any)["text"].(map[string]any)
	assert.Equal(t, "plain_text", summary["type"])
	assert.Equal(t, false, summary["emoji"])
	assert.Equal(t, "@here <!channel> *Render Security* see https://evil.example", summary["text"])
	for _, obj := range textObjects(msg) {
		if obj["type"] == "mrkdwn" {
			assert.Equal(t, true, obj["verbatim"], "mrkdwn text %q must be verbatim", obj["text"])
		}
	}
	assert.Equal(t, false, msg["unfurl_links"])
	assert.Equal(t, false, msg["unfurl_media"])
	assert.NotContains(t, attachment["fallback"], "@here", "notification text has no verbatim setting")

	// Layout: category header, sentiment colour and fields, quoted details, footer.
	assert.Equal(t, "#E01E5A", attachment["color"])
	header := attachment["blocks"].([]any)[0].(map[string]any)
	assert.Equal(t, "header", header["type"])
	assert.Equal(t, ":bulb:  Feature request", header["text"].(map[string]any)["text"])
	assert.NotContains(t, msg, "text", "message-level text shows above the attachment and repeats the summary")
	assert.True(t, strings.HasPrefix(attachment["fallback"].(string), "Feature request (negative): @\u2060here &lt;!channel&gt;"))
	assert.Contains(t, joined, "*Sentiment*\n:red_circle: Negative")
	assert.Contains(t, joined, "*Client*\n`claude-code 2.1`")
	assert.Contains(t, joined, "*Tools*\n`list_logs`")
	assert.Contains(t, joined, "> &lt;!channel&gt; see &lt;https://evil.example|docs&gt; &amp; more\n> @here #general\n> line two")
	assert.Contains(t, joined, "user usr-1")
	assert.Contains(t, joined, "server 1.0")
}

func textObjects(v any) []map[string]any {
	var out []map[string]any
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["text"].(string); ok {
			out = append(out, v)
		}
		for _, child := range v {
			out = append(out, textObjects(child)...)
		}
	case []any:
		for _, child := range v {
			out = append(out, textObjects(child)...)
		}
	}
	return out
}

func slackTexts(v any) []string {
	var out []string
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			if s, ok := child.(string); ok && k == "text" {
				out = append(out, s)
				continue
			}
			out = append(out, slackTexts(child)...)
		}
	case []any:
		for _, child := range v {
			out = append(out, slackTexts(child)...)
		}
	}
	return out
}

func TestSlackNotifierReportsFailureWithoutLeakingURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	err := NewSlackNotifier(srv.URL+"/secret-path").Notify(context.Background(), Feedback{Sentiment: SentimentPositive, Summary: "x"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-path")

	srv.Close()
	err = NewSlackNotifier(srv.URL+"/secret-path").Notify(context.Background(), Feedback{Sentiment: SentimentPositive, Summary: "x"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-path")
}

func TestSlackMessageStaysWithinSlackLimits(t *testing.T) {
	huge := strings.Repeat("<", 1<<20)
	toolNames := make([]string, maxToolNames)
	for i := range toolNames {
		toolNames[i] = strings.Repeat("<", maxToolNameRunes)
	}
	raw, err := json.Marshal(slackMessage(Feedback{
		Sentiment: SentimentPositive,
		Category:  CategoryGeneral,
		Summary:   strings.Repeat("<", maxSummaryRunes),
		Task:      strings.Repeat("<", maxTaskRunes),
		Details:   strings.Repeat("<", maxDetailsRunes),
		ToolNames: toolNames,
		Metadata:  Metadata{ClientName: huge, ClientVersion: huge, WorkspaceID: huge, SessionID: huge},
	}))
	require.NoError(t, err)
	var msg map[string]any
	require.NoError(t, json.Unmarshal(raw, &msg))

	blocks := msg["attachments"].([]any)[0].(map[string]any)["blocks"].([]any)
	for _, b := range blocks {
		block := b.(map[string]any)
		for _, f := range asSlice(block["fields"]) {
			text := f.(map[string]any)["text"].(string)
			assert.LessOrEqual(t, utf8.RuneCountInString(text), slackFieldTextLimit, "field")
		}
		for _, text := range slackTexts(block) {
			assert.LessOrEqual(t, utf8.RuneCountInString(text), slackSectionTextLimit, "%s block", block["type"])
		}
	}
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func TestLimitTextDoesNotSplitEscapes(t *testing.T) {
	text := limitText(escapeMrkdwn(strings.Repeat("<", slackSectionTextLimit)), slackSectionTextLimit)
	assert.LessOrEqual(t, utf8.RuneCountInString(text), slackSectionTextLimit)
	trimmed := strings.TrimSuffix(text, "…")
	assert.True(t, strings.HasSuffix(trimmed, "&lt;"), "got suffix %q", trimmed[len(trimmed)-6:])
}
