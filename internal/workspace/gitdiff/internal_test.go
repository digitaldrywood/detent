package gitdiff

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestParseDiffStat(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		output  string
		want    DiffStat
		wantErr bool
	}{
		{name: "empty", output: "", want: DiffStat{}},
		{
			name: "full stat output",
			output: " README.md | 1 -\n added.txt | 2 ++\n" +
				" 2 files changed, 2 insertions(+), 1 deletion(-)\n",
			want: DiffStat{Files: 2, Added: 2, Removed: 1},
		},
		{
			name:   "insertions only",
			output: " 1 file changed, 5 insertions(+)\n",
			want:   DiffStat{Files: 1, Added: 5},
		},
		{
			name:   "deletions only",
			output: " 3 files changed, 8 deletions(-)\n",
			want:   DiffStat{Files: 3, Removed: 8},
		},
		{
			name:   "no line changes",
			output: " 1 file changed\n",
			want:   DiffStat{Files: 1},
		},
		{
			name:    "malformed",
			output:  "not a diff stat\n",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseStat(tt.output)
			if tt.wantErr {
				if err == nil {
					t.Fatal("parseStat() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseStat() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("parseStat() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestGitIndexLookupSpecialPathnamesAndUnborn(t *testing.T) {
	source := gitfixture.SourceRepo(t)
	head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD^{tree}"))
	for _, relative := range []bool{false, true} {
		t.Run(fmt.Sprintf("index pathname/relative=%t", relative), func(t *testing.T) {
			name := " index pathname "
			if runtime.GOOS != "windows" {
				name += "\nfinal record\n "
			}
			path := filepath.Join(t.TempDir(), name)
			if relative {
				var err error
				path, err = filepath.Rel(source, path)
				if err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("GIT_INDEX_FILE", path)
			want := path
			if relative {
				want = filepath.Join(source, path)
			}
			got, err := gitIndexPath(t.Context(), source)
			if err != nil || got != want {
				t.Fatalf("path-only index=%q, %v; want %q", got, err, want)
			}
			index, err := gitIndexLookup(t.Context(), source, true)
			if err != nil || index.Path != want || index.HeadSHA != head || index.TreeSHA != tree || index.HeadObservedAt.IsZero() {
				t.Fatalf("index observation=%+v, %v", index, err)
			}
		})
	}
	t.Run("unborn", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "repo")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		gitfixture.Git(t, path, "init")
		if _, err := gitIndexPath(t.Context(), path); err != nil {
			t.Fatalf("path-only lookup in unborn repository: %v", err)
		}
	})
}
