package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/compute"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestSSHErrorRoundTrip(t *testing.T) {
	t.Parallel()
	acceptanceFailure := func(err error) bool {
		failure := nativeTerminalFailure(err, time.Now().UTC(), false)
		return failure != nil && failure.Rejection != nil && failure.Rejection.Category == "acceptance_validation" && failure.Rejection.Field == "validator.session_id" && failure.Stage == "acceptance_publication" && failure.ErrorClass == "acceptance_publication" && failure.Attribution == "instance" && failure.Error == "publication rejected: category=acceptance_validation field=validator.session_id [private error text omitted]"
	}
	tests := []struct {
		name     string
		err      error
		sentinel error
		check    func(error) bool
	}{
		{"workspace", fmt.Errorf("setup: %w", ErrWorkspacePreparation), ErrWorkspacePreparation, func(err error) bool {
			return err.Error() == "setup: "+ErrWorkspacePreparation.Error()
		}},
		{"not found", store.ErrNotFound, store.ErrNotFound, nil},
		{"unsupported phase receipts", ErrPhaseReceiptsUnsupported, ErrPhaseReceiptsUnsupported, nil},
		{"superseded Change source", ErrChangeSourceVersionSuperseded, ErrChangeSourceVersionSuperseded, nil},
		{"superseded Change source identities", fmt.Errorf("%w (Change %q, selected version %q, current version %q)", ErrChangeSourceVersionSuperseded, "change_example", "version_selected", "version_current"), ErrChangeSourceVersionSuperseded, func(err error) bool {
			return strings.Contains(err.Error(), `Change "change_example", selected version "version_selected", current version "version_current"`)
		}},
		{"acceptance rejection", acceptanceRejectionError{}, nil, acceptanceFailure},
		{"wrapped acceptance rejection", fmt.Errorf("%w: acceptance publication: %w", ErrValidatorInfrastructure, acceptanceRejectionError{}), ErrValidatorInfrastructure, acceptanceFailure},
		{"cancelled", context.Canceled, context.Canceled, nil},
		{"artifact quota", artifact.ErrQuota, artifact.ErrQuota, nil},
		{"artifact storage", artifact.ErrStorage, artifact.ErrStorage, nil},
		{"GitHub quota authority", &github.StatusError{StatusCode: 429, Err: github.ErrRateLimited, CredentialIdentity: "local-credential", RateLimitKind: "secondary_throttled", RetryAfter: 120 * time.Second, ObservedAt: time.Date(2026, 10, 1, 21, 42, 42, 0, time.UTC)}, github.ErrRateLimited, func(err error) bool {
			var status *github.StatusError
			return errors.As(err, &status) && status.CredentialIdentity == "local-credential" && status.RetryAfter == 120*time.Second && !status.ObservedAt.IsZero()
		}},
		{"landing refusal", ErrLandingNotReviewed, ErrLandingNotReviewed, nil},
		{"landing conflict", &workspace.LandRefusal{Kind: workspace.LandRefusalConflict, Reason: "conflict"}, nil, func(err error) bool {
			var refusal *workspace.LandRefusal
			return errors.As(err, &refusal) && refusal.Kind == workspace.LandRefusalConflict
		}},
		{"landing validation", &workspace.ValidationError{Output: "failed package", Err: context.DeadlineExceeded}, context.DeadlineExceeded, func(err error) bool {
			var validation *workspace.ValidationError
			return errors.As(err, &validation) && validation.Output == "failed package"
		}},
		{"missing hook shell", &workspace.HookError{Hook: "after_create", ExitCode: -1, Err: &shell.UnavailableError{Shell: "bash"}}, workspace.ErrHookFailed, func(err error) bool {
			var unavailable *shell.UnavailableError
			return errors.As(err, &unavailable) && unavailable.Shell == "bash"
		}},
		{"joined", errors.Join(ErrWorkspacePreparation, context.DeadlineExceeded), context.DeadlineExceeded, nil},
		{"capacity", backendcapacity.NewError(backendcapacity.Scope{BackendID: "code"}, backendcapacity.Details{Type: backendcapacity.ErrorTypeTransientOverload}, errors.New("busy")), nil, func(err error) bool {
			e, ok := backendcapacity.As(err)
			return ok && e.Scope.BackendID == "code" && IsTransientOverload(err)
		}},
		{"credential", &WorkerGitHubBudgetMonitorError{CredentialIdentity: "isolated", Operation: "probe", Err: context.DeadlineExceeded}, context.DeadlineExceeded, func(err error) bool {
			e, ok := AsWorkerGitHubBudgetMonitorError(err)
			return ok && e.CredentialIdentity == "isolated" && e.Operation == "probe"
		}},
		{"configuration", &IssueConfigurationError{Field: "effort", Reason: "invalid"}, nil, func(err error) bool { var e *IssueConfigurationError; return errors.As(err, &e) && e.Field == "effort" }},
		{"source review parse failure", &NativeImplementationReviewError{Err: errors.New("malformed source review")}, nil, func(err error) bool {
			var status interface{ BackendErrorStatus() string }
			return errors.As(err, &status) && status.BackendErrorStatus() == "interrupted" && errors.Unwrap(err) != nil && err.Error() == "malformed source review"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data, err := json.Marshal(encodeSSHError(test.err))
			if err != nil {
				t.Fatal(err)
			}
			var wire sshError
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			got := wire.err()
			if test.sentinel != nil && !errors.Is(got, test.sentinel) {
				t.Fatalf("lost sentinel: %v", got)
			}
			if test.check != nil && !test.check(got) {
				t.Fatalf("lost structured error: %T %v", got, got)
			}
		})
	}
}

type sshTestWriter func([]byte) (int, error)

func (write sshTestWriter) Write(data []byte) (int, error) { return write(data) }

type sshDeadlineObservedContext struct {
	context.Context
	observed chan struct{}
}

func (ctx sshDeadlineObservedContext) Deadline() (time.Time, bool) {
	select {
	case ctx.observed <- struct{}{}:
	default:
	}
	return ctx.Context.Deadline()
}

