//go:build linux || darwin

package update

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRenameatNoReplaceFailsClosedWhenUnsupported(t *testing.T) {
	unsupportedErrs := []struct {
		name string
		err  error
	}{
		{name: "enosys", err: unix.ENOSYS},
	}
	if runtime.GOOS == "linux" {
		unsupportedErrs = append(unsupportedErrs,
			struct {
				name string
				err  error
			}{name: "einval", err: unix.EINVAL},
			struct {
				name string
				err  error
			}{name: "eopnotsupp", err: unix.EOPNOTSUPP},
		)
	} else {
		unsupportedErrs = append(unsupportedErrs,
			struct {
				name string
				err  error
			}{name: "enotsup", err: unix.ENOTSUP},
		)
	}

	origSyscall := renameatNoReplaceSyscall
	t.Cleanup(func() {
		renameatNoReplaceSyscall = origSyscall
	})

	for _, tc := range unsupportedErrs {
		t.Run(tc.name, func(t *testing.T) {
			renameatNoReplaceSyscall = func(int, string, string) error {
				return tc.err
			}

			dir := t.TempDir()
			stageDir := filepath.Join(dir, ".install-0123456789abcdef-fedcba9876543210-stage")
			if err := os.Mkdir(stageDir, 0o700); err != nil {
				t.Fatal(err)
			}
			stageInfo, err := statStageDirIdentity(stageDir)
			if err != nil {
				t.Fatal(err)
			}

			err = removeEmptyStageDir(stageDir, stageInfo, false, false, nil, stageDirRemoveHooks{})
			if !errors.Is(err, errAtomicRenameUnsupported) {
				t.Fatalf("removeEmptyStageDir() error = %v, want %v", err, errAtomicRenameUnsupported)
			}
			afterStageInfo, err := os.Lstat(stageDir)
			if err != nil {
				t.Fatalf("stage dir missing after fail-closed error: %v", err)
			}
			if !os.SameFile(stageInfo, afterStageInfo) {
				t.Fatalf("stage dir identity changed after fail-closed error")
			}

			quarantineName := ".install-0123456789abcdef-fedcba9876543210-foreign.rm-0123456789abcdef"
			origName := ".install-0123456789abcdef-fedcba9876543210-foreign"
			quarantineBody := []byte("quarantined-foreign\n")
			destBody := []byte("existing-destination\n")
			if err := os.WriteFile(filepath.Join(dir, quarantineName), quarantineBody, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, origName), destBody, 0o600); err != nil {
				t.Fatal(err)
			}
			destBefore, err := os.Lstat(filepath.Join(dir, origName))
			if err != nil {
				t.Fatal(err)
			}

			restoreErr := restoreQuarantinedEntry(dir, quarantineName, origName)
			if !errors.Is(restoreErr, errAtomicRenameUnsupported) {
				t.Fatalf("restoreQuarantinedEntry() error = %v, want %v", restoreErr, errAtomicRenameUnsupported)
			}
			destAfter, err := os.Lstat(filepath.Join(dir, origName))
			if err != nil {
				t.Fatalf("destination missing after fail-closed restore: %v", err)
			}
			if !os.SameFile(destBefore, destAfter) {
				t.Fatalf("destination identity changed after fail-closed restore")
			}
			gotDest, err := os.ReadFile(filepath.Join(dir, origName))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotDest, destBody) {
				t.Fatalf("destination body = %q, want %q", string(gotDest), string(destBody))
			}
			gotQuarantine, err := os.ReadFile(filepath.Join(dir, quarantineName))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotQuarantine, quarantineBody) {
				t.Fatalf("quarantine body = %q, want %q", string(gotQuarantine), string(quarantineBody))
			}
		})
	}
}
