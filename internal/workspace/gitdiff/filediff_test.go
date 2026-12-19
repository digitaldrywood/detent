package gitdiff

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/changesource"
	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

// fileDiffRepo returns a repository whose base commit already carries the
// files a rename and a deletion need, and the sha of that commit, so a test
// can diff a later worktree state against it.
func fileDiffRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := gitfixture.SourceRepo(t)
	writeFileDiffFile(t, dir, "renamed-source.txt", "rename me\n")
	writeFileDiffFile(t, dir, "deleted.txt", "gone\n")
	gitfixture.Git(t, dir, "add", "renamed-source.txt", "deleted.txt")
	gitfixture.Git(t, dir, "commit", "-m", "base content")
	base := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))
	return dir, base
}

func writeFileDiffFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", name, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func fileDiffByPath(files []FileDiff, path string) (FileDiff, bool) {
	for _, file := range files {
		if file.Path == path {
			return file, true
		}
	}
	return FileDiff{}, false
}

// GitFileDiffs splits the change per file with its status, its counts and its
// own patch, and reports the base it was taken against and the worktree head.
func TestGitFileDiffsStatusesAndCounts(t *testing.T) {
	t.Parallel()
	dir, base := fileDiffRepo(t)
	// A commit after the base so the head is not the base, then worktree
	// changes of every status the contract names.
	writeFileDiffFile(t, dir, "committed.txt", "committed\n")
	gitfixture.Git(t, dir, "add", "committed.txt")
	gitfixture.Git(t, dir, "commit", "-m", "later commit")
	head := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))
	writeFileDiffFile(t, dir, "added.txt", "one\ntwo\n")
	writeFileDiffFile(t, dir, "README.md", "source repo\nchanged\n")
	gitfixture.Git(t, dir, "mv", "renamed-source.txt", "renamed-target.txt")
	gitfixture.Git(t, dir, "rm", "deleted.txt")

	diffs, err := FileDiffsFrom(t.Context(), dir, base, 1<<20)
	if err != nil {
		t.Fatalf("GitFileDiffs: %v", err)
	}
	if diffs.BaseSHA != base {
		t.Fatalf("base = %q, want %q", diffs.BaseSHA, base)
	}
	if diffs.HeadSHA != head {
		t.Fatalf("head = %q, want %q", diffs.HeadSHA, head)
	}
	if diffs.Truncated {
		t.Fatal("a small diff must not be truncated")
	}
	tests := []struct {
		path      string
		status    string
		additions int
		deletions int
		oldPath   string
		patchHas  string
	}{
		{path: "added.txt", status: FileDiffAdded, additions: 2, patchHas: "+one"},
		{path: "README.md", status: FileDiffModified, additions: 1, patchHas: "+changed"},
		{path: "renamed-target.txt", status: FileDiffRenamed, oldPath: "renamed-source.txt"},
	}
	for _, test := range tests {
		t.Run(test.path, func(t *testing.T) {
			file, ok := fileDiffByPath(diffs.Files, test.path)
			if !ok {
				t.Fatalf("%s is missing from %+v", test.path, diffs.Files)
			}
			if file.Status != test.status {
				t.Fatalf("status = %q, want %q", file.Status, test.status)
			}
			if file.OldPath != test.oldPath {
				t.Fatalf("old path = %q, want %q", file.OldPath, test.oldPath)
			}
			if test.additions != 0 && file.Additions != test.additions {
				t.Fatalf("additions = %d, want %d", file.Additions, test.additions)
			}
			if test.patchHas != "" && !strings.Contains(file.Patch, test.patchHas) {
				t.Fatalf("patch of %s does not contain %q: %q", test.path, test.patchHas, file.Patch)
			}
			if test.patchHas != "" && !strings.HasPrefix(file.Patch, "diff --git ") {
				t.Fatalf("patch of %s is not a whole file section: %q", test.path, file.Patch)
			}
		})
	}
	// A file staged for deletion is reported as deleted, with the lines it
	// removed, whether or not the working tree still has it.
	deleted, ok := fileDiffByPath(diffs.Files, "deleted.txt")
	if !ok {
		t.Fatalf("deleted.txt is missing from %+v", diffs.Files)
	}
	if deleted.Status != FileDiffDeleted || deleted.Deletions != 1 {
		t.Fatalf("deleted file = %+v", deleted)
	}
}

