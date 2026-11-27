package workspace

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
	"github.com/digitaldrywood/detent/internal/workspace/phasegit"
	"github.com/digitaldrywood/detent/internal/workspace/rebase"
)

const (
	KindLocalGit   = "local_git"
	KindFilesystem = "filesystem"
)

const defaultHookTimeout = time.Minute
const failedWorkspacePreservationTimeout = time.Minute

const workerScratchRelativePath = workpath.LegacyScratchRelativePath

const quarantineTimestampFormat = "20060102T150405.000000000Z"
const quarantineAccumulationWarningThreshold = 5

var (
	ErrHookFailed         = errors.New("workspace hook failed")
	ErrMissingWorkspace   = model.ErrMissingWorkspace
	ErrUnsafePath         = workpath.ErrUnsafePath
	ErrUnsupportedBackend = errors.New("unsupported workspace backend")
	ErrWorktreeInvariant  = errors.New("workspace worktree invariant failed")
)

var nativeIdentifierPattern = regexp.MustCompile(`^(prj_[a-z0-9]+)#[1-9][0-9]*$`)

var unsafeKeyPattern = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// autoBranchPrefix is the namespace every branch this backend creates lives
// in, and the only namespace cleanup ever deletes a branch from.
const autoBranchPrefix = "detent/"

// workspaceSessionBranchPrefix names the auto-branch of a workspace session
// worktree (`worktree: "fresh"`). Such a worktree serves a
// read-only checkout of a `head_sha` somebody asked to look at; it produces no
// commits of its own, so cleanup removes its branch rather than retaining it
// the way it retains an attempt's branch. Keys never contain "/"
// (unsafeKeyPattern), so this namespace cannot collide with an attempt branch.
const workspaceSessionBranchPrefix = autoBranchPrefix + "workspace/"

func workspaceSessionBranchName(key string) string {
	return workspaceSessionBranchPrefix + strings.ToLower(key)
}

// sessionOwned reports whether a worktree belongs to a workspace session. The
// caller's own issue says so for a session it is closing; otherwise the only
// evidence is the branch this backend derives from the worktree's key, which
// an ordinary issue on an explicit detent/workspace/ branch never matches.
func sessionOwned(info Info, issue Issue) bool {
	if issue.WorkspaceSession {
		return true
	}
	key := strings.TrimSpace(info.Key)
	return key != "" && strings.TrimSpace(info.Branch) == workspaceSessionBranchName(key)
}

var sourceOperationLocks = struct {
	sync.Mutex
	bySource map[string]*sourceOperationLock
}{bySource: make(map[string]*sourceOperationLock)}

type sourceOperationLock struct {
	permit chan struct{}
}

type Backend interface {
	Create(context.Context, Issue) (Info, error)
	Cleanup(context.Context, string) error
	BeforeRun(context.Context, Info, Issue) error
	AfterRun(context.Context, Info, Issue)
	DiffStat(context.Context, Info, Issue) (DiffStat, error)
}

type RecoveryStateProvider interface {
	RecoveryState(context.Context, Info, Issue) (RecoveryState, error)
}

type DeliverableStateProvider interface {
	DeliverableState(context.Context, Info, Issue) (DeliverableState, error)
}

type ArtifactEvidenceProvider interface {
	ArtifactEvidence(context.Context, Info, Issue) (ArtifactEvidence, error)
}

type BranchHoldProvider interface {
	BranchHold(context.Context, Issue) (BranchHold, bool, error)
}

type BranchHold struct {
	Branch string
	Path   string
}

type IssueRecoveryStateProvider interface {
	IssueRecoveryState(context.Context, Issue) (RecoveryState, error)
}

type RecoveryState struct {
	DiffStat                       DiffStat
	BaseFingerprint                string
	HeadSHA                        string
	WorkspaceFingerprint           string
	UnpushedCommits                int
	UnpushedCommitRefs             []string
	TrackedPaths                   []string
	UntrackedPaths                 []string
	CommitsNotInPullRequest        []string
	PullRequestComparisonAvailable bool
	RebaseInProgress               bool
}

type ArtifactEvidence struct {
	Available   bool
	Files       int
	Fingerprint string
}

type DeliverableState = model.DeliverableState

type ReworkPreparer interface {
	PrepareRework(context.Context, Info, Issue, MergePrepareOptions, func(context.Context) error) (MergePrepareResult, error)
	VerifyReworkRecovery(context.Context, Info, Issue, string, string, RecoveryState) (bool, error)
}

type NativeWorkFinalizer interface {
	FinalizeNativeWork(context.Context, Info, Issue, func(context.Context) error) (string, error)
}

type MergePreparer interface {
	PrepareMerge(context.Context, Info, Issue, MergePrepareOptions) (MergePrepareResult, error)
}

type MergePrepareOptions struct {
	IssueDescription string
	LandingMode      string
	VerifyResolution bool
	// ValidateHead runs ValidationCommand on a cleanly rebased head before it
	// is pushed. A resolved merge always runs it.
	ValidateHead       bool
	ValidationCommand  string
	ExpectedRemoteHead string
	Remote             string
	TargetBranch       string
}

type MergePrepareResult struct {
	TargetCommitSubjects []string
	Findings             []string
	ConflictPaths        []string
	BaseSHA              string
	HeadSHA              string
	Status               MergePrepareStatus
	DiffStat             DiffStat
	Message              string
	HeadChanged          bool
	// Validated reports that ValidationCommand passed on exactly HeadSHA.
	Validated bool
}

type MergePrepareStatus string

const (
	MergePrepareStatusClean    MergePrepareStatus = "clean"
	MergePrepareStatusConflict MergePrepareStatus = "conflict"
	MergePrepareStatusDirty    MergePrepareStatus = "dirty"
)

type CleanupResult struct {
	Path      string
	Worktrees int
	Branches  int
	Processes int
}

type IssueCleaner interface {
	CleanupIssue(context.Context, Issue) (CleanupResult, error)
}

type CleanupFailure struct {
	Path  string
	Error string
}

type ReconcileResult struct {
	Removed           int
	ActiveSkipped     int
	PreservedSkipped  int
	RegisteredSkipped int
	UnownedSkipped    int
	CompletedPaths    []string
	Failures          []CleanupFailure
}

type ResidualReconciler interface {
	ReconcileResiduals(context.Context, []Issue) (ReconcileResult, error)
}

type Issue struct {
	AttemptWorkspace           AttemptWorkspace
	RecoveryAttemptWorkspace   AttemptWorkspace
	LocalCheckpoint            *tracker.NativeCheckpoint
	cleanupScope               string
	preparedValidationPath     string
	hookOwner                  *hookproc.Owner
	CleanupInUse               bool
	cleanupPublishedReviewHead string

	IsolateReviewCommands   bool
	ReviewVersionID         string
	ReleaseDelivery         *tracker.ReleaseDelivery
	Source                  *ChangeSource
	Checkpoint              *CheckpointRef
	RetainedCheckpoint      *CheckpointRef
	RequireCheckpoint       bool
	RetainedLanding         bool
	finalizationBranch      string
	PhaseSource             *tracker.NativePhaseReceipt
	VerifyPhaseBranch       bool
	RetainPhaseCheckout     bool
	PublishedChangeHeadSHA  string
	PinStartHead            bool
	Landing                 *LandOptions
	NoChangeNeeded          bool
	NativeRework            bool
	FreshCheckout           bool
	ProjectID               string
	ID                      string
	Identifier              string
	Terminal                bool
	LandedHeadSHA           string
	CleanupDeliveredHeadSHA string
	BranchName              string
	BaseRef                 string
	ProgressBaseRef         string
	PullRequestHeadSHA      string
	PublicationRepository   string
	ExpectedPhaseRemoteHead string
	PullRequestRepository   string
	PullRequestNumber       int
	PullRequestBranch       string
	// WorkspaceSession marks a workspace session checkout
	// (`worktree: "fresh"`): a worktree opened so a person can look at a
	// commit, not one an attempt commits into. It takes its own branch
	// namespace so cleanup can tell the two apart.
	WorkspaceSession bool
}

type Hooks struct {
	Shell             string
	AfterCreate       string
	BeforeRun         string
	AfterRun          string
	BeforeRemove      string
	Timeout           time.Duration
	StripGitHubTokens bool
}

type LocalGitOptions struct {
	ProcessSource  ProcessSource
	CommitIdentity CommitIdentity
	Root           string
	SourceRoot     string
	OutputRoot     string
	AutoBranch     bool
	Hooks          Hooks
	Logger         *slog.Logger
}

type LocalGit struct {
	cleanupInventory *cleanupInventoryScanner

	commits               commitPolicy
	uses                  *workspaceUses
	root                  string
	sourceRoot            string
	autoBranch            bool
	hooks                 Hooks
	logger                *slog.Logger
	createMu              *sync.Mutex
	removeOwnedPath       func(string, string) error
	scanWorkspacePaths    workspaceProcessScanner
	retentionCursorMu     sync.Mutex
	attemptCheckoutCursor string
	attemptExecCursor     string
}

type PathError = workpath.PathError

type HookError struct {
	Hook     string
	Command  string
	Dir      string
	ExitCode int
	LogPath  string
	Output   string
	Err      error
}

func (e *HookError) Error() string {
	return fmt.Sprintf("%s: %s (exit status %d)", ErrHookFailed, e.Hook, e.ExitCode)
}

func (e *HookError) Unwrap() error {
	if e.Err != nil {
		return e.Err
	}
	return ErrHookFailed
}

func (e *HookError) Is(target error) bool {
	return target == ErrHookFailed
}

type workspaceRemovalError struct {
	path        string
	remediation string
	err         error
}

type worktreeCreationError struct {
	err error
}

type BranchHeldError struct {
	Branch string
	Path   string
}

func (e *BranchHeldError) Error() string {
	if e == nil {
		return "branch held by another worktree"
	}
	return fmt.Sprintf("branch %q is held by worktree at %q", e.Branch, e.Path)
}

func (e *worktreeCreationError) Error() string {
	return e.err.Error()
}

func (e *worktreeCreationError) Unwrap() error {
	return e.err
}

func (e *workspaceRemovalError) Error() string {
	return fmt.Sprintf("remove workspace path %q: %v; remediation: %s", e.path, e.err, e.remediation)
}

func (e *workspaceRemovalError) Unwrap() error {
	return e.err
}

func (e *workspaceRemovalError) WorkspacePath() string {
	return e.path
}

func (e *workspaceRemovalError) Remediation() string {
	return e.remediation
}

func IsMissingWorkspaceError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrMissingWorkspace) {
		return true
	}

	var commandErr *CommandError
	if !errors.As(err, &commandErr) {
		return false
	}
	output := strings.ToLower(commandErr.Output)
	return strings.Contains(output, "cannot change to") && strings.Contains(output, "no such file or directory")
}

func NewBackend(kind string, opts LocalGitOptions) (Backend, error) {
	return NewBackendContext(context.Background(), kind, opts)
}

func NewBackendContext(ctx context.Context, kind string, opts LocalGitOptions) (Backend, error) {
	return newBackendContext(ctx, kind, opts, nil)
}

func newBackendContext(ctx context.Context, kind string, opts LocalGitOptions, policy *commitPolicy) (Backend, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case KindLocalGit:
		return newLocalGitContext(ctx, opts, policy)
	case KindFilesystem:
		return NewFilesystem(FilesystemOptions{
			Root:       opts.Root,
			SourceRoot: opts.SourceRoot,
			OutputRoot: opts.OutputRoot,
			Hooks:      opts.Hooks,
			Logger:     opts.Logger,
		})
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedBackend, kind)
	}
}

func ReconfigureBackend(current Backend, kind string, opts LocalGitOptions) (Backend, error) {
	return ReconfigureBackendContext(context.Background(), current, kind, opts)
}

func ReconfigureBackendContext(ctx context.Context, current Backend, kind string, opts LocalGitOptions) (Backend, error) {
	var policy *commitPolicy
	if previous, ok := current.(*LocalGit); ok {
		policy = &previous.commits
	}
	backend, err := newBackendContext(ctx, kind, opts, policy)
	if err != nil {
		return nil, err
	}
	var uses *workspaceUses
	switch previous := current.(type) {
	case *LocalGit:
		uses = previous.uses
		if next, ok := backend.(*LocalGit); ok {
			next.createMu = previous.createMu
			if next.root == previous.root && next.sourceRoot == previous.sourceRoot {
				next.cleanupInventory = previous.cleanupInventory
			}
		}
	case *Filesystem:
		uses = previous.uses
	}
	if uses != nil {
		switch next := backend.(type) {
		case *LocalGit:
			next.uses = uses
		case *Filesystem:
			next.uses = uses
		}
	}
	return backend, nil
}

