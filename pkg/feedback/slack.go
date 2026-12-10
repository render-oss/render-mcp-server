package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const slackPostTimeout = 3 * time.Second

// Notifier delivers a feedback submission to its destination.
type Notifier interface {
	Notify(ctx context.Context, fb Feedback) error
}

// SlackNotifier posts feedback to a Slack incoming webhook.
type SlackNotifier struct {
	webhookURL string
	httpClient *http.Client
}

func NewSlackNotifier(webhookURL string) *SlackNotifier {
	return &SlackNotifier{
		webhookURL: webhookURL,
		httpClient: &http.Client{Timeout: slackPostTimeout},
	}
}

func (s *SlackNotifier) Notify(ctx context.Context, fb Feedback) error {
	body, err := json.Marshal(slackMessage(fb))
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		// The error can include the webhook URL, which is a secret.
		return fmt.Errorf("posting feedback to Slack failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("posting feedback to Slack failed with status %d", resp.StatusCode)
	}
	return nil
}

type slackBlock map[string]any

// Slack's length limits for text in a section, a section field, and a context
// element. Escaping can make text longer than the raw input limits allow for.
const (
	slackSectionTextLimit = 3000
	slackFieldTextLimit   = 2000
)

// slackMessage lays out one submission:
//
//	┃ 🐛 Bug report                              (header: category)
//	┃ create_web_service rejected a valid runtime (summary)
//	┃ Sentiment          Client                   (fields)
//	┃ 🔴 Negative        claude-code 2.1
//	┃ Workspace          Tools
//	┃ tea-123            `create_web_service`
//	┃ Task / Details     (quoted, only when given)
//	┃ user · server · session                     (context footer)
//
// The coloured bar on the left shows the sentiment.
//
// Agent- and client-written text is untrusted. The summary is plain text, so
// Slack applies no formatting, mentions or links to it. Everything else goes
// into mrkdwn through escapeMrkdwn and with verbatim set, so Slack neither
// parses <...> sequences nor turns bare @here, #channel or URLs into
// mentions and links. The header only ever holds a fixed string.
func slackMessage(fb Feedback) map[string]any {
	blocks := []slackBlock{
		{
			"type": "header",
			"text": slackBlock{"type": "plain_text", "text": categoryHeading(fb.Category), "emoji": true},
		},
		{
			"type": "section",
			"text": slackBlock{"type": "plain_text", "text": fb.Summary, "emoji": false},
		},
		{"type": "section", "fields": summaryFields(fb)},
	}
	if fb.Task != "" {
		blocks = append(blocks, markdownSection("*Task*\n"+quote(escapeMrkdwn(fb.Task))))
	}
	if fb.Details != "" {
		blocks = append(blocks, markdownSection("*Details*\n"+quote(escapeMrkdwn(fb.Details))))
	}
	blocks = append(blocks, slackBlock{
		"type":     "context",
		"elements": []slackBlock{mrkdwn(limitText(escapeMrkdwn(footerLine(fb.Metadata)), slackSectionTextLimit))},
	})

	// Blocks inside an attachment get a coloured bar for the sentiment. There is
	// no message-level text: Slack would show it above the attachment, repeating
	// the summary. The fallback is used for notifications instead.
	return map[string]any{
		"attachments": []map[string]any{{
			"color": sentimentColour(fb.Sentiment),
			"fallback": fmt.Sprintf("%s (%s): %s",
				categoryName(fb.Category), fb.Sentiment, defuseMentions(escapeMrkdwn(fb.Summary))),
			"blocks": blocks,
		}},
		// Never fetch previews of links an agent wrote.
		"unfurl_links": false,
		"unfurl_media": false,
	}
}

