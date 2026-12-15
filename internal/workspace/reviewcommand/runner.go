package reviewcommand

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/gotestreceipt"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/reviewoutput"
	"github.com/digitaldrywood/detent/internal/workspace/validationcmd"
)

const (
	SourcePageBytes = reviewoutput.SourcePageBytes

	WorktreeReworkBasePrefix = "refs/worktree/detent-rework-base/"
	WorktreeReworkDefaultRef = WorktreeReworkBasePrefix + "default"
)

type OutputRange = reviewoutput.Range

type outputRangeKey struct{}

func WithOutputRange(ctx context.Context, selection OutputRange) context.Context {
	return context.WithValue(ctx, outputRangeKey{}, selection)
}

func OutputRangeFromContext(ctx context.Context) (OutputRange, bool) {
	selection, ok := ctx.Value(outputRangeKey{}).(OutputRange)
	return selection, ok
}

type outputActivityKey struct{}

func WithOutputActivityObserver(ctx context.Context, observe func()) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, outputActivityKey{}, observe)
}

func OutputActivityObserverFromContext(ctx context.Context) func() {
	if observe, ok := ctx.Value(outputActivityKey{}).(func()); ok {
		return observe
	}
	return nil
}

type exitActivityKey struct{}

func WithExitActivityObserver(ctx context.Context, observe func()) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, exitActivityKey{}, observe)
}

func ExitActivityObserverFromContext(ctx context.Context) func() {
	if observe, ok := ctx.Value(exitActivityKey{}).(func()); ok {
		return observe
	}
	return nil
}

type outputActivityWriter struct {
	dst     io.Writer
	observe func()
}

func (w *outputActivityWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n > 0 && w.observe != nil {
		w.observe()
	}
	return n, err
}

type Process interface {
	Started(context.Context, procgroup.Identity) error
	Finished(context.Context, gate.CommandResult, error) error
}

type HookOwner interface {
	ConfigureCommand(*exec.Cmd)
	OnExit(func(context.Context) error)
}

type SourceTarget struct {
	HeadSHA         string
	BaseRef         string
	ProgressBaseRef string
	NativeRework    bool
}

type Request struct {
	HeadSHA               string
	BaseRef               string
	ProgressBaseRef       string
	NativeRework          bool
	IsolateReviewCommands bool
	NativeAttempt         bool
	HookOwner             HookOwner
}

type Runner struct {
	Root                string
	SourceRoot          string
	Shell               string
	Logger              *slog.Logger
	PreservationTimeout time.Duration

	NormalizeInfo          func(model.Info) (model.Info, error)
	Head                   func(context.Context, model.Info) (string, error)
	AcquireSourceOperation func(context.Context) (func(), error)
	RemoveLandingWorktree  func(context.Context, string, string) error
	HookEnv                func(model.Info) []string
	CommandEnv             func(inherited []string, info model.Info) []string
	ReserveProcess         func(context.Context, model.Info, string) (Process, error)
	RetireProcess          func(context.Context, *exec.Cmd, procgroup.Identity) error
	PrepareExecutionRoot   func() (string, error)
	PrepareWorkerScratch   func(context.Context, string, string) (string, error)
	CleanupWorkerScratch   func(context.Context, string, string) error
	ReapScratchProcesses   func(context.Context, string, string, time.Duration) (int, error)
	PrepareIsolatedVolume  func(context.Context, string, string) (string, error)
	GitCommonDir           func(context.Context, string) (string, error)
	StartGoTestReceipts    func(context.Context, *exec.Cmd, string, string) *gotestreceipt.Session
	FinishGoTestReceipts   func(context.Context, *gotestreceipt.Session, *gate.CommandResult)
}

