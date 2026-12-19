package antigravity

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestEnsureDarwinKeychains(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		goos  string
		setup func(t *testing.T) (customHome string, userHomeDir func() (string, error), check func(t *testing.T))
	}{
		{
			name: "creates symlink when absent on darwin",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				src := filepath.Join(userHome, "Library", "Keychains")
				if err := os.MkdirAll(src, 0o700); err != nil {
					t.Fatal(err)
				}
				customHome := t.TempDir()
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					dst := filepath.Join(customHome, "Library", "Keychains")
					info, err := os.Lstat(dst)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", dst, err)
					}
					if info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("%q mode = %v, want symlink", dst, info.Mode())
					}
					gotTarget, err := filepath.EvalSymlinks(dst)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", dst, err)
					}
					wantTarget, err := filepath.EvalSymlinks(src)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", src, err)
					}
					if gotTarget != wantTarget {
						t.Fatalf("symlink target = %q, want %q", gotTarget, wantTarget)
					}
				}
			},
		},
		{
			name: "uses configured home verbatim with trailing space",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				src := filepath.Join(userHome, "Library", "Keychains")
				if err := os.MkdirAll(src, 0o700); err != nil {
					t.Fatal(err)
				}
				parent := t.TempDir()
				siblingHome := filepath.Join(parent, "agy")
				customHome := siblingHome + " "
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					dst := filepath.Join(customHome, "Library", "Keychains")
					info, err := os.Lstat(dst)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", dst, err)
					}
					if info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("%q mode = %v, want symlink", dst, info.Mode())
					}
					gotTarget, err := filepath.EvalSymlinks(dst)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", dst, err)
					}
					wantTarget, err := filepath.EvalSymlinks(src)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", src, err)
					}
					if gotTarget != wantTarget {
						t.Fatalf("symlink target = %q, want %q", gotTarget, wantTarget)
					}
					if _, err := os.Lstat(siblingHome); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("Lstat(%q) error = %v, want ErrNotExist", siblingHome, err)
					}
				}
			},
		},
		{
			name: "preserves symlink parent traversal in configured home",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				root := t.TempDir()
				userHome := filepath.Join(root, "source")
				src := filepath.Join(userHome, "Library", "Keychains")
				for _, dir := range []string{
					src,
					filepath.Join(root, "actual", "child"),
					filepath.Join(root, "actual", "agy"),
					filepath.Join(root, "agy"),
				} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(filepath.Join(root, "actual", "child"), filepath.Join(root, "alias")); err != nil {
					t.Fatal(err)
				}
				customHome := root + "/alias/../agy"
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					dst := customHome + "/Library/Keychains"
					info, err := os.Lstat(dst)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", dst, err)
					}
					if info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("%q mode = %v, want symlink", dst, info.Mode())
					}
					gotTarget, err := filepath.EvalSymlinks(dst)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", dst, err)
					}
					wantTarget, err := filepath.EvalSymlinks(src)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", src, err)
					}
					if gotTarget != wantTarget {
						t.Fatalf("symlink target = %q, want %q", gotTarget, wantTarget)
					}
					if _, err := os.Lstat(filepath.Join(root, "agy", "Library")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("sibling Library Lstat error = %v, want ErrNotExist", err)
					}
				}
			},
		},
		{
			name: "preserves symlink parent traversal when user home is lexical sibling",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				root := t.TempDir()
				userHome := filepath.Join(root, "agy")
				src := filepath.Join(userHome, "Library", "Keychains")
				for _, dir := range []string{
					src,
					filepath.Join(root, "actual", "child"),
					filepath.Join(root, "actual", "agy"),
				} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(filepath.Join(root, "actual", "child"), filepath.Join(root, "alias")); err != nil {
					t.Fatal(err)
				}
				customHome := root + "/alias/../agy"
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					dst := customHome + "/Library/Keychains"
					info, err := os.Lstat(dst)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", dst, err)
					}
					if info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("%q mode = %v, want symlink", dst, info.Mode())
					}
					gotTarget, err := filepath.EvalSymlinks(dst)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", dst, err)
					}
					wantTarget, err := filepath.EvalSymlinks(src)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", src, err)
					}
					if gotTarget != wantTarget {
						t.Fatalf("symlink target = %q, want %q", gotTarget, wantTarget)
					}
				}
			},
		},
		{
			name: "no-op when configured home through directory alias equals user home",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				root := t.TempDir()
				userHome := filepath.Join(root, "actual", "user")
				src := filepath.Join(userHome, "Library", "Keychains")
				for _, dir := range []string{
					src,
					filepath.Join(root, "actual", "child"),
					filepath.Join(root, "user"),
				} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(filepath.Join(root, "actual", "child"), filepath.Join(root, "alias")); err != nil {
					t.Fatal(err)
				}
				customHome := root + "/alias/../user"
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					info, err := os.Lstat(src)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", src, err)
					}
					if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
						t.Fatalf("%q mode = %v, want original directory", src, info.Mode())
					}
					if _, err := os.Lstat(filepath.Join(root, "user", "Library")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("sibling Library Lstat error = %v, want ErrNotExist", err)
					}
				}
			},
		},
		{
			name: "preserves symlink parent traversal in user home",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				root := t.TempDir()
				realSrc := filepath.Join(root, "actual", "source", "Library", "Keychains")
				customHome := filepath.Join(root, "custom")
				for _, dir := range []string{
					realSrc,
					filepath.Join(root, "actual", "child"),
					filepath.Join(root, "source"),
					customHome,
				} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(filepath.Join(root, "actual", "child"), filepath.Join(root, "alias")); err != nil {
					t.Fatal(err)
				}
				userHome := root + "/alias/../source"
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					dst := filepath.Join(customHome, "Library", "Keychains")
					info, err := os.Lstat(dst)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", dst, err)
					}
					if info.Mode()&os.ModeSymlink == 0 {
						t.Fatalf("%q mode = %v, want symlink", dst, info.Mode())
					}
					gotTarget, err := filepath.EvalSymlinks(dst)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", dst, err)
					}
					wantTarget, err := filepath.EvalSymlinks(realSrc)
					if err != nil {
						t.Fatalf("EvalSymlinks(%q) error = %v", realSrc, err)
					}
					if gotTarget != wantTarget {
						t.Fatalf("symlink target = %q, want %q", gotTarget, wantTarget)
					}
				}
			},
		},
		{
			name: "no-op when destination directory already exists",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				if err := os.MkdirAll(filepath.Join(userHome, "Library", "Keychains"), 0o700); err != nil {
					t.Fatal(err)
				}
				customHome := t.TempDir()
				dst := filepath.Join(customHome, "Library", "Keychains")
				if err := os.MkdirAll(dst, 0o700); err != nil {
					t.Fatal(err)
				}
				marker := filepath.Join(dst, "existing.keychain-db")
				if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					info, err := os.Lstat(dst)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", dst, err)
					}
					if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
						t.Fatalf("%q mode = %v, want existing directory", dst, info.Mode())
					}
					got, err := os.ReadFile(marker)
					if err != nil || string(got) != "keep" {
						t.Fatalf("marker = (%q, %v), want keep", string(got), err)
					}
				}
			},
		},
		{
			name: "no-op when destination regular file already exists",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				if err := os.MkdirAll(filepath.Join(userHome, "Library", "Keychains"), 0o700); err != nil {
					t.Fatal(err)
				}
				customHome := t.TempDir()
				dst := filepath.Join(customHome, "Library", "Keychains")
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte("existing-file"), 0o600); err != nil {
					t.Fatal(err)
				}
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					info, err := os.Lstat(dst)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", dst, err)
					}
					if !info.Mode().IsRegular() {
						t.Fatalf("%q mode = %v, want regular file", dst, info.Mode())
					}
					got, err := os.ReadFile(dst)
					if err != nil || string(got) != "existing-file" {
						t.Fatalf("content = (%q, %v), want existing-file", string(got), err)
					}
				}
			},
		},
		{
			name: "no-op when destination symlink already exists",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				if err := os.MkdirAll(filepath.Join(userHome, "Library", "Keychains"), 0o700); err != nil {
					t.Fatal(err)
				}
				otherTarget := filepath.Join(t.TempDir(), "custom-keychains")
				if err := os.MkdirAll(otherTarget, 0o700); err != nil {
					t.Fatal(err)
				}
				customHome := t.TempDir()
				dst := filepath.Join(customHome, "Library", "Keychains")
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(otherTarget, dst); err != nil {
					t.Fatal(err)
				}
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					gotTarget, err := os.Readlink(dst)
					if err != nil {
						t.Fatalf("Readlink(%q) error = %v", dst, err)
					}
					if gotTarget != otherTarget {
						t.Fatalf("symlink target = %q, want %q", gotTarget, otherTarget)
					}
				}
			},
		},
		{
			name: "no-op when destination dangling symlink already exists",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				if err := os.MkdirAll(filepath.Join(userHome, "Library", "Keychains"), 0o700); err != nil {
					t.Fatal(err)
				}
				missingTarget := filepath.Join(t.TempDir(), "missing-keychains")
				customHome := t.TempDir()
				dst := filepath.Join(customHome, "Library", "Keychains")
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(missingTarget, dst); err != nil {
					t.Fatal(err)
				}
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					gotTarget, err := os.Readlink(dst)
					if err != nil {
						t.Fatalf("Readlink(%q) error = %v", dst, err)
					}
					if gotTarget != missingTarget {
						t.Fatalf("symlink target = %q, want %q", gotTarget, missingTarget)
					}
				}
			},
		},
		{
			name: "no-op when custom home equals user home",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				src := filepath.Join(userHome, "Library", "Keychains")
				if err := os.MkdirAll(src, 0o700); err != nil {
					t.Fatal(err)
				}
				return userHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					info, err := os.Lstat(src)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", src, err)
					}
					if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
						t.Fatalf("%q mode = %v, want original directory", src, info.Mode())
					}
				}
			},
		},
		{
			name: "no-op when custom home is a symlink to user home",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				src := filepath.Join(userHome, "Library", "Keychains")
				if err := os.MkdirAll(src, 0o700); err != nil {
					t.Fatal(err)
				}
				aliasHome := filepath.Join(t.TempDir(), "home-alias")
				if err := os.Symlink(userHome, aliasHome); err != nil {
					t.Fatal(err)
				}
				return aliasHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					info, err := os.Lstat(src)
					if err != nil {
						t.Fatalf("Lstat(%q) error = %v", src, err)
					}
					if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
						t.Fatalf("%q mode = %v, want original directory", src, info.Mode())
					}
				}
			},
		},
		{
			name: "no-op when source keychains directory does not exist",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				customHome := t.TempDir()
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					if _, err := os.Lstat(filepath.Join(customHome, "Library")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("Lstat(Library) error = %v, want ErrNotExist", err)
					}
				}
			},
		},
		{
			name: "no-op when user home lookup fails",
			goos: "darwin",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				customHome := t.TempDir()
				return customHome, func() (string, error) { return "", errors.New("home unavailable") }, func(t *testing.T) {
					if _, err := os.Lstat(filepath.Join(customHome, "Library")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("Lstat(Library) error = %v, want ErrNotExist", err)
					}
				}
			},
		},
		{
			name: "no-op on linux",
			goos: "linux",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				if err := os.MkdirAll(filepath.Join(userHome, "Library", "Keychains"), 0o700); err != nil {
					t.Fatal(err)
				}
				customHome := t.TempDir()
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					if _, err := os.Lstat(filepath.Join(customHome, "Library")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("Lstat(Library) error = %v, want ErrNotExist", err)
					}
				}
			},
		},
		{
			name: "no-op on windows",
			goos: "windows",
			setup: func(t *testing.T) (string, func() (string, error), func(t *testing.T)) {
				userHome := t.TempDir()
				if err := os.MkdirAll(filepath.Join(userHome, "Library", "Keychains"), 0o700); err != nil {
					t.Fatal(err)
				}
				customHome := t.TempDir()
				return customHome, func() (string, error) { return userHome, nil }, func(t *testing.T) {
					if _, err := os.Lstat(filepath.Join(customHome, "Library")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("Lstat(Library) error = %v, want ErrNotExist", err)
					}
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			customHome, userHomeDir, check := tt.setup(t)
			if err := ensureDarwinKeychains(tt.goos, customHome, userHomeDir); err != nil {
				t.Fatalf("ensureDarwinKeychains() error = %v", err)
			}
			check(t)
		})
	}
}

