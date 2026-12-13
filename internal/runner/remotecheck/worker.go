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
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultWorkerLeaseSec        = 120
	defaultWorkerRenewEvery      = 30 * time.Second
	defaultWorkerOutputLimit     = 64 << 10
	defaultWorkerLiveOutputLimit = 4 << 10
	defaultWorkerBufferLimit     = 256 << 10
	defaultCompleteTimeout       = 15 * time.Second
	maxConsecutiveRenewFailures  = 3
)

const (
	stopReasonNormal int32 = iota
	stopReasonCancelled
	stopReasonLeaseLost
)

type CommandRunner func(ctx context.Context, dir string, env []string, command string) (exitCode int, output string, err error)

type outputObserverContextKey struct{}

func WithOutputObserver(ctx context.Context, observer func([]byte)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, outputObserverContextKey{}, observer)
}

func OutputObserverFromContext(ctx context.Context) func([]byte) {
	if ctx == nil {
		return nil
	}
	observer, ok := ctx.Value(outputObserverContextKey{}).(func([]byte))
	if !ok {
		return nil
	}
	return observer
}

type Worker struct {
	Client          Client
	Checkout        *WarmCheckout
	RunnerID        string
	RunnerOS        string
	RunnerArch      string
	GoVersion       string
	Capabilities    []string
	AllowedCommands []string
	MaxOrgRunning   int
	LeaseSeconds    int
	RenewInterval   time.Duration
	RunCommand      CommandRunner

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

	job, claimed, err := w.Client.ClaimNextRemoteCheckJob(ctx, tracker.RemoteCheckJobClaimRequest{
		RunnerID:            w.RunnerID,
		RunnerOS:            runnerOS,
		RunnerArch:          runnerArch,
		Capabilities:        w.Capabilities,
		LeaseDurationSecond: leaseSec,
		MaxOrgRunning:       w.MaxOrgRunning,
	})
	if err != nil || !claimed {
		return false, err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var stopReason atomic.Int32
	liveOutput := &liveOutputTracker{
		buf: boundedBuffer{limit: defaultWorkerLiveOutputLimit * 2},
	}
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
				renewReq := tracker.RemoteCheckJobRenewRequest{
					RunnerID:            w.RunnerID,
					LeaseToken:          job.LeaseToken,
					LeaseDurationSecond: leaseSec,
				}
				var reportedBytes int64
				if summary, truncated, observedBytes, ok := liveOutput.pendingSnapshot(); ok {
					renewReq.OutputSummary = summary
					renewReq.OutputTruncated = truncated
					reportedBytes = observedBytes
				}
				resp, renewErr := w.Client.RenewRemoteCheckJobLease(runCtx, job.JobID, renewReq)
				if renewErr != nil {
					consecutiveFailures++
					if consecutiveFailures >= maxConsecutiveRenewFailures {
						stopReason.Store(stopReasonLeaseLost)
						cancelRun()
						return
					}
					continue
				}
				if reportedBytes > 0 {
					liveOutput.markReported(reportedBytes)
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
	} else {
		releaseActive := w.Checkout.AcquireActive()
		defer releaseActive()
		defer w.Checkout.CleanScratch(context.WithoutCancel(runCtx))
		if prep, prepErr := w.Checkout.Prepare(runCtx, job.HeadSHA, job.GitRef); prepErr != nil {
			exitCode = 1
			output = prepErr.Error()
			attribution = tracker.RemoteCheckFailureInstance
		} else {
			execFn := w.RunCommand
			if execFn == nil {
				execFn = defaultShellCommandRunner
			}
			var execErr error
			execCtx := WithOutputObserver(runCtx, liveOutput.observe)
			exitCode, output, execErr = execFn(execCtx, w.Checkout.Dir, prep.Env, job.Command)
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

type liveOutputTracker struct {
	mu                sync.Mutex
	buf               boundedBuffer
	totalBytes        int64
	lastReportedBytes int64
}

func (t *liveOutputTracker) observe(p []byte) {
	if len(p) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.append(p)
	t.totalBytes += int64(len(p))
}

func (t *liveOutputTracker) pendingSnapshot() (summary string, truncated bool, observedBytes int64, ok bool) {
	t.mu.Lock()
	if t.totalBytes == t.lastReportedBytes {
		t.mu.Unlock()
		return "", false, 0, false
	}
	raw := string(t.buf.data)
	observedBytes = t.totalBytes
	t.mu.Unlock()

	redacted := tracker.RedactGateOutput(strings.ToValidUTF8(raw, ""))
	summary, truncated = boundedUTF8Tail(redacted, defaultWorkerLiveOutputLimit)
	if observedBytes > int64(len(raw)) {
		truncated = true
	}
	if summary == "" {
		return "", false, 0, false
	}
	return summary, truncated, observedBytes, true
}

func (t *liveOutputTracker) markReported(observedBytes int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if observedBytes > t.lastReportedBytes {
		t.lastReportedBytes = observedBytes
	}
}

func boundedUTF8Tail(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:], true
}

type boundedBuffer struct {
	limit   int
	data    []byte
	onWrite func([]byte)
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.onWrite != nil && len(p) > 0 {
		b.onWrite(p)
	}
	b.append(p)
	return len(p), nil
}

func (b *boundedBuffer) append(p []byte) {
	if b.limit <= 0 {
		return
	}
	if len(p) >= b.limit {
		b.data = append(b.data[:0], p[len(p)-b.limit:]...)
		return
	}
	if overflow := len(b.data) + len(p) - b.limit; overflow > 0 {
		copy(b.data, b.data[overflow:])
		b.data = b.data[:len(b.data)-overflow]
	}
	b.data = append(b.data, p...)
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
	buf := &boundedBuffer{
		limit:   defaultWorkerBufferLimit,
		onWrite: OutputObserverFromContext(ctx),
	}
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
		"no space left on device",
		"enospc",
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
