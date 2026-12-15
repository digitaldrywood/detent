package workspace

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/retention"
)

const (
	CheckoutStagingPrefix       = retention.CheckoutStagingPrefix
	CheckoutIdentityFile        = retention.CheckoutIdentityFile
	maxAttemptRetentionScans    = retention.MaxAttemptRetentionScans
	retentionFailureBaseBackoff = retention.FailureBaseBackoff
	quarantineTimestampFormat   = retention.QuarantineTimestampFormat
)

type (
	RemovalTotal             = retention.RemovalTotal
	RetentionTotals          = retention.RetentionTotals
	ProjectCheckoutRetention = retention.ProjectCheckoutRetention
	CheckoutIdentity         = retention.CheckoutIdentity
	CheckoutRemovalEntry     = retention.CheckoutRemovalEntry
	CheckoutRemovalManifest  = retention.CheckoutRemovalManifest
)

// RetentionRequest supplies authoritative tracker and process ownership evidence.
// Missing or failed evidence never authorizes deleting a workspace or scratch.
type RetentionRequest struct {
	Now              time.Time
	Organization     string
	Project          string
	Active           []Issue
	ActivePaths      []string
	Completed        func(context.Context, []Issue) (map[string]time.Time, error)
	ScratchState     func(context.Context, string) (registered, terminal bool, err error)
	ProjectCheckouts *ProjectCheckoutRetention
}

type RetentionSweeper interface {
	SweepRetention(context.Context, RetentionRequest) (RetentionTotals, error)
}

func TrackActiveCheckoutPath(paths ...string) func() {
	return retention.TrackActiveCheckoutPath(paths...)
}

func CheckoutPayloadIdentity(path string) string {
	return retention.CheckoutPayloadIdentity(path)
}

func WriteCheckoutStagingIdentity(stagingDir, workdir, projectID, repository string) error {
	return retention.WriteCheckoutStagingIdentity(stagingDir, workdir, projectID, repository)
}

func WriteCheckoutStagingIdentityForPayload(stagingDir, workdir, projectID, repository, payloadIdentity string) error {
	return retention.WriteCheckoutStagingIdentityForPayload(stagingDir, workdir, projectID, repository, payloadIdentity)
}

func WriteCheckoutStagingIdentityForWrapper(stagingDir, expectedStagingID, workdir, projectID, repository, payloadIdentity string) error {
	return retention.WriteCheckoutStagingIdentityForWrapper(stagingDir, expectedStagingID, workdir, projectID, repository, payloadIdentity)
}

func WriteCheckoutIdentity(ctx context.Context, checkoutDir, workdir, projectID, repository string) error {
	return retention.WriteCheckoutIdentity(ctx, checkoutDir, workdir, projectID, repository)
}

func WriteCheckoutIdentityForPayload(ctx context.Context, checkoutDir, workdir, projectID, repository, expectedPayloadID string) error {
	return retention.WriteCheckoutIdentityForPayload(ctx, checkoutDir, workdir, projectID, repository, expectedPayloadID)
}

func CleanupCheckoutStaging(stagingDir, expectedPayloadID string) error {
	return retention.CleanupCheckoutStaging(stagingDir, expectedPayloadID)
}

func CleanupCheckoutStagingWithIdentity(stagingDir, expectedStagingID, expectedPayloadID string) error {
	return retention.CleanupCheckoutStagingWithIdentity(stagingDir, expectedStagingID, expectedPayloadID)
}

func SweepProjectCheckouts(ctx context.Context, request RetentionRequest, logger *slog.Logger) (RetentionTotals, error) {
	return retention.SweepProjectCheckouts(
		ctx,
		retention.Request{
			Now:              request.Now,
			ProjectCheckouts: request.ProjectCheckouts,
		},
		func(scanCtx context.Context, path string) ([]int, error) {
			return scanOwnedWorkspaceProcessIDs(scanCtx, path, workspaceProcessIDs)
		},
		AcquireSourceCommonDirLock,
		logger,
	)
}

func checkoutRootIdentity(root *os.Root, rel string) string {
	return retention.CheckoutRootIdentity(root, rel)
}

func retentionFailureBackoff(failures int) time.Duration {
	return retention.FailureBackoff(failures)
}

func removeRetentionPath(root *os.Root, path string, total *RemovalTotal) error {
	return retention.RemovePath(root, path, total)
}

func sweepHookLogs(root *os.Root, now time.Time, total *RemovalTotal) error {
	return retention.SweepHookLogs(root, now, total)
}

func cleanupRetentionScratchVolumes(ctx context.Context, root *os.Root, relPath, fullPath string) error {
	return retention.CleanupScratchVolumes(ctx, root, relPath, fullPath, CleanupScratchVolumes)
}

func (l *LocalGit) closeRetentionRoot(root *os.Root) {
	retention.CloseRoot(l.logger, root)
}