func TestReadCapacityPreservesDarwinKeychains(t *testing.T) {
	sourceHome := t.TempDir()
	src := filepath.Join(sourceHome, "Library", "Keychains")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", sourceHome)

	customHome := t.TempDir()
	usagePath := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(usagePath, []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.5}]}]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	backend, err := NewAgentBackend(Options{
		BackendID: "antigravity",
		Home:      customHome,
		CommandFactory: func(ctx context.Context, _ []string) *exec.Cmd {
			return exec.CommandContext(ctx, "cat", usagePath)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.ReadCapacity(t.Context()); err != nil {
		t.Fatalf("ReadCapacity() error = %v", err)
	}
	if runtime.GOOS != "darwin" {
		if _, err := os.Lstat(filepath.Join(customHome, "Library")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("non-darwin Lstat(Library) error = %v, want ErrNotExist", err)
		}
		return
	}
	dst := filepath.Join(customHome, "Library", "Keychains")
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("Lstat(%q) error = %v", dst, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%q mode = %v, want symlink", dst, info.Mode())
	}
	gotHome, err := filepath.EvalSymlinks(dst)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q) error = %v", dst, err)
	}
	wantHome, err := filepath.EvalSymlinks(src)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q) error = %v", src, err)
	}
	if gotHome != wantHome {
		t.Fatalf("keychains target = %q, want %q", gotHome, wantHome)
	}
}