func (r *Runner) PrepareNoChangeReview(ctx context.Context, info model.Info, expected string) (model.Info, string, func() error, error) {
	noop := func() error { return nil }
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return info, "", noop, nil
	}
	normalized, err := r.NormalizeInfo(info)
	if err != nil {
		return model.Info{}, "", noop, err
	}
	checkedOut, err := r.Head(ctx, normalized)
	if err != nil {
		return model.Info{}, "", noop, err
	}
	checkedOut = strings.TrimSpace(checkedOut)
	if checkedOut == "" || checkedOut == expected {
		return info, "", noop, nil
	}
	checkedOutTree, err := gitexec.Run(ctx, normalized.Path, "rev-parse", "--verify", checkedOut+"^{tree}")
	if err != nil {
		return info, "", noop, nil
	}
	expectedTree, err := gitexec.Run(ctx, normalized.Path, "rev-parse", "--verify", expected+"^{tree}")
	if err != nil || strings.TrimSpace(checkedOutTree) == "" || strings.TrimSpace(checkedOutTree) != strings.TrimSpace(expectedTree) {
		return info, "", noop, nil
	}
	scratch, err := os.MkdirTemp(r.Root, "nochange-review-*")
	if err != nil {
		return model.Info{}, "", noop, fmt.Errorf("prepare no-change review scratch: %w", err)
	}
	basePath := filepath.Join(scratch, filepath.Base(normalized.Path))
	release, err := r.AcquireSourceOperation(ctx)
	if err != nil {
		return model.Info{}, "", noop, errors.Join(err, os.Remove(scratch))
	}
	_, addErr := gitexec.Run(ctx, normalized.Path, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", basePath, expected)
	if addErr != nil {
		err := rollbackNoChangeReviewWorktree(ctx, basePath, scratch, addErr, func(cleanupCtx context.Context, path string) error {
			return r.RemoveLandingWorktree(cleanupCtx, r.SourceRoot, path)
		})
		release()
		return model.Info{}, "", noop, err
	}
	release()
	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		rel, lockErr := r.AcquireSourceOperation(cleanupCtx)
		if lockErr != nil {
			return lockErr
		}
		defer rel()
		if err := r.RemoveLandingWorktree(cleanupCtx, r.SourceRoot, basePath); err != nil {
			return err
		}
		if err := os.Remove(scratch); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	reviewInfo := normalized
	reviewInfo.Path = basePath
	reviewInfo.Branch = ""
	return reviewInfo, basePath, cleanup, nil
}

func rollbackNoChangeReviewWorktree(ctx context.Context, basePath, scratch string, addErr error, remove func(context.Context, string) error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	var cleanupErr error
	if rmErr := remove(cleanupCtx, basePath); rmErr != nil {
		cleanupErr = rmErr
	} else if rmDirErr := os.Remove(scratch); rmDirErr != nil && !errors.Is(rmDirErr, os.ErrNotExist) {
		cleanupErr = rmDirErr
	}
	return errors.Join(fmt.Errorf("checkout no-change review base: %w", addErr), cleanupErr)
}

func (r *Runner) Environment(ctx context.Context, info model.Info, validation string) gate.CheckEnvironment {
	return r.Evidence(ctx, info, validation).Environment
}

func (r *Runner) Evidence(ctx context.Context, info model.Info, validation string) *gate.CommandEvidence {
	normalized, err := r.NormalizeInfo(info)
	if err != nil {
		return &gate.CommandEvidence{Checks: []gate.CheckObservation{}}
	}
	command := commandshell.Command(ctx, "", r.Shell)
	command.Dir = normalized.Path
	command.Env = r.HookEnv(normalized)
	r.applyValidationGoBudget(ctx, command)
	return validationInputs(command).Evidence(ctx, validation)
}

func validationInputs(cmd *exec.Cmd) validationcmd.Inputs {
	return validationcmd.Inputs{Dir: cmd.Dir, Path: cmd.Path, Args: cmd.Args, Env: cmd.Env}
}

func (r *Runner) applyValidationGoBudget(ctx context.Context, command *exec.Cmd) {
	variables, err := validationcmd.GoBudget(ctx, command.Environ())
	if err != nil {
		r.Logger.Warn("go build budget unavailable; validation Go commands run unqueued", "error", err)
		return
	}
	procgroup.SetEnvironment(command, procgroup.Environment{Variables: variables})
}

func (r *Runner) RunReview(ctx context.Context, info model.Info, req Request, command string) (result gate.CommandResult, resultErr error) {
	defer func() { gate.ObservePipelineCommand(ctx, &result) }()
	if strings.TrimSpace(command) == "" || strings.TrimSpace(req.HeadSHA) == "" {
		return gate.CommandResult{}, errors.New("review command requires a command and immutable head")
	}
	normalized, err := r.NormalizeInfo(info)
	if err != nil {
		return gate.CommandResult{}, err
	}
	return validationcmd.RunReview(ctx, normalized.Path, req.HeadSHA, command, func(ctx context.Context, command string) (gate.CommandResult, error) {
		return r.RunValidation(ctx, normalized, req, command)
	})
}