func NewLocalGit(opts LocalGitOptions) (*LocalGit, error) {
	return NewLocalGitContext(context.Background(), opts)
}

func NewLocalGitContext(ctx context.Context, opts LocalGitOptions) (*LocalGit, error) {
	return newLocalGitContext(ctx, opts, nil)
}

func newLocalGitContext(ctx context.Context, opts LocalGitOptions, policy *commitPolicy) (*LocalGit, error) {
	root, err := prepareRoot(opts.Root)
	if err != nil {
		return nil, err
	}

	sourceRoot, err := canonicalExistingPath(opts.SourceRoot)
	if err != nil {
		return nil, fmt.Errorf("source root: %w", err)
	}

	hooks := opts.Hooks
	if hooks.Timeout == 0 {
		hooks.Timeout = defaultHookTimeout
	}
	if hooks.Timeout < 0 {
		return nil, errors.New("hooks timeout must be greater than or equal to 0")
	}
	hooks.Shell = commandshell.Normalize(hooks.Shell)

	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	var commits commitPolicy
	if policy != nil {
		commits = *policy
	} else {
		commits, err = probeCommitPolicy(ctx, sourceRoot, opts.CommitIdentity)
		if err != nil {
			return nil, err
		}
	}
	logger.Info("runner commit policy", "identity", commits.Report.Identity, "signing", commits.Report.Signing)
	scan := workspaceProcessIDs
	if opts.ProcessSource != nil {
		scan = workspaceProcessScanner(opts.ProcessSource)
	}
	return &LocalGit{
		uses:               &workspaceUses{},
		cleanupInventory:   &cleanupInventoryScanner{},
		createMu:           &sync.Mutex{},
		commits:            commits,
		root:               root,
		sourceRoot:         sourceRoot,
		autoBranch:         opts.AutoBranch,
		hooks:              hooks,
		logger:             logger,
		removeOwnedPath:    removeWorkspacePath,
		scanWorkspacePaths: scan,
	}, nil
}

func newSourceOperationLock() *sourceOperationLock {
	lock := &sourceOperationLock{permit: make(chan struct{}, 1)}
	lock.permit <- struct{}{}
	return lock
}

func ResolveRetainedRoot(ctx context.Context, sourceRoot, fallback string) (string, error) {
	output, err := runGitAt(ctx, sourceRoot, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", withCommandOutput(err)
	}

	var root string
	for _, entry := range strings.Split(output, "\x00\x00") {
		var workdir, branch string
		for _, field := range strings.Split(entry, "\x00") {
			if value, ok := strings.CutPrefix(field, "worktree "); ok {
				workdir = value
			}
			if value, ok := strings.CutPrefix(field, "branch refs/heads/"); ok {
				branch = value
			}
		}
		if !strings.HasPrefix(branch, autoBranchPrefix) || workdir == "" || filepath.Clean(workdir) == sourceRoot {
			continue
		}
		if filepath.Base(workdir) != strings.TrimPrefix(branch, autoBranchPrefix) {
			continue
		}
		candidate := filepath.Dir(filepath.Clean(workdir))
		if root != "" && root != candidate {
			return "", fmt.Errorf("retained worktrees for %s have different workspace roots", sourceRoot)
		}
		root = candidate
	}
	if root == "" {
		return fallback, nil
	}
	return root, nil
}

func sourceOperationLockFor(sourceRoot string) *sourceOperationLock {
	key := filepath.Clean(sourceRoot)
	sourceOperationLocks.Lock()
	defer sourceOperationLocks.Unlock()
	lock, ok := sourceOperationLocks.bySource[key]
	if !ok {
		lock = newSourceOperationLock()
		sourceOperationLocks.bySource[key] = lock
	}
	return lock
}

func (l *sourceOperationLock) acquire(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.permit:
		return func() {
			l.permit <- struct{}{}
		}, nil
	}
}

func (l *LocalGit) acquireSourceOperation(ctx context.Context) (func(), error) {
	key := l.sourceRoot
	if key != "" {
		commonDir, err := gitCommonDir(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("source git common dir: %w", err)
		}
		key = commonDir
	}
	return sourceOperationLockFor(key).acquire(ctx)
}

type worktreeOperationLock struct {
	permit chan struct{}
	refs   int
}

var worktreeOperationLocks = struct {
	sync.Mutex
	byPath map[string]*worktreeOperationLock
}{byPath: map[string]*worktreeOperationLock{}}

type worktreeOperationHeldKey string

func withHeldWorktreeOperation(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, worktreeOperationHeldKey(worktreeOperationKey(path)), struct{}{})
}

func worktreeOperationHeld(ctx context.Context, path string) bool {
	return ctx != nil && ctx.Value(worktreeOperationHeldKey(worktreeOperationKey(path))) != nil
}

func worktreeOperationKey(path string) string {
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(cleaned)); err == nil {
		return filepath.Join(filepath.Clean(parent), filepath.Base(cleaned))
	}
	return cleaned
}

func acquireWorktreeOperation(ctx context.Context, path string) (func(), error) {
	key := worktreeOperationKey(path)
	worktreeOperationLocks.Lock()
	lock, ok := worktreeOperationLocks.byPath[key]
	if !ok {
		lock = &worktreeOperationLock{permit: make(chan struct{}, 1)}
		lock.permit <- struct{}{}
		worktreeOperationLocks.byPath[key] = lock
	}
	lock.refs++
	worktreeOperationLocks.Unlock()

	releaseRef := func() {
		worktreeOperationLocks.Lock()
		lock.refs--
		if lock.refs == 0 && worktreeOperationLocks.byPath[key] == lock {
			delete(worktreeOperationLocks.byPath, key)
		}
		worktreeOperationLocks.Unlock()
	}

	select {
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	case <-lock.permit:
		var once sync.Once
		return func() {
			once.Do(func() {
				lock.permit <- struct{}{}
				releaseRef()
			})
		}, nil
	}
}

func tryAcquireWorktreeOperation(path string) (func(), bool) {
	key := worktreeOperationKey(path)
	worktreeOperationLocks.Lock()
	lock, ok := worktreeOperationLocks.byPath[key]
	if !ok {
		lock = &worktreeOperationLock{permit: make(chan struct{}, 1)}
		lock.permit <- struct{}{}
		worktreeOperationLocks.byPath[key] = lock
	}
	select {
	case <-lock.permit:
		lock.refs++
		worktreeOperationLocks.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				lock.permit <- struct{}{}
				worktreeOperationLocks.Lock()
				lock.refs--
				if lock.refs == 0 && worktreeOperationLocks.byPath[key] == lock {
					delete(worktreeOperationLocks.byPath, key)
				}
				worktreeOperationLocks.Unlock()
			})
		}, true
	default:
		worktreeOperationLocks.Unlock()
		return nil, false
	}
}

func SafeKey(identifier string) string {
	key := unsafeKeyPattern.ReplaceAllString(strings.TrimSpace(identifier), "_")
	if key == "" || key == "." || key == ".." || key == ".detent" {
		return "issue"
	}
	return key
}

func nativeProjectID(issue Issue) string {
	if !strings.HasPrefix(issue.ID, "wi_") {
		return ""
	}
	parts := nativeIdentifierPattern.FindStringSubmatch(issue.Identifier)
	if len(parts) != 2 {
		return ""
	}
	return parts[1]
}

func issueKey(issue Issue) string {
	if project := nativeProjectID(issue); project != "" {
		issue.ProjectID = project
	}
	key := legacyIssueKey(issue)
	if issue.ReviewVersionID != "" {
		key += "-review-" + SafeKey(issue.ReviewVersionID)
	}
	return key
}

func legacyIssueKey(issue Issue) string {
	identifierKey := SafeKey(issue.Identifier)
	projectKey := SafeKey(issue.ProjectID)
	if strings.TrimSpace(issue.ProjectID) == "" {
		return identifierKey
	}
	return projectKey + "-" + identifierKey + "-" + issueKeyDigest(issue)
}

func issueKeyDigest(issue Issue) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(issue.ProjectID) + "\x00" + strings.TrimSpace(issue.Identifier)))
	return hex.EncodeToString(sum[:])[:12]
}