func TestSSHCheckpointLeavesWriterQueueOnCancellation(t *testing.T) {
	t.Parallel()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	writing, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var writes atomic.Int32
	writer := sshTestWriter(func(data []byte) (int, error) {
		if writes.Add(1) == 1 {
			close(writing)
			<-release
		}
		return a.Write(data)
	})
	central := NewSSHPeer(t.Context(), a, writer, nil)
	defer central.Close()
	worker := NewSSHPeer(t.Context(), b, b, func(context.Context, string, []json.RawMessage) (any, error) {
		return nil, nil
	})
	defer worker.Close()

	first := make(chan error, 1)
	go func() { first <- central.Call(t.Context(), "hold_writer", nil) }()
	<-writing

	budget, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	ctx, cancel := context.WithCancelCause(budget)
	defer cancel(nil)
	queued := make(chan error, 1)
	observed := make(chan struct{}, 1)
	go func() {
		queued <- (&sshExecution{peer: central}).Checkpoint(sshDeadlineObservedContext{ctx, observed}, tracker.NativeCheckpoint{})
	}()
	<-observed
	want := errors.New("checkpoint cancelled while queued")
	cancel(want)

	select {
	case err := <-queued:
		if !errors.Is(err, want) {
			t.Errorf("queued checkpoint error = %v, want %v", err, want)
		}
	case <-time.After(3 * time.Second):
		t.Error("checkpoint remained queued after its context ended")
		unblock()
		<-queued
	}
	unblock()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if got := writes.Load(); got != 1 {
		t.Fatalf("SSH writer received %d frames, want the original frame only", got)
	}
}

func TestSSHCheckpointReceiverRejectsExpiredRequest(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"execution.Validate", "execution.Checkpoint", "execution.ObserveRuntime"} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				writer := sshTestWriter(func(data []byte) (int, error) {
					<-ctx.Done()
					return a.Write(data)
				})
				received := make(chan string, 1)
				worker := NewSSHPeer(t.Context(), a, writer, nil)
				defer worker.Close()
				owner := NewSSHPeer(t.Context(), b, b, func(_ context.Context, method string, _ []json.RawMessage) (any, error) {
					received <- method
					return nil, nil
				})
				defer owner.Close()

				if err := worker.Call(ctx, method, nil); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("expired request error = %v, want deadline exceeded", err)
				}
				synctest.Wait()
				select {
				case method := <-received:
					t.Errorf("receiver handled expired %q", method)
				default:
				}
			})
		})
	}
}

func TestSSHCheckpointDeadlineReachesSource(t *testing.T) {
	t.Parallel()
	for _, sourceMethod := range []string{"source.diff", "source.change"} {
		t.Run(sourceMethod, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				wantDeadline, _ := ctx.Deadline()
				sourceDone := make(chan error, 1)
				delayed := func(conn net.Conn) sshTestWriter {
					return func(data []byte) (int, error) {
						var frame sshMessage
						if err := json.Unmarshal(data, &frame); err != nil {
							return 0, err
						}
						if frame.Method != "" {
							<-time.After(time.Second)
						}
						return conn.Write(data)
					}
				}
				var owner *SSHPeer
				owner = NewSSHPeer(t.Context(), a, delayed(a), func(ctx context.Context, method string, _ []json.RawMessage) (any, error) {
					if got, _ := ctx.Deadline(); !got.Equal(wantDeadline) {
						return nil, fmt.Errorf("%s deadline = %v, want %v", method, got, wantDeadline)
					}
					switch method {
					case "execution.Validate":
						return nil, nil
					case "execution.Checkpoint":
						return nil, owner.Call(ctx, sourceMethod, nil)
					default:
						return nil, fmt.Errorf("unexpected owner method %q", method)
					}
				})
				defer owner.Close()
				child := NewSSHPeer(t.Context(), b, delayed(b), func(ctx context.Context, method string, _ []json.RawMessage) (any, error) {
					if method != sourceMethod {
						return nil, fmt.Errorf("unexpected source method %q", method)
					}
					if got, _ := ctx.Deadline(); !got.Equal(wantDeadline) {
						return nil, fmt.Errorf("checkpoint source deadline = %v, want %v", got, wantDeadline)
					}
					<-ctx.Done()
					sourceDone <- context.Cause(ctx)
					return nil, context.Cause(ctx)
				})
				defer child.Close()

				execution := &sshExecution{peer: child}
				if err := execution.Validate(ctx); err != nil {
					t.Errorf("checkpoint validation: %v", err)
				}
				if err := recordExecutionCheckpoint(ctx, execution, tracker.NativeCheckpoint{}); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("checkpoint error = %v, want deadline exceeded", err)
				} else {
					wireErr := NewSSHRunResponse(RunResult{}, err).Err()
					var cause *CancellationCause
					if !errors.Is(wireErr, context.DeadlineExceeded) || !errors.As(wireErr, &cause) || cause.Source != "runner.checkpoint" {
						t.Fatalf("worker response lost checkpoint cancellation: %v", wireErr)
					}
				}
				synctest.Wait()
				select {
				case err := <-sourceDone:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("checkpoint source error = %v, want deadline exceeded", err)
					}
				default:
					t.Fatal("checkpoint source outlived its deadline")
				}
			})
		})
	}
}