func validReadSourceArgs(args []string) bool {
	if len(args) < 4 || args[0] != "--no-pager" || args[1] != "--literal-pathspecs" {
		return false
	}
	switch args[2] {
	case "show":
		return len(args) == 6 && args[3] == "--no-ext-diff" && args[4] == "--no-textconv" && !strings.HasPrefix(args[5], "-")
	case "ls-tree":
		return len(args) == 8 && args[3] == "-r" && args[4] == "--name-only" && !strings.HasPrefix(args[5], "-") && args[6] == "--"
	default:
		return false
	}
}

func (r *Runner) ReadSource(ctx context.Context, info model.Info, req Request, command string, gitArgs []string, selection OutputRange) (result gate.CommandResult, resultErr error) {
	defer func() { gate.ObservePipelineCommand(ctx, &result) }()
	if strings.TrimSpace(command) == "" || strings.TrimSpace(req.HeadSHA) == "" {
		return gate.CommandResult{}, errors.New("review command requires a command and immutable head")
	}
	if selection.Offset < 0 || selection.Length < 1 || selection.Length > SourcePageBytes {
		return gate.CommandResult{}, errors.New("invalid review output range")
	}
	if !validReadSourceArgs(gitArgs) {
		return gate.CommandResult{}, errors.New("invalid review source git arguments")
	}
	normalized, err := r.NormalizeInfo(info)
	if err != nil {
		return gate.CommandResult{}, err
	}
	return validationcmd.RunReview(ctx, normalized.Path, req.HeadSHA, command, func(ctx context.Context, command string) (gate.CommandResult, error) {
		res := gate.CommandResult{
			Command:  command,
			ExitCode: -1,
			Evidence: &gate.CommandEvidence{Checks: []gate.CheckObservation{}},
		}
		args := make([]string, 0, len(gitArgs)+8)
		args = append(args, "-C", normalized.Path, "-c", "core.fsmonitor=false", "-c", "core.hooksPath="+os.DevNull, "-c", "log.showSignature=false")
		args = append(args, gitArgs...)
		cmd := exec.CommandContext(ctx, "git")
		cmd.Args = append([]string{"git"}, args...)
		cmd.Dir = normalized.Path
		cmd.WaitDelay = gitexec.WaitDelay
		cmd.Env = append(gitexec.IsolatedEnvironment(), "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0", "GIT_ATTR_NOSYSTEM=1")
		source := reviewoutput.Capture{Selection: selection}
		diagnostics := reviewoutput.Capture{Selection: OutputRange{Length: 4 * 1024}}
		cmd.Stdout, cmd.Stderr = &source, &diagnostics
		started := time.Now()
		res.StartedAt = started.UTC()
		wait, err := procgroup.StartLocalInspection(ctx, cmd)
		if err != nil {
			return res, fmt.Errorf("start review source read: %w", err)
		}
		res.Execution = "executed"
		err = wait()
		res.FinishedAt = time.Now().UTC()
		res.DurationNS = time.Since(started).Nanoseconds()
		if err == nil {
			res.Output, res.OutputTruncated = source.Result()
			if diagnostics.Total > 0 {
				res.Output += "\n[git diagnostics]\n" + string(diagnostics.Page)
			}
		} else {
			res.Output = string(source.Page) + string(diagnostics.Page)
			res.OutputTruncated = source.Total > int64(len(source.Page))
		}
		res.OutputTruncated = res.OutputTruncated || diagnostics.Total > int64(len(diagnostics.Page))
		res.Evidence.Checks = gate.CheckObservations(res.Output)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if err != nil {
			var exited *exec.ExitError
			if errors.As(err, &exited) && exited.Exited() {
				res.ExitCode = exited.ExitCode()
				return res, nil
			}
			return res, fmt.Errorf("review source read failed: %w", err)
		}
		res.ExitCode = 0
		return res, nil
	})
}

func (r *Runner) RunBase(ctx context.Context, info model.Info, req Request, base, command string) (gate.CommandResult, error) {
	return validationcmd.RunBase(ctx, info.Path, base, func() (string, error) {
		return r.PrepareWorkerScratch(ctx, info.Path, "")
	}, func(path string) (gate.CommandResult, error) {
		info.Path = path
		req.HeadSHA = base
		return r.RunValidation(ctx, info, req, command)
	})
}