func (l *LocalGit) Create(ctx context.Context, issue Issue) (result Info, returnErr error) {
	info, err := l.infoForIssue(issue)
	if err != nil {
		return Info{}, err
	}
	releaseWorktree, err := acquireWorktreeOperation(ctx, info.Path)
	if err != nil {
		return Info{}, err
	}
	worktreeReleased := false
	releaseWorktreeNow := func() {
		if !worktreeReleased {
			worktreeReleased = true
			releaseWorktree()
		}
	}
	defer releaseWorktreeNow()
	if retry, err := l.uses.CheckWorkspaceSetup(l.root, info.Path); err != nil {
		if retry {
			err = l.preserveFailedWorkspace(ctx, info.Path, err)
		}
		return Info{}, err
	}
	if issue.Landing != nil && issue.RetainedLanding {
		target := *issue.Landing
		if target.Repository == "" || !validLandingHead(target.HeadSHA) {
			return Info{}, refuse(LandRefusalMissingHead, "retained landing requires an exact repository and head")
		}
		if err := l.verifyLandingWorktree(ctx, info, issue, target); err != nil {
			return Info{}, err
		}
		head, err := l.Head(ctx, info, issue)
		if err != nil {
			return Info{}, err
		}
		if head != target.HeadSHA {
			return Info{}, refuse(LandRefusalHeadMoved, "the retained item worktree differs from the reviewed head")
		}
		return info, nil
	}
	if issue.VerifyPhaseBranch {
		if issue.RetainPhaseCheckout {
			_, err := l.Existing(issue)
			switch {
			case err == nil:
				if err := l.verifyRetainedItemPhaseCheckout(ctx, info, issue); err != nil {
					return Info{}, err
				}
				if receipt := issue.PhaseSource; receipt != nil {
					if !validItemPhaseReceipt(info, receipt) {
						return Info{}, ErrItemPhaseSource
					}
					info.PhaseRemoteHead = &receipt.HeadSHA
				}
				return info, l.recordCleanupOwnership(ctx, info, issue, true)
			case !errors.Is(err, ErrMissingWorkspace):
				return Info{}, err
			}
		}
		if err := l.recoverItemPhaseBranch(ctx, &info, issue); err != nil {
			return Info{}, err
		}
		issue.FreshCheckout = true
	}

	localHead, err := l.verifiedLocalCheckpointHead(ctx, info, issue)
	if err != nil {
		return Info{}, err
	}
	if issue.Source != nil {
		if err := l.importWorkspaceChangeSource(ctx, issue); err != nil {
			return Info{}, err
		}
	}
	deliveryHead := ""
	if issue.ReleaseDelivery != nil && issue.Landing == nil {
		release, err := l.acquireSourceOperation(ctx)
		if err != nil {
			return Info{}, err
		}
		deliveryHead, err = l.prepareReleaseDelivery(ctx, issue)
		release()
		if err != nil {
			return Info{}, err
		}
	}
	if ref := cmp.Or(issue.Checkpoint, issue.RetainedCheckpoint); ref != nil {
		checkpoint := *ref
		if issue.AttemptWorkspace.Key() != "" && !ownsCheckpointRef(issue, checkpoint.Ref) {
			return Info{}, fmt.Errorf("%w: checkpoint belongs to another attempt", ErrCheckpointUnsafe)
		}
		if err := l.fetchCheckpointRef(ctx, &checkpoint); err != nil {
			return Info{}, err
		}
		retainProgress := issue.Checkpoint == nil && checkpoint.Transaction == nil
		if checkpoint.Transaction != nil && !issue.NativeRework && !issue.RequireCheckpoint && ownsCheckpointRef(issue, checkpoint.Ref) {
			issue.Checkpoint, issue.FreshCheckout = nil, true
		} else if err := l.bindCheckpointBranch(issue, info, &checkpoint); err != nil {
			return Info{}, err
		} else if _, isDir, err := pathExists(info.Path); err != nil {
			return Info{}, err
		} else if !issue.FreshCheckout && isDir && l.isSourceWorktree(ctx, info.Path) && (retainProgress || checkpointMatches(ctx, info.Path, &checkpoint)) {
			issue.Checkpoint = nil
		} else {
			issue.Checkpoint, issue.FreshCheckout = &checkpoint, true
		}
	}
	if issue.NativeRework && !issue.FreshCheckout && issue.PhaseSource == nil {
		exists, isDir, err := pathExists(info.Path)
		if err != nil {
			return Info{}, err
		}
		if exists && isDir {
			release, err := l.acquireSourceOperation(ctx)
			if err != nil {
				return Info{}, err
			}
			_, err = l.verifyReworkBranch(ctx, info, issue)
			if err == nil && issue.PinStartHead {
				ref := "HEAD"
				if issue.Source != nil {
					ref = issue.Source.Version.HeadSHA
				} else if issue.VerifyPhaseBranch {
					ref, err = l.newBranchBaseRef(ctx)
				} else if info.PublicationBranch != "" {
					ref, err = l.newBranchStartRef(ctx, info.PublishBranch())
				}
				if err == nil {
					info.StartHeadSHA, err = l.resolveWorktreeStartHead(ctx, ref)
				}
			}
			release()
			if err != nil {
				return Info{}, err
			}
			releaseWorktreeNow()
			created, err := l.prepareChangeSourceWorktree(ctx, info, issue)
			if err != nil {
				return Info{}, err
			}
			info.Created = created
			if created {
				if err := l.runAfterCreate(ctx, info, issue); err != nil {
					return Info{}, l.preserveFailedWorkspace(ctx, info.Path, err)
				}
			}
			return info, nil
		}
	}

	var created bool
	if issue.Landing != nil {
		info, created, err = l.createLandingWorktree(ctx, info, issue)
	} else {
		head := "HEAD"
		if issue.FreshCheckout && issue.BaseRef != "" {
			head = issue.BaseRef
		}
		if deliveryHead != "" {
			head = deliveryHead
		}
		if issue.Source != nil {
			head = issue.Source.Version.HeadSHA
		}
		if issue.Checkpoint != nil {
			head = issue.Checkpoint.HeadSHA
		}
		if localHead != "" {
			head = localHead
		}
		if receipt := issue.PhaseSource; receipt != nil {
			if !issue.VerifyPhaseBranch {
				if err := l.fetchItemPhase(ctx, info, issue, PhaseSource{Branch: receipt.Branch, HeadSHA: receipt.HeadSHA, TreeSHA: receipt.TreeSHA}); err != nil {
					return Info{}, err
				}
			}
			head = receipt.HeadSHA
		}
		head = cmp.Or(info.RecoveredPhase.HeadSHA, head)
		created, err = l.createWorktree(ctx, &info, issue, head)
	}
	preservationAttempted := false
	if issue.Landing != nil && created {
		defer func() {
			if returnErr != nil && !preservationAttempted {
				l.uses.SetSetupFailed(info.Path, true)
				returnErr = errors.Join(returnErr, l.CleanupLanding(context.WithoutCancel(ctx), info, issue))
			}
		}()
	}
	if err != nil {
		var creationErr *worktreeCreationError
		if errors.As(err, &creationErr) {
			err = l.preserveFailedWorkspace(ctx, info.Path, err)
		}
		return Info{}, err
	}
	info.Created = created
	if source := itemPhaseCheckoutSource(info, issue.PhaseSource); source.HeadSHA != "" {
		if err := phasegit.VerifyCheckout(ctx, info.Path, source.HeadSHA, source.TreeSHA); err != nil {
			return Info{}, err
		}
	}
	if created {
		if err := l.validateCreatedWorktree(ctx, info.Path); err != nil {
			preservationAttempted = true
			return Info{}, l.preserveFailedWorkspace(ctx, info.Path, err)
		}
	}
	if issue.Checkpoint != nil {
		observed, err := runGitAt(ctx, info.Path, "rev-parse", "HEAD")
		if err != nil || strings.TrimSpace(observed) != issue.Checkpoint.HeadSHA {
			return Info{}, errors.Join(fmt.Errorf("restored worktree head differs from checkpoint %s", issue.Checkpoint.Ref), err)
		}
		if err := restoreCheckpointTree(ctx, info.Path, issue.Checkpoint); err != nil {
			return Info{}, err
		}
		releaseWorktreeNow()
	} else {
		releaseWorktreeNow()
		restored, err := l.prepareChangeSourceWorktree(ctx, info, issue)
		if err != nil {
			return Info{}, err
		}
		info.Created = created || restored
	}
	if issue.LocalCheckpoint != nil {
		if err := l.verifyLocalCheckpoint(ctx, info, issue); err != nil {
			return Info{}, err
		}
	}
	if err := l.recordCleanupOwnership(ctx, info, issue, true); err != nil {
		return Info{}, err
	}

	if info.Created {
		if err := l.runAfterCreate(ctx, info, issue); err != nil {
			preservationAttempted = true
			return Info{}, l.preserveFailedWorkspace(ctx, info.Path, err)
		}
	}

	return info, nil
}

func (l *LocalGit) runAfterCreate(ctx context.Context, info Info, issue Issue) error {
	return hookproc.RunWorkspaceSetup(ctx, l.root, info.Path, l.hooks.AfterCreate, func(ctx context.Context) error {
		return l.runHook(ctx, "after_create", l.hooks.AfterCreate, info, issue)
	})
}

func (l *LocalGit) createWorktree(ctx context.Context, info *Info, issue Issue, baseRef string) (bool, error) {
	l.createMu.Lock()
	defer l.createMu.Unlock()
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	path, branch := info.Path, info.Branch
	exists, _, err := pathExists(path)
	if err != nil {
		return false, err
	}
	if baseRef == "HEAD" {
		switch {
		case issue.VerifyPhaseBranch:
			baseRef, err = l.newBranchBaseRef(ctx)
			if err == nil {
				baseRef, err = l.resolveWorktreeStartHead(ctx, baseRef)
			}
		case issue.FreshCheckout || (!exists || issue.PinStartHead) && info.PublicationBranch != "":
			baseRef, err = l.newBranchStartRef(ctx, info.PublishBranch())
		}
		if err != nil {
			return false, err
		}
	}
	if issue.PinStartHead {
		info.StartHeadSHA, err = l.resolveWorktreeStartHead(ctx, baseRef)
		if err != nil {
			return false, err
		}
		baseRef = info.StartHeadSHA
	}
	if issue.FreshCheckout {
		if scope, _ := splitCheckoutIssueKey(info.Key); scope == "" {
			if err := l.releaseBranchHolders(ctx, branch, path); err != nil {
				return false, err
			}
		}
		if exists {
			if _, err := l.quarantineWorktree(ctx, path); err != nil {
				return false, err
			}
		}
		if l.autoBranch {
			if _, err := l.runGit(ctx, "branch", "-f", branch, baseRef); err != nil {
				return false, withCommandOutput(err)
			}
		}
	}
	return l.ensureWorktree(ctx, path, branch, baseRef)
}

func (l *LocalGit) resolveWorktreeStartHead(ctx context.Context, ref string) (string, error) {
	head, err := l.runGit(ctx, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve workspace start commit: %w", withCommandOutput(err))
	}
	return strings.TrimSpace(head), nil
}

func (l *LocalGit) Cleanup(ctx context.Context, identifier string) error {
	_, err := l.CleanupIssue(ctx, Issue{Identifier: identifier})
	return err
}

func (l *LocalGit) CleanupIssue(ctx context.Context, issue Issue) (CleanupResult, error) {
	scope := issue.AttemptWorkspace.Key()
	if issue.AttemptWorkspace != (AttemptWorkspace{}) && scope == "" {
		return CleanupResult{}, fmt.Errorf("%w: cleanup requires an exact attempt", ErrWorkspacePreserved)
	}
	if nativeProjectID(issue) != "" && scope == "" && !issue.WorkspaceSession {
		return CleanupResult{}, nil
	}
	info, err := l.infoForIssue(issue)
	if err != nil {
		return CleanupResult{}, err
	}

	result, cleanupErr := l.cleanupWorkspace(ctx, info, issue)
	if issue.ReviewVersionID != "" {
		return result, cleanupErr
	}
	inventory, err := l.cleanupRecords(ctx)
	if err != nil {
		return result, errors.Join(cleanupErr, err)
	}
	for _, record := range inventory.records {
		review := record.issue()
		if record.requiresAttemptOwner() {
			var matched bool
			review, matched = record.attemptIssue(issue)
			if !matched {
				continue
			}
		} else if scope != "" || review.ProjectID != issue.ProjectID || review.ID != "" && review.ID != issue.ID {
			continue
		}
		if review.ReviewVersionID == "" || review.Identifier != issue.Identifier {
			continue
		}
		review.Terminal = issue.Terminal
		review.LandedHeadSHA = issue.LandedHeadSHA
		review.CleanupDeliveredHeadSHA = issue.CleanupDeliveredHeadSHA
		cleaned, err := l.cleanupWorkspace(ctx, Info{Path: record.Path, Key: record.Key, Branch: record.Branch}, review)
		result.Worktrees += cleaned.Worktrees
		result.Branches += cleaned.Branches
		result.Processes += cleaned.Processes
		cleanupErr = errors.Join(cleanupErr, err)
	}
	return result, cleanupErr
}

func (l *LocalGit) cleanupWorkspace(ctx context.Context, info Info, issue Issue) (CleanupResult, error) {
	result := CleanupResult{Path: info.Path}
	release, ok := l.uses.TryCleanup(info.Path)
	if !ok {
		return result, fmt.Errorf("%w: workspace in use", ErrWorkspacePreserved)
	}
	defer release()
	if sessionHeld(info.Path) {
		return result, fmt.Errorf("%w: an open workspace session holds %s", ErrWorkspacePreserved, info.Path)
	}
	issue.cleanupPublishedReviewHead = ""
	if issue.ReviewVersionID != "" {
		relative := cleanupOwnershipRecordRelativePath(info.Path)
		if record, err := l.readOwnershipRecord(relative); err == nil && l.validOwnershipRecord(ctx, relative, record) {
			issue.cleanupPublishedReviewHead = record.ReviewHeadSHA
		}
	}
	if err := l.checkWorkspaceCleanup(ctx, info, issue); err != nil {
		return result, err
	}
	session := l.sessionRecorded(info, issue)
	if !takeCleanupSlot(ctx) {
		return result, fmt.Errorf("%w: cleanup batch complete", ErrWorkspacePreserved)
	}
	exists, isDir, err := pathExists(info.Path)
	if err != nil {
		return result, err
	}
	if !exists {
		if err := l.uses.Stop(ctx, info.Path); err != nil {
			return result, err
		}
		_, pruneErr := l.runGit(ctx, "worktree", "prune")
		if pruneErr != nil {
			return result, pruneErr
		}
		branchRemoved, branchErr := l.deleteBranch(ctx, info.Branch, session, issue)
		if branchErr != nil {
			return result, branchErr
		}
		if branchRemoved {
			result.Branches = 1
		}
		if err := l.removeOwnershipRecord(info.Path); err != nil {
			return result, err
		}
		l.deleteCheckpointRef(ctx, issue)
		return result, nil
	}
	if err := errors.Join(l.uses.CheckRemoval(ctx, info.Path), l.uses.CheckWorkspaceSetupRemoval(l.root, info.Path)); err != nil {
		return result, err
	}
	var hookErr error
	if isDir && l.isSourceWorktree(ctx, info.Path) {
		hookErr = l.runHook(ctx, "before_remove", l.hooks.BeforeRemove, info, issue)
	}

	result.Processes, err = l.uses.Reap(ctx, info.Path)
	if hookErr != nil || err != nil {
		return result, errors.Join(hookErr, err)
	}
	if err := l.beginWorkspaceCleanup(ctx, info, issue, isDir); err != nil {
		return result, err
	}
	if err := l.removePath(ctx, info.Path); err != nil {
		return result, err
	}
	result.Worktrees = 1
	if _, err := l.runGit(ctx, "worktree", "prune"); err != nil {
		return result, err
	}
	branchRemoved, err := l.deleteBranch(ctx, info.Branch, session, issue)
	if err != nil {
		return result, err
	}
	if branchRemoved {
		result.Branches = 1
	}
	if err := l.removeOwnershipRecord(info.Path); err != nil {
		return result, err
	}
	l.deleteCheckpointRef(ctx, issue)
	return result, nil
}