func TestSSHPeerConcurrentCallbacksAndDisconnect(t *testing.T) {
	t.Parallel()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	execution := &readToolTestExecution{}
	callback := NewSSHCallbackHandler(RunRequest{Execution: execution}, nil, nil, nil)
	publicationOwner := &artifactExecutionProbe{testExecution: testExecution{validateErr: errors.New("public validation is forbidden during PrepareFinish"), onCheckpoint: func(tracker.NativeCheckpoint) {
		t.Error("publication transport called public Checkpoint during PrepareFinish")
	}}}
	callbacks := (&Runner{}).SSHRunCallbacks(RunRequest{Execution: publicationOwner})
	callbacks.handle = func(ctx context.Context, method string, args []json.RawMessage) (any, error) {
		if method == "execution.PrepareFinish" || method == "execution.RecordPipelineTiming" {
			return callback(ctx, method, args)
		}
		if method != "echo" {
			return nil, errors.New("unexpected callback")
		}
		var value int
		err := json.Unmarshal(args[0], &value)
		return value, err
	}
	central := NewSSHPeer(t.Context(), a, a, callbacks.Handle)
	callbacks.BindExecutionSources(central, t.TempDir())
	t.Cleanup(central.Close)
	var remote *SSHPeer
	sources := &SSHExecutionSources{}
	var invocation atomic.Uint64
	ready := make(chan struct{})
	remote = NewSSHPeer(t.Context(), b, b, func(ctx context.Context, method string, args []json.RawMessage) (any, error) {
		<-ready
		if method == "source.publication" {
			var id uint64
			if len(args) > 0 {
				if err := json.Unmarshal(args[0], &id); err != nil {
					return nil, err
				}
			}
			if id != 0 {
				invocation.Store(id)
			}
			return sources.Handle(ctx, method, args)
		}
		var value int
		if err := remote.Call(ctx, "echo", &value, 42); err != nil {
			return nil, err
		}
		return value, nil
	})
	close(ready)
	t.Cleanup(remote.Close)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			var value int
			if err := central.Call(t.Context(), "nested", &value); err != nil || value != 42 {
				t.Errorf("nested callback = %d, %v", value, err)
			}
		})
	}
	wg.Wait()
	code, maxChars, actualChars := -32602, int64(1048576), int64(2927066)
	failure := tracker.NativeTerminalFailure{ObservedAt: time.Now().UTC(), Provider: "codex", Operation: "turn/start", RPCCode: &code, ProviderCode: "input_too_large", MaxChars: &maxChars, ActualChars: &actualChars}
	if err := (&sshNativeExecution{sshExecution: &sshExecution{peer: remote}}).PrepareFinish(t.Context(), "failed", "failed request", &failure); err != nil {
		t.Fatal(err)
	}
	got := execution.completionFailure
	if execution.completionBody != "failed request" || got == nil || got.Operation != failure.Operation || got.RPCCode == nil || *got.RPCCode != code || got.MaxChars == nil || *got.MaxChars != maxChars || got.ActualChars == nil || *got.ActualChars != actualChars || !got.ObservedAt.Equal(failure.ObservedAt) {
		t.Fatalf("SSH completion dropped provider failure: %+v", got)
	}
	remoteExecution := &sshNativeExecution{sshExecution: &sshExecution{peer: remote}, sources: sources}
	for _, stage := range []string{"worker_check_land", "rebase", "conflict_resolution"} {
		t.Run("pipeline/"+stage, func(t *testing.T) {
			start := time.Now().UTC()
			timing := gate.Interval(stage, start, start.Add(time.Second), "clean")
			recorder, ok := any(remoteExecution).(PipelineExecution)
			if !ok {
				t.Fatal("SSH execution does not forward pipeline evidence")
			}
			before := len(execution.pipeline)
			recorder.RecordPipelineTiming(timing)
			if len(execution.pipeline) != before+1 || execution.pipeline[before] != timing {
				t.Fatalf("SSH pipeline evidence: %+v", execution.pipeline)
			}
		})
	}
	version := tracker.ChangeVersion{ID: "version", ChangeVersionInput: tracker.ChangeVersionInput{Repository: "https://github.com/example/repo", HeadSHA: strings.Repeat("a", 40), PolicyID: "policy"}}
	identity := workspace.GitHubPublication{Repository: version.Repository, HeadSHA: version.HeadSHA, Branch: "detent/rework", BaseRef: "develop"}
	pushed := workspace.GitHubPublicationPush{EffectID: "effect_retained", Publication: tracker.NativePRPublication{ChangeID: "change", VersionID: "previous", Repository: version.Repository, HeadSHA: strings.Repeat("b", 40), PolicyID: "previous-policy", SourceVersion: tracker.NativeChangeReference{ChangeID: "change", VersionID: "previous", HeadSHA: strings.Repeat("b", 40)}, SourceAttemptID: "attempt_previous", External: tracker.ChangeExternalReference{Provider: "github", ID: "7", URL: version.Repository + "/pull/7"}}}
	remoteExecution.setPublicationIdentity(func(_ context.Context, _ tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
		if opts.External != nil && (len(opts.PublicationPushes) != 1 || opts.PublicationPushes[0] != pushed) {
			return workspace.GitHubPublication{}, errors.New("publication identity forwarding lost historical push authority")
		}
		return identity, nil
	})
	var privateOwner sync.Mutex
	for _, mode := range []string{"pending empty", "pending previous", "invalid state", "invalid kind", "expected PR", "expected confirmed", "effect head", "effect branch", "effect repository", "effect base", "confirmed", "nested callback", "retained branch", "wrong head", "wrong base", "wrong repository", "wrong branch", "wrong expected ref", "wrong version", "stale invocation", "merge", "cancelled", "lost authority", "ambiguous", "disconnect"} {
		t.Run("publication/"+mode, func(t *testing.T) {
			identity = workspace.GitHubPublication{Repository: version.Repository, HeadSHA: version.HeadSHA, Branch: "detent/rework", BaseRef: "develop"}
			pending := strings.HasPrefix(mode, "pending ")
			checkpointErr := errors.New("checkpoint stored; publication interrupted")
			expected := ""
			var producer func(context.Context, tracker.ChangeVersion, workspace.LandOptions) (workspace.GitHubPublication, error)
			if pending {
				source := initRunnerSourceRepo(t)
				previous := strings.TrimSpace(runRunnerGit(t, source, "rev-parse", "HEAD"))
				remoteDir := filepath.Join(t.TempDir(), "remote.git")
				runRunnerGit(t, source, "init", "--bare", remoteDir)
				runRunnerGit(t, remoteDir, "symbolic-ref", "HEAD", "refs/heads/develop")
				runRunnerGit(t, source, "remote", "add", "origin", remoteDir)
				testenv.UseGitHubFixtureRemote(t, source, remoteDir, identity.Repository)
				runRunnerGit(t, source, "push", "origin", "HEAD:refs/heads/develop")
				local, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: source, AutoBranch: true})
				if err != nil {
					t.Fatal(err)
				}
				issue := workspace.Issue{ProjectID: "prj_example", ID: "wi_example", Identifier: "prj_example#1", BranchName: identity.Branch}
				info, err := local.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				runRunnerGit(t, info.Path, "-c", "user.name=Test User", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "immutable source")
				version.HeadSHA = strings.TrimSpace(runRunnerGit(t, info.Path, "rev-parse", "HEAD"))
				identity.HeadSHA = version.HeadSHA
				if mode == "pending previous" {
					expected = previous
					runRunnerGit(t, source, "push", "origin", previous+":refs/heads/"+identity.Branch)
				}
				client, err := github.NewClient(github.ClientConfig{TokenSource: github.StaticTokenSource("test"), HTTPClient: &http.Client{Transport: nativeExecutionTransport(func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodGet || req.URL.Path != "/repos/example/repo/pulls" {
						return nil, fmt.Errorf("unexpected publication request: %s %s", req.Method, req.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("[]"))}, nil
				})}})
				if err != nil {
					t.Fatal(err)
				}
				producer = func(ctx context.Context, received tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
					if received.ID != version.ID || received.HeadSHA != version.HeadSHA {
						return workspace.GitHubPublication{}, errors.New("retry changed version")
					}
					opts.GitHubClient, opts.PublicationRepository = client, remoteDir
					return local.PrepareGitHubPublication(ctx, info, issue, opts)
				}
			}
			if mode == "retained branch" {
				identity.Branch = "manual/recovery"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var authorizations, effects atomic.Int32
			refusal := errors.New("current lease was lost")
			opts := workspace.LandOptions{Authorize: func(ctx context.Context) error {
				authorizations.Add(1)
				if err := ctx.Err(); err != nil {
					return err
				}
				if mode == "lost authority" && authorizations.Load() >= 4 {
					return refusal
				}
				return nil
			}, PublicationEffect: func(_ context.Context, kind, state string, value workspace.GitHubPublication) error {
				effects.Add(1)
				if pending {
					want := identity
					want.ExpectedHeadSHA = expected
					if kind != "git_push" || state != "pending" || value != want {
						t.Errorf("pending checkpoint changed: %s %s %+v; want %+v", kind, state, value, want)
					}
					return checkpointErr
				}
				if mode == "nested callback" {
					var result int
					if err := central.Call(ctx, "nested", &result); err != nil {
						return err
					}
					if result != 42 {
						return errors.New("publication checkpoint lost its nested worker callback")
					}
				}
				if kind == "pr_create" && state == "confirmed" && value.External.ID != "7" {
					t.Error("PR identity was dropped")
				}
				return nil
			}}
			if mode == "retained branch" {
				opts.External = &tracker.ChangeExternalReference{Provider: "github", ID: "7", URL: version.Repository + "/pull/7"}
				opts.ExternalHeadSHA = strings.Repeat("b", 40)
				opts.PublicationPushes = []workspace.GitHubPublicationPush{pushed}
			}
			remoteExecution.SetPublicationSource(func(ctx context.Context, received tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
				if received.ID != version.ID || opts.Repository != version.Repository || opts.HeadSHA != version.HeadSHA || opts.TargetBranch != "develop" || opts.Authorize == nil || opts.PublicationEffect == nil || opts.GitHubClient != nil {
					return workspace.GitHubPublication{}, errors.New("publication forwarding lost exact binding or leaked a client")
				}
				if mode == "retained branch" && (opts.External == nil || opts.External.ID != "7" || opts.ExternalHeadSHA != strings.Repeat("b", 40) || len(opts.PublicationPushes) != 1 || opts.PublicationPushes[0] != pushed) {
					return workspace.GitHubPublication{}, errors.New("publication forwarding lost the retained PR identity")
				}
				if producer != nil {
					return producer(ctx, received, opts)
				}
				if mode == "cancelled" {
					cancel()
				}
				if err := opts.Authorize(ctx); err != nil {
					return workspace.GitHubPublication{}, err
				}
				if mode == "disconnect" {
					b.Close()
				}
				if mode == "merge" {
					return workspace.GitHubPublication{}, remote.Call(ctx, "publication.merge", nil)
				}
				if strings.HasPrefix(mode, "wrong") || mode == "stale invocation" {
					target := identity
					id, versionID := invocation.Load(), version.ID
					switch mode {
					case "wrong head":
						target.HeadSHA = strings.Repeat("b", 40)
					case "wrong repository":
						target.Repository += "-other"
					case "wrong branch":
						target.Branch += "-other"
					case "wrong base":
						target.BaseRef = "main"
					case "wrong expected ref":
						target.ExpectedHeadSHA = strings.Repeat("b", 40)
					case "wrong version":
						versionID = "replaced"
					case "stale invocation":
						id++
					}
					return workspace.GitHubPublication{}, remote.Call(ctx, "publication.effect", nil, id, versionID, target, "git_push", "pending", target)
				}
				if mode == "invalid state" || mode == "invalid kind" || strings.HasPrefix(mode, "expected ") || strings.HasPrefix(mode, "effect ") {
					result := identity
					kind, state := "git_push", "pending"
					if strings.HasPrefix(mode, "effect ") {
						result.ExpectedHeadSHA = strings.Repeat("b", 40)
					}
					switch mode {
					case "invalid state":
						state = "invalid"
					case "invalid kind":
						kind = "invalid"
					case "expected PR":
						kind = "pr_create"
						result.ExpectedHeadSHA = strings.Repeat("b", 40)
					case "expected confirmed":
						state = "confirmed"
						result.ExpectedHeadSHA = strings.Repeat("b", 40)
					case "effect head":
						result.HeadSHA = strings.Repeat("b", 40)
					case "effect branch":
						result.Branch += "-other"
					case "effect repository":
						result.Repository += "-other"
					case "effect base":
						result.BaseRef = "main"
					}
					return workspace.GitHubPublication{}, opts.PublicationEffect(ctx, kind, state, result)
				}
				if err := opts.PublicationEffect(ctx, "git_push", "confirmed", identity); err != nil {
					return workspace.GitHubPublication{}, err
				}
				if mode == "ambiguous" {
					if err := opts.PublicationEffect(ctx, "pr_create", "ambiguous", identity); err != nil {
						return workspace.GitHubPublication{}, err
					}
					return workspace.GitHubPublication{}, errors.New("create response lost")
				}
				result := identity
				result.External = tracker.ChangeExternalReference{Provider: "github", ID: "7", URL: version.Repository + "/pull/7"}
				if err := opts.PublicationEffect(ctx, "pr_create", "confirmed", result); err != nil {
					return workspace.GitHubPublication{}, err
				}
				return result, nil
			})
			privateOwner.Lock()
			result, err := publicationOwner.publicationSource(ctx, version, opts)
			privateOwner.Unlock()
			if pending {
				if err == nil || !strings.Contains(err.Error(), checkpointErr.Error()) || effects.Load() != 1 {
					t.Fatalf("pending checkpoint refused: effects=%d error=%v", effects.Load(), err)
				}
				firstInvocation := invocation.Load()
				privateOwner.Lock()
				_, err = publicationOwner.publicationSource(ctx, version, opts)
				privateOwner.Unlock()
				if err == nil || !strings.Contains(err.Error(), checkpointErr.Error()) || effects.Load() != 2 || invocation.Load() == firstInvocation {
					t.Fatalf("checkpoint retry changed source or operation: effects=%d error=%v", effects.Load(), err)
				}
			} else if mode == "confirmed" || mode == "nested callback" || mode == "retained branch" {
				if err != nil || result.External.ID != "7" || effects.Load() != 2 {
					t.Fatalf("SSH held publication=%s effects=%d error=%v", result.External.ID, effects.Load(), err)
				}
			} else if err == nil || result.External.ID != "" || mode != "ambiguous" && effects.Load() != 0 {
				t.Fatalf("unbound or uncertain SSH publication succeeded: mode=%s effects=%d error=%v", mode, effects.Load(), err)
			}
			if err := remote.Call(t.Context(), "publication.authorize", nil, invocation.Load(), version.ID, identity); err == nil {
				t.Fatal("publication callback survived its invocation")
			}
		})
	}
	b.Close()
	<-central.Context().Done()
	if err := central.Call(t.Context(), "closed", nil); err == nil {
		t.Fatal("disconnected peer accepted a call")
	}
}

