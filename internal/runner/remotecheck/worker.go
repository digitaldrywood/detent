package remotecheck

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultWorkerLeaseSec       = 120
	defaultWorkerRenewEvery     = 30 * time.Second
	defaultWorkerOutputLimit    = 64 << 10
	defaultWorkerBufferLimit    = 256 << 10
	defaultCompleteTimeout      = 15 * time.Second
	maxConsecutiveRenewFailures = 3
)

const (
	stopReasonNormal int32 = iota
	stopReasonCancelled
	stopReasonLeaseLost
)

type CommandRunner func(ctx context.Context, dir string, env []string, command string) (exitCode int, output string, err error)

type Worker struct {
	Client        Client
	Checkout      *WarmCheckout
	RunnerID      string
	RunnerOS      string
	RunnerArch    string
	GoVersion       string
	Capabilities    []string
	AllowedCommands []string
	MaxOrgRunning   int
	LeaseSeconds  int
	RenewInterval time.Duration
	RunCommand    CommandRunner

	drainMu sync.Mutex
	drainCh chan struct{}
}

func (w *Worker) drainSignal() chan struct{} {
	w.drainMu.Lock()
	defer w.drainMu.Unlock()
	if w.drainCh == nil {
		w.drainCh = make(chan struct{})
	}
	return w.drainCh
}

func (w *Worker) BeginDrain() {
	if w == nil {
		return
	}
	w.drainMu.Lock()
	defer w.drainMu.Unlock()
	if w.drainCh == nil {
		w.drainCh = make(chan struct{})
	}
	select {
	case <-w.drainCh:
	default:
		close(w.drainCh)
	}
}

func (w *Worker) draining() bool {
	if w == nil {
		return false
	}
	select {
	case <-w.drainSignal():
		return true
	default:
		return false
	}
}

func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	if w.draining() {
		return false, nil
	}
	runnerOS := strings.TrimSpace(w.RunnerOS)
	if runnerOS == "" {
		runnerOS = runtime.GOOS
	}
	runnerArch := strings.TrimSpace(w.RunnerArch)
	if runnerArch == "" {
		runnerArch = runtime.GOARCH
	}
	goVersion := strings.TrimSpace(w.GoVersion)
	if goVersion == "" {
		goVersion = runtime.Version()
	}
	leaseSec := w.LeaseSeconds
	if leaseSec <= 0 {
		leaseSec = defaultWorkerLeaseSec
	}

	claimCtx, cancelClaim := context.WithCancel(ctx)
	claimWatchDone := make(chan struct{})
	drainCh := w.drainSignal()
	go func() {
		defer close(claimWatchDone)
		select {
		case <-drainCh:
			cancelClaim()
		case <-claimCtx.Done():
		}
	}()
	job, claimed, err := w.Client.ClaimNextRemoteCheckJob(claimCtx, tracker.RemoteCheckJobClaimRequest{
		RunnerID:            w.RunnerID,
		RunnerOS:            runnerOS,
		RunnerArch:          runnerArch,
		Capabilities:        w.Capabilities,
		LeaseDurationSecond: leaseSec,
		MaxOrgRunning:       w.MaxOrgRunning,
	})
	cancelClaim()
	<-claimWatchDone
	if err != nil {
		if ctx.Err() == nil && w.draining() {
			return false, nil
		}
		return false, err
	}
	if !claimed {
		return false, nil
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var stopReason atomic.Int32
	renewEvery := w.RenewInterval
	if renewEvery <= 0 {
		renewEvery = defaultWorkerRenewEvery
	}
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		ticker := time.NewTicker(renewEvery)
		defer ticker.Stop()
		consecutiveFailures := 0
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				resp, renewErr := w.Client.RenewRemoteCheckJobLease(runCtx, job.JobID, tracker.RemoteCheckJobRenewRequest{
					RunnerID:            w.RunnerID,
					LeaseToken:          job.LeaseToken,
					LeaseDurationSecond: leaseSec,
				})
				if renewErr != nil {
					consecutiveFailures++
					if consecutiveFailures >= maxConsecutiveRenewFailures {
						stopReason.Store(stopReasonLeaseLost)
						cancelRun()
						return
					}
					continue
				}
				consecutiveFailures = 0
				if resp.Cancelled {
					stopReason.Store(stopReasonCancelled)
					cancelRun()
					return
				}
			}
		}
	}()

	var (
		exitCode    int
		output      string
		attribution string
	)
	if !w.commandAllowed(job.Command) {
		exitCode = 1
		output = "refused unapproved check command"
		attribution = tracker.RemoteCheckFailureSource
	} else if !validRemoteCheckJobTrust(job) {
		exitCode = 1
		output = "refused untrusted remote check job requester or ref"
		attribution = tracker.RemoteCheckFailureSource
	} else if prep, prepErr := w.Checkout.Prepare(runCtx, job.HeadSHA, job.GitRef); prepErr != nil {
		exitCode = 1
		output = prepErr.Error()
		attribution = tracker.RemoteCheckFailureInstance
	} else {
		execFn := w.RunCommand
		if execFn == nil {
			execFn = defaultShellCommandRunner
		}
		var execErr error
		exitCode, output, execErr = execFn(runCtx, w.Checkout.Dir, prep.Env, job.Command)
		if execErr != nil {
			if output == "" {
				output = execErr.Error()
			}
			if exitCode == 0 {
				exitCode = 1
			}
		}
		if exitCode != 0 {
			attribution = classifyCheckFailure(output, execErr)
		}
	}

	cancelRun()
	<-renewDone

	reason := stopReason.Load()
	if reason == stopReasonCancelled {
		return true, nil
	}
	if reason == stopReasonLeaseLost || ctx.Err() != nil {
		attribution = tracker.RemoteCheckFailureInstance
		if exitCode == 0 {
			exitCode = 1
		}
	}

	redacted := tracker.RedactGateOutput(output)
	bounded, truncated := runtimeoutput.Diagnostic(redacted, defaultWorkerOutputLimit)
	completeCtx, stopComplete := context.WithTimeout(context.WithoutCancel(ctx), defaultCompleteTimeout)
	defer stopComplete()
	_, completeErr := w.Client.CompleteRemoteCheckJob(completeCtx, job.JobID, tracker.RemoteCheckJobCompleteRequest{
		RunnerID:           w.RunnerID,
		LeaseToken:         job.LeaseToken,
		ExitCode:           exitCode,
		OutputSummary:      bounded,
		OutputTruncated:    truncated,
		RunnerOS:           runnerOS,
		RunnerArch:         runnerArch,
		GoVersion:          goVersion,
		FailureAttribution: attribution,
	})
	return true, completeErr
}