func (l *LocalGit) BeforeRun(ctx context.Context, info Info, issue Issue) error {
	normalized, err := l.normalizeInfo(info, issue)
	if err != nil {
		return err
	}
	return l.runHook(ctx, "before_run", l.hooks.BeforeRun, normalized, issue)
}

func (l *LocalGit) AfterRun(ctx context.Context, info Info, issue Issue) {
	normalized, err := l.normalizeInfo(info, issue)
	if err != nil {
		l.logger.Warn("workspace after_run path validation failed", slog.String("path", info.Path), slog.Any("error", err))
		return
	}
	if err := l.runHook(ctx, "after_run", l.hooks.AfterRun, normalized, issue); err != nil {
		l.logger.Warn("workspace after_run hook failed", slog.String("path", normalized.Path), slog.Any("error", err))
	}
}

func (l *LocalGit) infoForIssue(issue Issue) (Info, error) {
	if issue.AttemptWorkspace != (AttemptWorkspace{}) && issue.AttemptWorkspace.Key() == "" {
		return Info{}, errors.New("workspace requires an exact attempt")
	}
	key := workspaceIssueKey(issue)
	if !issue.AttemptWorkspace.permitsCheckout(key) {
		return Info{}, ErrMissingWorkspace
	}
	path, err := l.workspacePathForIssue(issue, key)
	if err != nil {
		return Info{}, err
	}
	return Info{Path: path, Key: key, Branch: l.branchName(issue, key), PublicationBranch: l.publicationBranch(issue, key)}, nil
}

// Existing reports the worktree this backend keeps for issue without creating
// one. It answers ErrMissingWorkspace when that worktree is not on disk.
func (l *LocalGit) Existing(issue Issue) (Info, error) {
	info, err := l.infoForIssue(issue)
	if err != nil {
		return Info{}, err
	}
	exists, isDir, err := pathExists(info.Path)
	if err != nil {
		return Info{}, err
	}
	if !exists || !isDir {
		return Info{}, ErrMissingWorkspace
	}
	return info, nil
}

func (l *LocalGit) IssueRecoveryState(ctx context.Context, issue Issue) (RecoveryState, error) {
	info, err := l.infoForIssue(issue)
	if err != nil {
		return RecoveryState{}, err
	}
	return l.RecoveryState(ctx, info, issue)
}

func (l *LocalGit) BranchHold(ctx context.Context, issue Issue) (BranchHold, bool, error) {
	info, err := l.infoForIssue(issue)
	if err != nil {
		return BranchHold{}, false, err
	}
	if strings.TrimSpace(info.Branch) == "" {
		return BranchHold{}, false, nil
	}
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return BranchHold{}, false, err
	}
	defer release()
	holder, held, err := l.branchWorktreePath(ctx, info.Branch, info.Path)
	if err != nil || !held {
		return BranchHold{}, held, err
	}
	return BranchHold{Branch: info.Branch, Path: holder}, true, nil
}

func (l *LocalGit) normalizeInfo(info Info, issue Issue) (Info, error) {
	if !issue.AttemptWorkspace.permitsCheckout(info.Key) || !issue.AttemptWorkspace.permitsCheckout(filepath.Base(info.Path)) {
		return Info{}, ErrMissingWorkspace
	}
	if issue.AttemptWorkspace != (AttemptWorkspace{}) {
		expected, err := l.infoForIssue(issue)
		if err != nil {
			return Info{}, err
		}
		if info.Key != "" && info.Key != expected.Key || info.Path != "" && info.Path != expected.Path && info.Path != issue.preparedValidationPath {
			return Info{}, ErrMissingWorkspace
		}
		if info.Branch != "" && info.Branch != expected.Branch || info.PublicationBranch != "" && info.PublicationBranch != expected.PublicationBranch {
			return Info{}, ErrMissingWorkspace
		}
	}
	key := info.Key
	if key == "" {
		defaultInfo, err := l.infoForIssue(issue)
		if err != nil {
			return Info{}, err
		}
		key = defaultInfo.Key
	}
	path := info.Path
	if path == "" {
		var err error
		path, err = l.workspacePathForIssue(issue, key)
		if err != nil {
			return Info{}, err
		}
	} else {
		var err error
		path, err = validateWorkspacePath(l.root, path)
		if err != nil {
			return Info{}, err
		}
	}
	branch := info.Branch
	if branch == "" {
		branch = l.branchName(issue, key)
	}

	info.Path = path
	info.Key = key
	info.Branch = branch
	if info.PublicationBranch == "" {
		info.PublicationBranch = l.publicationBranch(issue, key)
	}
	return info, nil
}

func (l *LocalGit) workspacePath(key string) (string, error) {
	return validateWorkspacePath(l.root, filepath.Join(l.root, key))
}

func (issue Issue) usesVersionLandingCheckout() bool {
	return issue.Landing != nil && !issue.RetainedLanding && (!issue.Landing.Native || issue.AttemptWorkspace.Key() == "")
}

func (l *LocalGit) workspacePathForIssue(issue Issue, key string) (string, error) {
	if !issue.usesVersionLandingCheckout() {
		return l.workspacePath(key)
	}
	if !validLandingHead(issue.Landing.HeadSHA) {
		return "", refuse(LandRefusalMissingHead, "landing requires an immutable commit identity")
	}
	return validateWorkspacePath(l.root, filepath.Join(l.root, ".detent", "landing", issue.Landing.HeadSHA, key))
}

func (l *LocalGit) branchName(issue Issue, key string) string {
	if !l.autoBranch {
		return ""
	}
	if issue.usesVersionLandingCheckout() {
		return autoBranchPrefix + "landing/" + strings.ToLower(key) + "/" + issue.Landing.HeadSHA
	}
	if issue.WorkspaceSession {
		return workspaceSessionBranchName(key)
	}
	if issue.ReviewVersionID != "" {
		digest := sha256.Sum256([]byte(l.root))
		return fmt.Sprintf("%s%s-%x", autoBranchPrefix, strings.ToLower(key), digest[:6])
	}
	if scope, _ := splitCheckoutIssueKey(key); scope == "" && strings.TrimSpace(issue.BranchName) != "" {
		return strings.TrimSpace(issue.BranchName)
	}
	return autoBranchPrefix + strings.ToLower(key)
}

func (l *LocalGit) publicationBranch(issue Issue, key string) string {
	if issue.finalizationBranch != "" {
		return issue.finalizationBranch
	}
	scope, _ := splitCheckoutIssueKey(key)
	if scope == "" || !l.autoBranch || issue.usesVersionLandingCheckout() || issue.WorkspaceSession || issue.ReviewVersionID != "" {
		return ""
	}
	return l.branchName(issue, issueKey(issue))
}

