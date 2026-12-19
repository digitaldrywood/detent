package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type UsageExecution interface {
	RecordUsage(context.Context, tracker.NativeUsage) error
}

type ProcessUsageExecution interface {
	RecordProcessUsage(procgroup.Usage)
}

type usagePricer func(model string, input, cachedInput, output int64, backendKind string) float64

const (
	usageCurrency             = "USD"
	usageReportMaxAttempts    = 4
	usageReportAttemptTimeout = 5 * time.Second
	usageReportBaseBackoff    = 100 * time.Millisecond
	usageReportMaxBackoff     = time.Second
)

var (
	textTurnUsageSeq              atomic.Uint64
	ErrUsageReconciliationPending = errors.New("pending Hub usage reconciliation")
)

type PendingUsageError struct {
	Err error
}

func (e *PendingUsageError) Error() string {
	if e == nil || e.Err == nil {
		return ErrUsageReconciliationPending.Error()
	}
	return fmt.Sprintf("%s: %v", ErrUsageReconciliationPending, e.Err)
}

func (e *PendingUsageError) Unwrap() []error {
	if e == nil || e.Err == nil {
		return []error{ErrUsageReconciliationPending}
	}
	return []error{ErrUsageReconciliationPending, e.Err}
}

func (e *PendingUsageError) isPendingUsageError() {}

func WithoutPendingUsageError(err error) error {
	filtered, _ := withoutPendingUsageError(err)
	return filtered
}

func withoutPendingUsageError(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	if _, ok := err.(interface{ isPendingUsageError() }); ok {
		return nil, true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		if len(children) > 0 {
			var kept []error
			changed := false
			for _, child := range children {
				filtered, childChanged := withoutPendingUsageError(child)
				if childChanged {
					changed = true
				}
				if filtered != nil {
					kept = append(kept, filtered)
				}
			}
			if changed {
				return errors.Join(kept...), true
			}
		}
		return err, false
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		inner := single.Unwrap()
		filtered, changed := withoutPendingUsageError(inner)
		if !changed {
			return err, false
		}
		if filtered == nil {
			return nil, true
		}
		return filtered, true
	}
	if errors.Is(err, ErrUsageReconciliationPending) {
		return nil, true
	}
	return err, false
}

func textTurnUsageSourceID() string {
	return "text_" + strconv.FormatUint(textTurnUsageSeq.Add(1), 10)
}

func turnUsageEntry(result RunResult, sessionModel, backendKind string, price usagePricer, includeSession bool) (tracker.NativeUsage, bool) {
	model := strings.TrimSpace(agentselect.EffectiveModel(
		agentselect.EffectiveModel(result.RuntimeIdentity.ResolvedModel.Value, result.Model),
		strings.TrimSpace(sessionModel),
	))
	if model == "" {
		return tracker.NativeUsage{}, false
	}
	entry := tracker.NativeUsage{
		BillingMode:        result.BillingMode,
		ReportedCostMicros: result.ReportedCostMicros,
		CostSource:         result.CostSource,
		Provider:           tracker.UsageProviderID(backendKind),
		Model:              model,
		Input:              max(result.Tokens.InputTokens, 0),
		CachedInput:        max(result.Tokens.CachedInputTokens, 0),
		Output:             max(result.Tokens.OutputTokens, 0),
		Currency:           usageCurrency,
	}
	if entry.Input == 0 && entry.CachedInput == 0 && entry.Output == 0 && entry.ReportedCostMicros == nil && !includeSession {
		return tracker.NativeUsage{}, false
	}
	if price != nil {
		entry.CostEstimate = max(price(model, entry.Input, entry.CachedInput, entry.Output, backendKind), 0)
	}
	return entry, true
}

func sameUsagePayload(a, b tracker.NativeUsage) bool {
	a.SourceID, a.UsageKind, a.Revision, a.From, a.To, a.ReportedAt = "", "", 0, time.Time{}, time.Time{}, time.Time{}
	b.SourceID, b.UsageKind, b.Revision, b.From, b.To, b.ReportedAt = "", "", 0, time.Time{}, time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}

func IsRetryableUsageError(err error) bool {
	return isRetryableUsageError(err)
}

func isRetryableUsageError(err error) bool {
	if err == nil || errors.Is(err, ErrExecutionAuthorityUnavailable) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) {
		code := statusErr.HTTPStatusCode()
		return code >= http.StatusInternalServerError || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout
	}
	return false
}

func recordUsageWithRetry(ctx context.Context, recorder UsageExecution, entry tracker.NativeUsage) error {
	var err error
	for attempt := 1; attempt <= usageReportMaxAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, usageReportAttemptTimeout)
		err = recorder.RecordUsage(attemptCtx, entry)
		cancel()
		if err == nil || !isRetryableUsageError(err) || ctx.Err() != nil || attempt == usageReportMaxAttempts {
			return err
		}
		delay := JitteredFailureRetryDelay(failureRetryDelay(attempt, usageReportBaseBackoff, usageReportMaxBackoff))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, context.Cause(ctx))
		case <-timer.C:
		}
	}
	return err
}

type turnUsageReporter struct {
	baseline  TokenTotals
	sourceID  string
	revision  int64
	startedAt time.Time
	published *tracker.NativeUsage
	pending   *tracker.NativeUsage
}

func sessionUsageSourceID(sessionID int64, turn int) string {
	base := "session_" + strconv.FormatInt(sessionID, 10)
	if turn <= 1 {
		return base
	}
	return base + "_turn_" + strconv.Itoa(turn)
}