func TestSSHCallbackDoesNotPublishRemotePID(t *testing.T) {
	t.Parallel()
	var got UsageUpdate
	request := RunRequest{OnUsageUpdate: func(update UsageUpdate) error { got = update; return nil }}
	handler := NewSSHCallbackHandler(request, nil, nil, nil)
	data, err := json.Marshal(UsageUpdate{WorkerProcess: procgroup.Identity{PID: 12345}, DetentSessionID: 77, WorkspacePath: "/remote/work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handler(t.Context(), "usage", []json.RawMessage{data}); err != nil {
		t.Fatal(err)
	}
	if got.WorkerProcess != (procgroup.Identity{}) || got.DetentSessionID != 77 || got.WorkspacePath != "/remote/work" {
		t.Fatalf("unsafe or lost usage: %+v", got)
	}
	for _, method := range []string{"store.UpdateSessionWorkerProcess", "store.MarkSessionWorkerProcessReaped", "store.Close"} {
		if _, err := handler(t.Context(), method, nil); err == nil {
			t.Fatalf("allowed %s", method)
		}
	}
	if _, ok := any(SSHSessionStore{}).(sessionWorkerProcessStore); ok {
		t.Fatal("remote PIDs can enter the local reaper")
	}
	if _, ok := any(SSHSessionStore{}).(sessionWorkerProcessReaper); ok {
		t.Fatal("remote store exposes the local process registry")
	}

	t.Run("combined process lifecycle", func(t *testing.T) {
		sessions := &fakeSessionStore{sessionID: 77}
		r := &Runner{store: sessions}
		remote, local, other := r.SSHRunCallbacks(RunRequest{}), r.LocalRunCallbacks(RunRequest{}), r.LocalRunCallbacks(RunRequest{})
		call := func(callbacks *SSHCallbacks, method string, values ...any) error {
			t.Helper()
			args := make([]json.RawMessage, len(values))
			for i, value := range values {
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				args[i] = raw
			}
			_, err := callbacks.Handle(t.Context(), method, args)
			return err
		}
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		start := store.SessionStart{Worker: &store.WorkerProcessRegistration{
			WorkerProcessIdentity: store.WorkerProcessIdentity{PID: 12345},
			CleanupRoot:           root, CleanupPath: filepath.Join(root, "scratch"),
		}}
		finish := store.SessionFinish{Reap: &store.WorkerProcessReap{Outcome: "already_exited"}}
		const launchKey = "00000000-0000-4000-8000-000000000001"
		for _, test := range []struct {
			name      string
			callbacks *SSHCallbacks
			method    string
			values    []any
		}{
			{"remote generic registration", remote, "store.StartSession", []any{start}},
			{"remote generic reap", remote, "store.FinishSession", []any{int64(77), finish}},
			{"local generic registration", local, "store.StartSession", []any{start}},
			{"local generic reap", local, "store.FinishSession", []any{int64(77), finish}},
			{"remote local registration", remote, "local.start", []any{start, launchKey}},
			{"remote local reap", remote, "local.finish", []any{int64(77), finish}},
		} {
			t.Run(test.name, func(t *testing.T) {
				if err := call(test.callbacks, test.method, test.values...); err == nil {
					t.Errorf("accepted process payload via %s", test.method)
				}
			})
		}
		escaped := start
		worker := *start.Worker
		worker.CleanupPath = filepath.Join(t.TempDir(), "scratch")
		escaped.Worker = &worker
		if err := call(local, "local.start", escaped, launchKey); err == nil || sessions.startCalls != 0 || sessions.finishCalls != 0 {
			t.Fatalf("rejected payload reached session store: starts=%d finishes=%d cleanup error=%v", sessions.startCalls, sessions.finishCalls, err)
		}

		a, b := net.Pipe()
		controller := NewSSHPeer(t.Context(), a, a, local.Handle)
		client := NewSSHPeer(t.Context(), b, b, nil)
		t.Cleanup(func() {
			a.Close()
			b.Close()
			<-controller.Context().Done()
			<-client.Context().Done()
		})
		workerStore := LocalSessionStore{SSHSessionStore: SSHSessionStore{Peer: client}, Combined: true}
		id, err := workerStore.StartSession(t.Context(), start)
		if err != nil || id != 77 || sessions.startCalls != 1 || sessions.started.Worker == nil || sessions.started.Worker.CleanupRoot != root {
			t.Fatalf("local registration failed: id=%d calls=%d error=%v", id, sessions.startCalls, err)
		}
		if err := call(other, "local.finish", id, finish); err == nil {
			t.Fatal("another local channel reaped the session")
		}
		if err := workerStore.FinishSession(t.Context(), id, finish); err != nil || sessions.finishCalls != 1 || sessions.finished.Reap == nil {
			t.Fatalf("local reap failed: calls=%d error=%v", sessions.finishCalls, err)
		}
		if err := call(local, "local.finish", id, finish); err == nil {
			t.Fatal("closed local session retained process ownership")
		}

		sessions.sessionID, sessions.startErr = 78, context.DeadlineExceeded
		recovered, err := workerStore.StartSession(t.Context(), start)
		if recovered != 78 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("local launch did not receive the recovered ID and failure: id=%d error=%v", recovered, err)
		}
		if err := workerStore.FinishSession(t.Context(), recovered, finish); err != nil || sessions.finishCalls != 2 {
			t.Fatalf("recovering channel could not reap its refused worker: calls=%d error=%v", sessions.finishCalls, err)
		}
	})
}