func (l *LocalGit) ensureWorktree(ctx context.Context, path string, branch string, baseRef string) (bool, error) {
	if err := l.checkDanglingSourceWorktree(ctx, path); err != nil {
		return false, err
	}
	if _, err := l.runGit(ctx, "worktree", "prune"); err != nil {
		return false, fmt.Errorf("prune stale worktree registrations during preparation: %w", withCommandOutput(err))
	}
	exists, isDir, err := pathExists(path)
	if err != nil {
		return false, err
	}
	if exists {
		if isDir {
			if l.isSourceWorktree(ctx, path) {
				matches, current, err := l.workspaceOnExpectedBranch(ctx, path, branch)
				if err != nil {
					return false, err
				}
				if matches {
					return false, nil
				}
				if err := l.recoverStaleSourceWorktree(ctx, path, current, branch); err != nil {
					return false, err
				}
				exists = false
			} else if l.isGitWorkspace(ctx, path) {
				return false, fmt.Errorf("workspace path is a git worktree not managed by source: %s", path)
			} else {
				empty, err := dirIsEmpty(path)
				if err != nil {
					return false, err
				}
				if !empty {
					return false, fmt.Errorf("workspace path exists but is not a git worktree: %s", path)
				}
			}
		}
		if exists {
			if err := removeWorkspacePath(l.root, path); err != nil {
				return false, fmt.Errorf("remove stale workspace path: %w", err)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("create workspace parent: %w", err)
	}

	if err := hookproc.MarkWorkspaceSetupPending(l.root, path, l.hooks.AfterCreate); err != nil {
		return false, err
	}
	if l.autoBranch {
		if err := l.addBranchedWorktree(ctx, path, branch, baseRef); err != nil {
			return false, &worktreeCreationError{err: err}
		}
		return true, nil
	}

	err = l.addWorktreeWithPrune(ctx, func() error {
		_, addErr := l.runGit(ctx, "worktree", "add", "--detach", path, baseRef)
		return addErr
	})
	if err != nil {
		return false, &worktreeCreationError{err: err}
	}
	return true, nil
}

func (l *LocalGit) validateCreatedWorktree(ctx context.Context, path string) error {
	sourceCommon, sourceErr := gitCommonDir(ctx, l.sourceRoot)
	workspaceCommon, workspaceErr := gitCommonDirWithinRoot(ctx, path)
	registered, registrationErr := l.sourceWorktreeRegistered(ctx, path)
	if sourceErr == nil && workspaceErr == nil && registrationErr == nil && workspaceCommon == sourceCommon && registered {
		return nil
	}

	sourceObservation := fmt.Sprintf("%q", sourceCommon)
	if sourceErr != nil {
		sourceObservation = fmt.Sprintf("unavailable (%v)", sourceErr)
	}
	workspaceObservation := fmt.Sprintf("%q", workspaceCommon)
	if workspaceErr != nil {
		workspaceObservation = fmt.Sprintf("unavailable (%v)", workspaceErr)
	}
	registrationObservation := strconv.FormatBool(registered)
	if registrationErr != nil {
		registrationObservation = fmt.Sprintf("unavailable (%v)", registrationErr)
	}
	return fmt.Errorf(
		"%w: path %q; workspace common dir: %s; source common dir: %s; registered with source: %s",
		ErrWorktreeInvariant,
		path,
		workspaceObservation,
		sourceObservation,
		registrationObservation,
	)
}

func (l *LocalGit) sourceWorktreeRegistered(ctx context.Context, path string) (bool, error) {
	output, err := l.runGit(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, withCommandOutput(err)
	}
	want, err := canonicalExistingPath(path)
	if err != nil {
		return false, fmt.Errorf("resolve workspace registration path: %w", err)
	}
	for _, field := range strings.Split(output, "\x00") {
		listed, ok := strings.CutPrefix(field, "worktree ")
		if !ok {
			continue
		}
		listed, err = canonicalExistingPath(listed)
		if err == nil && listed == want {
			return true, nil
		}
	}
	return false, nil
}

func (l *LocalGit) addBranchedWorktree(ctx context.Context, path string, branch string, sourceHead ...string) error {
	return l.addWorktreeWithPrune(ctx, func() error {
		exists, err := l.branchExists(ctx, branch)
		if err != nil {
			return err
		}
		if exists {
			if len(sourceHead) == 0 || sourceHead[0] == "HEAD" {
				baseRef, err := l.newBranchBaseRef(ctx)
				if err != nil {
					return err
				}
				_, err = l.runGit(ctx, "merge-base", "--is-ancestor", branch, baseRef)
				if err == nil {
					_, err = l.runGit(ctx, "worktree", "add", "-B", branch, path, baseRef)
					return err
				}
				var commandErr *CommandError
				if !errors.As(err, &commandErr) || commandErr.ExitCode != 1 {
					return err
				}
			}
			_, err = l.runGit(ctx, "worktree", "add", path, branch)
			return err
		}

		baseRef := "HEAD"
		if len(sourceHead) > 0 {
			baseRef = sourceHead[0]
		}
		if baseRef == "HEAD" {
			baseRef, err = l.newBranchStartRef(ctx, branch)
			if err != nil {
				return err
			}
		}
		_, err = l.runGit(ctx, "worktree", "add", "-b", branch, path, baseRef)
		return err
	})
}

func (l *LocalGit) branchWorktreePath(ctx context.Context, branch string, targetPath string) (string, bool, error) {
	output, err := l.runGit(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return "", false, withCommandOutput(err)
	}
	wantRef := "refs/heads/" + strings.TrimSpace(branch)
	targetPath = filepath.Clean(targetPath)
	var worktreePath string
	for _, field := range strings.Split(output, "\x00") {
		switch {
		case strings.HasPrefix(field, "worktree "):
			worktreePath = filepath.Clean(strings.TrimPrefix(field, "worktree "))
		case strings.HasPrefix(field, "branch "):
			if strings.TrimSpace(strings.TrimPrefix(field, "branch ")) == wantRef && worktreePath != targetPath {
				return worktreePath, true, nil
			}
		}
	}
	return "", false, nil
}

func (l *LocalGit) releaseBranchHolders(ctx context.Context, branch string, targetPath string) error {
	if _, err := l.runGit(ctx, "worktree", "prune"); err != nil {
		return fmt.Errorf("prune worktrees before releasing %s: %w", branch, withCommandOutput(err))
	}
	output, err := l.runGit(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return withCommandOutput(err)
	}
	wantRef := "refs/heads/" + strings.TrimSpace(branch)
	targetPath = filepath.Clean(targetPath)
	type holder struct {
		path     string
		rebasing bool
		attached bool
	}
	var holders []*holder
	var current *holder
	for _, field := range strings.Split(output, "\x00") {
		switch {
		case strings.HasPrefix(field, "worktree "):
			current = &holder{path: filepath.Clean(strings.TrimPrefix(field, "worktree "))}
			if current.path == targetPath {
				current = nil
				continue
			}
			current.rebasing = worktreeRebasingRef(ctx, current.path) == wantRef
			holders = append(holders, current)
		case strings.HasPrefix(field, "branch ") && current != nil:
			current.attached = strings.TrimSpace(strings.TrimPrefix(field, "branch ")) == wantRef
		}
	}
	for _, h := range holders {
		if !h.rebasing && !h.attached {
			continue
		}
		releaseHolder, ok := tryAcquireWorktreeOperation(h.path)
		if !ok {
			return fmt.Errorf("%w: branch %s is actively in use at %s", ErrMergeResolutionInvalid, branch, h.path)
		}
		if h.rebasing {
			if _, err := runGitAt(ctx, h.path, "rebase", "--quit"); err != nil {
				releaseHolder()
				return fmt.Errorf("release %s from interrupted rebase at %s: %w", branch, h.path, withCommandOutput(err))
			}
		}
		if h.attached {
			if _, err := runGitAt(ctx, h.path, "checkout", "--detach", "--quiet"); err != nil {
				releaseHolder()
				return fmt.Errorf("release %s from worktree %s: %w", branch, h.path, withCommandOutput(err))
			}
		}
		releaseHolder()
	}
	return nil
}

func worktreeRebasingRef(ctx context.Context, path string) string {
	for _, state := range []string{"rebase-merge/head-name", "rebase-apply/head-name"} {
		location, err := runGitAt(ctx, path, "rev-parse", "--git-path", state)
		if err != nil {
			return ""
		}
		location = strings.TrimSpace(location)
		if !filepath.IsAbs(location) {
			location = filepath.Join(path, location)
		}
		if raw, err := os.ReadFile(location); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

func (l *LocalGit) addWorktreeWithPrune(ctx context.Context, add func() error) error {
	return runWorktreeAddWithPrune(func() error {
		_, err := l.runGit(ctx, "worktree", "prune")
		return err
	}, add)
}

func runWorktreeAddWithPrune(prune func() error, add func() error) error {
	if err := prune(); err != nil {
		return fmt.Errorf("prune stale worktree registrations before add: %w", withCommandOutput(err))
	}

	err := add()
	var commandErr *CommandError
	if !errors.As(err, &commandErr) || commandErr.ExitCode != 128 {
		return withCommandOutput(err)
	}
	if pruneErr := prune(); pruneErr != nil {
		return errors.Join(
			withCommandOutput(err),
			fmt.Errorf("prune stale worktree registrations before retry: %w", withCommandOutput(pruneErr)),
		)
	}
	return withCommandOutput(add())
}

func withCommandOutput(err error) error {
	if err == nil {
		return nil
	}
	var commandErr *CommandError
	if !errors.As(err, &commandErr) {
		return err
	}
	output := strings.TrimSpace(commandErr.Output)
	if output == "" {
		return err
	}
	return fmt.Errorf("%w\n%s", err, output)
}

// newBranchStartRef restores published work before considering a new branch base.
func (l *LocalGit) newBranchStartRef(ctx context.Context, branch string) (string, error) {
	remotes, err := l.gitRemotes(ctx)
	if err != nil {
		return "", fmt.Errorf("list git remotes: %w", err)
	}
	if stringListContains(remotes, defaultGitRemote) {
		_, exists, err := remoteBranchHead(ctx, l.sourceRoot, defaultGitRemote, branch)
		if err != nil {
			return "", fmt.Errorf("inspect published workspace branch: %w", err)
		}
		if exists {
			ref := "refs/remotes/" + defaultGitRemote + "/" + branch
			if _, err := l.runGit(ctx, remoteGitArgs("fetch", defaultGitRemote, "+refs/heads/"+branch+":"+ref)...); err != nil {
				return "", fmt.Errorf("fetch published workspace branch: %w", err)
			}
			return ref, nil
		}
	}
	return l.newBranchBaseRef(ctx)
}

func (l *LocalGit) newBranchBaseRef(ctx context.Context) (string, error) {
	remotes, err := l.gitRemotes(ctx)
	if err != nil {
		return "", fmt.Errorf("list git remotes: %w", err)
	}
	if !stringListContains(remotes, defaultGitRemote) {
		return "HEAD", nil
	}

	branch, err := remoteDefaultBranch(ctx, l.sourceRoot, defaultGitRemote)
	if err != nil {
		return "", fmt.Errorf("resolve %s default branch: %w", defaultGitRemote, err)
	}
	remoteRef := defaultGitRemote + "/" + branch
	refspec := "+refs/heads/" + branch + ":refs/remotes/" + remoteRef
	if _, err := l.runGit(ctx, remoteGitArgs("fetch", defaultGitRemote, refspec)...); err != nil {
		return "", fmt.Errorf("fetch remote default branch %s: %w", remoteRef, err)
	}
	return remoteRef, nil
}

func (l *LocalGit) gitRemotes(ctx context.Context) (string, error) {
	return gitexec.WithEnvCapture(ctx, l.sourceRoot, nil, true, "remote")
}

func stringListContains(list string, want string) bool {
	for _, value := range strings.Fields(list) {
		if value == want {
			return true
		}
	}
	return false
}

func (l *LocalGit) workspaceOnExpectedBranch(ctx context.Context, path string, branch string) (bool, string, error) {
	branch = strings.TrimSpace(branch)
	if !l.autoBranch || branch == "" {
		return true, "", nil
	}

	output, err := runGitAt(ctx, path, "branch", "--show-current")
	if err != nil {
		return false, "", fmt.Errorf("inspect workspace branch: %w", err)
	}
	current := strings.TrimSpace(output)
	return current == branch, current, nil
}

func (l *LocalGit) recoverStaleSourceWorktree(ctx context.Context, path string, currentBranch string, expectedBranch string) error {
	dirty, err := l.worktreeHasChanges(ctx, path)
	if err != nil {
		return fmt.Errorf("inspect stale workspace changes for branch %q, want %q: %w", currentBranch, expectedBranch, err)
	}
	unreferencedDetachedHead, err := l.unreferencedDetachedHead(ctx, path, currentBranch)
	if err != nil {
		return fmt.Errorf("inspect detached workspace HEAD for branch %q, want %q: %w", currentBranch, expectedBranch, err)
	}
	if dirty || unreferencedDetachedHead {
		quarantinePath, err := l.quarantineWorktree(ctx, path)
		if err != nil {
			reason := "has uncommitted changes"
			if unreferencedDetachedHead {
				reason = "has a detached HEAD commit that is not reachable from a ref"
			}
			return fmt.Errorf("workspace path is on branch %q, want %q and %s; preserve it by moving or cleaning %s: %w", currentBranch, expectedBranch, reason, path, err)
		}
		quarantineCount, countErr := l.quarantineWorkspaceCount(path)
		if countErr != nil {
			l.logger.Warn(
				"workspace quarantine count failed",
				slog.String("path", path),
				slog.String("quarantine_path", quarantinePath),
				slog.Any("error", countErr),
			)
		}
		l.logger.Warn(
			"quarantined stale workspace",
			slog.String("path", path),
			slog.String("quarantine_path", quarantinePath),
			slog.Int("quarantine_count", quarantineCount),
			slog.String("current_branch", currentBranch),
			slog.String("expected_branch", expectedBranch),
			slog.Bool("dirty", dirty),
			slog.Bool("unreferenced_detached_head", unreferencedDetachedHead),
		)
		if quarantineCount > quarantineAccumulationWarningThreshold {
			l.logger.Error(
				"workspace quarantine accumulation exceeded threshold",
				slog.String("path", path),
				slog.String("quarantine_path", quarantinePath),
				slog.Int("quarantine_count", quarantineCount),
				slog.Int("threshold", quarantineAccumulationWarningThreshold),
			)
		}
		return nil
	}

	if err := l.removeCleanWorktree(ctx, path); err != nil {
		return fmt.Errorf("recover stale clean workspace on branch %q, want %q: %w", currentBranch, expectedBranch, err)
	}
	l.logger.Info(
		"removed stale clean workspace",
		slog.String("path", path),
		slog.String("current_branch", currentBranch),
		slog.String("expected_branch", expectedBranch),
		slog.Bool("dirty", false),
	)
	return nil
}

func (l *LocalGit) worktreeHasChanges(ctx context.Context, path string) (bool, error) {
	output, err := runGitAt(ctx, path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return false, fmt.Errorf("inspect workspace status: %w", err)
	}
	return strings.TrimSpace(output) != "", nil
}

func (l *LocalGit) unreferencedDetachedHead(ctx context.Context, path string, currentBranch string) (bool, error) {
	if strings.TrimSpace(currentBranch) != "" {
		return false, nil
	}
	output, err := runGitAt(ctx, path, "for-each-ref", "--contains", "HEAD", "--format=%(refname)")
	if err != nil {
		return false, fmt.Errorf("inspect refs containing HEAD: %w", err)
	}
	return strings.TrimSpace(output) == "", nil
}

func (l *LocalGit) removeCleanWorktree(ctx context.Context, path string) error {
	if err := l.uses.CheckWorkspaceSetupRemoval(l.root, path); err != nil {
		return err
	}
	if err := l.uses.Stop(ctx, path); err != nil {
		return err
	}
	_, err := l.runGit(ctx, "worktree", "remove", path)
	if err == nil {
		return nil
	}
	removeErr := fmt.Errorf("remove stale clean worktree: %w", err)
	if cleanupErr := removeWorkspacePath(l.root, path); cleanupErr != nil {
		return errors.Join(removeErr, fmt.Errorf("remove partially recovered workspace: %w", cleanupErr))
	}
	if _, pruneErr := l.runGit(ctx, "worktree", "prune"); pruneErr != nil {
		return errors.Join(removeErr, fmt.Errorf("prune partially recovered workspace registration: %w", withCommandOutput(pruneErr)))
	}
	l.logger.Warn("removed partially recovered clean workspace", slog.String("path", path), slog.Any("git_remove_error", err))
	return nil
}

func (l *LocalGit) quarantineWorktree(ctx context.Context, path string) (string, error) {
	metadata, err := inspectGitMetadata(ctx, path)
	if err != nil {
		return "", fmt.Errorf("inspect stale worktree before quarantine: %w", err)
	}
	sourceCommon, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return "", fmt.Errorf("inspect source before quarantine: %w", err)
	}
	if metadata.commonDir != sourceCommon {
		return "", fmt.Errorf("refusing to quarantine worktree not managed by source: %s", path)
	}
	if err := l.uses.CheckWorkspaceSetupRemoval(l.root, path); err != nil {
		return "", err
	}
	if err := l.uses.StopBounded(ctx, path); err != nil {
		return "", err
	}
	if err := hookproc.MarkWorkspaceSetupRetired(l.root, path); err != nil {
		return "", err
	}
	quarantinePath, err := l.nextQuarantinePath(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(quarantinePath), 0o700); err != nil {
		return "", fmt.Errorf("create quarantine parent: %w", err)
	}
	if _, err := l.runGit(ctx, "worktree", "move", path, quarantinePath); err != nil {
		return "", fmt.Errorf("move stale worktree to quarantine: %w", err)
	}
	if err := relocateWorktreeAdmin(metadata, quarantinePath); err != nil {
		if _, rollbackErr := l.runGit(ctx, "worktree", "move", quarantinePath, path); rollbackErr != nil {
			return "", errors.Join(fmt.Errorf("release quarantined worktree admin name: %w", err), fmt.Errorf("restore stale worktree path: %w", rollbackErr))
		}
		return "", fmt.Errorf("release quarantined worktree admin name: %w", err)
	}
	if err := detachWorktreeHead(ctx, quarantinePath); err != nil {
		return quarantinePath, fmt.Errorf("workspace quarantined at %q: %w", quarantinePath, err)
	}
	return quarantinePath, nil
}

func (l *LocalGit) preserveFailedWorkspace(ctx context.Context, path string, cause error) error {
	l.uses.SetSetupFailed(path, true)
	preservationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	quarantinePath, preserved, err := l.quarantineFailedWorkspace(preservationCtx, path)
	if err == nil || preserved {
		l.uses.SetSetupFailed(path, false)
		err = errors.Join(err, hookproc.ClearWorkspaceSetupPending(l.root, path))
	}
	if err != nil {
		l.logger.Warn(
			"failed to quarantine workspace failure state",
			slog.String("path", path),
			slog.String("quarantine_path", quarantinePath),
			slog.Bool("preserved", preserved),
			slog.Any("cause", cause),
			slog.Any("error", err),
		)
		if preserved {
			return fmt.Errorf("%w; workspace quarantined at %q but failed to release its branch: %s", cause, quarantinePath, err.Error())
		}
		return fmt.Errorf("%w; quarantine failed workspace %q: %s", cause, path, err.Error())
	}
	if !preserved {
		return cause
	}

	quarantineCount, countErr := l.quarantineWorkspaceCount(path)
	if countErr != nil {
		l.logger.Warn(
			"workspace quarantine count failed",
			slog.String("path", path),
			slog.String("quarantine_path", quarantinePath),
			slog.Any("error", countErr),
		)
	}
	l.logger.Warn(
		"quarantined failed workspace",
		slog.String("path", path),
		slog.String("quarantine_path", quarantinePath),
		slog.Int("quarantine_count", quarantineCount),
		slog.Any("cause", cause),
	)
	if quarantineCount > quarantineAccumulationWarningThreshold {
		l.logger.Error(
			"workspace quarantine accumulation exceeded threshold",
			slog.String("path", path),
			slog.String("quarantine_path", quarantinePath),
			slog.Int("quarantine_count", quarantineCount),
			slog.Int("threshold", quarantineAccumulationWarningThreshold),
		)
	}
	return fmt.Errorf("%w; workspace quarantined at %q", cause, quarantinePath)
}

func (l *LocalGit) quarantineFailedWorkspace(ctx context.Context, path string) (string, bool, error) {
	exists, isDir, err := pathExists(path)
	if err != nil {
		return "", false, err
	}
	if !exists {
		return "", false, l.uses.StopBounded(ctx, path)
	}
	linkedWorktree := false
	if isDir {
		_, linkedWorktree, err = readLinkedWorktreeGitDir(path)
		if err != nil {
			return "", false, fmt.Errorf("inspect failed workspace linkage: %w", err)
		}
	}
	if isDir && linkedWorktree {
		quarantinePath, err := l.quarantineWorktree(ctx, path)
		return quarantinePath, quarantinePath != "", err
	}

	path, err = validateWorkspacePath(l.root, path)
	if err != nil {
		return "", false, err
	}
	if err := l.uses.StopBounded(ctx, path); err != nil {
		return "", false, err
	}
	quarantinePath, err := l.nextQuarantinePath(path)
	if err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(quarantinePath), 0o700); err != nil {
		return "", false, fmt.Errorf("create quarantine parent: %w", err)
	}
	if err := os.Rename(path, quarantinePath); err != nil {
		return "", false, fmt.Errorf("move failed workspace to quarantine: %w", err)
	}
	return quarantinePath, true, nil
}

func detachWorktreeHead(ctx context.Context, path string) error {
	// Quit operations rather than aborting them: quarantine must retain the
	// working files and conflicted index, but rebase metadata holds the branch
	// even when HEAD is detached.
	rebasing, err := rebase.InProgress(ctx, path)
	if err != nil {
		return fmt.Errorf("inspect quarantined worktree rebase: %w", err)
	}
	if rebasing {
		command := "rebase"
		// git am shares rebase-apply, but requires its own quit command.
		applying, err := gitPathFor(ctx, path, "rebase-apply/applying")
		if err != nil {
			return fmt.Errorf("inspect quarantined worktree am: %w", err)
		}
		if _, err := os.Stat(applying); err == nil {
			command = "am"
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect quarantined worktree am: %w", err)
		}
		if _, err := runGitAt(ctx, path, command, "--quit"); err != nil {
			return fmt.Errorf("quit quarantined worktree %s: %w", command, withCommandOutput(err))
		}
	}
	for _, operation := range []struct{ marker, command string }{
		{"MERGE_HEAD", "merge"},
		{"CHERRY_PICK_HEAD", "cherry-pick"},
	} {
		marker, err := gitPathFor(ctx, path, operation.marker)
		if err != nil {
			return fmt.Errorf("inspect quarantined worktree operation: %w", err)
		}
		if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return fmt.Errorf("inspect quarantined worktree operation: %w", err)
		}
		if _, err := runGitAt(ctx, path, operation.command, "--quit"); err != nil {
			return fmt.Errorf("quit quarantined worktree %s: %w", operation.command, withCommandOutput(err))
		}
	}

	output, err := runGitAt(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return fmt.Errorf("resolve quarantined worktree HEAD: %w", withCommandOutput(err))
	}
	head := strings.TrimSpace(output)
	if head == "" {
		return errors.New("resolve quarantined worktree HEAD: empty revision")
	}
	if _, err := runGitAt(ctx, path, "update-ref", "--no-deref", "HEAD", head); err != nil {
		return fmt.Errorf("detach quarantined worktree HEAD: %w", withCommandOutput(err))
	}
	return nil
}

func (l *LocalGit) checkDanglingSourceWorktree(ctx context.Context, path string) error {
	gitDir, ok, err := readLinkedWorktreeGitDir(path)
	if err != nil || !ok {
		return err
	}
	sourceCommon, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return fmt.Errorf("inspect source for dangling workspace: %w", err)
	}
	adminRoot := filepath.Join(sourceCommon, "worktrees")
	if filepath.Dir(gitDir) != adminRoot {
		return nil
	}
	exists, _, err := pathExists(gitDir)
	if err != nil {
		return fmt.Errorf("inspect linked worktree admin directory: %w", err)
	}
	if exists {
		return nil
	}
	return fmt.Errorf("%w at %s: linked worktree admin metadata is unavailable; surviving files retained, source and index cannot be verified", ErrWorkspacePreserved, path)
}

