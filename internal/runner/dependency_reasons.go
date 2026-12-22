package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type DependencyReasonGenerator func(context.Context, string) (string, error)

type DependencyReasonExecution interface {
	SetDependencyReasonGenerator(DependencyReasonGenerator)
}

type dependencyReasonGeneratorKey struct{}

func WithDependencyReasonGenerator(ctx context.Context, generate DependencyReasonGenerator) context.Context {
	return context.WithValue(ctx, dependencyReasonGeneratorKey{}, generate)
}

func DependencyReasonGeneratorFromContext(ctx context.Context) DependencyReasonGenerator {
	generate, ok := ctx.Value(dependencyReasonGeneratorKey{}).(DependencyReasonGenerator)
	if !ok {
		return nil
	}
	return generate
}

func (r *Runner) dependencyReasonGenerator(backend AgentBackend, template AgentTurnRequest, execution Execution, backendKind string) DependencyReasonGenerator {
	return r.textGenerator(backend, template, execution, backendKind, 560, "Return only the requested sentence. Do not call tools or read files.")
}

func (r *Runner) textGenerator(backend AgentBackend, template AgentTurnRequest, execution Execution, backendKind string, maxBytes int, instructions string) DependencyReasonGenerator {
	return func(ctx context.Context, prompt string) (textResult string, returnErr error) {
		scratchRoot := template.TempDir
		if scratchRoot == "" {
			scratchRoot = os.TempDir()
		}
		scratchRoot, err := filepath.EvalSymlinks(scratchRoot)
		if err != nil {
			return "", fmt.Errorf("resolve text turn scratch root: %w", err)
		}
		scratch, err := os.MkdirTemp(scratchRoot, "detent-reason-")
		if err != nil {
			return "", fmt.Errorf("prepare dependency reason scratch: %w", err)
		}
		defer func() {
			if !UnretiredProviderSession(returnErr) && !errors.Is(returnErr, ErrWorkerProcessReap) {
				if removeErr := os.RemoveAll(scratch); removeErr != nil {
					returnErr = errors.Join(returnErr, removeErr)
				}
			}
		}()
		request := template
		request.Workspace = scratch
		request.TempDir = scratch
		request.Environment = r.withGoBudget(ctx, scratch, procgroup.Environment{Variables: serviceapi.RestrictedEnvironment()})
		request.ExtraWritableRoots = nil
		request.ExtraNetworkDomains = nil
		request.AllowLocalBinding = false
		request.Attachments = nil
		request.ConversationControl = nil
		request.Prompt = prompt
		request.ReadOnly = true
		request.TextOnly = true
		request.SupplementalTools = false
		request.Resume = AgentResume{}
		request.MaxTurns = 1
		request.ToolInstructions = instructions
		return r.generateTextTurn(ctx, backend, request, execution, backendKind, maxBytes, nil)
	}
}

var ErrGeneratedTextLimitExceeded = errors.New("generated text exceeds limit")

func (r *Runner) generateTextTurn(ctx context.Context, backend AgentBackend, request AgentTurnRequest, execution Execution, backendKind string, maxBytes int, onUpdate AgentUpdateHandler) (string, error) {
	text, _, err := r.generateTextTurnResult(ctx, backend, request, execution, backendKind, maxBytes, onUpdate)
	return text, err
}

func (r *Runner) generateTextTurnResult(ctx context.Context, backend AgentBackend, request AgentTurnRequest, execution Execution, backendKind string, maxBytes int, onUpdate AgentUpdateHandler) (string, AgentTurnResult, error) {
	text, _, _, _, result, err := r.generateTextTurnCore(ctx, backend, request, execution, backendKind, maxBytes, false, "", "", onUpdate)
	return text, result, err
}

func (r *Runner) generateBoundedTextTurn(ctx context.Context, backend AgentBackend, request AgentTurnRequest, execution Execution, backendKind string, maxBytes int, spillDir string, processWorkspace string, onUpdate AgentUpdateHandler) (string, bool, int, string, error) {
	text, truncated, totalBytes, spillPath, _, err := r.generateTextTurnCore(ctx, backend, request, execution, backendKind, maxBytes, true, spillDir, processWorkspace, onUpdate)
	return text, truncated, totalBytes, spillPath, err
}

