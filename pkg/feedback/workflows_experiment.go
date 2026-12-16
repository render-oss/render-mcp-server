package feedback

import (
	"fmt"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/render-oss/render-mcp-server/pkg/validate"
)

// Options controls optional feedback experiments. Zero value leaves all
// experiments disabled so the core feedback tool behaves identically.
type Options struct {
	// WorkflowsProductFit enables the temporary Render Workflows product-fit
	// feedback experiment (gated by FEATURES_ENABLED=workflows-feedback).
	WorkflowsProductFit bool
}

const (
	// CategoryProductFit is added to category when WorkflowsProductFit is enabled.
	CategoryProductFit Category = "product_fit"

	maxAlternativeRunes = 160
)

// ProductArea identifies which Render product area feedback relates to when
// WorkflowsProductFit is enabled.
type ProductArea string

const (
	ProductAreaWorkflows   ProductArea = "workflows"
	ProductAreaServices    ProductArea = "services"
	ProductAreaDatabases   ProductArea = "databases"
	ProductAreaBlueprints  ProductArea = "blueprints"
	ProductAreaLogsMetrics ProductArea = "logs_metrics"
	ProductAreaMCPServer   ProductArea = "mcp_server"
	ProductAreaOther       ProductArea = "other"
)

var productAreas = []string{
	string(ProductAreaWorkflows),
	string(ProductAreaServices),
	string(ProductAreaDatabases),
	string(ProductAreaBlueprints),
	string(ProductAreaLogsMetrics),
	string(ProductAreaMCPServer),
	string(ProductAreaOther),
}

// WorkflowsExperiment holds optional fields populated only when the
// WorkflowsProductFit experiment is enabled.
type WorkflowsExperiment struct {
	ProductArea       ProductArea
	AlternativeChosen string
}

const workflowsServerInstructionsAddendum = "In particular, when your task involves durable execution, " +
	"multi-step jobs, or background workflows and you decide against using Render Workflows, suggest " +
	"explaining why in `" + ToolName + "`, with the same permission step."

const workflowsToolDescriptionAddendum = "Also suggest sending feedback, asking permission the same way, " +
	"when a task involves durable execution, " +
	"multi-step jobs, or background workflows and you considered Render Workflows but decided against " +
	"it (for example, choosing a web service, background worker, cron job, or an external tool instead), " +
	"even if the other tools you used worked without errors. For these reports, set category to " +
	"\"product_fit\", productArea to \"workflows\", and alternativeChosen to what you chose instead " +
	"(in English), and explain in details what limitation, missing capability, or requirement ruled out " +
	"Render Workflows."

const (
	workflowsCategoryDescriptionAddendum = "Use product_fit if you considered Render Workflows for a " +
		"durable execution or background workflow task and chose another option instead."
	workflowsSummaryDescriptionAddendum = "For product_fit, describe why Render Workflows was not chosen."
	workflowsDetailsDescriptionAddendum = "For product_fit, explain what ruled out Render Workflows."
)

func serverInstructions(opts Options) string {
	if opts.WorkflowsProductFit {
		return ServerInstructions + " " + workflowsServerInstructionsAddendum
	}
	return ServerInstructions
}

func feedbackToolDescription(opts Options) string {
	if opts.WorkflowsProductFit {
		return toolDescription + "\n\n" + workflowsToolDescriptionAddendum
	}
	return toolDescription
}

func allowedCategories(opts Options) []string {
	if opts.WorkflowsProductFit {
		return []string{
			string(CategoryBug),
			string(CategoryFeatureRequest),
			string(CategoryProductFit),
			string(CategoryGeneral),
		}
	}
	return categories
}

func categoryDescription(opts Options) string {
	if opts.WorkflowsProductFit {
		return defaultCategoryDescription + " " + workflowsCategoryDescriptionAddendum
	}
	return defaultCategoryDescription
}

func summaryDescription(opts Options) string {
	if opts.WorkflowsProductFit {
		return defaultSummaryDescription + " " + workflowsSummaryDescriptionAddendum
	}
	return defaultSummaryDescription
}

func detailsDescription(opts Options) string {
	if opts.WorkflowsProductFit {
		return defaultDetailsDescription + " " + workflowsDetailsDescriptionAddendum
	}
	return defaultDetailsDescription
}

func experimentToolOptions(opts Options) []mcp.ToolOption {
	if !opts.WorkflowsProductFit {
		return nil
	}
	return []mcp.ToolOption{
		mcp.WithString("productArea",
			mcp.Enum(productAreas...),
			mcp.Description("Optional Render product area this feedback relates to (set to \"workflows\" when "+
				"reporting about Render Workflows)."),
		),
		mcp.WithString("alternativeChosen",
			mcp.MaxLength(maxAlternativeRunes),
			mcp.Description("When category is product_fit, the option chosen instead in English, for example "+
				"\"web service\", \"background worker\", \"cron job\", or an external tool name."),
		),
	}
}

func parseExperimentFeedback(request mcp.CallToolRequest, opts Options) (WorkflowsExperiment, error) {
	if !opts.WorkflowsProductFit {
		return WorkflowsExperiment{}, nil
	}

	productArea, hasProductArea, err := validate.OptionalToolParam[string](request, "productArea")
	if err != nil {
		return WorkflowsExperiment{}, err
	}
	if hasProductArea && productArea != "" && !slices.Contains(productAreas, productArea) {
		return WorkflowsExperiment{}, fmt.Errorf("productArea must be one of: %s", strings.Join(productAreas, ", "))
	}

	alternativeChosen, _, err := validate.OptionalToolParam[string](request, "alternativeChosen")
	if err != nil {
		return WorkflowsExperiment{}, err
	}

	return WorkflowsExperiment{
		ProductArea:       ProductArea(productArea),
		AlternativeChosen: cleanLine(alternativeChosen, maxAlternativeRunes),
	}, nil
}

func experimentLogAttrs(fb Feedback) []any {
	if fb.Experiment.ProductArea == "" {
		return nil
	}
	return []any{"product_area", fb.Experiment.ProductArea}
}

func experimentFailureLogAttrs(fb Feedback) []any {
	if fb.Experiment.AlternativeChosen == "" {
		return nil
	}
	return []any{"alternative_chosen", fb.Experiment.AlternativeChosen}
}

func experimentSlackFields(fb Feedback) []slackBlock {
	var fields []slackBlock
	if fb.Experiment.ProductArea != "" {
		fields = append(fields, field("Product area", productAreaName(fb.Experiment.ProductArea)))
	}
	if fb.Experiment.AlternativeChosen != "" {
		// Agent-written, so shown as code: it cannot pass for formatted text.
		fields = append(fields, field("Alternative", codeSpan(fb.Experiment.AlternativeChosen)))
	}
	return fields
}

func experimentCategoryHeading(c Category) (string, bool) {
	if c == CategoryProductFit {
		return ":compass:  Product fit", true
	}
	return "", false
}

func experimentCategoryName(c Category) (string, bool) {
	if c == CategoryProductFit {
		return "Product fit", true
	}
	return "", false
}

func productAreaName(a ProductArea) string {
	switch a {
	case ProductAreaWorkflows:
		return "Workflows"
	case ProductAreaServices:
		return "Services"
	case ProductAreaDatabases:
		return "Databases"
	case ProductAreaBlueprints:
		return "Blueprints"
	case ProductAreaLogsMetrics:
		return "Logs & metrics"
	case ProductAreaMCPServer:
		return "MCP server"
	case ProductAreaOther:
		return "Other"
	default:
		return escapeMrkdwn(string(a))
	}
}