func TestSSHDisconnectKeepsLatestSessionObservation(t *testing.T) {
	sessions := &fakeSessionStore{sessionID: 41}
	callbacks := (&Runner{store: sessions}).SSHRunCallbacks(RunRequest{})
	args, err := json.Marshal(store.SessionStart{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callbacks.Handle(t.Context(), "store.StartSession", []json.RawMessage{args}); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(200, 0).UTC()
	request := RunRequest{Admission: &AdmissionRequest{}, OnUsageUpdate: func(update UsageUpdate) error {
		if update.SessionID == update.ProviderThreadID {
			t.Fatalf("usage failed to distinguish session and thread: %+v", update)
		}
		data, err := json.Marshal(update)
		if err != nil {
			return err
		}
		_, err = callbacks.Handle(t.Context(), "usage", []json.RawMessage{data})
		return err
	}}
	r := &Runner{}
	for _, observation := range []struct {
		thread string
		at     time.Time
		tokens int64
	}{
		{"current", at, 73},
		{"stale", at.Add(-time.Second), 12},
	} {
		progress := newAgentRunProgress(runtimeoutput.Policy{}, "", 1)
		progress.apply(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: observation.thread, TurnID: "turn-2"}, observation.at)
		if err := r.publishRunUpdate(t.Context(), request, workspace.Info{}, workspace.Issue{}, progress,
			RunResult{Tokens: TokenTotals{TotalTokens: observation.tokens}}, observation.at, observation.at, 41, false, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := callbacks.Finish(t.Context(), at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if sessions.finishCalls != 1 || sessions.finished.ProviderThreadID != "current" || sessions.finished.TotalTokens != 73 || sessions.finished.Turns != 2 {
		t.Fatalf("disconnect finalization = %+v", sessions.finished)
	}
}

func TestSSHWorkerSessionFinalizationReachesOwner(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		callbacks func(*Runner) *SSHCallbacks
		worker    func(*SSHPeer) SessionStore
	}{
		{
			name:      "remote",
			callbacks: func(run *Runner) *SSHCallbacks { return run.SSHRunCallbacks(RunRequest{}) },
			worker:    func(peer *SSHPeer) SessionStore { return SSHSessionStore{Peer: peer} },
		},
		{
			name:      "local",
			callbacks: func(run *Runner) *SSHCallbacks { return run.LocalRunCallbacks(RunRequest{}) },
			worker: func(peer *SSHPeer) SessionStore {
				return LocalSessionStore{SSHSessionStore: SSHSessionStore{Peer: peer}}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			sessions := &fakeSessionStore{sessionID: 41}
			callbacks := test.callbacks(&Runner{store: sessions})
			left, right := net.Pipe()
			central := NewSSHPeer(t.Context(), left, left, callbacks.Handle)
			remote := NewSSHPeer(t.Context(), right, right, nil)
			t.Cleanup(func() {
				central.Close()
				remote.Close()
				left.Close()
				right.Close()
			})
			worker := &Runner{store: test.worker(remote), projectID: "project"}
			id, err := worker.store.StartSession(t.Context(), store.SessionStart{AgentRole: string(RoleValidator)})
			if err != nil || id != 41 {
				t.Fatalf("start validator session = %d, %v", id, err)
			}
			finishedAt := time.Unix(200, 0).UTC()
			finalization := worker.sessionFinalization(t.Context(), id, connector.Issue{ID: "issue", Identifier: "owner/repository#1"}, time.Unix(100, 0).UTC(), finishedAt, RunResult{Tokens: TokenTotals{TotalTokens: 73}}, "example-model", "codex", 1, AgentTurnResult{ThreadID: "thread"}, 0)
			if finalization.Phase == nil {
				t.Fatal("worker session store dropped the agent phase owner")
			}
			if err := worker.reconcileSessionFinalization(t.Context(), nil, id, finalization); err != nil {
				t.Fatalf("worker validator finalization did not reach the owner: %v", err)
			}
			if sessions.finishCalls != 1 || sessions.usageCalls != 1 || sessions.finished.TotalTokens != 73 || !sessions.finished.CompletedAt.Equal(finishedAt) || sessions.usage.SessionID != id || sessions.phase.PhaseName != "agent_active" {
				t.Fatalf("owner finalization = finish %d %+v, usage %d %+v, phase %+v", sessions.finishCalls, sessions.finished, sessions.usageCalls, sessions.usage, sessions.phase)
			}
			if err := callbacks.Finish(t.Context(), time.Unix(300, 0).UTC()); err != nil {
				t.Fatal(err)
			}
			if sessions.finishCalls != 1 || sessions.finished.FinalState != FinalStateCompleted {
				t.Fatalf("channel close overwrote finalized session: %d %+v", sessions.finishCalls, sessions.finished)
			}
		})
	}
}

func TestSSHRunResponseRetainsResultOnFailure(t *testing.T) {
	t.Parallel()
	response := NewSSHRunResponse(RunResult{NativeChange: &NativeChange{ReusedDispositionAttemptID: "attempt_source"}, TurnStarted: true, TurnCount: 2, Tokens: TokenTotals{TotalTokens: 19}, Compute: &compute.Usage{CPUSeconds: 3, AvgMemoryBytes: 1e9, WallSeconds: 4, ComputeUSD: .001}}, io.ErrUnexpectedEOF)
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var got SSHRunResponse
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Result.Compute == nil || *got.Result.Compute != *response.Result.Compute || !got.Result.TurnStarted || got.Result.Tokens.TotalTokens != 19 || got.Result.NativeChange == nil || got.Result.NativeChange.ReusedDispositionAttemptID != "attempt_source" || got.Err() == nil {
		t.Fatalf("lost failure result: %+v", got)
	}
}

func TestResolveSSHWorkflowPreservesHookShell(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "bash", "sh", "pwsh"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			workflow, err := config.ParseWorkflow([]byte(fmt.Sprintf("---\ntracker:\n  kind: hub_native\nhooks:\n  shell: %q\n---\nPrompt\n", name)))
			if err != nil {
				t.Fatal(err)
			}
			forwarded, err := ResolveSSHWorkflow(t.Context(), workflow)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(forwarded)
			if err != nil {
				t.Fatal(err)
			}
			var received config.Workflow
			if err := json.Unmarshal(data, &received); err != nil {
				t.Fatal(err)
			}
			if received.Config.Hooks.Shell != name || workflow.Config.Hooks.Shell != name {
				t.Fatalf("hook shell changed during forwarding: source %q, received %q, want %q", workflow.Config.Hooks.Shell, received.Config.Hooks.Shell, name)
			}
		})
	}
}

