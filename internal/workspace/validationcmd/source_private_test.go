package validationcmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func TestPreparePrivateSourceCopiesOnlyComparisonHistory(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		out, err := gitexec.ReadPublicationSource(ctx, dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	commit := func(label string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, "data"), []byte(label), 0o600); err != nil {
			t.Fatal(err)
		}
		run(source, "add", "data")
		run(source, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", label)
		return run(source, "rev-parse", "HEAD")
	}
	run(source, "init", "--template=")
	old := commit("old")
	oldBlob := run(source, "rev-parse", old+":data")
	base := commit("base")
	head := commit("head")
	run(source, "checkout", "--detach", old)
	unrelated := commit("unrelated")
	run(source, "update-ref", "refs/remotes/origin/unrelated", unrelated)
	run(source, "tag", "unrelated", unrelated)
	run(source, "checkout", "--detach", base)
	target := commit("advanced comparison")
	const comparison = "origin/compare"
	run(source, "update-ref", "refs/remotes/"+comparison, target)

	for _, test := range []struct {
		name, base, branch, wantBase string
		defaultComparison            bool
	}{
		{name: "exact head"},
		{name: "tracked default comparison", wantBase: target, defaultComparison: true},
		{name: "pinned base with tracked default ref", base: base, wantBase: base, defaultComparison: true},
		{name: "pinned comparison", base: base, branch: "compare", wantBase: base},
		{name: "diverged comparison", branch: "compare", wantBase: target},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.defaultComparison {
				run(source, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/"+comparison)
				defer run(source, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
			}
			path, err := PreparePrivateSource(ctx, source, t.TempDir(), head, test.base, test.branch)
			if err != nil {
				t.Fatal(err)
			}
			if got := run(path, "rev-parse", "HEAD"); got != head {
				t.Fatalf("head = %s, want %s", got, head)
			}
			data, err := os.ReadFile(filepath.Join(path, "data"))
			if err != nil || string(data) != "head" {
				t.Fatalf("checkout = %q, %v", data, err)
			}
			if test.wantBase != "" {
				got, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", comparison+"^{commit}")
				if err != nil || strings.TrimSpace(got) != test.wantBase {
					t.Fatalf("comparison = %q, want %s: %v", got, test.wantBase, err)
				}
				if got := run(path, "merge-base", comparison, "HEAD"); got != base {
					t.Errorf("merge base = %s, want %s", got, base)
				}
			} else if got := run(path, "rev-list", "--count", "HEAD"); got != "1" {
				t.Errorf("snapshot includes %s commits, want 1", got)
			}
			if got := run(path, "for-each-ref", "--format=%(refname)", "refs/tags", "refs/remotes/origin/unrelated"); got != "" {
				t.Errorf("checkout contains unrelated refs: %s", got)
			}
			if _, err := gitexec.ReadPublicationSource(ctx, path, "cat-file", "-e", unrelated); err == nil {
				t.Errorf("checkout contains unrelated commit %s", unrelated)
			}
			if _, err := gitexec.ReadPublicationSource(ctx, path, "cat-file", "-e", oldBlob); err == nil {
				t.Errorf("checkout contains a blob from before the merge base")
			}
		})
	}

	t.Run("all comparison merge bases survive", func(t *testing.T) {
		tree := run(source, "rev-parse", base+"^{tree}")
		merge := func(first, second, message string) string {
			return run(source, "-c", "user.name=Test", "-c", "user.email=test@example.org",
				"commit-tree", tree, "-p", first, "-p", second, "-m", message)
		}
		left, right := merge(head, target, "left"), merge(target, head, "right")
		const comparison = "origin/compare"
		path, err := PreparePrivateSource(ctx, source, t.TempDir(), left, right, "compare")
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Fields(run(path, "merge-base", "--all", comparison, "HEAD"))
		if len(got) != 2 || got[0] != head && got[0] != target || got[0] == got[1] || got[1] != head && got[1] != target {
			t.Fatalf("comparison bases = %v, want %s and %s", got, head, target)
		}
	})

	t.Run("checkout counts identical content at each path", func(t *testing.T) {
		run(source, "checkout", "--detach", head)
		body := []byte(strings.Repeat("data", 16<<10))
		for _, name := range []string{"first", "second"} {
			if err := os.WriteFile(filepath.Join(source, name), body, 0o600); err != nil {
				t.Fatal(err)
			}
			run(source, "add", name)
		}
		run(source, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", "repeated blobs")
		head := run(source, "rev-parse", "HEAD")
		path := filepath.Join(t.TempDir(), "source")
		const maxBytes = 1<<20 + 180<<10
		err := preparePrivateSource(t.Context(), source, path, head, "", "", gitexec.ValidationSourceLimit{Bytes: maxBytes, Inodes: 4096})
		if !errors.Is(err, gitexec.ErrValidationSourceSize) {
			t.Fatalf("prepare source over its scratch budget = %v", err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("oversized checkout created a destination: %v", err)
		}
		bounded := gitexec.ValidationSourceLimit{Bytes: 16 << 20, Inodes: 257}
		if err := preparePrivateSource(t.Context(), source, path, head, "", "", bounded); !errors.Is(err, gitexec.ErrValidationSourceSize) {
			t.Fatalf("prepare source over its inode budget = %v", err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("inode budget refusal created a destination: %v", err)
		}
	})

	t.Run("checkout materializes stored bytes despite conversion attributes", func(t *testing.T) {
		run(source, "checkout", "--detach", head)
		attributes := "data ident text eol=crlf\nencoded working-tree-encoding=UTF-16LE\n"
		fixtures := map[string]string{
			".gitattributes": attributes,
			"data":           strings.Repeat("$Id$\n", 16<<10),
		}
		for name, contents := range fixtures {
			if err := os.WriteFile(filepath.Join(source, name), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(source, "encoded"), []byte("G\x00o\x00\n\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		run(source, "add", ".gitattributes", "data", "encoded")
		fixtures["encoded"] = "Go\n"
		run(source, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-m", "conversion attributes")
		head := run(source, "rev-parse", "HEAD")
		path := filepath.Join(t.TempDir(), "source")
		const maxBytes = 1<<20 + 192<<10
		if err := preparePrivateSource(t.Context(), source, path, head, "", "", gitexec.ValidationSourceLimit{Bytes: maxBytes, Inodes: 4096}); err != nil {
			t.Fatal(err)
		}
		for name, want := range fixtures {
			data, err := os.ReadFile(filepath.Join(path, name))
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != want {
				t.Errorf("checkout converted %s: got %d bytes, want %d", name, len(data), len(want))
			}
		}
		if status := run(path, "status", "--porcelain"); status != "" {
			t.Errorf("validation checkout is dirty: %q", status)
		}
	})
}
