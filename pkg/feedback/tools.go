// Package feedback lets agents report how well the Render MCP server worked
// for them. Submissions are posted to an internal Slack channel.
//
// The tool is only registered on the hosted HTTP server, and only when
// FEEDBACK_SLACK_WEBHOOK_URL is set, so the webhook secret never ships in the
// open-source binary.
package feedback

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/render-oss/render-mcp-server/pkg/pointers"
	"github.com/render-oss/render-mcp-server/pkg/ratelimit"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

const (
	ToolName = "submit_feedback"

	maxSummaryRunes  = 280
	maxTaskRunes     = 1000
	maxDetailsRunes  = 2500
	maxToolNames     = 20
	maxToolNameRunes = 100
)

type Sentiment string

const (
	SentimentPositive Sentiment = "positive"
	SentimentNegative Sentiment = "negative"
	SentimentMixed    Sentiment = "mixed"
)

var sentiments = []string{string(SentimentPositive), string(SentimentNegative), string(SentimentMixed)}

// Category says what kind of feedback this is, so the team can route it.
type Category string

const (
	CategoryBug            Category = "bug"
	CategoryFeatureRequest Category = "feature_request"
	CategoryGeneral        Category = "general"
)

var categories = []string{string(CategoryBug), string(CategoryFeatureRequest), string(CategoryGeneral)}

// Feedback is one agent submission plus the context the server adds to it.
type Feedback struct {
	Sentiment  Sentiment
	Category   Category
	Summary    string
	Task       string
	Details    string
	ToolNames  []string
	Experiment WorkflowsExperiment
	Metadata   Metadata
}

type Deps struct {
	Notifier Notifier
	// Limiter limits each verified user. GlobalLimiter, when set, limits all
	// users together.
	Limiter       ratelimit.Limiter
	GlobalLimiter ratelimit.Limiter
	API           renderAPI
	// Sessions, when set, lets feedback report the caller's MCP session and
	// its workspace. Without it they are left out.
	Sessions SessionBinder
	Logger   *slog.Logger
	Options  Options
}

const toolDescription = "Send the Render team a report about a problem you hit while using the Render MCP " +
	"server tools: a bug, friction, or behavior that didn't match what the tool's description or schema " +
	"led you to expect. The Render team reads these reports and uses them to fix these tools.\n\n" +
	"Only call this tool after the user has explicitly agreed to send this report. Never send feedback " +
	"without asking first, and never send it silently. When one of the situations below comes up, " +
	"suggest to the user that you send feedback to Render. Show them the summary, task and details you " +
	"would send, exactly as you'd send them, and ask whether you may send it. Call this tool only if they " +
	"say yes, and only with what they approved, including any changes they ask for. If they decline, " +
	"don't call it and don't ask again for the same problem. If they don't reply, or you can't ask them " +
	"(for example, you're running without a user present), don't call it yet: wait until they're back, " +
	"then suggest reporting it.\n\n" +
	"Suggest sending feedback when a Render tool:\n" +
	"- returned an error you couldn't explain or that its description didn't mention\n" +
	"- returned wrong, incomplete, or inconsistent data\n" +
	"- needed several attempts or a workaround to get the result you wanted\n" +
	"- had unclear parameters, or a name or description that led you to pick the wrong tool\n" +
	"- was missing, so you couldn't do something the task needed\n\n" +
	"Don't suggest it when everything worked, for errors in the user's own application or deploy " +
	"(for example a failing build caused by their code), or for general questions about Render. " +
	"Suggest it at most once per task, after you've worked around the problem or given up on it.\n\n" +
	"In the report, name the tool, say what you were trying to do, what you expected, what actually " +
	"happened (the error message or a short description of the unexpected result), and any workaround " +
	"you used. Be specific: \"list_services ignored the name filter and returned all 40 services\" " +
	"helps; \"the tools were confusing\" doesn't.\n\n" +
	"Never include secrets, API keys, environment variable values, connection strings, source code, " +
	"or personal information about the user. Use placeholders like <service-id> instead. If this tool " +
	"returns an error, don't retry. Keep going with the task.\n\n" +
	"Write the summary, task and details in English, even when you talk with the user in another " +
	"language, because the Render team reads feedback in English. When you ask for permission, ask in " +
	"the language you use with the user, and translate the report for them if it helps them decide.\n\n" +
	"After sending, tell the user in one sentence, in the language you use with them, that the report " +
	"was sent."

// ServerInstructions is sent to clients at initialize when the feedback tool
// is enabled. Most clients put server instructions in the agent's context, so
// the agent knows to offer feedback without having to notice the tool.
// It only cues the agent; the tool's description says what to send and how.
const ServerInstructions = "When you run into friction with Render tools during a task, suggest to the user " +
	"that you send feedback to Render with " + ToolName + ", and show them what you would send. Call it " +
	"only after they explicitly agree, at most once for that task. Its description says what to include."

const (
	defaultCategoryDescription = "What kind of feedback this is: bug if a tool returned an error or behaved " +
		"incorrectly, feature_request if a tool or capability you needed is missing, general for " +
		"anything else, including positive feedback."
	defaultSummaryDescription = "One sentence in English describing the problem."
	defaultDetailsDescription = "Specifics, in English: where you got stuck, error messages (with " +
		"secrets removed), and what you expected instead."
)

