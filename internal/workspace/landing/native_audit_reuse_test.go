package landing_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestNativeLandingSecurityAuditReuse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		method           string
		advanceUnrelated bool
		advanceSameFile  bool
		omitApproved     bool
		tamperDigest     bool
		wantAuditCalls   int
		wantLandingAudit bool
		wantRebased      bool
	}{
		{
			name:             "clean push reuses approved pre-landing audit",
			method:           "squash",
			wantAuditCalls:   0,
			wantLandingAudit: false,
		},
		{
			name:             "clean push on unrelated base advance reuses approved pre-landing audit",
			method:           "squash",
			advanceUnrelated: true,
			wantAuditCalls:   0,
			wantLandingAudit: false,
		},
		{
			name:             "clean push with overlapping base edit still runs landing audit",
			method:           "squash",
			advanceSameFile:  true,
			wantAuditCalls:   1,
			wantLandingAudit: true,
		},
		{
			name:             "non-trivial rebase still runs landing audit",
			method:           "rebase",
			advanceUnrelated: true,
			wantAuditCalls:   1,
			wantLandingAudit: true,
			wantRebased:      true,
		},
		{
			name:             "missing pre-landing approved audit still runs landing audit",
			method:           "squash",
			omitApproved:     true,
			wantAuditCalls:   1,
			wantLandingAudit: true,
		},
		{
			name:             "mismatched approved audit digest still runs landing audit",
			method:           "squash",
			tamperDigest:     true,
			wantAuditCalls:   1,
			wantLandingAudit: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newLandingFixture(t)
			gitfixture.WriteFile(t, f.source, "change.txt", "line 1\nline 2\nline 3\nline 4\nline 5\n")
			gitfixture.Git(t, f.source, "add", "change.txt")
			gitfixture.Git(t, f.source, "commit", "-m", "seed change.txt")
			gitfixture.Git(t, f.source, "push", "origin", "main")
			fixtureBase := f.remoteMain(t)

			issue := workspace.Issue{ID: "native-audit-reuse", Identifier: "DD-AUDIT"}
			info, err := f.backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			gitfixture.WriteFile(t, info.Path, "change.txt", "line 1\nline 2\nline 3\nline 4\nfeature line 5\n")
			gitfixture.Git(t, info.Path, "add", "change.txt")
			gitfixture.Git(t, info.Path, "commit", "-m", "feature edit")
			head := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
			tree := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD^{tree}"))
			rawDiff := gitfixture.Git(t, info.Path, "diff", "--raw", "--no-abbrev", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", fixtureBase, head, "--")
			diffDigest := tracker.ChangeSourceDigest([]byte(rawDiff))
			repoURL := workspace.RepositoryURL(t.Context(), info.Path)

			now := time.Now().UTC()
			approved := &tracker.SecurityAuditReview{
				VersionID:  "version_1",
				Landing:    false,
				SessionID:  77,
				DiffDigest: diffDigest,
				Verdict:    "pass",
				Run: securityaudit.Run{
					ID:                 77,
					InvocationID:       "pre-landing-audit",
					ProjectID:          "project",
					Repository:         repoURL,
					BaseSHA:            fixtureBase,
					HeadSHA:            head,
					ReviewerVersion:    securityaudit.ReviewerVersion,
					ReviewerDigest:     securityaudit.ReviewerDigest(),
					AuthenticationMode: "api_key",
					ExitStatus:         securityaudit.ExitStatusSuccess,
					OutputDigest:       securityaudit.OutputDigest("pass"),
					OutputBytes:        4,
					Verdict:            "pass",
					Summary:            "No findings",
					WorkerPID:          1,
					WorkerPGID:         1,
					WorkerStartedAt:    now,
					StartedAt:          now,
					CompletedAt:        now,
				},
			}
			if tt.tamperDigest {
				approved.DiffDigest = strings.Repeat("0", 64)
			}
			if tt.omitApproved {
				approved = nil
			}

			if tt.advanceUnrelated {
				f.advanceMain(t, "unrelated.txt", "unrelated change\n")
			}
			if tt.advanceSameFile {
				if err := os.WriteFile(filepath.Join(f.source, "change.txt"), []byte("base line 1\nline 2\nline 3\nline 4\nline 5\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitfixture.Git(t, f.source, "add", "change.txt")
				gitfixture.Git(t, f.source, "commit", "-m", "edit top of change.txt")
				gitfixture.Git(t, f.source, "push", "origin", "main")
			}

			auditCalls := 0
			options := workspace.LandOptions{
				Native:                true,
				HeadSHA:               head,
				SourceBaseSHA:         fixtureBase,
				Method:                tt.method,
				TargetBranch:          "main",
				Message:               "Land feature",
				Repository:            repoURL,
				ValidationCommand:     "true",
				Validation:            &gate.CommandResult{Command: "true", HeadSHA: head, TreeSHA: tree, DurationNS: int64(time.Second)},
				SecurityAuditRequired: true,
				ApprovedSecurityAudit: approved,
				SecurityAudit: func(_ context.Context, diff workspace.FileDiffs) (*tracker.SecurityAuditReview, error) {
					auditCalls++
					run := securityaudit.Run{
						ID:                 88,
						InvocationID:       "landing-audit",
						ProjectID:          "project",
						Repository:         repoURL,
						BaseSHA:            diff.BaseSHA,
						HeadSHA:            diff.HeadSHA,
						ReviewerVersion:    securityaudit.ReviewerVersion,
						ReviewerDigest:     securityaudit.ReviewerDigest(),
						AuthenticationMode: "api_key",
						ExitStatus:         securityaudit.ExitStatusSuccess,
						OutputDigest:       securityaudit.OutputDigest("pass"),
						OutputBytes:        4,
						Verdict:            "pass",
						Summary:            "No findings",
						WorkerPID:          1,
						WorkerPGID:         1,
						WorkerStartedAt:    now,
						StartedAt:          now,
						CompletedAt:        now,
					}
					return &tracker.SecurityAuditReview{VersionID: "version_1", Landing: true, SessionID: 88, DiffDigest: diffDigest, Verdict: "pass", Run: run}, nil
				},
			}

			result, err := f.backend.LandChange(t.Context(), info, issue, options)
			if err != nil {
				t.Fatalf("LandChange failed: %v", err)
			}
			if auditCalls != tt.wantAuditCalls {
				t.Fatalf("auditCalls = %d, want %d (path=%q rebased=%v)", auditCalls, tt.wantAuditCalls, result.Path, result.Rebased)
			}
			if result.SecurityAudit == nil || result.SecurityAudit.Landing != tt.wantLandingAudit {
				t.Fatalf("result.SecurityAudit = %+v, want Landing=%v", result.SecurityAudit, tt.wantLandingAudit)
			}
			if !tt.wantLandingAudit && result.DiffDigest != diffDigest {
				t.Fatalf("result.DiffDigest = %q, want %q", result.DiffDigest, diffDigest)
			}
			if result.Rebased != tt.wantRebased {
				t.Fatalf("result.Rebased = %v, want %v", result.Rebased, tt.wantRebased)
			}
			if result.MergeSHA == "" || f.remoteMain(t) != result.MergeSHA {
				t.Fatalf("remote main = %q, want merge SHA %q", f.remoteMain(t), result.MergeSHA)
			}
		})
	}
}