func summaryFields(fb Feedback) []slackBlock {
	fields := []slackBlock{
		field("Sentiment", sentimentEmoji(fb.Sentiment)+" "+sentimentName(fb.Sentiment)),
		// Client-reported, so shown as code: it cannot pass for formatted text.
		field("Client", codeSpan(orUnknown(strings.TrimSpace(fb.Metadata.ClientName+" "+fb.Metadata.ClientVersion)))),
	}
	if fb.Metadata.WorkspaceID != "" {
		fields = append(fields, field("Workspace", escapeMrkdwn(fb.Metadata.WorkspaceID)))
	}
	fields = append(fields, experimentSlackFields(fb)...)
	if len(fb.ToolNames) > 0 {
		names := make([]string, len(fb.ToolNames))
		for i, name := range fb.ToolNames {
			names[i] = codeSpan(name)
		}
		fields = append(fields, field("Tools", strings.Join(names, " ")))
	}
	return fields
}

func field(label, value string) slackBlock {
	return mrkdwn(limitText("*"+label+"*\n"+value, slackFieldTextLimit))
}

func markdownSection(text string) slackBlock {
	return slackBlock{"type": "section", "text": mrkdwn(limitText(text, slackSectionTextLimit))}
}

// mrkdwn builds a text object that Slack will not auto-link or mention-parse.
// Every mrkdwn object must go through here.
func mrkdwn(text string) slackBlock {
	return slackBlock{"type": "mrkdwn", "text": text, "verbatim": true}
}

func codeSpan(s string) string {
	return "`" + escapeMrkdwn(strings.ReplaceAll(s, "`", "")) + "`"
}

// defuseMentions puts a word joiner after each @ in notification text, which
// has no verbatim setting, so a bare @here cannot become a mention there.
func defuseMentions(s string) string {
	return strings.ReplaceAll(s, "@", "@\u2060")
}

// limitText caps s at limit runes without leaving half of an escape sequence
// such as "&am".
func limitText(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	cut := string([]rune(s)[:limit-1])
	if amp := strings.LastIndex(cut, "&"); amp != -1 && !strings.Contains(cut[amp:], ";") {
		cut = cut[:amp]
	}
	return cut + "…"
}

func footerLine(m Metadata) string {
	parts := []string{}
	if m.UserID != "" {
		parts = append(parts, "user "+m.UserID)
	}
	parts = append(parts, "server "+orUnknown(m.ServerVersion))
	if m.SessionID != "" {
		parts = append(parts, "session "+m.SessionID)
	}
	return strings.Join(parts, "  ·  ")
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func categoryHeading(c Category) string {
	if h, ok := experimentCategoryHeading(c); ok {
		return h
	}
	switch c {
	case CategoryBug:
		return ":bug:  Bug report"
	case CategoryFeatureRequest:
		return ":bulb:  Feature request"
	default:
		return ":speech_balloon:  Feedback"
	}
}

func categoryName(c Category) string {
	if n, ok := experimentCategoryName(c); ok {
		return n
	}
	switch c {
	case CategoryBug:
		return "Bug report"
	case CategoryFeatureRequest:
		return "Feature request"
	default:
		return "Feedback"
	}
}

func sentimentName(s Sentiment) string {
	switch s {
	case SentimentPositive:
		return "Positive"
	case SentimentNegative:
		return "Negative"
	default:
		return "Mixed"
	}
}

func sentimentEmoji(s Sentiment) string {
	switch s {
	case SentimentPositive:
		return ":large_green_circle:"
	case SentimentNegative:
		return ":red_circle:"
	default:
		return ":large_yellow_circle:"
	}
}

// sentimentColour uses Slack's own brand green, red and yellow.
func sentimentColour(s Sentiment) string {
	switch s {
	case SentimentPositive:
		return "#2EB67D"
	case SentimentNegative:
		return "#E01E5A"
	default:
		return "#ECB22E"
	}
}

// escapeMrkdwn escapes the characters Slack treats as control sequences, so
// agent-written text cannot ping channels (<!channel>), mention users, or
// disguise links (<https://evil|innocent text>).
func escapeMrkdwn(s string) string {
	return mrkdwnEscaper.Replace(s)
}

var mrkdwnEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func quote(s string) string {
	return "> " + strings.ReplaceAll(s, "\n", "\n> ")
}