// A binary file reports no counts and no patch, so a renderer is never handed
// bytes it cannot draw.
func TestGitFileDiffsBinary(t *testing.T) {
	t.Parallel()
	dir, base := fileDiffRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0, 1, 2, 0, 3, 4}, 0o600); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	diffs, err := FileDiffsFrom(t.Context(), dir, base, 1<<20)
	if err != nil {
		t.Fatalf("GitFileDiffs: %v", err)
	}
	file, ok := fileDiffByPath(diffs.Files, "blob.bin")
	if !ok {
		t.Fatalf("blob.bin is missing from %+v", diffs.Files)
	}
	if !file.Binary || file.Additions != 0 || file.Deletions != 0 {
		t.Fatalf("binary file = %+v", file)
	}
}

// The whole-diff byte cap keeps the file list and its counts and drops every
// patch, rather than serving a patch set that stops partway through.
func TestGitFileDiffsTruncatesAtLimit(t *testing.T) {
	t.Parallel()
	dir, base := fileDiffRepo(t)
	writeFileDiffFile(t, dir, "large.txt", strings.Repeat("line of text\n", 2000))
	diffs, err := FileDiffsFrom(t.Context(), dir, base, 64)
	if err != nil {
		t.Fatalf("GitFileDiffs: %v", err)
	}
	if !diffs.Truncated {
		t.Fatal("a diff past the limit must report truncated")
	}
	file, ok := fileDiffByPath(diffs.Files, "large.txt")
	if !ok {
		t.Fatalf("large.txt is missing from %+v", diffs.Files)
	}
	if file.Additions != 2000 {
		t.Fatalf("additions = %d, want 2000", file.Additions)
	}
	if file.Patch != "" {
		t.Fatalf("a truncated diff must carry no patch, got %d bytes", len(file.Patch))
	}
}

// maxBytes zero asks for counts only, which is what a caller that just wants
// the file list pays for.
func TestGitFileDiffsCountsOnly(t *testing.T) {
	t.Parallel()
	dir, base := fileDiffRepo(t)
	writeFileDiffFile(t, dir, "added.txt", "one\n")
	diffs, err := FileDiffsFrom(t.Context(), dir, base, 0)
	if err != nil {
		t.Fatalf("GitFileDiffs: %v", err)
	}
	if len(diffs.Files) != 1 || diffs.Files[0].Patch != "" {
		t.Fatalf("files = %+v", diffs.Files)
	}
	if !diffs.Truncated {
		t.Fatal("a counts-only diff with changes reports truncated")
	}
}

// A clean worktree answers an empty file list, not an error.
func TestGitFileDiffsClean(t *testing.T) {
	t.Parallel()
	dir, base := fileDiffRepo(t)
	diffs, err := FileDiffsFrom(t.Context(), dir, base, 1<<20)
	if err != nil {
		t.Fatalf("GitFileDiffs: %v", err)
	}
	if len(diffs.Files) != 0 || diffs.Truncated {
		t.Fatalf("clean diff = %+v", diffs)
	}
}

