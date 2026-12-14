package projectops

import (
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

type ActionRunRecord struct {
	ID             string
	ActionID       string
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	WorkspaceID    string
	Command        string
	Status         string
	ExitCode       *int
	Reason         string
	StartedAt      *time.Time
	FinishedAt     *time.Time
	Output         string
	OutputBytes    int64
	OutputArtifact string
	Truncated      bool
	CreatedBy      string
	ClaimedBy      string
	Revision       int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (r ActionRunRecord) Resource() workspacesession.Run {
	return workspacesession.Run{
		ID: r.ID, ActionID: r.ActionID, WorkspaceID: r.WorkspaceID, Command: r.Command,
		Status: r.Status, ExitCode: r.ExitCode, Reason: r.Reason, StartedAt: r.StartedAt,
		FinishedAt: r.FinishedAt, OutputArtifact: r.OutputArtifact, OutputBytes: r.OutputBytes,
		Truncated: r.Truncated, CreatedBy: r.CreatedBy, Revision: r.Revision,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func actionRunOutputPath(r ActionRunRecord) string {
	if r.OutputBytes <= 0 {
		return ""
	}
	return "/api/v2/organizations/" + string(r.OrganizationID) + "/projects/" + string(r.ProjectID) +
		"/actions/" + r.ActionID + "/runs/" + r.ID + "/output"
}

const ActionRunSweepBatch = 500
const ActionRunDispatchBatch = 20
