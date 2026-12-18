package hubserver

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/operatorcommands"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type nativeBoardCounts = operatorcommands.NativeBoardCounts
type nativeBoardResult = operatorcommands.NativeBoardResult

func (s *Service) executeBoardRead(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	deps := operatorcommands.BoardDeps{
		Now: s.config.Clock, ReadProject: s.ReadProjectRecord, ReadIssues: s.readIssues,
		NativeProject: func(ctx context.Context, record projectstore.Record) (tracker.NativeProject, error) {
			return s.projectRecordNativeToleratingMissingSettings(ctx, record)
		},
		ListProjects: func(ctx context.Context, scope hubscope.NativeScope, limit int) ([]projectstore.Record, bool, error) {
			return s.operatorProjectRecords(ctx, scope, operatortool.ProjectReadRequest{Limit: limit})
		},
	}
	return deps.Read(ctx, call)
}