// Secrets and vendored trees still appear with their counts; stripping their
// patch is the hub's write-side filter, not the runner's git call, so the
// runner reports them and the filter decides.
func TestGitFileDiffsReportsDeniedPathsForTheFilter(t *testing.T) {
	isolateFileDiffGitConfig(t)
	dir, base := fileDiffRepo(t)
	writeFileDiffFile(t, dir, ".env", "TOKEN=secret\n")
	writeFileDiffFile(t, dir, "web/node_modules/pkg/index.js", "module.exports = 1\n")
	diffs, err := FileDiffsFrom(t.Context(), dir, base, 1<<20)
	if err != nil {
		t.Fatalf("GitFileDiffs: %v", err)
	}
	for _, path := range []string{".env", "web/node_modules/pkg/index.js"} {
		if _, ok := fileDiffByPath(diffs.Files, path); !ok {
			t.Fatalf("%s is missing from %+v", path, diffs.Files)
		}
	}
}

func TestParseGitNumstat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		output  string
		want    []FileDiff
		wantErr bool
	}{
		{name: "empty"},
		{
			name:   "text and binary",
			output: "3\t1\ta.go\x00-\t-\tb.png\x00",
			want: []FileDiff{
				{Path: "a.go", Status: FileDiffModified, Additions: 3, Deletions: 1},
				{Path: "b.png", Status: FileDiffModified, Binary: true},
			},
		},
		{
			name:   "rename",
			output: "1\t0\t\x00old.go\x00new.go\x00",
			want:   []FileDiff{{Path: "new.go", OldPath: "old.go", Status: FileDiffRenamed, Additions: 1}},
		},
		{name: "malformed record", output: "oops\x00", wantErr: true},
		{name: "non numeric additions", output: "x\t1\ta.go\x00", wantErr: true},
		{name: "non numeric deletions", output: "1\tx\ta.go\x00", wantErr: true},
		{name: "truncated rename", output: "1\t0\t\x00old.go\x00", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseGitNumstat(test.output)
			if (err != nil) != test.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, test.wantErr)
			}
			if err != nil {
				return
			}
			if len(got) != len(test.want) {
				t.Fatalf("len = %d, want %d (%+v)", len(got), len(test.want), got)
			}
			for index := range got {
				if got[index] != test.want[index] {
					t.Fatalf("file %d = %+v, want %+v", index, got[index], test.want[index])
				}
			}
		})
	}
}

func TestSplitGitPatchAndAttach(t *testing.T) {
	t.Parallel()
	patch := "diff --git a/a.go b/a.go\n@@ -1 +1 @@\n-a\n+b\ndiff --git a/b.go b/b.go\n@@ -0,0 +1 @@\n+c\n"
	sections := splitGitPatch(patch)
	if len(sections) != 2 {
		t.Fatalf("sections = %d, want 2: %q", len(sections), sections)
	}
	if !strings.HasSuffix(sections[0], "+b\n") || !strings.HasPrefix(sections[1], "diff --git a/b.go") {
		t.Fatalf("sections split wrongly: %q", sections)
	}
	files := []FileDiff{{Path: "a.go"}, {Path: "b.go"}}
	attachGitPatches(files, sections)
	if files[0].Patch != sections[0] || files[1].Patch != sections[1] {
		t.Fatal("patches were not attached in order")
	}
	// A mismatched count attaches nothing rather than the wrong patch.
	mismatched := []FileDiff{{Path: "a.go"}}
	attachGitPatches(mismatched, sections)
	if mismatched[0].Patch != "" {
		t.Fatal("a mismatched section count must attach no patch")
	}
	if splitGitPatch("") != nil {
		t.Fatal("an empty patch has no sections")
	}
}

