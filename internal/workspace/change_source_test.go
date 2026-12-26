package workspace

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func TestCaptureChangeSourceRepairsMissingBlob(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		remove    bool
		published bool
		baseSide  bool
		multiple  bool
	}{
		{name: "local blob"},
		{name: "missing local blob with remote copy", remove: true, published: true},
		{name: "missing local blob without remote copy", remove: true},
		{name: "deleted base blob with remote copy", remove: true, published: true, baseSide: true},
		{name: "deleted base blob without remote copy", remove: true, baseSide: true},
		{name: "multiple missing history blobs with remote copy", remove: true, published: true, multiple: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repo := initSourceRepo(t)
			remote := initBareRemote(t)
			runGit(t, repo, "remote", "add", "origin", remote)
			runGit(t, repo, "push", "origin", "HEAD:refs/heads/main")
			const contents = "intermediate revision\n"
			const secondContents = "second intermediate revision\n"
			writeFileDiffFile(t, repo, "revision.txt", contents)
			if test.multiple {
				writeFileDiffFile(t, repo, "second.txt", secondContents)
			}
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "add intermediate revision")
			blob := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD:revision.txt"))
			var secondBlob string
			if test.multiple {
				secondBlob = strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD:second.txt"))
			}
			base := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD^"))
			if test.baseSide {
				base = strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
				if test.published {
					runGit(t, repo, "push", "origin", "HEAD:refs/heads/main")
				}
				runGit(t, repo, "rm", "revision.txt")
				runGit(t, repo, "commit", "-m", "delete base file")
			} else {
				writeFileDiffFile(t, repo, "revision.txt", "final revision\n")
				if test.multiple {
					writeFileDiffFile(t, repo, "second.txt", "final second revision\n")
				}
				runGit(t, repo, "commit", "-am", "final revision")
			}
			head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
			if test.published && !test.baseSide {
				runGit(t, repo, "push", "origin", "HEAD:refs/heads/retained")
			}
			dir := filepath.Join(t.TempDir(), "worktree")
			runGit(t, repo, "worktree", "add", "--detach", dir, head)
			if test.remove {
				removeFixtureBlob(t, dir, blob)
				if secondBlob != "" {
					removeFixtureBlob(t, dir, secondBlob)
				}
			}
			refs := runGit(t, repo, "show-ref")
			capture, err := CaptureChangeSource(t.Context(), dir, base, head)
			if test.remove && !test.published {
				if err == nil || !strings.Contains(err.Error(), "restore required Git blob "+blob) || len(capture.Bundle) != 0 {
					t.Fatalf("capture with unavailable blob = %d bytes, %v", len(capture.Bundle), err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if got := runGit(t, dir, "cat-file", "blob", blob); got != contents {
					t.Fatalf("blob contents = %q, want %q", got, contents)
				}
				if secondBlob != "" {
					if got := runGit(t, dir, "cat-file", "blob", secondBlob); got != secondContents {
						t.Fatalf("second blob contents = %q, want %q", got, secondContents)
					}
				}
				if err := VerifyChangeSource(t.Context(), capture.Source, capture.Bundle); err != nil {
					t.Fatal(err)
				}
				if test.baseSide && !strings.Contains(capture.Patch, "-"+contents) {
					t.Fatalf("deletion patch does not contain the original bytes: %q", capture.Patch)
				}
			}
			if got := runGit(t, repo, "show-ref"); got != refs {
				t.Fatal("capture changed repository refs")
			}
		})
	}
}

func removeFixtureBlob(t *testing.T, dir, oid string) {
	t.Helper()
	path := strings.TrimSpace(runGit(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "objects/"+oid[:2]+"/"+oid[2:]))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	_, err := gitexec.Run(t.Context(), dir, "cat-file", "blob", oid)
	var failure *gitexec.CommandError
	if !errors.As(err, &failure) || failure.ExitCode != 128 {
		t.Fatalf("removed blob read = %v, want exit status 128", err)
	}
}

