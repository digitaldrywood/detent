package runner

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/runner/internal/runobserve"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type sessionProgressSnapshot struct {
	LocalProgress        *workspace.LocalProgress
	DiffStats            DiffStats
	HeadSHA              string
	WorkspaceFingerprint string
	WorkpadFingerprint   string
	UnpushedCommits      int
}

func (s sessionProgressSnapshot) fingerprint() string {
	return strings.Join([]string{
		strings.TrimSpace(s.WorkspaceFingerprint),
		strings.TrimSpace(s.WorkpadFingerprint),
		strconv.Itoa(s.DiffStats.FilesChanged),
		strconv.Itoa(s.DiffStats.AddedLines),
		strconv.Itoa(s.DiffStats.RemovedLines),
		strconv.Itoa(s.UnpushedCommits),
	}, "\x00")
}

func (r *Runner) sessionProgressSnapshot(
	ctx context.Context,
	backend workspace.Backend,
	info workspace.Info,
	issue workspace.Issue,
	external SessionProgressProbe,
) (sessionProgressSnapshot, error) {
	snapshot := sessionProgressSnapshot{}
	var workspaceErr error
	if provider, ok := backend.(workspace.RecoveryStateProvider); ok {
		recovery, err := provider.RecoveryState(ctx, info, issue)
		if err != nil {
			workspaceErr = err
		} else {
			snapshot.DiffStats = runobserve.DiffStatsFromWorkspace(recovery.DiffStat)
			snapshot.DiffStats.ApplyRecoveryState(&recovery)
			snapshot.HeadSHA = strings.TrimSpace(recovery.HeadSHA)
			snapshot.WorkspaceFingerprint = strings.TrimSpace(recovery.WorkspaceFingerprint)
			snapshot.UnpushedCommits = recovery.UnpushedCommits
		}
	} else {
		stat, err := backend.DiffStat(ctx, info, issue)
		if err != nil {
			workspaceErr = err
		} else {
			snapshot.DiffStats = runobserve.DiffStatsFromWorkspace(stat)
			snapshot.WorkspaceFingerprint = strings.TrimSpace(stat.Fingerprint)
		}
	}
	var externalErr error
	if provider, ok := backend.(workspace.LocalProgressProvider); ok {
		local, err := provider.LocalProgress(ctx, info, issue)
		if err != nil {
			workspaceErr = errors.Join(workspaceErr, err)
		} else {
			snapshot.LocalProgress = &local
		}
	}
	if external != nil {
		snapshot.WorkpadFingerprint, externalErr = external(ctx)
		snapshot.WorkpadFingerprint = strings.TrimSpace(snapshot.WorkpadFingerprint)
	}
	if workspaceErr != nil || externalErr != nil {
		return snapshot, errors.Join(workspaceErr, externalErr)
	}
	return snapshot, nil
}
