package workspace

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func TestWithBlobRecoveryTimeoutScoping(t *testing.T) {
	t.Parallel()
	const oid = "0123456789abcdef0123456789abcdef01234567"

	for _, tt := range []struct {
		name              string
		parentTimeout     time.Duration
		prepareWait       time.Duration
		cancelParentAfter time.Duration
		restoreWait       time.Duration
		wantErr           error
		wantErrSubstr     string
		wantOutput        string
		wantGitCalls      int
		wantRestoreCalls  int
	}{
		{
			name:             "lock wait longer than fetch timeout does not starve restore",
			prepareWait:      blobRecoveryTimeout + 5*time.Second,
			restoreWait:      blobRecoveryTimeout - time.Second,
			wantOutput:       "restored-blob",
			wantGitCalls:     2,
			wantRestoreCalls: 1,
		},
		{
			name:             "progressing blob recovery past 90s succeeds under longer bounded parent",
			parentTimeout:    5 * time.Minute,
			restoreWait:      blobRecoveryTimeout + 30*time.Second,
			wantOutput:       "restored-blob",
			wantGitCalls:     2,
			wantRestoreCalls: 1,
		},
		{
			name:             "restore exceeding fallback timeout on unbounded parent fails with deadline exceeded",
			restoreWait:      blobRecoveryTimeout + time.Second,
			wantErr:          context.DeadlineExceeded,
			wantErrSubstr:    "restore required Git blob " + oid,
			wantGitCalls:     1,
			wantRestoreCalls: 1,
		},
		{
			name:             "parent deadline expiration during restore",
			parentTimeout:    2 * time.Second,
			restoreWait:      blobRecoveryTimeout,
			wantErr:          context.DeadlineExceeded,
			wantErrSubstr:    "restore required Git blob " + oid,
			wantGitCalls:     1,
			wantRestoreCalls: 1,
		},
		{
			name:              "parent cancellation during lock wait aborts prepare",
			prepareWait:       blobRecoveryTimeout + 5*time.Second,
			cancelParentAfter: time.Second,
			wantErr:           context.Canceled,
			wantErrSubstr:     "prepare recovery for required Git blob " + oid,
			wantGitCalls:      1,
			wantRestoreCalls:  0,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var ctx context.Context
				var cancelParent context.CancelFunc
				if tt.parentTimeout > 0 {
					ctx, cancelParent = context.WithTimeout(t.Context(), tt.parentTimeout)
				} else {
					ctx, cancelParent = context.WithCancel(t.Context())
				}
				defer cancelParent()
				if tt.cancelParentAfter > 0 {
					go func() {
						timer := time.NewTimer(tt.cancelParentAfter)
						defer timer.Stop()
						select {
						case <-timer.C:
							cancelParent()
						case <-ctx.Done():
						}
					}()
				}

				gitCalls := 0
				restoreCalls := 0
				released := false
				releasedBeforeRetry := false
				var retryHadDeadline bool
				var restoreRemaining time.Duration

				git := func(callCtx context.Context, args ...string) (string, error) {
					gitCalls++
					if gitCalls == 1 {
						return "", &gitexec.CommandError{ExitCode: 128, Err: errors.New("exit status 128")}
					}
					releasedBeforeRetry = released
					_, retryHadDeadline = callCtx.Deadline()
					return "restored-blob", nil
				}

				prepare := func(prepareCtx context.Context) (func(), error) {
					if tt.prepareWait > 0 {
						timer := time.NewTimer(tt.prepareWait)
						defer timer.Stop()
						select {
						case <-timer.C:
						case <-prepareCtx.Done():
							return nil, prepareCtx.Err()
						}
					}
					return func() { released = true }, nil
				}

				restore := func(fetchCtx context.Context, gotOID string) error {
					restoreCalls++
					if gotOID != oid {
						t.Errorf("restore oid = %q, want %q", gotOID, oid)
					}
					deadline, ok := fetchCtx.Deadline()
					if !ok {
						t.Errorf("restore context missing deadline")
					} else {
						restoreRemaining = time.Until(deadline)
					}
					if tt.restoreWait > 0 {
						timer := time.NewTimer(tt.restoreWait)
						defer timer.Stop()
						select {
						case <-timer.C:
						case <-fetchCtx.Done():
							return fetchCtx.Err()
						}
					}
					return nil
				}

				wrapped := withBlobRecoveryUsing(git, prepare, restore)
				got, err := wrapped(ctx, "cat-file", "blob", oid)
				if tt.wantErr != nil {
					if !errors.Is(err, tt.wantErr) {
						t.Fatalf("error = %v, want %v", err, tt.wantErr)
					}
					if tt.wantErrSubstr != "" && !strings.Contains(err.Error(), tt.wantErrSubstr) {
						t.Fatalf("error = %q, want substring %q", err.Error(), tt.wantErrSubstr)
					}
				} else {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if got != tt.wantOutput {
						t.Fatalf("output = %q, want %q", got, tt.wantOutput)
					}
					if !releasedBeforeRetry {
						t.Fatal("prepare lock was not released before retrying cat-file")
					}
					if tt.parentTimeout > 0 {
						if !retryHadDeadline {
							t.Fatal("retry cat-file lost parent deadline")
						}
						if restoreRemaining != tt.parentTimeout {
							t.Fatalf("restore remaining deadline = %v, want parent timeout %v", restoreRemaining, tt.parentTimeout)
						}
					} else {
						if retryHadDeadline {
							t.Fatal("retry cat-file inherited restore fetch deadline")
						}
						if restoreRemaining != blobRecoveryTimeout {
							t.Fatalf("restore remaining deadline = %v, want %v", restoreRemaining, blobRecoveryTimeout)
						}
					}
				}
				if gitCalls != tt.wantGitCalls {
					t.Fatalf("git calls = %d, want %d", gitCalls, tt.wantGitCalls)
				}
				if restoreCalls != tt.wantRestoreCalls {
					t.Fatalf("restore calls = %d, want %d", restoreCalls, tt.wantRestoreCalls)
				}
				if tt.wantRestoreCalls > 0 && !released {
					t.Fatal("prepare lock was not released")
				}
			})
		})
	}

	t.Run("panic during restore releases lock", func(t *testing.T) {
		t.Parallel()
		released := false
		git := func(context.Context, ...string) (string, error) {
			return "", &gitexec.CommandError{ExitCode: 128, Err: errors.New("exit status 128")}
		}
		prepare := func(context.Context) (func(), error) {
			return func() { released = true }, nil
		}
		restore := func(context.Context, string) error {
			panic("boom")
		}
		wrapped := withBlobRecoveryUsing(git, prepare, restore)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_, _ = wrapped(t.Context(), "cat-file", "blob", oid)
		}()
		if recovered != "boom" {
			t.Fatalf("recovered = %v, want boom", recovered)
		}
		if !released {
			t.Fatal("prepare lock was not released after restore panic")
		}
	})
}