func (r *Runner) generateTextTurnCore(ctx context.Context, backend AgentBackend, request AgentTurnRequest, execution Execution, backendKind string, maxBytes int, boundOnLimit bool, spillDir string, processWorkspace string, onUpdate AgentUpdateHandler) (string, bool, int, string, AgentTurnResult, error) {
	if err := reconcilePendingUsage(ctx, execution); err != nil {
		return "", false, 0, "", AgentTurnResult{}, err
	}
	request.activeScratchDir = nil
	ownerWorkspace := strings.TrimSpace(processWorkspace)
	if ownerWorkspace == "" {
		ownerWorkspace = request.Workspace
	}
	ctx, finish := (AgentProcessRequest{Workspace: ownerWorkspace, TempDir: request.TempDir}).OwnProviderLaunch(ctx)
	startedAt := time.Now().UTC()
	if r != nil && r.now != nil {
		startedAt = r.now().UTC()
	}
	var text strings.Builder
	bounded := runtimeoutput.NewBuffer(runtimeoutput.Policy{MaxBytes: maxBytes})
	spill := newReviewSpill(spillDir)
	boundedTruncated := false
	lastItem := ""
	usage := RunResult{Model: request.Model}
	if usage.Model == "" {
		usage.Model = "provider_default"
	}
	normalizeUsage := NewTokenUsageNormalizer(!agentResumeEmpty(request.Resume))
	result, err, cleanupErr := runAgentBackendTurnWithTools(ctx, textGenerationBackend{AgentBackend: backend}, request, nil, nil, func(_ context.Context, update AgentUpdate) error {
		if update.Type == AgentUpdateTokenUsage {
			update.Tokens = normalizeUsage(update.Tokens)
			usage.Tokens = TokenTotals{InputTokens: update.Tokens.InputTokens, CachedInputTokens: update.Tokens.CachedInputTokens, OutputTokens: update.Tokens.OutputTokens}
		}
		if update.Billing != "" {
			usage.BillingMode = update.Billing
		}
		if update.Type == AgentUpdateMessageDelta {
			key := update.ItemID
			if key == "" {
				key = update.TurnID
			}
			if key != lastItem {
				text.Reset()
				bounded = runtimeoutput.NewBuffer(runtimeoutput.Policy{MaxBytes: maxBytes})
				r.cleanupReviewSpill(spill)
				spill = newReviewSpill(spillDir)
				boundedTruncated = false
				lastItem = key
			}
			if boundOnLimit {
				if boundedTruncated {
					bounded.Append(update.Delta)
					if writeErr := spill.Write("", update.Delta); writeErr != nil {
						return writeErr
					}
				} else {
					before := bounded.Text()
					bounded.Append(update.Delta)
					if bounded.Text().Truncation != nil {
						boundedTruncated = true
						if writeErr := spill.Write(before.Value, update.Delta); writeErr != nil {
							return writeErr
						}
					}
				}
			} else {
				if text.Len()+len(update.Delta) > maxBytes {
					return ErrGeneratedTextLimitExceeded
				}
				text.WriteString(update.Delta)
			}
		}
		if onUpdate != nil {
			return onUpdate(update)
		}
		return nil
	})
	usage.ReportedCostMicros, usage.CostSource = result.ReportedCostMicros, result.CostSource
	usageReport := &turnUsageReporter{startedAt: startedAt, sourceID: textTurnUsageSourceID()}
	usageCtx, cancelUsage := r.completionContext(ctx)
	usageErr := r.reportCompletedTurnUsage(usageCtx, execution, usageReport, usage, request.Model, backendKind, r.usagePricerForContext(ctx), false)
	cancelUsage()
	isolatedTextGen := reflect.TypeOf(err) == reflect.TypeFor[*textGenerationError]()
	turnOutcome := err
	if cleanupErr != nil {
		turnOutcome = errors.Join(err, cleanupErr)
	}
	finishErr := finish(turnOutcome)
	var ownership *providerLaunchOwnershipError
	if isolatedTextGen && cleanupErr == nil && usageErr == nil && !errors.As(finishErr, &ownership) {
		r.cleanupReviewSpill(spill)
		return "", false, 0, "", result, &textGenerationError{err: finishErr}
	}
	if combined := errors.Join(finishErr, usageErr); combined != nil {
		r.cleanupReviewSpill(spill)
		return "", false, 0, "", result, combined
	}
	if boundOnLimit {
		spillPath, closeErr := spill.Close()
		if closeErr != nil {
			r.cleanupReviewSpill(spill)
			return "", false, 0, "", result, closeErr
		}
		out := bounded.Text()
		if out.Truncation != nil {
			return strings.TrimSpace(out.Value), true, out.Truncation.OriginalBytes, spillPath, result, nil
		}
		r.cleanupReviewSpill(spill)
		return strings.TrimSpace(out.Value), false, len(out.Value), "", result, nil
	}
	return strings.TrimSpace(text.String()), false, text.Len(), "", result, nil
}