func relocateWorktreeAdmin(metadata gitMetadata, workspacePath string) error {
	adminRoot := filepath.Join(metadata.commonDir, "worktrees")
	if filepath.Dir(metadata.gitDir) != adminRoot {
		return fmt.Errorf("worktree admin directory %s is not directly under %s", metadata.gitDir, adminRoot)
	}
	info, err := os.Lstat(metadata.gitDir)
	if err != nil {
		return fmt.Errorf("inspect worktree admin directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("worktree admin path is not a directory: %s", metadata.gitDir)
	}

	newGitDir, err := nextWorktreeAdminPath(adminRoot, filepath.Base(workspacePath))
	if err != nil {
		return err
	}
	gitFilePath := filepath.Join(workspacePath, ".git")
	linkedGitDir, ok, err := readLinkedWorktreeGitDir(workspacePath)
	if err != nil {
		return err
	}
	if !ok || linkedGitDir != metadata.gitDir {
		return fmt.Errorf("worktree gitdir pointer changed during quarantine: got %s, want %s", linkedGitDir, metadata.gitDir)
	}
	if err := os.Rename(metadata.gitDir, newGitDir); err != nil {
		return fmt.Errorf("rename worktree admin directory: %w", err)
	}
	if err := writeLinkedWorktreeGitDir(gitFilePath, newGitDir); err != nil {
		if rollbackErr := os.Rename(newGitDir, metadata.gitDir); rollbackErr != nil {
			return errors.Join(err, fmt.Errorf("restore worktree admin directory: %w", rollbackErr))
		}
		return err
	}
	return nil
}

func nextWorktreeAdminPath(adminRoot string, workspaceBase string) (string, error) {
	base := SafeKey(workspaceBase)
	for i := range 100 {
		name := base
		if i > 0 {
			name += strconv.Itoa(i)
		}
		candidate := filepath.Join(adminRoot, name)
		exists, _, err := pathExists(candidate)
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
	return "", errors.New("exhausted worktree admin path attempts")
}

func readLinkedWorktreeGitDir(workspacePath string) (string, bool, error) {
	path := filepath.Join(workspacePath, ".git")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect linked worktree gitdir: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, fmt.Errorf("read linked worktree gitdir: %w", err)
	}
	value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok || strings.TrimSpace(value) == "" {
		return "", false, nil
	}
	gitDir := strings.TrimSpace(value)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(workspacePath, gitDir)
	}
	return filepath.Clean(gitDir), true, nil
}

func (l *LocalGit) WorkspaceGitDir(ctx context.Context, path string) (string, error) {
	root, err := canonicalExistingPath(path)
	if err != nil {
		return "", fmt.Errorf("resolve worktree: %w", err)
	}
	link, linked, err := readLinkedWorktreeGitDir(root)
	if err != nil {
		return "", err
	}
	if !linked {
		return "", fmt.Errorf("%w: workspace requires a linked worktree", ErrWorktreeInvariant)
	}
	common, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve source Git directory: %w", err)
	}
	gitDir, err := canonicalExistingPath(link)
	if err != nil {
		return "", fmt.Errorf("resolve workspace Git directory: %w", err)
	}
	if filepath.Dir(gitDir) != filepath.Join(common, "worktrees") || pathWithin(root, common) {
		return "", fmt.Errorf("%w: workspace metadata is outside the source Git directory or inside the worktree", ErrWorktreeInvariant)
	}
	backlink, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return "", fmt.Errorf("read worktree registration: %w", err)
	}
	registered := strings.TrimSpace(string(backlink))
	if !filepath.IsAbs(registered) {
		registered = filepath.Join(gitDir, registered)
	}
	registered, err = canonicalExistingPath(registered)
	if err != nil || registered != filepath.Join(root, ".git") {
		return "", errors.Join(fmt.Errorf("%w: workspace metadata belongs to another worktree", ErrWorktreeInvariant), err)
	}
	return gitDir, nil
}

func writeLinkedWorktreeGitDir(path string, gitDir string) (err error) {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect linked worktree gitdir file: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".git.detent-*")
	if err != nil {
		return fmt.Errorf("create linked worktree gitdir file: %w", err)
	}
	tempPath := temp.Name()
	closed := false
	defer func() {
		if !closed {
			err = errors.Join(err, temp.Close())
		}
		if cleanupErr := os.Remove(tempPath); cleanupErr != nil && !errors.Is(cleanupErr, fs.ErrNotExist) {
			err = errors.Join(err, cleanupErr)
		}
	}()
	if err := temp.Chmod(info.Mode().Perm()); err != nil {
		return fmt.Errorf("set linked worktree gitdir file mode: %w", err)
	}
	if _, err := fmt.Fprintf(temp, "gitdir: %s\n", gitDir); err != nil {
		return fmt.Errorf("write linked worktree gitdir file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close linked worktree gitdir file: %w", err)
	}
	closed = true
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("replace linked worktree gitdir file: %w", err)
	}
	return nil
}

