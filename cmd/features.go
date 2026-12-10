package cmd

import (
	"crypto/x509"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/render-oss/render-mcp-server/pkg/feedback"
	"github.com/render-oss/render-mcp-server/pkg/logging"
	"github.com/render-oss/render-mcp-server/pkg/postgres"
	"github.com/render-oss/render-mcp-server/pkg/service"
	"github.com/render-oss/render-mcp-server/pkg/workflow"
)

const featuresEnabledEnv = "FEATURES_ENABLED"

// Features listed here are off unless named in FEATURES_ENABLED.
const (
	featureDurability21      = "durability-2.1"
	featureServiceSuspend    = "service-suspend"
	featureResourceWorkspace = "resource-workspace"
	featureWorkflowsFeedback = "workflows-feedback"
)

var knownFeatures = []string{featureDurability21, featureServiceSuspend, featureResourceWorkspace, featureWorkflowsFeedback}

// warnedUnknownFeatures holds the unknown names already logged, so each is
// logged once even though enabledFeatures runs once per feature group.
var warnedUnknownFeatures sync.Map

// enabledFeatures reads the comma-separated FEATURES_ENABLED list. An unknown
// name is logged as a warning and ignored, so FEATURES_ENABLED never stops
// startup. This lets a deployment keep the name of a flag that has been
// removed, such as sole-workspace, until its config is cleaned up.
func enabledFeatures() map[string]bool {
	enabled := map[string]bool{}
	for _, name := range strings.Split(os.Getenv(featuresEnabledEnv), ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if !slices.Contains(knownFeatures, name) {
			if _, warned := warnedUnknownFeatures.LoadOrStore(name, true); !warned {
				logging.Warn("unknown feature, ignored",
					logging.OneOffField("env", featuresEnabledEnv),
					logging.OneOffField("feature", name),
					logging.OneOffField("known_features", knownFeatures),
				)
			}
			continue
		}
		enabled[name] = true
	}
	return enabled
}

func resourceWorkspaceEnabled() bool {
	enabled := enabledFeatures()[featureResourceWorkspace]
	logging.Info("Resource workspace inference", logging.OneOffField("enabled", enabled))
	return enabled
}

// serviceOptions gates suspend_service and resume_service, the first tools
// that take a running service offline.
func serviceOptions() service.Options {
	opts := service.Options{SuspendResume: enabledFeatures()[featureServiceSuspend]}
	logging.Info("Service suspend and resume tools", logging.OneOffField("enabled", opts.SuspendResume))
	return opts
}

func workflowOptions() workflow.Options {
	opts := workflow.Options{Durability21: enabledFeatures()[featureDurability21]}
	logging.Info("Workflows Durability 2.1", logging.OneOffField("enabled", opts.Durability21))
	return opts
}

func feedbackOptions() feedback.Options {
	opts := feedback.Options{WorkflowsProductFit: enabledFeatures()[featureWorkflowsFeedback]}
	logging.Info("Workflows product-fit feedback experiment", logging.OneOffField("enabled", opts.WorkflowsProductFit))
	return opts
}

// postgresEgress reads MCP_EGRESS_IPS and stops startup on a value it can't use.
func postgresEgress() postgres.Egress {
	egress, err := postgres.EgressFromEnv()
	if err != nil {
		logging.WithError(err).Fatal("Postgres egress configuration")
	}
	logging.Info("Postgres egress IP addresses", logging.OneOffField("addresses", egress.String()))
	return egress
}

// postgresRoots loads the system's root certificates, which query_render_postgres verifies database servers against, and stops startup if loading fails.
func postgresRoots() *x509.CertPool {
	roots, err := x509.SystemCertPool()
	if err != nil {
		logging.WithError(err).Fatal("System root certificates")
	}
	return roots
}