func (r *Runner) RunValidation(ctx context.Context, info model.Info, req Request, command string) (result gate.CommandResult, resultErr error) {
	result.Command = command
	result.ExitCode = -1
	if r.ReserveProcess == nil && req.NativeAttempt {
		return result, errors.New("native host validation requires a fenced session owner")
	}
	selection, paged := OutputRangeFromContext(ctx)
	if paged && (selection.Offset < 0 || selection.Length < 1 || selection.Length > SourcePageBytes) {
		return result, errors.New("invalid review output range")
	}
	cache, pinRoot := toolcache.WorkerBuildCache(ctx), os.Getenv(toolcache.PinScratchRootEnvironment)
	cacheNamespace := os.Getenv(toolcache.BuildCacheNamespaceEnvironment)
	policy, pinned := isolation.FromContext(ctx)
	nativeTrusted := pinned && policy.Tier == isolation.NativeTrusted
	isolateCache := !nativeTrusted && (cache != "" || cacheNamespace != "" || pinRoot != "")
	isolateCommand := isolateCache && req.HookOwner == nil
	if isolateCache {
		root, err := r.PrepareExecutionRoot()
		if err != nil {
			return result, err
		}
		if pinRoot != "" && pinRoot != root {
			return result, errors.New("validation requires the runner execution scratch root")
		}
		pinRoot = root
	}
	scratch, err := r.PrepareWorkerScratch(ctx, info.Path, pinRoot)
	if err != nil {
		return result, err
	}
	var process Process
	var startedCommand bool
	var groupCleanupErr error
	defer func() {
		if owner := req.HookOwner; owner != nil {
			status := gate.CommandResult{ExitCode: result.ExitCode, StartedAt: result.StartedAt, FinishedAt: result.FinishedAt, DurationNS: result.DurationNS}
			owner.OnExit(func(cleanup context.Context) error {
				if groupCleanupErr != nil {
					return groupCleanupErr
				}
				if err := r.CleanupWorkerScratch(cleanup, info.Path, scratch); err != nil {
					return err
				}
				if process != nil {
					return process.Finished(cleanup, status, nil)
				}
				return nil
			})
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.PreservationTimeout)
		defer cancel()
		cleanupErr := groupCleanupErr
		if startedCommand && (process != nil || toolcache.WorkerBuildCache(ctx) != "") {
			_, err := r.ReapScratchProcesses(cleanupCtx, info.Path, scratch, procgroup.DefaultTerminationGrace)
			cleanupErr = errors.Join(cleanupErr, err)
		}
		if cleanupErr == nil {
			cleanupErr = r.CleanupWorkerScratch(cleanupCtx, info.Path, scratch)
		}
		resultErr = errors.Join(resultErr, cleanupErr)
		if process != nil {
			resultErr = errors.Join(resultErr, process.Finished(cleanupCtx, result, cleanupErr))
		}
	}()
	if r.ReserveProcess != nil {
		process, err = r.ReserveProcess(ctx, info, scratch)
		if err != nil {
			return result, fmt.Errorf("reserve host validation process: %w", err)
		}
	}
	if process == nil && req.NativeAttempt {
		return result, errors.New("native validation has no fenced session")
	}
	commandScratch := scratch
	if isolateCache {
		commandScratch, err = r.PrepareIsolatedVolume(ctx, pinRoot, scratch)
		if err != nil {
			return result, err
		}
	}
	variables, err := toolcache.ValidationEnvironment(ctx, commandScratch)
	if err != nil {
		return result, err
	}
	commandInfo := info
	privateSource := isolateCommand && (runtime.GOOS == "linux" || runtime.GOOS == "darwin")
	if privateSource {
		var release func() error
		ctx, release, err = validationcmd.ReserveValidationScratch(ctx, pinRoot)
		if err != nil {
			return result, err
		}
		defer func() { resultErr = errors.Join(resultErr, release()) }()
		commandInfo.Path, err = PreparePrivateSource(ctx, info.Path, commandScratch, SourceTarget{
			HeadSHA:         req.HeadSHA,
			BaseRef:         req.BaseRef,
			ProgressBaseRef: req.ProgressBaseRef,
			NativeRework:    req.NativeRework,
		})
	} else if req.IsolateReviewCommands {
		commandInfo.Path, err = validationcmd.PrepareIsolatedSource(ctx, info.Path, commandScratch, req.HeadSHA)
	}
	if err != nil {
		return result, err
	}
	cmd := commandshell.Command(ctx, command, r.Shell)
	cmd.Dir = commandInfo.Path
	inherited := os.Environ()
	if isolateCache {
		inherited = validationcmd.RestrictedEnvironment(inherited, commandScratch)
	}
	cmd.Env = r.CommandEnv(inherited, commandInfo)
	r.applyValidationGoBudget(ctx, cmd)
	cmd.WaitDelay = gitexec.WaitDelay
	if len(variables) > 0 {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: variables})
	}
	if req.IsolateReviewCommands {
		procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"GIT_ALLOW_PROTOCOL": ""}})
		if privateSource {
			ctx = validationcmd.WithReviewSource(ctx)
			procgroup.SetEnvironment(cmd, procgroup.Environment{Variables: map[string]string{"GIT_OPTIONAL_LOCKS": "0"}})
		}
	}
	procgroup.SetTempDir(cmd, commandScratch)
	if isolateCache {
		validationcmd.PrepareBuildCacheEnvironment(cmd, commandScratch, cache != "")
	}
	if !paged && !isolateCache && r.StartGoTestReceipts != nil {
		if session := r.StartGoTestReceipts(ctx, cmd, commandInfo.Path, scratch); session != nil {
			defer func() { r.FinishGoTestReceipts(ctx, session, &result) }()
		}
	}
	procgroup.Configure(ctx, cmd)
	inputs := validationInputs(cmd)
	result.Evidence = inputs.Evidence(ctx, command)
	if !result.Evidence.Environment.Known() {
		result.Evidence = inputs.Environment(ctx)
	}
	pinScratch := variables[toolcache.PinScratchEnvironment]
	bindPins := pinScratch != "" && (runtime.GOOS == "darwin" || runtime.GOOS == "linux")
	if isolateCommand {
		readOnly := []string{cmd.Path}
		if r.SourceRoot != "" && !req.IsolateReviewCommands && !privateSource {
			common, err := r.GitCommonDir(ctx, r.SourceRoot)
			if err != nil {
				return result, fmt.Errorf("resolve validation Git directory: %w", err)
			}
			readOnly = append(readOnly, common)
		}
		if program := variables["GOCACHEPROG"]; cache != "" {
			executable, ok := toolcache.ManagedProgramExecutable(program)
			if !ok {
				return result, errors.New("invalid managed validation cache program")
			}
			readOnly = append(readOnly, executable)
		}
		moduleCache := os.Getenv("GOMODCACHE")
		if moduleCache == "" {
			paths, err := toolcache.Resolve(ctx)
			if err != nil {
				return result, fmt.Errorf("resolve validation Go caches: %w", err)
			}
			moduleCache = paths.Modules
		}
		var pinMaintenance string
		if bindPins {
			pinMaintenance, err = os.Executable()
			if err != nil {
				return result, fmt.Errorf("resolve validation pin maintenance executable: %w", err)
			}
			if runtime.GOOS == "linux" {
				readOnly = append(readOnly, pinMaintenance)
				toolcache.WrapValidationPinMaintenance(cmd, pinMaintenance)
			}
		}
		closeSandbox, err := validationcmd.IsolateBuildCache(ctx, cmd, cache, cacheNamespace, pinRoot, moduleCache, commandScratch, readOnly...)
		if err != nil {
			return result, err
		}
		defer func() { resultErr = errors.Join(resultErr, closeSandbox()) }()
		if bindPins && runtime.GOOS == "darwin" {
			toolcache.WrapValidationPinMaintenance(cmd, pinMaintenance)
		}
	}
	r.Logger.Info("validating workspace", "workspace_path", info.Path, "command", command)
	started := time.Now()
	result.StartedAt = started.UTC()
	var output bytes.Buffer
	var stdout, stderr io.Writer = &output, &output
	source := reviewoutput.Capture{Selection: selection}
	diagnostics := reviewoutput.Capture{Selection: OutputRange{Length: 4 * 1024}}
	if paged {
		stdout, stderr = &source, &diagnostics
	}
	observe := OutputActivityObserverFromContext(ctx)
	if observe != nil {
		if paged {
			stdout = &outputActivityWriter{dst: stdout, observe: observe}
			stderr = &outputActivityWriter{dst: stderr, observe: observe}
		} else {
			shared := &outputActivityWriter{dst: stdout, observe: observe}
			stdout, stderr = shared, shared
		}
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if req.HookOwner != nil {
		req.HookOwner.ConfigureCommand(cmd)
	}
	launchCtx := ctx
	var identity procgroup.Identity
	if process != nil || bindPins {
		launchCtx = procgroup.WithStartAcknowledgement(ctx, func(observed procgroup.Identity) error {
			identity = observed
			if bindPins {
				if err := toolcache.BindValidationPinOwner(pinScratch, observed); err != nil {
					return fmt.Errorf("bind validation cache pins: %w", err)
				}
			}
			if process != nil {
				return process.Started(ctx, observed)
			}
			return nil
		})
	}
	if err := procgroup.StartAuthorized(launchCtx, cmd); err != nil {
		groupCleanupErr = procgroup.StartRollbackCleanup(err)
		return result, fmt.Errorf("start validation command: %w", err)
	}
	startedCommand = true
	result.Execution = "executed"
	exitObserver := ExitActivityObserverFromContext(ctx)
	if exitObserver == nil {
		exitObserver = observe
	}
	notifyExit := func() {
		if exitObserver != nil && ctx.Err() == nil {
			exitObserver()
		}
	}
	if process != nil && req.HookOwner == nil {
		err = cmd.Wait()
		notifyExit()
		retire := r.RetireProcess
		if retire == nil {
			retire = procgroup.RetireOwned
		}
		groupCleanupErr = retire(ctx, cmd, identity)
	} else {
		err = procgroup.Wait(cmd)
		notifyExit()
	}
	if req.HookOwner != nil && errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil
	}
	result.FinishedAt = time.Now().UTC()
	result.DurationNS = time.Since(started).Nanoseconds()
	result.Output = tracker.RedactGateOutput(output.String())
	if paged {
		if err == nil {
			result.Output, result.OutputTruncated = source.Result()
			if diagnostics.Total > 0 {
				result.Output += "\n[git diagnostics]\n" + string(diagnostics.Page)
			}
		} else {
			result.Output = string(source.Page) + string(diagnostics.Page)
			result.OutputTruncated = source.Total > int64(len(source.Page))
		}
		result.OutputTruncated = result.OutputTruncated || diagnostics.Total > int64(len(diagnostics.Page))
	}
	result.Evidence.Checks = gate.CheckObservations(result.Output)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if req.IsolateReviewCommands && (!privateSource || runtime.GOOS != "linux") {
		unchanged, err := validationcmd.IsolatedSourceUnchanged(ctx, commandInfo.Path, req.HeadSHA)
		if err != nil {
			return result, err
		}
		if !unchanged {
			result.ExitCode = 1
			result.Output += "\nValidation command modified the reviewed source."
			return result, nil
		}
	}
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) && exited.Exited() {
			result.ExitCode = exited.ExitCode()
			return result, nil
		}
		return result, fmt.Errorf("validation command failed: %w: %s", err, result.Output)
	}
	result.ExitCode = 0
	return result, nil
}