func (l *LocalGit) nextQuarantinePath(path string) (string, error) {
	parent := filepath.Join(l.root, ".detent", "quarantine")
	base := SafeKey(filepath.Base(path))
	stamp := time.Now().UTC().Format(quarantineTimestampFormat)
	for i := range 100 {
		name := base + "-" + stamp
		if i > 0 {
			name += fmt.Sprintf("-%d", i)
		}
		candidate, err := validateWorkspacePath(l.root, filepath.Join(parent, name))
		if err != nil {
			return "", err
		}
		exists, _, err := pathExists(candidate)
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
	return "", errors.New("exhausted quarantine workspace path attempts")
}

func (l *LocalGit) quarantineWorkspaceCount(path string) (int, error) {
	parent := filepath.Join(l.root, ".detent", "quarantine")
	entries, err := os.ReadDir(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read quarantine directory: %w", err)
	}
	base := SafeKey(filepath.Base(path))
	count := 0
	for _, entry := range entries {
		if entry.IsDir() && quarantineEntryMatchesWorkspace(base, entry.Name()) {
			count++
		}
	}
	return count, nil
}

func quarantineEntryMatchesWorkspace(base string, name string) bool {
	suffix, ok := strings.CutPrefix(name, base+"-")
	if !ok {
		return false
	}
	stampEnd := strings.IndexByte(suffix, 'Z')
	if stampEnd < 0 {
		return false
	}
	stampEnd++
	if _, err := time.Parse(quarantineTimestampFormat, suffix[:stampEnd]); err != nil {
		return false
	}
	collision := suffix[stampEnd:]
	if collision == "" {
		return true
	}
	value, err := strconv.Atoi(strings.TrimPrefix(collision, "-"))
	return err == nil && strings.HasPrefix(collision, "-") && value > 0
}

func (l *LocalGit) branchExists(ctx context.Context, branch string) (bool, error) {
	_, err := l.runGit(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err == nil {
		return true, nil
	}

	var cmdErr *CommandError
	if errors.As(err, &cmdErr) && cmdErr.ExitCode == 1 {
		return false, nil
	}
	return false, err
}

func (l *LocalGit) deleteBranch(ctx context.Context, branch string, session bool, issue Issue) (bool, error) {
	branch = strings.TrimSpace(branch)
	if !l.autoBranch || branch == "" || !strings.HasPrefix(branch, autoBranchPrefix) {
		return false, nil
	}
	exists, err := l.branchExists(ctx, branch)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	if err := l.checkCleanupBranch(ctx, branch, session, issue); err != nil {
		return false, err
	}
	_, err = l.runGit(ctx, "branch", "-D", branch)
	return err == nil, err
}

func (l *LocalGit) isGitWorkspace(ctx context.Context, path string) bool {
	output, err := runGitAtWithEnv(ctx, path, gitDiscoveryBoundary(path), "rev-parse", "--is-inside-work-tree")
	return err == nil && strings.TrimSpace(output) == "true"
}

func (l *LocalGit) isSourceWorktree(ctx context.Context, path string) bool {
	workspaceCommon, err := gitCommonDirWithinRoot(ctx, path)
	if err != nil {
		return false
	}
	sourceCommon, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return false
	}
	return workspaceCommon == sourceCommon
}

func (l *LocalGit) removePath(ctx context.Context, path string) error {
	if err := l.uses.Stop(ctx, path); err != nil {
		return err
	}
	exists, _, err := pathExists(path)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}

	sourceWorktree := l.isSourceWorktree(ctx, path)
	if _, err := l.runGit(ctx, "worktree", "remove", "--force", path); err != nil {
		if sourceWorktree {
			return l.retrySourceWorktreeRemoveAfterPermissionRemediation(ctx, path, err)
		}
		if l.isGitWorkspace(ctx, path) {
			return fmt.Errorf("refusing to remove git workspace not managed by source: %s", path)
		}
		if owned, ownershipErr := l.cleanupOwnershipRecorded(ctx, path); ownershipErr != nil {
			return ownershipErr
		} else if !owned {
			return fmt.Errorf("refusing to remove unregistered workspace without Detent ownership evidence: %s", path)
		}
		if err := l.removeOwnedPath(l.root, path); err != nil {
			return &workspaceRemovalError{path: path, remediation: workspaceRemovalRemediation, err: err}
		}
		return nil
	}
	if exists, _, err := pathExists(path); err != nil {
		return err
	} else if exists {
		if !sourceWorktree {
			return fmt.Errorf("refusing to remove residual workspace without pre-removal source ownership: %s", path)
		}
		if err := l.removeOwnedPath(l.root, path); err != nil {
			return &workspaceRemovalError{path: path, remediation: workspaceRemovalRemediation, err: err}
		}
	}
	return nil
}

const workspaceRemovalRemediation = "ensure the Detent user owns the workspace, chmod writable directories inside it, then remove it or rerun Detent cleanup"

func (l *LocalGit) retrySourceWorktreeRemoveAfterPermissionRemediation(ctx context.Context, path string, removeErr error) error {
	path, chmodErr := remediateWorkspacePathPermissions(l.root, path)
	if chmodErr != nil {
		return &workspaceRemovalError{
			path:        path,
			remediation: workspaceRemovalRemediation,
			err:         errors.Join(removeErr, fmt.Errorf("remediate workspace permissions: %w", chmodErr)),
		}
	}
	if !l.isSourceWorktree(ctx, path) {
		if retryErr := l.removeOwnedPath(l.root, path); retryErr != nil {
			return &workspaceRemovalError{
				path:        path,
				remediation: workspaceRemovalRemediation,
				err:         errors.Join(removeErr, retryErr),
			}
		}
		return nil
	}
	if _, retryErr := l.runGit(ctx, "worktree", "remove", "--force", path); retryErr != nil {
		return &workspaceRemovalError{
			path:        path,
			remediation: workspaceRemovalRemediation,
			err:         retryErr,
		}
	}
	if exists, _, retryErr := pathExists(path); retryErr != nil {
		return &workspaceRemovalError{path: path, remediation: workspaceRemovalRemediation, err: retryErr}
	} else if exists {
		if retryErr := l.removeOwnedPath(l.root, path); retryErr != nil {
			return &workspaceRemovalError{path: path, remediation: workspaceRemovalRemediation, err: retryErr}
		}
	}
	return nil
}

func removeWorkspacePath(root string, path string) error {
	path, err := validateWorkspacePath(root, path)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if chmodErr := makeWorkspaceTreeRemovable(path); chmodErr != nil {
			return &workspaceRemovalError{
				path:        path,
				remediation: workspaceRemovalRemediation,
				err:         errors.Join(err, fmt.Errorf("remediate workspace permissions: %w", chmodErr)),
			}
		}
		if retryErr := os.RemoveAll(path); retryErr != nil {
			return &workspaceRemovalError{
				path:        path,
				remediation: workspaceRemovalRemediation,
				err:         retryErr,
			}
		}
	}
	if exists, _, err := pathExists(path); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("workspace path still exists after removal: %s", path)
	}
	return nil
}

func PrepareWorkerScratch(ctx context.Context, workspacePath string) (scratchPath string, err error) {
	return prepareWorkerScratch(ctx, workspacePath, "")
}

func prepareWorkerScratch(ctx context.Context, workspacePath, validationBase string) (scratchPath string, err error) {
	workspacePath, err = canonicalExistingPath(workspacePath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: resolve worker workspace: %w", ErrMissingWorkspace, err)
	}
	if err != nil {
		return "", fmt.Errorf("resolve worker workspace: %w", err)
	}
	base, scratchRoot := workerScratchBase(), WorkerScratchRoot(workspacePath)
	if validationBase != "" {
		base, scratchRoot = validationBase, validationScratchRoot(validationBase, workspacePath)
	}
	key := AttemptWorkspaceFromContext(ctx).Key()
	if key != "" {
		scratchRoot = filepath.Join(scratchRoot, key)
	}
	if err := ensurePrivateDirectories(base, scratchRoot); err != nil {
		return "", fmt.Errorf("create worker scratch: %w", err)
	}
	if key == "" {
		scratchPath = filepath.Join(scratchRoot, "attempt-"+uuid.NewString())
		err = os.Mkdir(scratchPath, 0o700)
	} else {
		scratchPath, err = os.MkdirTemp(scratchRoot, "scratch-")
	}
	if err != nil {
		return "", fmt.Errorf("create worker scratch: %w", err)
	}
	return scratchPath, nil
}

// RemoveWorkerScratchRoot removes every attempt scratch of a workspace, for
// callers that delete the workspace itself. The group directory is shared
// with sibling workspaces that may be creating scratch in it, so it stays.
func RemoveWorkerScratchRoot(workspacePath string) error {
	if err := os.RemoveAll(WorkerScratchRoot(workspacePath)); err != nil {
		return fmt.Errorf("remove worker scratch root: %w", err)
	}
	if base, err := ExistingExecutionScratchRoot(); err == nil && base != "" {
		root := validationScratchRoot(base, bestEffortCanonicalPath(workspacePath))
		if err := removeReleasedScratch(context.Background(), base, root); err != nil {
			return fmt.Errorf("remove validation scratch root: %w", err)
		}
	}
	return nil
}

// ensurePrivateDirectories creates base and every directory down to path, and
// refuses any component that is a symlink or writable by others, because the
// OS temp root may be shared between users.
func WorkerArtifactCleanupRoot(workspacePath, cleanupPath string) (string, error) {
	if strings.TrimSpace(workspacePath) == "" || strings.TrimSpace(cleanupPath) == "" {
		return workspacePath, nil
	}
	root := bestEffortCanonicalPath(workspacePath)
	if parent, ok := workerScratchParent(root, cleanupPath); ok {
		if _, err := validateWorkspacePath(parent, cleanupPath); err != nil {
			return "", err
		}
		return parent, nil
	}
	if _, err := validateWorkspacePath(root, cleanupPath); err != nil {
		return "", err
	}
	return root, nil
}

func CleanupWorkerScratch(ctx context.Context, workspacePath, scratchPath string) error {
	if strings.TrimSpace(scratchPath) == "" {
		return nil
	}
	workspacePath = bestEffortCanonicalPath(workspacePath)
	scratchRoot, ok := workerScratchParent(workspacePath, scratchPath)
	if !ok {
		return fmt.Errorf("remove worker scratch: %w", &PathError{Path: scratchPath, Root: WorkerScratchRoot(workspacePath), Reason: "worker scratch escapes root"})
	}
	if _, err := os.Lstat(scratchRoot); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := removeReleasedScratch(ctx, scratchRoot, scratchPath); err != nil {
		return fmt.Errorf("remove worker scratch: %w", err)
	}
	return nil
}

func CleanupOwnedPath(ctx context.Context, root, path string) error {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(path) == "" {
		return nil
	}
	for _, scratchRoot := range workerScratchRoots(root) {
		if !pathWithin(scratchRoot, filepath.Clean(path)) {
			continue
		}
		if _, err := os.Lstat(scratchRoot); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err := removeReleasedScratch(ctx, scratchRoot, path); err != nil {
			return fmt.Errorf("remove owned path: %w", err)
		}
		return nil
	}
	root, err := canonicalExistingPath(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve cleanup root: %w", err)
	}
	if err := removeReleasedScratch(ctx, root, path); err != nil {
		return fmt.Errorf("remove owned path: %w", err)
	}
	return nil
}

func removeReleasedScratch(ctx context.Context, root, path string) error {
	if runtime.GOOS == "darwin" {
		checked, err := validateWorkspacePath(root, path)
		if err != nil {
			return err
		}
		if err := detachScratchVolumes(ctx, checked); err != nil {
			return err
		}
	}
	err := removeWorkspacePath(root, path)
	if !errors.Is(err, fs.ErrPermission) || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return err
	}
	path, checkErr := validateWorkspacePath(root, path)
	if checkErr != nil {
		return errors.Join(err, checkErr)
	}
	ctx, cancel := context.WithTimeout(ctx, failedWorkspacePreservationTimeout)
	defer cancel()
	if reclaimErr := toolcache.ReclaimReleasedScratch(ctx, path); reclaimErr != nil {
		return errors.Join(err, reclaimErr)
	}
	return removeWorkspacePath(root, path)
}

func ReapWorkerArtifactPathProcesses(ctx context.Context, root string, path string, grace time.Duration) (int, error) {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(path) == "" {
		return 0, nil
	}
	root = bestEffortCanonicalPath(root)
	if _, ok := workerScratchParent(root, path); ok {
		return ReapProcesses(ctx, path, grace)
	}
	path, err := validateWorkspacePath(root, path)
	if err != nil {
		return 0, err
	}
	return ReapProcesses(ctx, path, grace)
}

