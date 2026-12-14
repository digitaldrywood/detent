package cli

import (
	"path/filepath"
	"testing"
)

func TestSharedRunnerCacheDir(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		workspaceRoot string
		want          string
	}{
		{
			name:          "sprite tmp work root",
			workspaceRoot: filepath.Join("/tmp", "detent-runner", "work"),
			want:          filepath.Join("/tmp", "detent-runner", "cache"),
		},
		{
			name:          "non-work workspace root",
			workspaceRoot: filepath.Join("/home", "user", "detent-runner"),
			want:          "",
		},
		{
			name:          "root work dir ignored",
			workspaceRoot: filepath.Join(string(filepath.Separator), "work"),
			want:          "",
		},
		{
			name:          "empty",
			workspaceRoot: "",
			want:          "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sharedRunnerCacheDir(tc.workspaceRoot); got != tc.want {
				t.Fatalf("sharedRunnerCacheDir(%q) = %q, want %q", tc.workspaceRoot, got, tc.want)
			}
		})
	}
}