func retentionRequestFromWorkspace(request RetentionRequest) retention.Request {
	active := make([]retention.Issue, len(request.Active))
	for i, issue := range request.Active {
		active[i] = retention.Issue{
			ProjectID:    issue.ProjectID,
			ID:           issue.ID,
			Identifier:   issue.Identifier,
			Key:          issueKey(issue),
			LegacyKey:    legacyIssueKey(issue),
			AttemptScope: issue.AttemptWorkspace.Key(),
			CleanupInUse: issue.CleanupInUse,
		}
	}
	var completed func(context.Context, []retention.Issue) (map[string]time.Time, error)
	if request.Completed != nil {
		completed = func(ctx context.Context, issues []retention.Issue) (map[string]time.Time, error) {
			wsIssues := make([]Issue, len(issues))
			for i, issue := range issues {
				wsIssues[i] = Issue{ProjectID: issue.ProjectID, ID: issue.ID, Identifier: issue.Identifier}
			}
			return request.Completed(ctx, wsIssues)
		}
	}
	return retention.Request{
		Now:              request.Now,
		Organization:     request.Organization,
		Project:          request.Project,
		Active:           active,
		ActivePaths:      request.ActivePaths,
		Completed:        completed,
		ScratchState:     request.ScratchState,
		ProjectCheckouts: request.ProjectCheckouts,
	}
}

func (l *LocalGit) retentionHost(request RetentionRequest) *retention.Host {
	return &retention.Host{
		Root:                        l.root,
		SourceRoot:                  l.sourceRoot,
		Logger:                      l.logger,
		Cursors:                     &l.retentionCursors,
		WorkerScratchRelativePath:   workerScratchRelativePath,
		AcquireSourceOperation:      l.acquireSourceOperation,
		AcquireSourceCommonDirLock:  AcquireSourceCommonDirLock,
		TryAcquireWorktreeOperation: tryAcquireWorktreeOperation,
		TryCleanupUse:               l.uses.TryCleanup,
		TryCleanupExecutionUse:      executionUses.TryCleanup,
		TryCleanupOpenSession:       openSessions.TryCleanup,
		StopUse:                     l.uses.Stop,
		SetSetupFailed:              l.uses.SetSetupFailed,
		ClearWorkspaceSetupPending:  hookproc.ClearWorkspaceSetupPending,
		SessionHeld:                 sessionHeld,
		ScanOwnedWorkspaceProcessIDs: func(ctx context.Context, path string) ([]int, error) {
			return scanOwnedWorkspaceProcessIDs(ctx, path, l.scanWorkspacePaths)
		},
		CleanupBatchExhausted:         cleanupBatchExhausted,
		TakeCleanupSlot:               takeCleanupSlot,
		ReadOwnershipRecord:           l.readOwnershipRecord,
		ValidOwnershipRecord:          l.validOwnershipRecord,
		WriteOwnershipRecord:          l.writeOwnershipRecord,
		RemoveOwnershipRecord:         l.removeOwnershipRecord,
		RecordRetentionFailure:        l.recordRetentionFailure,
		CleanupOwnershipRecorded:      l.cleanupOwnershipRecorded,
		CleanupOwnershipRecordRelPath: cleanupOwnershipRecordRelativePath,
		RequiresAttemptOwner:          requiresAttemptOwner,
		NativeOwnershipActive: func(record cleanupOwnershipRecord) bool {
			return nativeOwnershipActive(record, request.Active)
		},
		MatchesNativeWorkspaceKey:         nativeWorkspaceKeyPattern.MatchString,
		SplitCheckoutIssueKey:             splitCheckoutIssueKey,
		IsLandingWorkspacePath:            isLandingWorkspacePath,
		IsGitWorkspace:                    l.isGitWorkspace,
		IsSourceWorktree:                  l.isSourceWorktree,
		RunGit:                            l.runGit,
		ReadGitAt:                         readGitAt,
		GitCommonDir:                      gitCommonDir,
		RemediateWorkspacePathPermissions: remediateWorkspacePathPermissions,
		WrapWorkspaceRemovalError: func(path string, err error) error {
			return &workspaceRemovalError{
				path:        path,
				remediation: workspaceRemovalRemediation,
				err:         err,
			}
		},
		RemoveLandingWorktree: l.removeLandingWorktree,
		PreserveLandingRecord: preserveLandingRecord,
		MaintainSourceRepo:    l.maintainSourceRepo,
		PruneOrphanedExecutionScratch: func(ctx context.Context, now time.Time, total *RemovalTotal) error {
			pruneReq := request
			pruneReq.Now = now
			return l.pruneOrphanedExecutionScratch(ctx, pruneReq, total)
		},
		CleanupScratchVolumes:        CleanupScratchVolumes,
		ExistingExecutionScratchRoot: ExistingExecutionScratchRoot,
		EnsurePrivateDirectories:     ensurePrivateDirectories,
		WorkerScratchBase:            workerScratchBase,
		SharedWorkerScratchBase:      sharedWorkerScratchBase,
		WorkerScratchRoots:           workerScratchRoots,
		WorkerScratchGroupIn:         workerScratchGroupIn,
		PathWithin:                   pathWithin,
		BestEffortCanonicalPath:      bestEffortCanonicalPath,
	}
}

func (l *LocalGit) SweepRetention(ctx context.Context, request RetentionRequest) (RetentionTotals, error) {
	return l.retentionHost(request).SweepRetention(ctx, retentionRequestFromWorkspace(request))
}

func (l *LocalGit) sweepScratchParents(ctx context.Context, root *os.Root, base string, parents []string, request RetentionRequest, total *RemovalTotal) error {
	return l.retentionHost(request).SweepScratchParents(ctx, root, base, parents, retentionRequestFromWorkspace(request), total)
}
