package project

import (
	"context"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/store"
)

func InitializeIssueLane(ctx context.Context, projectID string, _ workflowconfig.Config, tracker connector.Connector, ledger store.LaneLedgerStore, metrics orchestrator.WorkflowMetricsRecorder, issue connector.Issue, target string) error {
	return orchestrator.InitializeIssueLane(ctx, orchestrator.Config{Project: scheduler.ProjectCandidate{ID: projectID}}, orchestrator.Dependencies{Connector: tracker, LaneLedger: ledger, WorkflowMetrics: metrics}, issue, target)
}