// isolateFileDiffGitConfig isolates one test's git commands from the host's global and system git
// configuration, so a developer's global excludes file (which commonly lists
// .env) cannot hide the files the test asserts on. It uses t.Setenv, so the
// calling test must not run in parallel.
func isolateFileDiffGitConfig(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func TestAttemptBase(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		remote    bool
		localHead bool
	}{
		{name: "no remote uses the current commit"},
		{name: "a tracked remote default branch uses the merge base", remote: true},
		{name: "a local origin HEAD answers without the remote", remote: true, localHead: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dir := gitfixture.SourceRepo(t)
			want := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))
			if test.remote {
				origin := gitfixture.BareRemote(t)
				gitfixture.Git(t, dir, "remote", "add", "origin", origin)
				gitfixture.Git(t, dir, "push", "-u", "origin", "HEAD:main")
				writeFileDiffFile(t, dir, "ahead.txt", "ahead\n")
				gitfixture.Git(t, dir, "add", "ahead.txt")
				gitfixture.Git(t, dir, "commit", "-m", "ahead of the remote")
				if test.localHead {
					gitfixture.Git(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
					gitfixture.Git(t, dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "unreachable.git"))
				}
			}
			if got := AttemptBase(t.Context(), dir); got != want {
				t.Fatalf("AttemptBase() = %q, want %q", got, want)
			}
		})
	}
}