func (w *Worker) RunLoop(ctx context.Context, pollInterval time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	drainCh := w.drainSignal()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if w.draining() {
			return nil
		}
		handled, err := w.RunOnce(ctx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if w.draining() {
			return nil
		}
		if handled {
			continue
		}
		jitter := cryptoJitter(pollInterval/4 + 1)
		timer := time.NewTimer(pollInterval + jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-drainCh:
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

type boundedBuffer struct {
	limit int
	data  []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	if len(p) >= b.limit {
		b.data = append(b.data[:0], p[len(p)-b.limit:]...)
		return len(p), nil
	}
	if overflow := len(b.data) + len(p) - b.limit; overflow > 0 {
		copy(b.data, b.data[overflow:])
		b.data = b.data[:len(b.data)-overflow]
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (w *Worker) commandAllowed(command string) bool {
	if len(w.AllowedCommands) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(command)
	for _, allowed := range w.AllowedCommands {
		if trimmed != "" && trimmed == strings.TrimSpace(allowed) {
			return true
		}
	}
	return false
}

func validRemoteCheckJobTrust(job tracker.RemoteCheckJob) bool {
	requester := strings.TrimSpace(job.RequestedByRunnerID)
	if !strings.HasPrefix(requester, "runner_") {
		return false
	}
	ref := strings.TrimSpace(job.GitRef)
	return strings.HasPrefix(ref, "refs/detent/checks/") || strings.HasPrefix(ref, "refs/detent/checkpoints/")
}

func defaultShellCommandRunner(ctx context.Context, dir string, env []string, command string) (int, string, error) {
	// #nosec G204 -- check command is allowlisted against the project's approved workflow gate and run in an isolated warm checkout
	cmd := exec.CommandContext(ctx, "bash", "--noprofile", "--norc", "-c", command)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = env
	}
	buf := &boundedBuffer{limit: defaultWorkerBufferLimit}
	cmd.Stdout = buf
	cmd.Stderr = buf
	runErr, cleanupErr := procgroup.RunOwned(ctx, cmd)
	output := string(buf.data)
	if runErr == nil {
		return 0, output, cleanupErr
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return exitErr.ExitCode(), output, nil
	}
	return 1, output, fmt.Errorf("run check command: %w", runErr)
}

func classifyCheckFailure(output string, err error) string {
	lower := strings.ToLower(output)
	if err != nil {
		lower += " " + strings.ToLower(err.Error())
	}
	for _, marker := range []string{
		"ext4-fs",
		"nbd0:",
		"read-only file system",
		"storage not ready",
		"input/output error",
		"sigbus",
		"signal: bus error",
	} {
		if strings.Contains(lower, marker) {
			return tracker.RemoteCheckFailureInstance
		}
	}
	return tracker.RemoteCheckFailureSource
}