type reviewSpill struct {
	dir  string
	file *os.File
	path string
}

func newReviewSpill(dir string) *reviewSpill {
	return &reviewSpill{dir: strings.TrimSpace(dir)}
}

func (r *Runner) cleanupReviewSpill(s *reviewSpill) {
	if s == nil {
		return
	}
	if err := s.Cleanup(); err != nil && r != nil && r.logger != nil {
		r.logger.Warn("cleanup review spill file failed", "error", err)
	}
}

func (s *reviewSpill) Write(prefix, delta string) error {
	if s.dir == "" {
		return nil
	}
	if s.file == nil {
		f, err := os.CreateTemp(s.dir, "detent-review-*.txt")
		if err != nil {
			return fmt.Errorf("create review spill file: %w", err)
		}
		s.file = f
		s.path = f.Name()
		if prefix != "" {
			if _, err := io.WriteString(f, prefix); err != nil {
				return fmt.Errorf("write review spill prefix: %w", err)
			}
		}
	}
	if delta != "" {
		if _, err := io.WriteString(s.file, delta); err != nil {
			return fmt.Errorf("write review spill file: %w", err)
		}
	}
	return nil
}

func (s *reviewSpill) Close() (string, error) {
	if s.file != nil {
		err := s.file.Close()
		s.file = nil
		if err != nil {
			return "", fmt.Errorf("close review spill file: %w", err)
		}
	}
	return s.path, nil
}

func (s *reviewSpill) Cleanup() error {
	var closeErr, removeErr error
	if s.file != nil {
		closeErr = s.file.Close()
		s.file = nil
	}
	if s.path != "" {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			removeErr = err
		}
		s.path = ""
	}
	return errors.Join(closeErr, removeErr)
}

type textGenerationBackend struct {
	AgentBackend
}

func (b textGenerationBackend) RunTurn(ctx context.Context, request AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	result, err := b.AgentBackend.RunTurn(ctx, request, onUpdate)
	if err != nil {
		var ownership *providerLaunchOwnershipError
		if errors.As(err, &ownership) {
			return result, err
		}
		return result, &textGenerationError{err: err}
	}
	return result, nil
}

type textGenerationError struct {
	err error
}

func (e *textGenerationError) Error() string { return e.err.Error() }
func (e *textGenerationError) Unwrap() error { return e.err }

func isIsolatedGeneratedTextLimitError(err error) bool {
	if reflect.TypeOf(err) != reflect.TypeFor[*textGenerationError]() {
		return false
	}
	var textErr *textGenerationError
	return errors.As(err, &textErr) && errors.Is(textErr.err, ErrGeneratedTextLimitExceeded)
}

func (r *Runner) installDependencyReasonGenerator(ctx context.Context, req RunRequest) context.Context {
	source, ok := req.Execution.(DependencyReasonExecution)
	if !ok {
		return ctx
	}
	attempt := workspace.AttemptWorkspaceFromContext(ctx)
	owner := workspace.ValidationProcessOwnerFromContext(ctx)
	generate := func(ctx context.Context, prompt string) (string, error) {
		ctx = workspace.WithAttemptWorkspace(ctx, attempt)
		ctx = workspace.WithValidationProcessOwner(ctx, owner)
		workflow, runtime, _, _, source := r.runtimeSnapshotWithWorkspace()
		ctx, err := withNativePricing(ctx, workflow, source, "")
		if err != nil {
			return "", err
		}
		role, selection, backend, backendConfig, err := agentselect.SelectReadOnlyBackend(runtime.backendSet(), req.Issue, runworkspace.SelectorContext(req.SelectorContext, workflow), req.executionRole())
		if err != nil {
			return "", err
		}
		modelProvider, serviceTier, effort := agentselect.AgentTurnIdentityOptions(backendConfig)
		request := AgentTurnRequest{Model: agentselect.EffectiveModel("", selection.Model, agentselect.DefaultModelForSelection(runtime.router, role, selection)), ModelProvider: modelProvider, ServiceTier: serviceTier, ReasoningEffort: effort, MaxDuration: durationFromMillis(workflow.Config.Agent.MaxTurnDurationMS), MaxRSSBytes: r.maxAgentRSSBytes, RSSPollInterval: r.rssPollInterval, processRSS: r.processRSS}
		return r.dependencyReasonGenerator(backend, request, req.Execution, backendConfig.Kind)(ctx, prompt)
	}
	source.SetDependencyReasonGenerator(generate)
	return WithDependencyReasonGenerator(ctx, generate)
}