func TestLocalGitRestoresExactPushedHeadWithoutBundle(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                  string
		pushed, corruptDigest bool
	}{
		{name: "pushed exact head", pushed: true},
		{name: "pushed head with a corrupt recorded diff digest", pushed: true, corruptDigest: true},
		{name: "unpublished reviewed head"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source, remote := initSourceRepo(t), initBareRemote(t)
			const repository = "https://github.com/example-org/example-project"
			runGit(t, source, "remote", "add", "origin", repository)
			runGit(t, source, "config", "url."+remote+".insteadOf", repository)
			runGit(t, source, "push", "origin", "main")
			receiver := filepath.Join(t.TempDir(), "receiver")
			runGit(t, source, "clone", "--no-local", remote, receiver)
			runGit(t, receiver, "remote", "set-url", "origin", repository)
			runGit(t, receiver, "config", "url."+remote+".insteadOf", repository)
			base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			writeFileDiffFile(t, source, "retained.txt", "committed change")
			runGit(t, source, "add", "retained.txt")
			runGit(t, source, "commit", "-m", "retain change")
			head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			capture, err := CaptureChangeSource(t.Context(), source, base, head)
			if err != nil {
				t.Fatal(err)
			}
			if test.pushed {
				runGit(t, source, "push", "origin", "HEAD:refs/heads/change")
			}
			backend, err := NewLocalGit(LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: receiver, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			if test.corruptDigest {
				capture.Source.DiffSHA256 = strings.Repeat("d", 64)
			}
			result := &ChangeSource{Version: tracker.ChangeVersion{ID: "version", ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: base, HeadSHA: head, Repository: repository, Source: &capture.Source}}}
			info, err := backend.Create(t.Context(), Issue{ProjectID: "example", Identifier: "example#1", Source: result, FreshCheckout: true})
			switch {
			case !test.pushed:
				if !errors.Is(err, ErrChangeSourceUnavailable) || info.Path != "" || result.VerifiedGit {
					t.Fatalf("unpublished reviewed head was replaced: %+v %v", info, err)
				}
			case test.corruptDigest:
				if err == nil || info.Path != "" || result.VerifiedGit {
					t.Fatalf("corrupt diff was treated as verified: %+v %v", info, err)
				}
			default:
				if err != nil || !result.VerifiedGit || strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")) != head {
					t.Fatalf("reviewed commit was not restored: %+v %v", info, err)
				}
			}
		})
	}
}