func TestApplyHomeEnvironmentForceFileTokenStorage(t *testing.T) {
	t.Parallel()

	envMap := func(env []string) map[string]string {
		out := make(map[string]string, len(env))
		for _, entry := range env {
			if k, v, ok := strings.Cut(entry, "="); ok {
				out[k] = v
			}
		}
		return out
	}

	tests := []struct {
		name             string
		configureHome    bool
		baseEnv          []string
		wantForceStorage string
		wantHasForceKey  bool
		wantCustomHome   bool
	}{
		{
			name:             "isolated home injects HOME and AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
			configureHome:    true,
			baseEnv:          []string{"PATH=/usr/bin", "HOME=/original/home"},
			wantForceStorage: "1",
			wantHasForceKey:  true,
			wantCustomHome:   true,
		},
		{
			name:             "isolated home overrides existing AGY_CLI_FORCE_FILE_TOKEN_STORAGE",
			configureHome:    true,
			baseEnv:          []string{"PATH=/usr/bin", "HOME=/original/home", ForceFileTokenStorageEnv + "=0"},
			wantForceStorage: "1",
			wantHasForceKey:  true,
			wantCustomHome:   true,
		},
		{
			name:             "empty home does not inject AGY_CLI_FORCE_FILE_TOKEN_STORAGE",
			configureHome:    false,
			baseEnv:          []string{"PATH=/usr/bin", "HOME=/original/home"},
			wantForceStorage: "",
			wantHasForceKey:  false,
			wantCustomHome:   false,
		},
		{
			name:             "empty home preserves pre-existing AGY_CLI_FORCE_FILE_TOKEN_STORAGE",
			configureHome:    false,
			baseEnv:          []string{"PATH=/usr/bin", "HOME=/original/home", ForceFileTokenStorageEnv + "=0"},
			wantForceStorage: "0",
			wantHasForceKey:  true,
			wantCustomHome:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			customHome := ""
			if tt.configureHome {
				customHome = t.TempDir()
			}
			backend, err := NewAgentBackend(Options{
				Home: customHome,
				CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
					return exec.CommandContext(ctx, "true", args...)
				},
			})
			if err != nil {
				t.Fatalf("NewAgentBackend() error = %v", err)
			}
			cmd := exec.CommandContext(t.Context(), "true")
			cmd.Env = append([]string(nil), tt.baseEnv...)
			if err := backend.applyHomeEnvironment(cmd); err != nil {
				t.Fatalf("applyHomeEnvironment() error = %v", err)
			}
			got := envMap(cmd.Env)
			if tt.wantCustomHome {
				if got["HOME"] != customHome {
					t.Fatalf("HOME = %q, want %q", got["HOME"], customHome)
				}
			} else if got["HOME"] != "/original/home" {
				t.Fatalf("HOME = %q, want %q", got["HOME"], "/original/home")
			}
			val, ok := got[ForceFileTokenStorageEnv]
			if ok != tt.wantHasForceKey || val != tt.wantForceStorage {
				t.Fatalf("%s = (%q, %v), want (%q, %v)", ForceFileTokenStorageEnv, val, ok, tt.wantForceStorage, tt.wantHasForceKey)
			}
		})
	}
}