func TestAdvanceDiffBaseAfterUpstreamMergeOrRebase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		mode            string
		wantAdvance     bool
		wantCaptureErr  bool
		wantErrContains string
	}{
		{name: "merge origin/develop touching .detent advances base and captures", mode: "merge", wantAdvance: true},
		{name: "rebase onto origin/develop touching .detent advances base and captures", mode: "rebase", wantAdvance: true},
		{name: "fast-forward to origin/develop with no own commits advances base to head", mode: "fast_forward", wantAdvance: true},
		{name: "unverified local remote ref does not advance base and rejects .detent", mode: "unverified_local_ref", wantAdvance: false, wantCaptureErr: true, wantErrContains: `excluded source path ".detent/local.md"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := gitfixture.SourceRepo(t)
			writeFileDiffFile(t, dir, ".detent/environment.md", "v1\n")
			writeFileDiffFile(t, dir, "app.go", "package app\n")
			gitfixture.Git(t, dir, "add", ".detent/environment.md", "app.go")
			gitfixture.Git(t, dir, "commit", "-m", "base commit A")
			commitA := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))

			origin := gitfixture.BareRemote(t)
			gitfixture.Git(t, origin, "symbolic-ref", "HEAD", "refs/heads/develop")
			gitfixture.Git(t, dir, "remote", "add", "origin", origin)
			gitfixture.Git(t, dir, "push", "-u", "origin", "HEAD:develop")

			gitfixture.Git(t, dir, "checkout", "-b", "feature", commitA)
			writeFileDiffFile(t, dir, "app.go", "package app\n\nfunc Feature() {}\n")
			gitfixture.Git(t, dir, "add", "app.go")
			gitfixture.Git(t, dir, "commit", "-m", "worker commit W1")

			upstream := filepath.Join(t.TempDir(), "upstream")
			gitfixture.Git(t, dir, "clone", "--branch", "develop", origin, upstream)
			gitfixture.Git(t, upstream, "config", "user.name", "Test")
			gitfixture.Git(t, upstream, "config", "user.email", "test@example.com")
			writeFileDiffFile(t, upstream, ".detent/environment.md", "v2 upstream\n")
			gitfixture.Git(t, upstream, "add", ".detent/environment.md")
			gitfixture.Git(t, upstream, "commit", "-m", "upstream commit B touching .detent")
			gitfixture.Git(t, upstream, "push", "origin", "develop")
			commitB := strings.TrimSpace(gitfixture.Git(t, upstream, "rev-parse", "HEAD"))

			switch tt.mode {
			case "merge":
				gitfixture.Git(t, dir, "fetch", "origin", "develop")
				gitfixture.Git(t, dir, "merge", "--no-ff", "-m", "merge origin/develop", "origin/develop")
			case "rebase":
				gitfixture.Git(t, dir, "fetch", "origin", "develop")
				gitfixture.Git(t, dir, "rebase", "origin/develop")
			case "fast_forward":
				gitfixture.Git(t, dir, "fetch", "origin", "develop")
				gitfixture.Git(t, dir, "reset", "--hard", "origin/develop")
			case "unverified_local_ref":
				writeFileDiffFile(t, dir, ".detent/local.md", "local edit\n")
				gitfixture.Git(t, dir, "add", ".detent/local.md")
				gitfixture.Git(t, dir, "commit", "-m", "local worker commit")
				localSHA := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))
				gitfixture.Git(t, dir, "update-ref", "refs/remotes/origin/develop", localSHA)
				writeFileDiffFile(t, dir, "app.go", "package app\n\nfunc Feature() int { return 2 }\n")
				gitfixture.Git(t, dir, "add", "app.go")
				gitfixture.Git(t, dir, "commit", "-m", "follow-up commit")
			}

			head := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))
			advanced := AdvanceDiffBase(t.Context(), dir, commitA, "develop", head)
			wantBase := commitA
			if tt.wantAdvance {
				wantBase = commitB
			}
			if advanced != wantBase {
				t.Fatalf("AdvanceDiffBase() = %q, want %q", advanced, wantBase)
			}

			diffs, err := CommitFileDiffs(t.Context(), dir, advanced, head, 1<<20)
			if err != nil {
				t.Fatalf("CommitFileDiffs() error: %v", err)
			}
			if diffs.BaseSHA != wantBase {
				t.Fatalf("CommitFileDiffs().BaseSHA = %q, want %q", diffs.BaseSHA, wantBase)
			}
			if tt.mode == "fast_forward" {
				if len(diffs.Files) != 0 || diffs.HeadSHA != commitB {
					t.Fatalf("fast-forward CommitFileDiffs() = %+v, want empty diff at %s", diffs, commitB)
				}
				return
			}

			capture, err := changesource.Capture(t.Context(), dir, diffs.BaseSHA, diffs.HeadSHA)
			if tt.wantCaptureErr {
				if !errors.Is(err, checkpoint.ErrUnsafe) {
					t.Fatalf("CaptureChangeSource() error = %v, want %v", err, checkpoint.ErrUnsafe)
				}
				if tt.wantErrContains != "" && !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("CaptureChangeSource() error = %q, want substring %q", err.Error(), tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("CaptureChangeSource() unexpected error: %v", err)
			}
			if len(diffs.Files) != 1 || diffs.Files[0].Path != "app.go" {
				t.Fatalf("CommitFileDiffs().Files = %+v, want only app.go", diffs.Files)
			}
			if err := capture.Source.Validate(diffs.BaseSHA, diffs.HeadSHA, capture.Bundle); err != nil {
				t.Fatalf("capture.Source.Validate() error: %v", err)
			}
		})
	}
}

func TestParseRawDiffBlobOIDs(t *testing.T) {
	t.Parallel()
	const (
		oidA = "1111111111111111111111111111111111111111"
		oidB = "2222222222222222222222222222222222222222"
		zero = "0000000000000000000000000000000000000000"
	)
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "modified regular file includes old and new blobs",
			raw:  ":100644 100644 " + oidA + " " + oidB + " M\x00app.go\x00",
			want: []string{oidA, oidB},
		},
		{
			name: "added and deleted files skip zero modes and oids",
			raw:  ":000000 100755 " + zero + " " + oidA + " A\x00run.sh\x00:120000 000000 " + oidB + " " + zero + " D\x00link\x00",
			want: []string{oidA, oidB},
		},
		{
			name: "worktree zero new oid and submodules are skipped and duplicates compacted",
			raw:  ":100644 100644 " + oidA + " " + zero + " M\x00dirty.go\x00:160000 160000 " + oidB + " " + oidB + " M\x00sub\x00:100644 100644 " + oidA + " " + oidA + " M\x00copy.go\x00",
			want: []string{oidA},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := parseRawDiffBlobOIDs(tt.raw); !slices.Equal(got, tt.want) {
				t.Fatalf("parseRawDiffBlobOIDs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFileDiffsWithBlobRecovery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		mode            string
		removeBaseBlob  bool
		restoreErr      error
		wantRestoreCall bool
		wantErrContains string
	}{
		{
			name:            "commit diff skips recovery when all blobs are local",
			mode:            "commit",
			removeBaseBlob:  false,
			wantRestoreCall: false,
		},
		{
			name:            "commit diff recovers missing base blob",
			mode:            "commit",
			removeBaseBlob:  true,
			wantRestoreCall: true,
		},
		{
			name:            "commit diff surfaces recovery failure",
			mode:            "commit",
			removeBaseBlob:  true,
			restoreErr:      errors.New("remote unavailable"),
			wantRestoreCall: true,
			wantErrContains: "recover missing diff blobs: remote unavailable",
		},
		{
			name:            "worktree diff recovers missing base blob",
			mode:            "worktree",
			removeBaseBlob:  true,
			wantRestoreCall: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := gitfixture.SourceRepo(t)
			writeFileDiffFile(t, dir, "routes.go", "package routes\n\nconst Version = 1\n")
			gitfixture.Git(t, dir, "add", "routes.go")
			gitfixture.Git(t, dir, "commit", "-m", "base routes")
			base := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))
			baseBlobOID := strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", base+":routes.go"))

			writeFileDiffFile(t, dir, "routes.go", "package routes\n\nconst Version = 200\n")
			var head string
			if tt.mode == "commit" {
				gitfixture.Git(t, dir, "add", "routes.go")
				gitfixture.Git(t, dir, "commit", "-m", "update routes")
				head = strings.TrimSpace(gitfixture.Git(t, dir, "rev-parse", "HEAD"))
			}

			objectPath := filepath.Join(dir, ".git", "objects", baseBlobOID[:2], baseBlobOID[2:])
			var backup []byte
			if tt.removeBaseBlob {
				var err error
				backup, err = os.ReadFile(objectPath)
				if err != nil {
					t.Fatalf("read loose base blob: %v", err)
				}
				if err := os.Remove(objectPath); err != nil {
					t.Fatalf("remove loose base blob: %v", err)
				}
				if tt.mode == "commit" && tt.restoreErr == nil {
					if _, err := CommitFileDiffs(t.Context(), dir, base, head, 1<<20); err == nil || !strings.Contains(err.Error(), "git diff numstat") {
						t.Fatalf("CommitFileDiffs() without recovery error = %v, want git diff numstat failure", err)
					}
				}
			}

			var restoredOIDs []string
			restoreCalls := 0
			restore := func(_ context.Context, oids []string) error {
				restoreCalls++
				restoredOIDs = append([]string(nil), oids...)
				if tt.restoreErr != nil {
					return tt.restoreErr
				}
				return os.WriteFile(objectPath, backup, 0o444)
			}

			var diffs FileDiffs
			var err error
			if tt.mode == "commit" {
				diffs, err = CommitFileDiffsWithBlobRecovery(t.Context(), dir, base, head, 1<<20, restore)
			} else {
				diffs, err = FileDiffsFromWithBlobRecovery(t.Context(), dir, base, 1<<20, restore)
			}

			if tt.wantRestoreCall && restoreCalls != 1 {
				t.Fatalf("restore calls = %d, want 1", restoreCalls)
			}
			if !tt.wantRestoreCall && restoreCalls != 0 {
				t.Fatalf("restore calls = %d, want 0", restoreCalls)
			}
			if tt.wantRestoreCall && !slices.Equal(restoredOIDs, []string{baseBlobOID}) {
				t.Fatalf("restored OIDs = %v, want [%s]", restoredOIDs, baseBlobOID)
			}
			if tt.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("error = %v, want substring %q", err, tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(diffs.Files) != 1 || diffs.Files[0].Path != "routes.go" || diffs.Files[0].Additions != 1 || diffs.Files[0].Deletions != 1 {
				t.Fatalf("diffs.Files = %+v, want single modified routes.go (+1/-1)", diffs.Files)
			}
		})
	}
}