func TestResolveSSHWorkflowPreservesBackendOptions(t *testing.T) {
	t.Parallel()
	workflow, err := config.ParseWorkflow([]byte(`---
tracker:
  kind: hub_native
agents:
  backends:
    - id: agy
      kind: antigravity
      provider: google
      options:
        home: /var/tmp/detent-agy-home
        effort: high
        turn_timeout_ms: 1200000
    - id: claude
      kind: claude_code
      provider: anthropic
      options:
        permission_mode: bypassPermissions
    - id: codex
      kind: codex
      provider: openai
      options:
        approval_policy:
          reject:
            sandbox_approval: true
  routes:
    - name: default-agy
      role: code
      backend: agy
      model: gemini-pro
      default: true
---
Prompt
`))
	if err != nil {
		t.Fatal(err)
	}
	forwarded, err := ResolveSSHWorkflow(t.Context(), workflow)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(forwarded)
	if err != nil {
		t.Fatal(err)
	}
	var received config.Workflow
	if err := json.Unmarshal(data, &received); err != nil {
		t.Fatal(err)
	}
	byID := make(map[string]config.AgentBackend, len(received.Config.Agents.Backends))
	for _, b := range received.Config.Agents.Backends {
		byID[b.ID] = b
	}
	gotAgy := byID["agy"].AntigravityOptions()
	if gotAgy.Home != "/var/tmp/detent-agy-home" || gotAgy.Effort != "high" || gotAgy.TurnTimeoutMS != 1200000 {
		t.Fatalf("antigravity options changed during SSH forwarding: %+v", gotAgy)
	}
	gotClaude := byID["claude"].ClaudeCodeOptions()
	if gotClaude.PermissionMode != "bypassPermissions" {
		t.Fatalf("claude options changed during SSH forwarding: %+v", gotClaude)
	}
	gotCodex := byID["codex"].CodexOptions()
	if !gotCodex.ApprovalPolicy.IsMap {
		t.Fatalf("codex approval_policy changed during SSH forwarding: %+v", gotCodex.ApprovalPolicy)
	}
}