func TestRestoreGitBlobReturnsContextErrorWithoutFetching(t *testing.T) {
	t.Parallel()
	const oid = "0123456789abcdef0123456789abcdef01234567"
	repo := initSourceRepo(t)

	for _, tt := range []struct {
		name    string
		makeCtx func(context.Context) (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "canceled context",
			makeCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(parent)
				cancel()
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name: "expired deadline",
			makeCtx: func(parent context.Context) (context.Context, context.CancelFunc) {
				return context.WithDeadline(parent, time.Unix(0, 0))
			},
			wantErr: context.DeadlineExceeded,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := tt.makeCtx(t.Context())
			defer cancel()
			err := restoreGitBlob(ctx, repo, oid, nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("restoreGitBlob() error = %v, want %v", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "configured origin could not supply") {
				t.Fatalf("restoreGitBlob() attempted FetchBlob on expired context: %v", err)
			}
		})
	}
}

func TestRestoreGitBlobsBatchesMissingObjects(t *testing.T) {
	t.Parallel()
	repo := initSourceRepo(t)
	remote := initBareRemote(t)
	runGit(t, repo, "remote", "add", "origin", remote)
	runGit(t, repo, "push", "origin", "HEAD:refs/heads/main")

	writeFileDiffFile(t, repo, "first.txt", "first missing blob\n")
	writeFileDiffFile(t, repo, "second.txt", "second missing blob\n")
	writeFileDiffFile(t, repo, "present.txt", "already local blob\n")
	runGit(t, repo, "add", "first.txt", "second.txt", "present.txt")
	runGit(t, repo, "commit", "-m", "add batch blobs")
	runGit(t, repo, "push", "origin", "HEAD:refs/heads/retained")

	firstOID := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD:first.txt"))
	secondOID := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD:second.txt"))
	presentOID := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD:present.txt"))
	commitOID := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))

	removeFixtureBlob(t, repo, firstOID)
	removeFixtureBlob(t, repo, secondOID)

	if err := restoreGitBlobs(t.Context(), repo, []string{firstOID, presentOID, secondOID, firstOID}, nil); err != nil {
		t.Fatalf("restoreGitBlobs() error = %v", err)
	}
	if got := runGit(t, repo, "cat-file", "blob", firstOID); got != "first missing blob\n" {
		t.Fatalf("first blob = %q, want %q", got, "first missing blob\n")
	}
	if got := runGit(t, repo, "cat-file", "blob", secondOID); got != "second missing blob\n" {
		t.Fatalf("second blob = %q, want %q", got, "second missing blob\n")
	}
	if err := restoreGitBlobs(t.Context(), repo, []string{commitOID}, nil); err == nil || !strings.Contains(err.Error(), "object is a commit, expected blob") {
		t.Fatalf("restoreGitBlobs(commit) error = %v, want non-blob rejection", err)
	}
}