func PreparePrivateSource(ctx context.Context, source, scratch string, target SourceTarget) (string, error) {
	baseBranch := strings.TrimSpace(target.ProgressBaseRef)
	if baseBranch == "" && target.NativeRework && gitexec.ValidHead(target.BaseRef) {
		var err error
		baseBranch, err = recordedValidationTarget(ctx, source, target.BaseRef)
		if err != nil {
			return "", err
		}
	}
	return validationcmd.PreparePrivateSource(ctx, source, scratch, target.HeadSHA, target.BaseRef, baseBranch)
}

func recordedValidationTarget(ctx context.Context, path, base string) (string, error) {
	const branchPrefix = WorktreeReworkBasePrefix + "refs/heads/"
	if target, err := gitexec.ReadPublicationSource(ctx, path, "symbolic-ref", "--quiet", "--no-recurse", WorktreeReworkDefaultRef); err == nil {
		if branch, ok := strings.CutPrefix(strings.TrimSpace(target), branchPrefix); ok {
			return branch, nil
		}
		return "", nil
	}
	refs, err := gitexec.ReadPublicationSource(ctx, path, "for-each-ref", "--count=2", "--points-at="+base, "--format=%(refname)", branchPrefix)
	if err != nil {
		return "", fmt.Errorf("read recorded validation target: %w", err)
	}
	if matches := strings.Fields(refs); len(matches) == 1 {
		return strings.TrimPrefix(matches[0], branchPrefix), nil
	}
	return "", nil
}

func AttributeCommandFailure(result *gate.CommandResult, base string, reproduction gate.CommandResult, err error) {
	validationcmd.AttributeCommandFailure(result, base, reproduction, err)
}