func TestSSHArtifactSpoolingFollowsExecution(t *testing.T) {
	for _, test := range []struct {
		name  string
		owner Execution
		spool bool
	}{
		{name: "legacy owner", owner: &finalizingTestExecution{}},
		{name: "spool-capable owner", owner: &spooledRoundExecution{}, spool: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire := NewSSHRunRequest(RunRequest{Execution: test.owner})
			wire.Native = true
			wire.SourceIteration = true
			payload, err := json.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			var received SSHRunRequest
			if err := json.Unmarshal(payload, &received); err != nil {
				t.Fatal(err)
			}
			execution := received.Bind(t.Context(), nil).Execution
			request := RunRequest{Execution: execution, Mode: RunModeImplement}
			if got := spoolsArtifactLog(request.Execution); got != test.spool {
				t.Fatalf("spool capability after rebinding request = %t, want %t", got, test.spool)
			}
		})
	}
}

type sshReleaseDeliveryTestExecution struct {
	*readToolTestExecution
	result ReleaseDeliveryResult
	refuse bool
}

func (e *sshReleaseDeliveryTestExecution) ReconcileReleaseDelivery(ctx context.Context, attempt int64, generation uint64) (ReleaseDeliveryResult, error) {
	if err := ctx.Err(); err != nil {
		return ReleaseDeliveryResult{}, err
	}
	if attempt != 7 || generation != 11 {
		return ReleaseDeliveryResult{}, errors.New("release delivery lost attempt identity")
	}
	if e.refuse {
		return ReleaseDeliveryResult{}, ErrExecutionAuthorityUnavailable
	}
	return e.result, nil
}

type sshMergeResolutionExecution struct {
	testExecution
	publication bool
}

func (e *sshMergeResolutionExecution) PrepareMergeResolution(context.Context) error {
	e.publication = true
	return nil
}