func TestApplyHomeEnvironmentPreservesGoCaches(t *testing.T) {
	t.Parallel()

	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir() error = %v", err)
	}
	userCache, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir() error = %v", err)
	}
	wantDefaultGoCache := filepath.Join(filepath.Clean(userCache), "go-build")
	wantDefaultGoModCache := filepath.Join(filepath.Clean(userHome), "go", "pkg", "mod")
	wantDefaultLintCache := filepath.Join(filepath.Clean(userCache), "golangci-lint")

	envMap := func(env []string) map[string]string {
		out := make(map[string]string, len(env))
		for _, entry := range env {
			if k, v, ok := strings.Cut(entry, "="); ok {
				out[k] = v
			}
		}
		return out
	}

	tests := []struct {
		name               string
		configureHome      bool
		baseEnv            []string
		wantGoCache        string
		wantHasGoCache     bool
		wantGoModCache     string
		wantHasGoModCache  bool
		wantLintCache      string
		wantHasLintCache   bool
	}{
		{
			name:              "isolated home preserves default caches when unset",
			configureHome:     true,
			baseEnv:           []string{"PATH=/usr/bin", "HOME=/original/home"},
			wantGoCache:       wantDefaultGoCache,
			wantHasGoCache:    true,
			wantGoModCache:    wantDefaultGoModCache,
			wantHasGoModCache: true,
			wantLintCache:     wantDefaultLintCache,
			wantHasLintCache:  true,
		},
		{
			name:          "isolated home preserves explicit cache overrides",
			configureHome: true,
			baseEnv: []string{
				"PATH=/usr/bin",
				"HOME=/original/home",
				"GOCACHE=/managed/go-build",
				"GOMODCACHE=/managed/go-mod",
				"GOLANGCI_LINT_CACHE=/managed/golangci-lint",
			},
			wantGoCache:       "/managed/go-build",
			wantHasGoCache:    true,
			wantGoModCache:    "/managed/go-mod",
			wantHasGoModCache: true,
			wantLintCache:     "/managed/golangci-lint",
			wantHasLintCache:  true,
		},
		{
			name:          "isolated home preserves managed go caches while defaulting lint cache",
			configureHome: true,
			baseEnv: []string{
				"PATH=/usr/bin",
				"HOME=/original/home",
				"GOCACHE=/managed/go-build",
				"GOMODCACHE=/managed/go-mod",
			},
			wantGoCache:       "/managed/go-build",
			wantHasGoCache:    true,
			wantGoModCache:    "/managed/go-mod",
			wantHasGoModCache: true,
			wantLintCache:     wantDefaultLintCache,
			wantHasLintCache:  true,
		},
		{
			name:          "isolated home derives GOMODCACHE from GOPATH when GOMODCACHE unset",
			configureHome: true,
			baseEnv: []string{
				"PATH=/usr/bin",
				"HOME=/original/home",
				"GOPATH=/custom/gopath",
			},
			wantGoCache:       wantDefaultGoCache,
			wantHasGoCache:    true,
			wantGoModCache:    filepath.Join("/custom/gopath", "pkg", "mod"),
			wantHasGoModCache: true,
			wantLintCache:     wantDefaultLintCache,
			wantHasLintCache:  true,
		},
		{
			name:              "empty home leaves unset caches unchanged",
			configureHome:     false,
			baseEnv:           []string{"PATH=/usr/bin", "HOME=/original/home"},
			wantHasGoCache:    false,
			wantHasGoModCache: false,
			wantHasLintCache:  false,
		},
		{
			name:          "empty home leaves explicit caches unchanged",
			configureHome: false,
			baseEnv: []string{
				"PATH=/usr/bin",
				"HOME=/original/home",
				"GOCACHE=/explicit/go-build",
				"GOMODCACHE=/explicit/go-mod",
				"GOLANGCI_LINT_CACHE=/explicit/golangci-lint",
			},
			wantGoCache:       "/explicit/go-build",
			wantHasGoCache:    true,
			wantGoModCache:    "/explicit/go-mod",
			wantHasGoModCache: true,
			wantLintCache:     "/explicit/golangci-lint",
			wantHasLintCache:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			customHome := ""
			if tt.configureHome {
				customHome = t.TempDir()
			}
			backend, err := NewAgentBackend(Options{
				Home: customHome,
				CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
					return exec.CommandContext(ctx, "true", args...)
				},
			})
			if err != nil {
				t.Fatalf("NewAgentBackend() error = %v", err)
			}
			cmd := exec.CommandContext(t.Context(), "true")
			cmd.Env = append([]string(nil), tt.baseEnv...)
			if err := backend.applyHomeEnvironment(cmd); err != nil {
				t.Fatalf("applyHomeEnvironment() error = %v", err)
			}
			got := envMap(cmd.Env)
			checks := []struct {
				key     string
				want    string
				wantHas bool
			}{
				{key: "GOCACHE", want: tt.wantGoCache, wantHas: tt.wantHasGoCache},
				{key: "GOMODCACHE", want: tt.wantGoModCache, wantHas: tt.wantHasGoModCache},
				{key: "GOLANGCI_LINT_CACHE", want: tt.wantLintCache, wantHas: tt.wantHasLintCache},
			}
			for _, check := range checks {
				val, ok := got[check.key]
				if ok != check.wantHas || val != check.want {
					t.Fatalf("%s = (%q, %v), want (%q, %v)", check.key, val, ok, check.want, check.wantHas)
				}
				if tt.configureHome && strings.HasPrefix(val, customHome) {
					t.Fatalf("%s = %q must not be inside custom home %q", check.key, val, customHome)
				}
			}
		})
	}
}