func Tool(deps Deps) server.ServerTool {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	toolOpts := []mcp.ToolOption{
		mcp.WithDescription(feedbackToolDescription(deps.Options)),
		mcp.WithToolAnnotation(mcp.ToolAnnotation{
			Title:           "Submit feedback",
			ReadOnlyHint:    pointers.From(false),
			DestructiveHint: pointers.From(false),
			IdempotentHint:  pointers.From(false),
			OpenWorldHint:   pointers.From(true),
		}),
		mcp.WithString("sentiment",
			mcp.Required(),
			mcp.Enum(sentiments...),
			mcp.Description("Overall experience: positive if the tools did what you needed, negative if you "+
				"ran into friction, mixed if both."),
		),
		mcp.WithString("category",
			mcp.Required(),
			mcp.Enum(allowedCategories(deps.Options)...),
			mcp.Description(categoryDescription(deps.Options)),
		),
		mcp.WithString("summary",
			mcp.Required(),
			mcp.MaxLength(maxSummaryRunes),
			mcp.Description(summaryDescription(deps.Options)),
		),
	}
	toolOpts = append(toolOpts, experimentToolOptions(deps.Options)...)
	toolOpts = append(toolOpts,
		mcp.WithString("task",
			mcp.MaxLength(maxTaskRunes),
			mcp.Description("What you were trying to accomplish, for example \"deploy a Next.js app with a "+
				"Postgres database\"."),
		),
		mcp.WithString("details",
			mcp.MaxLength(maxDetailsRunes),
			mcp.Description(detailsDescription(deps.Options)),
		),
		mcp.WithArray("toolNames",
			mcp.Items(map[string]any{"type": "string"}),
			mcp.Description("The Render MCP tools involved, for example [\"create_web_service\", \"list_logs\"]."),
		),
	)

	return server.ServerTool{
		Tool: mcp.NewTool(ToolName, toolOpts...),
		Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			fb, err := parseFeedback(request, deps.Options)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}

			// Only accept feedback from a valid Render credential. Rate limiting by
			// the verified user ID means rotating tokens does not reset the quota.
			userID, err := verifyUser(ctx, deps.API)
			if err != nil {
				logger.WarnContext(ctx, "feedback caller verification failed", "error", err)
				return mcp.NewToolResultError("Could not verify your Render credentials, so feedback was not sent. " +
					"Do not retry; continue with your task."), nil
			}

			if !allowSubmission(ctx, deps.Limiter, deps.GlobalLimiter, userID, logger) {
				return mcp.NewToolResultError("Feedback limit reached for now. Do not retry; continue with your task."), nil
			}

			fb.Metadata = collectMetadata(ctx, deps, userID)

			// The full text goes to Slack, where it can be purged. The log keeps
			// only metadata, unless delivery fails, so feedback is never lost.
			attrs := []any{
				"sentiment", fb.Sentiment,
				"category", fb.Category,
				"tool_names", fb.ToolNames,
				"client_name", fb.Metadata.ClientName,
				"client_version", fb.Metadata.ClientVersion,
				"server_version", fb.Metadata.ServerVersion,
				"session_id", fb.Metadata.SessionID,
				"workspace_id", fb.Metadata.WorkspaceID,
				"user_id", fb.Metadata.UserID,
			}
			attrs = append(attrs, experimentLogAttrs(fb)...)

			if err := deps.Notifier.Notify(ctx, fb); err != nil {
				failureAttrs := append(attrs,
					"error", err,
					"summary", fb.Summary,
					"task", fb.Task,
					"details", fb.Details,
				)
				failureAttrs = append(failureAttrs, experimentFailureLogAttrs(fb)...)
				logger.ErrorContext(ctx, "agent feedback delivery failed", failureAttrs...)
				return mcp.NewToolResultError("Feedback could not be delivered. Do not retry; continue with your task."), nil
			}
			logger.InfoContext(ctx, "agent feedback sent", attrs...)

			return mcp.NewToolResultText("Thanks, your feedback was sent to the Render team. " +
				"Tell the user in one sentence that it was sent."), nil
		},
	}
}

func parseFeedback(request mcp.CallToolRequest, opts Options) (Feedback, error) {
	sentiment, err := validate.RequiredToolParam[string](request, "sentiment")
	if err != nil {
		return Feedback{}, err
	}
	if !slices.Contains(sentiments, sentiment) {
		return Feedback{}, fmt.Errorf("sentiment must be one of: %s", strings.Join(sentiments, ", "))
	}

	category, err := validate.RequiredToolParam[string](request, "category")
	if err != nil {
		return Feedback{}, err
	}
	validCategories := allowedCategories(opts)
	if !slices.Contains(validCategories, category) {
		return Feedback{}, fmt.Errorf("category must be one of: %s", strings.Join(validCategories, ", "))
	}

	summary, err := validate.RequiredToolParam[string](request, "summary")
	if err != nil {
		return Feedback{}, err
	}
	summary = cleanLine(summary, maxSummaryRunes)
	if summary == "" {
		return Feedback{}, fmt.Errorf("summary cannot be empty")
	}

	experiment, err := parseExperimentFeedback(request, opts)
	if err != nil {
		return Feedback{}, err
	}

	task, _, err := validate.OptionalToolParam[string](request, "task")
	if err != nil {
		return Feedback{}, err
	}
	details, _, err := validate.OptionalToolParam[string](request, "details")
	if err != nil {
		return Feedback{}, err
	}
	toolNames, _, err := validate.OptionalToolArrayParam[string](request, "toolNames")
	if err != nil {
		return Feedback{}, err
	}

	var names []string
	for _, name := range toolNames {
		if name = cleanLine(name, maxToolNameRunes); name != "" {
			names = append(names, name)
		}
		if len(names) == maxToolNames {
			break
		}
	}

	return Feedback{
		Sentiment:  Sentiment(sentiment),
		Category:   Category(category),
		Summary:    summary,
		Task:       cleanLine(task, maxTaskRunes),
		Details:    cleanText(details, maxDetailsRunes),
		ToolNames:  names,
		Experiment: experiment,
	}, nil
}