func ReapWorkerArtifactProcesses(ctx context.Context, root string, path string, grace time.Duration) (int, error) {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(path) == "" {
		return 0, nil
	}
	for _, scratchRoot := range workerScratchRoots(root) {
		if !pathWithin(scratchRoot, filepath.Clean(path)) {
			continue
		}
		if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
			return ReapProcesses(ctx, filepath.Clean(path), grace)
		}
	}
	root, err := canonicalExistingPath(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if _, ok := workerScratchParent(root, path); ok {
		return ReapProcesses(ctx, path, grace)
	}
	path, err = validateWorkspacePath(root, path)
	if err != nil {
		return 0, err
	}
	return ReapProcesses(ctx, path, grace)
}

func remediateWorkspacePathPermissions(root string, path string) (string, error) {
	validated, err := validateWorkspacePath(root, path)
	if err != nil {
		return path, err
	}
	return validated, makeWorkspaceTreeRemovable(validated)
}

func makeWorkspaceTreeRemovable(path string) error {
	return filepath.WalkDir(path, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		mode := info.Mode().Perm()
		switch {
		case entry.IsDir():
			mode |= 0o700
		case runtime.GOOS == "windows":
			mode |= 0o600
		default:
			return nil
		}
		if err := os.Chmod(path, mode); err != nil { // #nosec G122 -- the path is confined by validateWorkspacePath and symlinks are skipped before chmod.
			return fmt.Errorf("chmod %s: %w", path, err)
		}
		return nil
	})
}

func (l *LocalGit) runHook(ctx context.Context, name string, command string, info Info, issue Issue) error {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	return l.executeHook(ctx, name, command, info, issue)
}

func (l *LocalGit) executeHook(ctx context.Context, name string, command string, info Info, issue Issue) error {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	timeout := l.hooks.Timeout
	if timeout == 0 {
		timeout = defaultHookTimeout
	}

	hookCtx := ctx
	cancel := func() {}
	if timeout > 0 {
		hookCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()

	l.logger.Info(
		"running workspace hook",
		slog.String("hook", name),
		slog.String("path", info.Path),
		slog.String("command", command),
	)

	owner, _, ownerErr := l.uses.Start(ctx, info.Path)
	if ownerErr != nil {
		return ownerErr
	}
	issue.hookOwner = owner
	var output []byte
	var err error
	exitCode := -1
	if toolcache.ManagedBuildFromContext(hookCtx) != "" {
		result, runErr := l.runValidationCommand(hookCtx, info, issue, command)
		output, err, exitCode = []byte(result.Output), runErr, result.ExitCode
		if err == nil && exitCode != 0 {
			err = fmt.Errorf("hook exited with status %d", exitCode)
		}
	} else {
		output, err = runHookCommand(hookCtx, command, l.hooks, info, issue)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	err = errors.Join(err, owner.CommandFinished(ctx, err))
	if err == nil {
		return nil
	}

	logPath, logErr := l.writeHookLog(name, command, info, exitCode, err, output)
	hookErr := &HookError{
		Hook:     name,
		Command:  command,
		Dir:      info.Path,
		ExitCode: exitCode,
		LogPath:  logPath,
		Output:   string(output),
		Err:      err,
	}
	if logErr != nil {
		l.logger.Warn(
			"workspace hook log write failed",
			slog.String("hook", name),
			slog.String("path", info.Path),
			slog.String("command", command),
			slog.Any("error", logErr),
		)
	}
	l.logger.Warn(
		"workspace hook failed",
		slog.String("hook", name),
		slog.String("path", info.Path),
		slog.String("command", command),
		slog.Int("exit_code", exitCode),
		slog.String("log_path", logPath),
	)
	return hookErr
}

func (l *LocalGit) writeHookLog(
	name string,
	command string,
	info Info,
	exitCode int,
	err error,
	output []byte,
) (string, error) {
	root := strings.TrimSpace(l.root)
	if root == "" {
		root = strings.TrimSpace(info.Path)
	}
	if root == "" {
		return "", errors.New("workspace hook log root is empty")
	}
	dir := filepath.Join(root, ".detent", "hook-logs", SafeKey(info.Key))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, hookLogFileName(name, time.Now().UTC(), os.Getpid()))

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "hook: %s\n", name)
	fmt.Fprintf(&buf, "command: %s\n", command)
	fmt.Fprintf(&buf, "working_directory: %s\n", info.Path)
	fmt.Fprintf(&buf, "exit_status: %d\n", exitCode)
	if err != nil {
		fmt.Fprintf(&buf, "error: %s\n", err)
	}
	fmt.Fprint(&buf, "\noutput:\n")
	fmt.Fprint(&buf, string(output))
	if len(output) > 0 && output[len(output)-1] != '\n' {
		fmt.Fprint(&buf, "\n")
	}

	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func hookLogFileName(name string, at time.Time, pid int) string {
	return at.Format("20060102T150405.000000000Z") + "-" + SafeKey(name) + fmt.Sprintf("-%d.log", pid)
}

func (l *LocalGit) runGit(ctx context.Context, args ...string) (string, error) {
	return runGitAt(ctx, l.sourceRoot, args...)
}

func gitDiscoveryBoundary(dir string) []string {
	return []string{"GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir)}
}

func gitCommonDir(ctx context.Context, dir string) (string, error) {
	return gitCommonDirWithEnv(ctx, dir, nil)
}

func gitCommonDirWithinRoot(ctx context.Context, dir string) (string, error) {
	return gitCommonDirWithEnv(ctx, dir, gitDiscoveryBoundary(dir))
}

func gitCommonDirWithEnv(ctx context.Context, dir string, env []string) (string, error) {
	output, err := gitexec.WithEnvCapture(ctx, dir, env, true, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir := strings.TrimSpace(output)
	if commonDir == "" {
		return "", errors.New("git common dir is empty")
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(dir, commonDir)
	}
	return canonicalExistingPath(commonDir)
}

func GitMetadataWritableRoots(ctx context.Context, workspacePath string) ([]string, error) {
	workspaceRoot, err := canonicalExistingPath(workspacePath)
	if err != nil {
		return nil, fmt.Errorf("workspace path: %w", err)
	}
	if _, err := os.Lstat(filepath.Join(workspaceRoot, ".git")); err != nil {
		return nil, fmt.Errorf("workspace git metadata: %w", err)
	}
	metadata, err := inspectGitMetadata(ctx, workspaceRoot)
	if err != nil {
		return nil, err
	}

	roots := []string{}
	seen := map[string]struct{}{}
	addRoot := func(path string) {
		if path == "" || path == metadata.commonDir || pathWithin(workspaceRoot, path) || !pathWithin(metadata.commonDir, path) {
			return
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		roots = append(roots, path)
	}

	addRoot(metadata.gitDir)
	addRoot(metadata.objectsDir)
	if !strings.HasPrefix(metadata.headRef, "refs/heads/") {
		return roots, nil
	}

	for _, prefix := range []string{"", "logs"} {
		path := filepath.Join(metadata.commonDir, prefix, filepath.FromSlash(metadata.headRef))
		parent, err := canonicalGitMetadataPath(filepath.Dir(path))
		if err != nil {
			return nil, fmt.Errorf("git branch metadata parent: %w", err)
		}
		path = filepath.Join(parent, filepath.Base(path))
		addRoot(path)
		addRoot(path + ".lock")
	}

	return roots, nil
}

type gitMetadata struct {
	commonDir  string
	gitDir     string
	objectsDir string
	headRef    string
}

func inspectGitMetadata(ctx context.Context, dir string) (gitMetadata, error) {
	output, err := runGitAtWithEnv(
		ctx,
		dir,
		gitDiscoveryBoundary(dir),
		"rev-parse",
		"--path-format=absolute",
		"--git-common-dir",
		"--git-dir",
		"--git-path", "objects",
		"--symbolic-full-name", "HEAD",
	)
	if err != nil {
		return gitMetadata{}, fmt.Errorf("inspect git metadata: %w", err)
	}
	fields := strings.Split(strings.TrimSpace(output), "\n")
	if len(fields) != 4 {
		return gitMetadata{}, fmt.Errorf("inspect git metadata: expected 4 fields, got %d", len(fields))
	}

	paths := make([]string, 3)
	for i, field := range fields[:3] {
		path, err := canonicalExistingPath(strings.TrimSpace(field))
		if err != nil {
			return gitMetadata{}, fmt.Errorf("inspect git metadata field %d: %w", i+1, err)
		}
		paths[i] = path
	}
	headRef := strings.TrimSpace(fields[3])
	if headRef == "" {
		return gitMetadata{}, errors.New("inspect git metadata: head ref is empty")
	}

	return gitMetadata{
		commonDir:  paths[0],
		gitDir:     paths[1],
		objectsDir: paths[2],
		headRef:    headRef,
	}, nil
}

func canonicalGitMetadataPath(path string) (string, error) {
	var missing []string
	for {
		canonical, err := canonicalExistingPath(path)
		if err == nil {
			for _, component := range slices.Backward(missing) {
				canonical = filepath.Join(canonical, component)
			}
			return canonical, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		missing = append(missing, filepath.Base(path))
		path = parent
	}
}

func hookEnv(info Info, issue Issue, stripGitHubTokens bool) []string {
	return workspaceCommandEnvironment(os.Environ(), info, issue, stripGitHubTokens)
}

func workspaceCommandEnvironment(inherited []string, info Info, issue Issue, stripGitHubTokens bool) []string {
	env := make([]string, 0, len(inherited)+len(workspaceEnvironmentKeys))
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		if key == hookproc.HookOwnerKey || stripGitHubTokens && isGitHubTokenKey(key) {
			continue
		}
		env = append(env, entry)
	}
	if issue.hookOwner != nil {
		env = append(env, hookproc.HookOwnerKey+"="+issue.hookOwner.Token())
	}
	variables := EnvironmentVariables(info, issue)
	for _, key := range workspaceEnvironmentKeys {
		env = append(env, key+"="+variables[key])
	}
	return env
}

func isGitHubTokenKey(key string) bool {
	switch key {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
		return true
	default:
		return false
	}
}

var workspaceEnvironmentKeys = [...]string{
	"DETENT_WORKSPACE",
	"DETENT_WORKSPACE_KEY",
	"DETENT_BRANCH",
	"DETENT_ISSUE_ID",
	"DETENT_ISSUE_IDENTIFIER",
	"WORKSPACE",
	"WORKSPACE_KEY",
	"BRANCH",
	"ISSUE_ID",
	"ISSUE_IDENTIFIER",
}

// EnvironmentVariables returns the workspace and issue identity exported to
// processes that operate on a workspace.
func EnvironmentVariables(info Info, issue Issue) map[string]string {
	return map[string]string{
		"DETENT_WORKSPACE":        info.Path,
		"DETENT_WORKSPACE_KEY":    info.Key,
		"DETENT_BRANCH":           info.Branch,
		"DETENT_ISSUE_ID":         issue.ID,
		"DETENT_ISSUE_IDENTIFIER": issue.Identifier,
		"WORKSPACE":               info.Path,
		"WORKSPACE_KEY":           info.Key,
		"BRANCH":                  info.Branch,
		"ISSUE_ID":                issue.ID,
		"ISSUE_IDENTIFIER":        issue.Identifier,
	}
}

func prepareRoot(path string) (string, error) {
	expanded, err := expandPath(path)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(expanded) == "" {
		return "", errors.New("workspace root is required")
	}
	if err := os.MkdirAll(expanded, 0o700); err != nil {
		return "", fmt.Errorf("create workspace root: %w", err)
	}
	return canonicalExistingPath(expanded)
}

func validateWorkspacePath(root string, path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("absolute workspace path: %w", err)
	}
	clean := filepath.Clean(abs)

	if info, err := os.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", &PathError{Path: clean, Root: root, Reason: "workspace path is a symlink"}
		}
		canonical, err := filepath.EvalSymlinks(clean)
		if err != nil {
			return "", fmt.Errorf("canonicalize workspace path: %w", err)
		}
		clean = filepath.Clean(canonical)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("inspect workspace path: %w", err)
	}

	if clean == root {
		return "", &PathError{Path: clean, Root: root, Reason: "workspace path equals root"}
	}

	rel, err := filepath.Rel(root, clean)
	if err != nil {
		return "", fmt.Errorf("relative workspace path: %w", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", &PathError{Path: clean, Root: root, Reason: "workspace path escapes root"}
	}

	return clean, nil
}

type Info = model.Info
type PhaseSource = model.PhaseSource
