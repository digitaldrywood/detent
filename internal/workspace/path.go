package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
	"github.com/digitaldrywood/detent/internal/workspace/scratch"
)

type pathLeaseRegistry = scratch.LeaseRegistry

var executionUses = &scratch.ExecutionUses

const workerScratchBaseName = workpath.WorkerScratchBaseName

func WorkerScratchRoot(path string) string { return workpath.WorkerScratchRoot(path) }
func workerScratchRoots(path string) []string {
	roots := workpath.WorkerScratchRoots(path)
	if base, err := ExistingExecutionScratchRoot(); err == nil && base != "" {
		roots = append(roots, validationScratchRoot(base, path))
	}
	return roots
}

func validationScratchRoot(base, workspacePath string) string {
	return filepath.Join(workerScratchGroupIn(base, filepath.Dir(workspacePath)), filepath.Base(workspacePath))
}

func workerScratchParent(workspacePath, scratchPath string) (string, bool) {
	if parent, ok := workpath.WorkerScratchParent(workspacePath, scratchPath); ok {
		return parent, true
	}
	if base, err := ExistingExecutionScratchRoot(); err == nil && base != "" {
		if root := validationScratchRoot(base, workspacePath); pathWithin(root, scratchPath) && root != filepath.Clean(scratchPath) {
			return root, true
		}
	}
	return "", false
}
func workerScratchGroup(path string) string             { return workpath.WorkerScratchGroup(path) }
func workerScratchGroupIn(base, path string) string     { return workpath.WorkerScratchGroupIn(base, path) }
func workerScratchBase() string                         { return workpath.WorkerScratchBase() }
func sharedWorkerScratchBase() string                   { return workpath.SharedWorkerScratchBase() }
func bestEffortCanonicalPath(path string) string        { return workpath.BestEffortCanonicalPath(path) }
func canonicalExistingPath(path string) (string, error) { return workpath.CanonicalExistingPath(path) }
func expandPath(path string) (string, error)            { return workpath.ExpandPath(path) }
func pathWithin(root, path string) bool                 { return workpath.PathWithin(root, path) }

func ensurePrivateDirectories(base, path string) error {
	return workpath.EnsurePrivateDirectories(base, path)
}

func pathExists(path string) (bool, bool, error) { return workpath.PathExists(path) }
func dirIsEmpty(path string) (bool, error)       { return workpath.DirIsEmpty(path) }

type AttemptWorkspace struct {
	Organization string
	Project      string
	Attempt      string
}

func (a AttemptWorkspace) Key() string {
	return workpath.AttemptKey(a.Organization, a.Project, a.Attempt)
}

func workspaceIssueKey(issue Issue) string {
	key := issueKey(issue)
	if attempt := issue.AttemptWorkspace.Key(); attempt != "" {
		return attempt + "--" + key
	}
	return key
}

func (a AttemptWorkspace) permitsCheckout(key string) bool {
	owner, _ := splitCheckoutIssueKey(key)
	return owner == "" || owner == a.Key()
}

func (a AttemptWorkspace) PrepareScratch(root string) (string, error) {
	parent, err := a.executionScratch(root)
	if err != nil {
		return "", err
	}
	if err := ensurePrivateDirectories(root, parent); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "worker-")
}

func (a AttemptWorkspace) AcquireScratch(ctx context.Context, root string) (string, func(), error) {
	parent, err := a.executionScratch(root)
	if err != nil {
		return "", nil, err
	}
	leasePath := filepath.Join(bestEffortCanonicalPath(root), filepath.Base(parent))
	release, err := executionUses.Use(ctx, leasePath)
	if err != nil {
		return "", nil, err
	}
	if err := ensurePrivateDirectories(root, parent); err != nil {
		release()
		return "", nil, err
	}
	scratch, err := os.MkdirTemp(parent, "worker-")
	if err != nil {
		release()
		return "", nil, err
	}
	return scratch, release, nil
}

func (a AttemptWorkspace) RetireReleasedScratch(ctx context.Context, root string) (bool, error) {
	return a.retireReleasedScratch(ctx, root, nil)
}

func (a AttemptWorkspace) RetireReleasedScratchBatch(ctx context.Context, root string, reclaimer *toolcache.ReleasedScratchReclaimer) (bool, error) {
	return a.retireReleasedScratch(ctx, root, reclaimer)
}

func (a AttemptWorkspace) retireReleasedScratch(ctx context.Context, root string, reclaimer *toolcache.ReleasedScratchReclaimer) (bool, error) {
	return scratch.RetireReleased(ctx, scratch.RetireOptions{
		Root:                 root,
		AttemptID:            a.Attempt,
		ExecutionScratchPath: a.executionScratch,
		Canonicalize:         canonicalExistingPath,
		ValidatePath:         validateWorkspacePath,
		ScanProcesses: func(ctx context.Context, path string) ([]int, error) {
			return scanOwnedWorkspaceProcessIDs(ctx, path, workspaceProcessIDs)
		},
		DetachVolumes:  detachScratchVolumes,
		Reclaimer:      reclaimer,
		Remediation:    workspaceRemovalRemediation,
		ReclaimTimeout: failedWorkspacePreservationTimeout,
	})
}

func (a AttemptWorkspace) executionScratch(root string) (string, error) {
	key := a.Key()
	if key == "" {
		return "", errors.New("worker scratch requires an organization, project and attempt")
	}
	return filepath.Join(root, key+"-execution"), nil
}

func (a AttemptWorkspace) RemoveEmptyExecutionScratch(root string) error {
	path, err := a.executionScratch(root)
	if err != nil {
		return err
	}
	release, ok := executionUses.TryCleanup(path)
	if !ok {
		return nil
	}
	defer release()
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

type attemptWorkspaceContextKey struct{}

func AttemptWorkspaceFromContext(ctx context.Context) AttemptWorkspace {
	if ctx != nil {
		if attempt, ok := ctx.Value(attemptWorkspaceContextKey{}).(AttemptWorkspace); ok {
			return attempt
		}
	}
	return AttemptWorkspace{}
}

func splitCheckoutIssueKey(key string) (string, string) {
	return workpath.SplitCheckoutIssueKey(key)
}