func TestGitFileDiffsRecoverMissingPromisorBlobs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mode string
	}{
		{name: "commit diff", mode: "commit"},
		{name: "worktree diff", mode: "worktree"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := initSourceRepo(t)
			remote := initBareRemote(t)
			runGit(t, repo, "remote", "add", "origin", remote)

			writeFileDiffFile(t, repo, "routes.go", "package routes\n\nconst Version = 1\n")
			runGit(t, repo, "add", "routes.go")
			runGit(t, repo, "commit", "-m", "base routes")
			base := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
			baseBlobOID := strings.TrimSpace(runGit(t, repo, "rev-parse", base+":routes.go"))
			runGit(t, repo, "push", "origin", "HEAD:refs/heads/develop")

			writeFileDiffFile(t, repo, "routes.go", "package routes\n\nconst Version = 200\n")
			var head string
			if tt.mode == "commit" {
				runGit(t, repo, "add", "routes.go")
				runGit(t, repo, "commit", "-m", "update routes")
				head = strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
			}

			removeFixtureBlob(t, repo, baseBlobOID)

			var diffs FileDiffs
			var err error
			if tt.mode == "commit" {
				diffs, err = GitCommitFileDiffs(t.Context(), repo, base, head, 1<<20)
			} else {
				diffs, err = GitFileDiffs(t.Context(), repo, base, 1<<20)
			}
			if err != nil {
				t.Fatalf("%s error = %v", tt.name, err)
			}
			if len(diffs.Files) != 1 || diffs.Files[0].Path != "routes.go" || diffs.Files[0].Additions != 1 || diffs.Files[0].Deletions != 1 {
				t.Fatalf("%s Files = %+v, want single modified routes.go (+1/-1)", tt.name, diffs.Files)
			}
		})
	}
}