func TestSSHWorkerPreparesMergeResolutionPublication(t *testing.T) {
	t.Parallel()
	owner := &sshMergeResolutionExecution{}
	request := RunRequest{Execution: owner}
	wire := NewSSHRunRequest(request)
	wire.Native = true
	left, right := net.Pipe()
	t.Cleanup(func() { left.Close(); right.Close() })
	central := NewSSHPeer(t.Context(), left, left, NewSSHCallbackHandler(request, nil, nil, nil))
	t.Cleanup(central.Close)
	remote := NewSSHPeer(t.Context(), right, right, nil)
	t.Cleanup(remote.Close)
	execution, ok := wire.Bind(t.Context(), remote).Execution.(MergeResolutionExecution)
	if !ok {
		t.Fatal("worker has no merge resolution publication authority")
	}
	if err := execution.PrepareMergeResolution(t.Context()); err != nil || !owner.publication {
		t.Fatalf("worker did not prepare publication on the lease owner: prepared=%t, error=%v", owner.publication, err)
	}
}

func TestSSHReleaseDeliveryReconciliation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		settled bool
		message string
		refuse  bool
	}{
		{name: "open delivery continues"},
		{name: "delivered source settles", settled: true, message: "Source verified on release branch"},
		{name: "closed delivery retains human action", settled: true, message: "```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Reopen the delivery PR\n```"},
		{name: "expired authority refuses reconciliation", refuse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			owner := &sshReleaseDeliveryTestExecution{readToolTestExecution: &readToolTestExecution{}, result: ReleaseDeliveryResult{Settled: test.settled, Result: RunResult{FinalMessage: test.message}}, refuse: test.refuse}
			request := RunRequest{Execution: owner}
			wire := NewSSHRunRequest(request)
			wire.Native = true
			left, right := net.Pipe()
			t.Cleanup(func() { left.Close(); right.Close() })
			central := NewSSHPeer(t.Context(), left, left, NewSSHCallbackHandler(request, nil, nil, nil))
			t.Cleanup(central.Close)
			remote := NewSSHPeer(t.Context(), right, right, nil)
			t.Cleanup(remote.Close)
			execution := wire.Bind(t.Context(), remote).Execution.(ReleaseDeliveryExecution)
			result, err := execution.ReconcileReleaseDelivery(t.Context(), 7, 11)
			if test.refuse {
				if !errors.Is(err, ErrExecutionAuthorityUnavailable) {
					t.Fatalf("release delivery lost authority refusal: %v", err)
				}
				return
			}
			if err != nil || result.Settled != test.settled || result.Result.FinalMessage != test.message {
				t.Fatalf("release delivery lost settlement: %+v, %v", result, err)
			}
		})
	}
}

type sshSourceIterationTestExecution struct {
	*readToolTestExecution
	iterations int
}

func (*sshSourceIterationTestExecution) SourceReview(context.Context) (NativeChange, error) {
	return NativeChange{ChangeID: "change-fixture", VersionID: "version-fixture", HeadSHA: "head-fixture"}, nil
}

func (e *sshSourceIterationTestExecution) PrepareSourceIteration(_ context.Context, source tracker.NativeChangeReference) error {
	if source.ChangeID != "change-fixture" || source.VersionID != "version-fixture" || source.HeadSHA != "head-fixture" {
		return errors.New("source iteration lost its reviewed version")
	}
	e.iterations++
	return nil
}

func TestSSHWorkerSourceIterationCompatibility(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy controller=%t", legacy), func(t *testing.T) {
			t.Parallel()
			owner := &sshSourceIterationTestExecution{readToolTestExecution: &readToolTestExecution{}}
			request := RunRequest{Execution: owner}
			wire := NewSSHRunRequest(request)
			wire.Native = true
			data, err := json.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			if legacy {
				var bootstrap map[string]json.RawMessage
				if err := json.Unmarshal(data, &bootstrap); err != nil {
					t.Fatal(err)
				}
				delete(bootstrap, "SourceIteration")
				data, err = json.Marshal(bootstrap)
				if err != nil {
					t.Fatal(err)
				}
			}
			var transported SSHRunRequest
			if err := json.Unmarshal(data, &transported); err != nil {
				t.Fatal(err)
			}
			left, right := net.Pipe()
			t.Cleanup(func() { left.Close(); right.Close() })
			callback := NewSSHCallbackHandler(request, nil, nil, nil)
			central := NewSSHPeer(t.Context(), left, left, func(ctx context.Context, method string, args []json.RawMessage) (any, error) {
				if legacy && (method == "execution.SourceReview" || method == "execution.PrepareSourceIteration") {
					return nil, errors.New("unsupported SSH execution method")
				}
				return callback(ctx, method, args)
			})
			t.Cleanup(central.Close)
			remote := NewSSHPeer(t.Context(), right, right, nil)
			t.Cleanup(remote.Close)
			bound := transported.Bind(t.Context(), remote)
			if err := bound.Execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: RoleCode, Backend: "codex", Model: "fixture"}); err != nil {
				t.Fatal(err)
			}
			iteration, supported := bound.Execution.(NativeSourceIterationExecution)
			if supported == legacy {
				t.Fatalf("source iteration supported = %t for legacy controller = %t", supported, legacy)
			}
			if supported {
				change, err := iteration.SourceReview(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if err := iteration.PrepareSourceIteration(t.Context(), tracker.NativeChangeReference{ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: change.HeadSHA}); err != nil {
					t.Fatal(err)
				}
			}
			if err := bound.Execution.(CompletionExecution).PrepareFinish(t.Context(), "succeeded", "worker turn completed", nil); err != nil {
				t.Fatal(err)
			}
			if !owner.started || owner.completionBody != "worker turn completed" || (!legacy && owner.iterations != 1) || (legacy && owner.iterations != 0) {
				t.Fatalf("worker did not complete through compatible callbacks: %+v", owner)
			}
		})
	}
}

func TestSSHExecutionSourcesEvidence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "verification.log"), []byte("browser verification passed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remote := SSHExecutionSources{evidence: workspaceEvidenceSource(dir), directory: outside}
	path, err := json.Marshal("verification.log")
	if err != nil {
		t.Fatal(err)
	}
	result, err := remote.Handle(t.Context(), "source.evidence", []json.RawMessage{path})
	if err != nil || string(result.(ValidationEvidence).Content) != "browser verification passed\n" {
		t.Fatalf("remote workspace evidence = %+v, %v", result, err)
	}
}