func TestApplyHomeEnvironmentInheritsProcessEnvGoCaches(t *testing.T) {
	sourceHome := t.TempDir()
	t.Setenv("HOME", sourceHome)
	t.Setenv("GOPATH", "")
	t.Setenv("GOCACHE", "/operator/go-build")
	t.Setenv("GOMODCACHE", "")
	t.Setenv("GOLANGCI_LINT_CACHE", "")

	userCache, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir() error = %v", err)
	}
	customHome := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "true")
	if err := ApplyHomeEnvironment(cmd, customHome); err != nil {
		t.Fatalf("ApplyHomeEnvironment() error = %v", err)
	}

	got := make(map[string]string, len(cmd.Env))
	for _, entry := range cmd.Env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			got[k] = v
		}
	}
	if got["HOME"] != customHome {
		t.Fatalf("HOME = %q, want %q", got["HOME"], customHome)
	}
	if got["GOCACHE"] != "/operator/go-build" {
		t.Fatalf("GOCACHE = %q, want %q", got["GOCACHE"], "/operator/go-build")
	}
	wantMod := filepath.Join(filepath.Clean(sourceHome), "go", "pkg", "mod")
	if got["GOMODCACHE"] != wantMod {
		t.Fatalf("GOMODCACHE = %q, want %q", got["GOMODCACHE"], wantMod)
	}
	wantLint := filepath.Join(filepath.Clean(userCache), "golangci-lint")
	if got["GOLANGCI_LINT_CACHE"] != wantLint {
		t.Fatalf("GOLANGCI_LINT_CACHE = %q, want %q", got["GOLANGCI_LINT_CACHE"], wantLint)
	}
}