func TestLocalGitChangeSourceRefusesUnverifiedRecovery(t *testing.T) {
	t.Parallel()
	source := initSourceRepo(t)
	remote := initBareRemote(t)
	repository := "https://github.com/example/source"
	runGit(t, source, "remote", "add", "origin", repository)
	runGit(t, source, "config", "url."+remote+".insteadOf", repository)
	runGit(t, source, "push", "-u", "origin", "main")
	base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(source, "source.txt"), []byte("reviewed source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "add", "source.txt")
	runGit(t, source, "commit", "-m", "unpublished source")
	head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
	capture, err := CaptureChangeSource(t.Context(), source, base, head)
	if err != nil {
		t.Fatal(err)
	}
	editBundle := func(bundle []byte) func(*ChangeSource) {
		return func(source *ChangeSource) {
			source.Bundle = bundle
			source.Version.Source.BundleSHA256 = tracker.ChangeSourceDigest(bundle)
			source.Version.Source.Bytes = int64(len(bundle))
		}
	}
	for _, test := range []struct {
		name           string
		edit           func(*ChangeSource)
		pending        string
		published      bool
		unpublished    bool
		previous       bool
		absent         bool
		corrupt        bool
		transferred    bool
		locked         bool
		integrated     bool
		attemptPrivate bool
	}{
		{name: "additional advertised ref", edit: editBundle(bytes.Replace(capture.Bundle, []byte("\n\n"), []byte("\n"+head+" refs/heads/extra\n\n"), 1))},
		{name: "wrong advertised head", edit: editBundle(bytes.Replace(capture.Bundle, []byte(head+" HEAD"), []byte(base+" HEAD"), 1))},
		{name: "corrupt bundle", edit: func(s *ChangeSource) { s.Bundle = []byte("changed") }},
		{name: "wrong diff", edit: func(s *ChangeSource) { s.Version.Source.DiffSHA256 = strings.Repeat("a", 64) }},
		{name: "wrong repository", edit: func(s *ChangeSource) { s.Version.Repository = "https://github.com/other/source" }},
		{name: "missing legacy source", edit: func(s *ChangeSource) { s.Version.Source = nil; s.Bundle = nil }},
		{name: "staged divergence survives restoration", pending: "index"},
		{name: "mixed staged working and untracked source survives restoration", pending: "mixed"},
		{name: "staged addition with missing working file survives restoration", pending: "addition"},
		{name: "staged deletion with restored working file survives restoration", pending: "deletion"},
		{name: "working source survives restoration", pending: "working"},
		{name: "untracked source survives restoration", pending: "untracked"},
		{name: "newer clean published head survives older source restoration", published: true},
		{name: "integrated target head is preserved and restored", published: true, integrated: true},
		{name: "superseded published source is preserved and restored", published: true, previous: true},
		{name: "published source is restored into an upgraded private checkout", published: true, previous: true, attemptPrivate: true},
		{name: "corrupt retained source preserves existing workspace", published: true, previous: true, corrupt: true},
		{name: "superseded branch without workspace is preserved and restored", published: true, previous: true, absent: true},
		{name: "superseded Hub-only source is preserved and restored", unpublished: true, previous: true},
		{name: "superseded Hub-only branch without workspace is preserved and restored", unpublished: true, previous: true, absent: true},
		{name: "unknown unpublished source survives restoration", unpublished: true},
		{name: "transferred version refuses locked dirty custody", pending: "mixed", transferred: true, locked: true},
		{name: "transferred version preserves mixed dirty custody", pending: "mixed", transferred: true},
		{name: "transferred version preserves staged-only custody", pending: "index", transferred: true},
		{name: "transferred version preserves untracked custody", pending: "untracked", transferred: true},
		{name: "transferred version preserves unknown unpublished head", unpublished: true, transferred: true},
		{name: "transferred version restores superseded head with custody", published: true, previous: true, transferred: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			subRemote := remote
			if test.published || test.unpublished {
				subRemote = filepath.Join(t.TempDir(), "origin.git")
				if err := os.CopyFS(subRemote, os.DirFS(remote)); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(t.TempDir(), "second")
			runGit(t, source, "clone", "--no-local", subRemote, dir)
			runGit(t, dir, "remote", "set-url", "origin", repository)
			runGit(t, dir, "config", "url."+subRemote+".insteadOf", repository)
			backend, err := NewBackend(KindLocalGit, LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: dir, AutoBranch: true})
			if err != nil {
				t.Fatal(err)
			}
			metadata := capture.Source
			retained := &ChangeSource{Version: tracker.ChangeVersion{ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: base, HeadSHA: head, Repository: repository, Source: &metadata}}, Bundle: capture.Bundle}
			retained.Version.ID, retained.Transferred = "version_selected", test.transferred
			if test.edit != nil {
				test.edit(retained)
			}
			issue := Issue{Identifier: "native#584", NativeRework: true, Source: retained, BaseRef: base}
			if test.published || test.unpublished {
				initial := issue
				initial.Source = nil
				info, err := backend.Create(t.Context(), initial)
				if err != nil {
					t.Fatal(err)
				}
				runGit(t, source, "push", subRemote, head+":refs/heads/retained-work")
				runGit(t, dir, "fetch", "origin")
				start, publishedRef := head, "refs/heads/published-work-"+SafeKey(test.name)
				if test.integrated {
					start, publishedRef = base, "refs/heads/integration-"+SafeKey(test.name)
					issue.ProgressBaseRef = strings.TrimPrefix(publishedRef, "refs/heads/")
					initial.ProgressBaseRef = issue.ProgressBaseRef
				}
				runGit(t, info.Path, "reset", "--hard", start)
				writeFileDiffFile(t, info.Path, "source.txt", "newer completed work\n")
				runGit(t, info.Path, "add", "source.txt")
				runGit(t, info.Path, "-c", "user.name=Recovery Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", test.name)
				newer := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
				if test.published {
					runGit(t, info.Path, "push", "origin", "HEAD:"+publishedRef)
					runGit(t, dir, "fetch", "origin")
				}
				before, err := backend.(RecoveryStateProvider).RecoveryState(t.Context(), info, initial)
				if err != nil || before.HeadSHA != newer || (before.UnpushedCommits > 0) != test.unpublished || len(before.TrackedPaths) != 0 || len(before.UntrackedPaths) != 0 {
					t.Fatalf("fixture lacks expected clean commit publication state: %+v, %v", before, err)
				}
				if test.previous {
					retained.PreviousHeads = []string{newer}
				}
				if test.corrupt {
					retained.Bundle = []byte("corrupt bundle")
				}
				if test.absent {
					runGit(t, dir, "worktree", "remove", info.Path)
				}
				if test.attemptPrivate {
					issue.AttemptWorkspace = AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_" + strings.Repeat("3", 32)}
				}
				restored, restoreErr := backend.Create(t.Context(), issue)
				if (test.previous || test.transferred || test.integrated) && !test.corrupt {
					if restoreErr != nil {
						t.Fatalf("restore superseded source: %v", restoreErr)
					}
					if got := strings.TrimSpace(runGit(t, restored.Path, "rev-parse", "HEAD")); got != head || !restored.Created {
						t.Fatalf("restored source head=%s created=%v", got, restored.Created)
					}
					if got := readFile(t, filepath.Join(restored.Path, "source.txt")); got != "reviewed source\n" {
						t.Fatalf("restored source bytes=%q", got)
					}
					if test.attemptPrivate {
						if restored.Path == info.Path || strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")) != newer {
							t.Fatal("upgraded source recovery changed the legacy checkout")
						}
						return
					}
					return
				}
				var refusal *LandRefusal
				if test.unpublished && !test.corrupt && !test.transferred {
					if restoreErr != nil || restored.Created {
						t.Fatalf("unpublished work must remain available unchanged: %+v, %v", restored, restoreErr)
					}
				} else if test.corrupt && restoreErr == nil || !test.corrupt && (!errors.As(restoreErr, &refusal) || refusal.Kind != LandRefusalHeadMoved) {
					t.Errorf("older retained source must require explicit reconciliation: %v", restoreErr)
				}
				if got := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")); got != newer {
					t.Errorf("source restoration replaced newer published head: got=%s want=%s", got, newer)
				}
				if got := readFile(t, filepath.Join(info.Path, "source.txt")); got != "newer completed work\n" {
					t.Errorf("source restoration replaced newer published bytes: %q", got)
				}
				return
			}
			if test.pending != "" {
				runGit(t, dir, "config", "url."+remote+".insteadOf", repository)
				initial := issue
				initial.Source = nil
				info, err := backend.Create(t.Context(), initial)
				if err != nil {
					t.Fatal(err)
				}
				provider := backend.(RecoveryStateProvider)
				clean, err := provider.RecoveryState(t.Context(), info, initial)
				if err != nil {
					t.Fatal(err)
				}
				if clean.HeadSHA != base || clean.UnpushedCommits != 0 || len(clean.TrackedPaths) != 0 || len(clean.UntrackedPaths) != 0 {
					t.Fatalf("initial source is not the clean published base: %+v", clean)
				}
				wantFiles := map[string]string{"README.md": "source repo\n"}
				wantTracked := []string{"README.md"}
				var wantUntracked []string
				switch test.pending {
				case "index", "mixed":
					writeFileDiffFile(t, info.Path, "README.md", "staged source B\n")
					runGit(t, info.Path, "add", "README.md")
					if test.pending == "mixed" {
						wantFiles["README.md"] = "working source C\n"
						wantFiles["pending.go"] = "untracked sentinel\n"
						wantUntracked = []string{"pending.go"}
						writeFileDiffFile(t, info.Path, "pending.go", wantFiles["pending.go"])
					}
					writeFileDiffFile(t, info.Path, "README.md", wantFiles["README.md"])
					if got := runGit(t, info.Path, "show", ":README.md"); got != "staged source B\n" {
						t.Fatalf("fixture lacks staged divergence: %q", got)
					}
				case "addition":
					writeFileDiffFile(t, info.Path, "added.go", "staged addition\n")
					runGit(t, info.Path, "add", "added.go")
					if err := os.Remove(filepath.Join(info.Path, "added.go")); err != nil {
						t.Fatal(err)
					}
					wantTracked = []string{"added.go"}
				case "deletion":
					runGit(t, info.Path, "rm", "README.md")
					writeFileDiffFile(t, info.Path, "README.md", wantFiles["README.md"])
					wantUntracked = []string{"README.md"}
				case "working":
					wantFiles["README.md"] = "working source C\n"
					writeFileDiffFile(t, info.Path, "README.md", wantFiles["README.md"])
				case "untracked":
					wantTracked = nil
					wantUntracked = []string{"pending.go"}
					wantFiles["pending.go"] = "untracked sentinel\n"
					writeFileDiffFile(t, info.Path, "pending.go", wantFiles["pending.go"])
				}
				if test.pending == "index" || test.pending == "addition" {
					if got := runGit(t, info.Path, "diff", "HEAD", "--"); got != "" {
						t.Fatalf("fixture working bytes differ from HEAD: %q", got)
					}
				}
				staged := runGit(t, info.Path, "ls-files", "--stage", "-z")
				observed, err := provider.RecoveryState(t.Context(), info, initial)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(observed.TrackedPaths, wantTracked) || !slices.Equal(observed.UntrackedPaths, wantUntracked) || observed.DiffStat.IsEmpty() || observed.WorkspaceFingerprint == clean.WorkspaceFingerprint {
					t.Errorf("pending source was not observed: %+v; want tracked=%v untracked=%v", observed, wantTracked, wantUntracked)
				}
				if got := runGit(t, info.Path, "ls-files", "--stage", "-z"); got != staged {
					t.Errorf("observation changed staged entries: got=%q want=%q", got, staged)
				}
				if test.pending == "index" {
					writeFileDiffFile(t, info.Path, "README.md", "alternate staged source\n")
					runGit(t, info.Path, "add", "README.md")
					writeFileDiffFile(t, info.Path, "README.md", wantFiles["README.md"])
					changed, err := provider.RecoveryState(t.Context(), info, initial)
					if err != nil || changed.WorkspaceFingerprint == observed.WorkspaceFingerprint {
						t.Errorf("staged content changed without changing recovery identity: %+v, %v", changed, err)
					}
					writeFileDiffFile(t, info.Path, "README.md", "staged source B\n")
					runGit(t, info.Path, "add", "README.md")
					writeFileDiffFile(t, info.Path, "README.md", wantFiles["README.md"])
				}
				if test.locked {
					runGit(t, dir, "worktree", "lock", info.Path)
				}
				restored, restoreErr := backend.Create(t.Context(), issue)
				if test.locked {
					var refusal *LandRefusal
					if !errors.As(restoreErr, &refusal) || refusal.Kind != LandRefusalHeadMoved || !strings.Contains(refusal.Reason, retained.Version.ID) || !strings.Contains(refusal.Reason, "source recovery") {
						t.Fatalf("locked custody lacks an actionable refusal: %v", restoreErr)
					}
				} else if test.transferred {
					if restoreErr != nil || !restored.Created || strings.TrimSpace(runGit(t, restored.Path, "rev-parse", "HEAD")) != head || runGit(t, restored.Path, "status", "--porcelain") != "" {
						t.Fatalf("transfer did not restore clean selected source: %+v, %v", restored, restoreErr)
					}
					return
				}
				if restoreErr != nil {
					t.Logf("source restoration refused: %v", restoreErr)
				}
				if got := runGit(t, info.Path, "ls-files", "--stage", "-z"); got != staged {
					t.Errorf("source restoration discarded staged entries: got=%q want=%q", got, staged)
				}
				for path, want := range wantFiles {
					if got := readFile(t, filepath.Join(info.Path, path)); got != want {
						t.Errorf("source restoration changed %s working bytes: got=%q want=%q", path, got, want)
					}
				}
				if test.pending == "addition" {
					if _, err := os.Stat(filepath.Join(info.Path, "added.go")); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("source restoration changed missing working file: %v", err)
					}
				}
				if got := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")); got != base {
					t.Errorf("source restoration moved pending-source head: got=%s want=%s", got, base)
				}
				return
			}
			if _, err := backend.Create(t.Context(), issue); err == nil {
				t.Fatal("unverified source started a worker checkout")
			} else if test.name == "missing legacy source" && !errors.Is(err, ErrChangeSourceUnavailable) {
				t.Fatalf("legacy recovery lost its exact missing-source result: %v", err)
			}
			if _, err := backend.(*LocalGit).Existing(issue); !errors.Is(err, ErrMissingWorkspace) {
				t.Fatalf("refused recovery issued a fresh base checkout: %v", err)
			}
		})
	}
	for _, test := range []struct {
		name        string
		path        string
		content     string
		allowed     bool
		credential  bool
		emptyCommit bool
	}{
		{name: "host setup", path: ".detent/environment.md"},
		{name: "runtime tmp", path: ".detent/tmp/scratch.txt"},
		{name: "runtime worker tmp", path: ".detent/worker-tmp/attempt/scratch.txt"},
		{name: "runtime notes", path: ".detent/notes.md"},
		{name: "runtime lessons", path: ".detent/lessons.md"},
		{name: "runtime quarantine", path: ".detent/quarantine/old/file.txt"},
		{name: "runtime hook logs", path: ".detent/hook-logs/run.log"},
		{name: "runtime validation", path: ".detent/validation/1/test.png"},
		{name: "skill env", path: ".detent/skills/.env"},
		{name: "skill pem", path: ".detent/skills/secret.pem"},
		{name: "skill tmp", path: ".detent/skills/tmp/scratch.md"},
		{name: "skill credential", path: ".detent/skills/refresh-openapi-consumers.md", content: "API_TOKEN=ghp_" + strings.Repeat("Z", 36), credential: true},
		{name: "env", path: ".env"},
		{name: "local env", path: ".env.local"},
		{name: "production env", path: "config/.env.production"},
		{name: "envrc", path: ".envrc"},
		{name: "private ssh key", path: "keys/id_rsa"},
		{name: "public ssh key", path: "keys/id_rsa.pub"},
		{name: "pem", path: "keys/certificate.pem"},
		{name: "key", path: "keys/certificate.key"},
		{name: "p12", path: "keys/certificate.p12"},
		{name: "env template", path: ".env.example", content: "API_TOKEN=''\n", allowed: true},
		{name: "env sample", path: "apps/api/.env.sample", content: "API_TOKEN=''\n", allowed: true},
		{name: "env dot template", path: ".env.template", content: "API_TOKEN=''\n", allowed: true},
		{name: "env dist", path: ".env.dist", content: "API_TOKEN=''\n", allowed: true},
		{name: "envrc template", path: ".envrc.example", content: "export API_TOKEN=''\n", allowed: true},
		{name: "source with empty commit", path: "history.txt", content: "reviewed source\n", allowed: true, emptyCommit: true},
		{name: "nested env template", path: "config/.env.production.example", content: "API_TOKEN=''\n", allowed: true},
		{name: "env template credential", path: ".env.example", content: "API_TOKEN=ghp_" + strings.Repeat("Z", 36), credential: true},
		{name: "env sample credential", path: "apps/api/.env.sample", content: "API_TOKEN=ghp_" + strings.Repeat("Z", 36), credential: true},
		{name: "envrc template credential", path: ".envrc.example", content: "export API_TOKEN=ghp_" + strings.Repeat("Z", 36), credential: true},
	} {
		t.Run("capture path "+test.name, func(t *testing.T) {
			runGit(t, source, "reset", "--hard", head)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(source, test.path)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, test.path), []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, source, "add", "--force", test.path)
			runGit(t, source, "commit", "-m", "source path fixture")
			if test.emptyCommit {
				runGit(t, source, "commit", "--allow-empty", "-m", "empty source history")
			}
			selectedHead := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			capture, err := CaptureChangeSource(t.Context(), source, base, selectedHead)
			if test.allowed {
				if err != nil {
					t.Fatal(err)
				}
				if err := capture.Source.Validate(base, selectedHead, capture.Bundle); err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrCheckpointUnsafe) || len(capture.Bundle) != 0 {
				t.Fatalf("source capture uploaded unsafe material: bytes=%d, %v", len(capture.Bundle), err)
			}
			if test.credential && err.Error() != "checkpoint could not be safely published: possible credential in selected content" {
				t.Fatalf("template credential was not refused by the content scan: %v", err)
			}
		})
	}

	for _, scenario := range []string{"inherited synthetic fixtures", "runtime synthetic checkpoint fixtures", "introduced credential", "inherited credential", "inherited attributes credential", "unsafe intermediate commit"} {
		t.Run("capture "+scenario, func(t *testing.T) {
			source := initSourceRepo(t)
			paths := []string{"internal/hubserver/issue_email_test.go", "internal/hubserver/slack_delivery_test.go"}
			for _, path := range paths {
				data, err := os.ReadFile(filepath.Join("..", "hubserver", filepath.Base(path)))
				if err != nil {
					t.Fatal(err)
				}
				checkpointWrite(t, source, path, string(data))
			}
			if scenario == "runtime synthetic checkpoint fixtures" {
				path := "internal/workspace/checkpoint_ref_test.go"
				data, err := os.ReadFile("checkpoint_ref_test.go")
				if err != nil {
					t.Fatal(err)
				}
				checkpointWrite(t, source, path, string(data))
				paths = append(paths, path)
			}
			credential := "ghp_" + strings.Repeat("Z", 36)
			if scenario == "inherited attributes credential" {
				checkpointWrite(t, source, ".gitattributes", "* token="+credential+"\n")
				runGit(t, source, "add", ".gitattributes")
			}
			if scenario == "inherited credential" {
				checkpointWrite(t, source, paths[0], readFile(t, filepath.Join(source, paths[0]))+"\n"+credential)
			}
			runGit(t, source, append([]string{"add", "--"}, paths...)...)
			runGit(t, source, "commit", "-m", "inherited notification fixtures")
			base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			if scenario == "unsafe intermediate commit" {
				original := readFile(t, filepath.Join(source, paths[0]))
				checkpointWrite(t, source, paths[0], original+"\n"+credential)
				runGit(t, source, "add", "--", paths[0])
				runGit(t, source, "commit", "-m", "unsafe intermediate fixture")
				checkpointWrite(t, source, paths[0], original)
			}
			for _, path := range paths {
				checkpointWrite(t, source, path, readFile(t, filepath.Join(source, path))+"\n")
			}
			if scenario == "introduced credential" {
				checkpointWrite(t, source, paths[1], readFile(t, filepath.Join(source, paths[1]))+credential)
			}
			runGit(t, source, append([]string{"add", "--"}, paths...)...)
			runGit(t, source, "commit", "-m", "selected notification source")
			head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			tree := runGit(t, source, "rev-parse", "HEAD^{tree}")
			capture, err := CaptureChangeSource(t.Context(), source, base, head)
			if scenario != "inherited synthetic fixtures" && scenario != "runtime synthetic checkpoint fixtures" {
				if !errors.Is(err, ErrCheckpointUnsafe) || err.Error() != "checkpoint could not be safely published: possible credential in selected content" || len(capture.Bundle) != 0 {
					t.Fatalf("unsafe source escaped capture refusal: bytes=%d, error=%v", len(capture.Bundle), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := capture.Source.Validate(base, head, capture.Bundle); err != nil {
				t.Fatal(err)
			}
			if got := strings.Fields(runGit(t, source, "diff", "--name-only", base, head)); !slices.Equal(got, paths) || runGit(t, source, "rev-parse", "HEAD^{tree}") != tree {
				t.Fatal("capture changed selected paths or exact source tree")
			}
		})
	}

}

// A release pick may exist only in the retained bundle on a fresh runner.
func TestLocalGitReleaseDeliveryImportsRetainedHeadBeforeReview(t *testing.T) {
	t.Parallel()
	source := initSourceRepo(t)
	remote := initBareRemote(t)
	repository := "https://github.com/example/source"
	runGit(t, source, "remote", "add", "origin", repository)
	runGit(t, source, "config", "url."+remote+".insteadOf", repository)
	runGit(t, source, "push", "origin", "HEAD:refs/heads/release/v1.2", "HEAD:refs/heads/main")
	base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
	checkpointWrite(t, source, "repair.txt", "reviewed repair\n")
	runGit(t, source, "add", "repair.txt")
	runGit(t, source, "commit", "-m", "release repair")
	head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
	capture, err := CaptureChangeSource(t.Context(), source, base, head)
	if err != nil {
		t.Fatal(err)
	}
	receiver := filepath.Join(t.TempDir(), "receiver")
	runGit(t, source, "clone", "--no-local", "--branch", "release/v1.2", remote, receiver)
	runGit(t, receiver, "remote", "set-url", "origin", repository)
	runGit(t, receiver, "config", "url."+remote+".insteadOf", repository+".git")
	runGit(t, receiver, "config", "--add", "url."+remote+".insteadOf", repository)
	if _, err := runGitAt(t.Context(), receiver, "cat-file", "-e", head+"^{commit}"); err == nil {
		t.Fatal("fixture already has retained head")
	}
	backend, err := NewLocalGit(LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: receiver, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	issue := Issue{Identifier: "native#42", Source: &ChangeSource{Version: tracker.ChangeVersion{ChangeVersionInput: tracker.ChangeVersionInput{BaseSHA: base, HeadSHA: head, Repository: repository, Source: &capture.Source}}, Bundle: capture.Bundle}, ReleaseDelivery: &tracker.ReleaseDelivery{ReleasePickInput: tracker.ReleasePickInput{Repository: repository, PRNumber: 42, BaseRef: "release/v1.2", HeadRef: "release-pick/repair", BaseSHA: base, HeadSHA: head}}}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")); got != head {
		t.Fatalf("head = %s, want %s", got, head)
	}
	if got := readFile(t, filepath.Join(info.Path, "repair.txt")); got != "reviewed repair\n" {
		t.Fatalf("repair = %q", got)
	}
	if got := strings.TrimSpace(runGit(t, remote, "rev-parse", "refs/heads/release/v1.2")); got != base {
		t.Fatalf("release branch moved to %s", got)
	}
}

func TestCaptureChangeSourceTrackedSkillUpdateAndRestore(t *testing.T) {
	t.Parallel()
	source := initSourceRepo(t)
	remote := initBareRemote(t)
	repository := "https://github.com/example/source"
	runGit(t, source, "remote", "add", "origin", repository)
	runGit(t, source, "config", "url."+remote+".insteadOf", repository)
	const skillPath = ".detent/skills/refresh-openapi-consumers.md"
	const before = "# Refresh OpenAPI consumers\n\n- Expo consumer\n- Go/web/iOS consumers\n"
	const after = "# Refresh OpenAPI consumers\n\n- Go/web/iOS consumers\n"
	checkpointWrite(t, source, skillPath, before)
	runGit(t, source, "add", skillPath)
	runGit(t, source, "commit", "-m", "track normative skill documentation")
	runGit(t, source, "push", "-u", "origin", "main")
	base := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))

	checkpointWrite(t, source, skillPath, after)
	runGit(t, source, "add", skillPath)
	runGit(t, source, "commit", "-m", "update tracked skill documentation")
	head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))

	capture, err := CaptureChangeSource(t.Context(), source, base, head)
	if err != nil {
		t.Fatalf("CaptureChangeSource() error = %v", err)
	}
	if err := capture.Source.Validate(base, head, capture.Bundle); err != nil {
		t.Fatalf("Source.Validate() error = %v", err)
	}
	if err := VerifyChangeSource(t.Context(), capture.Source, capture.Bundle); err != nil {
		t.Fatalf("VerifyChangeSource() error = %v", err)
	}
	if !strings.Contains(capture.Patch, "a/"+skillPath) || !strings.Contains(capture.Patch, "-- Expo consumer\n") || !strings.Contains(capture.Patch, " - Go/web/iOS consumers\n") {
		t.Fatalf("CaptureChangeSource() patch missing expected skill diff:\n%s", capture.Patch)
	}

	receiver := filepath.Join(t.TempDir(), "receiver")
	runGit(t, source, "clone", "--no-local", "--branch", "main", remote, receiver)
	runGit(t, receiver, "remote", "set-url", "origin", repository)
	runGit(t, receiver, "config", "url."+remote+".insteadOf", repository+".git")
	runGit(t, receiver, "config", "--add", "url."+remote+".insteadOf", repository)
	if _, err := runGitAt(t.Context(), receiver, "cat-file", "-e", head+"^{commit}"); err == nil {
		t.Fatal("receiver already has captured head")
	}
	backend, err := NewLocalGit(LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: receiver, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	issue := Issue{
		Identifier: "native#508",
		Source: &ChangeSource{
			Version: tracker.ChangeVersion{
				ChangeVersionInput: tracker.ChangeVersionInput{
					BaseSHA:    base,
					HeadSHA:    head,
					Repository: repository,
					Source:     &capture.Source,
				},
			},
			Bundle:      capture.Bundle,
			Transferred: true,
		},
	}
	info, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatalf("backend.Create() restore error = %v", err)
	}
	if got := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")); got != head {
		t.Fatalf("restored head = %s, want %s", got, head)
	}
	if got := readFile(t, filepath.Join(info.Path, skillPath)); got != after {
		t.Fatalf("restored skill content = %q, want %q", got, after)
	}
}