func (u *turnUsageReporter) report(ctx context.Context, execution Execution, result RunResult, model, backend string, price usagePricer, finished bool) error {
	recorder, ok := execution.(UsageExecution)
	if !ok || recorder == nil {
		return nil
	}
	result.Tokens.InputTokens = max(0, result.Tokens.InputTokens-u.baseline.InputTokens)
	result.Tokens.CachedInputTokens = max(0, result.Tokens.CachedInputTokens-u.baseline.CachedInputTokens)
	result.Tokens.OutputTokens = max(0, result.Tokens.OutputTokens-u.baseline.OutputTokens)
	entry, reportable := turnUsageEntry(result, model, backend, price, finished && result.TurnStarted && !result.TurnStartRefused)
	if !reportable {
		return nil
	}
	if u.sourceID == "" {
		return errors.New("publish Hub usage: session identity is required")
	}
	if u.published != nil && sameUsagePayload(*u.published, entry) {
		return nil
	}
	if u.pending != nil && sameUsagePayload(*u.pending, entry) {
		entry = *u.pending
	} else {
		u.revision++
		entry.SourceID, entry.UsageKind, entry.Revision, entry.From = u.sourceID, "incremental", u.revision, u.startedAt
		pending := entry
		u.pending = &pending
	}
	if err := recordUsageWithRetry(ctx, recorder, entry); err != nil {
		return fmt.Errorf("publish Hub usage: %w", err)
	}
	published := entry
	u.published = &published
	u.pending = nil
	return nil
}

type pendingUsageBufferKey struct{}

type pendingUsageBuffer struct {
	mu      sync.Mutex
	entries []tracker.NativeUsage
}

func withPendingUsageBuffer(ctx context.Context, buf *pendingUsageBuffer) context.Context {
	if buf == nil {
		return ctx
	}
	return context.WithValue(ctx, pendingUsageBufferKey{}, buf)
}

func pendingUsageBufferFromContext(ctx context.Context) *pendingUsageBuffer {
	if ctx == nil {
		return nil
	}
	buf, ok := ctx.Value(pendingUsageBufferKey{}).(*pendingUsageBuffer)
	if !ok {
		return nil
	}
	return buf
}

func (b *pendingUsageBuffer) retain(entry tracker.NativeUsage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.entries {
		existing := &b.entries[i]
		if existing.Provider == entry.Provider && existing.Model == entry.Model && existing.SourceID == entry.SourceID && entry.SourceID != "" {
			entry.Input = max(entry.Input, existing.Input)
			entry.CachedInput = max(entry.CachedInput, existing.CachedInput)
			entry.Output = max(entry.Output, existing.Output)
			entry.CostEstimate = max(entry.CostEstimate, existing.CostEstimate)
			entry.Revision = max(entry.Revision, existing.Revision)
			if !existing.From.IsZero() {
				entry.From = existing.From
			}
			if existing.ReportedCostMicros != nil && (entry.ReportedCostMicros == nil || *entry.ReportedCostMicros < *existing.ReportedCostMicros) {
				value := *existing.ReportedCostMicros
				entry.ReportedCostMicros = &value
			}
			*existing = entry
			return
		}
	}
	b.entries = append(b.entries, entry)
}

func (b *pendingUsageBuffer) snapshot() []tracker.NativeUsage {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.entries) == 0 {
		return nil
	}
	out := make([]tracker.NativeUsage, len(b.entries))
	copy(out, b.entries)
	return out
}

func (b *pendingUsageBuffer) remove(entry tracker.NativeUsage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.entries {
		if reflect.DeepEqual(b.entries[i], entry) {
			b.entries = append(b.entries[:i], b.entries[i+1:]...)
			return
		}
	}
}

func reconcilePendingUsage(ctx context.Context, execution Execution) error {
	buf := pendingUsageBufferFromContext(ctx)
	if buf == nil {
		return nil
	}
	pending := buf.snapshot()
	if len(pending) == 0 {
		return nil
	}
	recorder, ok := execution.(UsageExecution)
	if !ok || recorder == nil {
		return &PendingUsageError{Err: errors.New("usage execution is unavailable")}
	}
	for _, entry := range pending {
		if err := recordUsageWithRetry(ctx, recorder, entry); err != nil {
			return &PendingUsageError{Err: err}
		}
		buf.remove(entry)
	}
	return nil
}

func ReconcilePendingUsage(ctx context.Context, execution Execution, result *RunResult) error {
	if result == nil || len(result.PendingUsage) == 0 {
		return nil
	}
	recorder, ok := execution.(UsageExecution)
	if !ok || recorder == nil {
		return &PendingUsageError{Err: errors.New("usage execution is unavailable")}
	}
	for len(result.PendingUsage) > 0 {
		entry := result.PendingUsage[0]
		if err := recordUsageWithRetry(ctx, recorder, entry); err != nil {
			return &PendingUsageError{Err: err}
		}
		result.PendingUsage = result.PendingUsage[1:]
	}
	result.PendingUsage = nil
	return nil
}

func (r *Runner) reportCompletedTurnUsage(ctx context.Context, execution Execution, reporter *turnUsageReporter, result RunResult, model, backend string, price usagePricer, finished bool) error {
	err := reporter.report(ctx, execution, result, model, backend, price, finished)
	if err == nil {
		return nil
	}
	if !isRetryableUsageError(err) || reporter.pending == nil {
		return err
	}
	buf := pendingUsageBufferFromContext(ctx)
	if buf == nil {
		return &PendingUsageError{Err: err}
	}
	buf.retain(*reporter.pending)
	if r != nil && r.logger != nil {
		r.logger.Warn("deferred Hub usage reconciliation after transient failure", "source_id", reporter.pending.SourceID, "revision", reporter.pending.Revision, "error", err)
	}
	return nil
}
