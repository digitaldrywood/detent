package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/service"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestServiceLogRetention(t *testing.T) {
	t.Parallel()
	for _, manager := range []service.ManagerName{service.ManagerLaunchd, service.ManagerSystemd, service.ManagerScheduledTask} {
		t.Run(string(manager), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stdout := openServiceLogFixture(t, outPath)
				defer stdout.Close()
				if err := os.Chmod(outPath, 0o640); err != nil {
					t.Fatal(err)
				}
				stderr := openServiceLogFixture(t, errPath)
				defer stderr.Close()
				if err := os.Chmod(errPath, 0o640); err != nil {
					t.Fatal(err)
				}
				inherited := openServiceLogFixture(t, errPath)
				defer inherited.Close()
				for _, path := range []string{configPath, filepath.Join(root, "identity.json"), filepath.Join(root, "source.go"), filepath.Join(root, "worker-artifact"), filepath.Join(root, "logs", "unrelated.log")} {
					if err := os.WriteFile(path, []byte("untouched"), 0o600); err != nil {
						t.Fatal(err)
					}
					defer assertServiceLogText(t, path, "untouched")
				}
				write := func(index int) {
					t.Helper()
					for streamIndex, stream := range []*os.File{stdout, inherited} {
						if _, err := fmt.Fprintf(stream, "%s%08d%08d", strings.Repeat("x", 64), streamIndex, index); err != nil {
							t.Fatal(err)
						}
					}
				}
				write(0)
				stop := startServiceLogRetention(t.Context(), string(manager), configPath, logRotation{MaxSizeBytes: 16, MaxBackups: 2}, stdout, stderr)
				defer stop()
				for streamIndex, path := range []string{outPath, errPath} {
					assertServiceLogText(t, path, "")
					assertServiceLogText(t, path+".1", fmt.Sprintf("%08d00000000", streamIndex))
				}
				for index := 1; index <= 4; index++ {
					write(index)
					time.Sleep(serviceLogRetentionInterval)
					synctest.Wait()
				}
				for streamIndex, path := range []string{outPath, errPath} {
					assertServiceLogText(t, path, "")
					assertServiceLogText(t, path+".1", fmt.Sprintf("%08d00000004", streamIndex))
					assertServiceLogText(t, path+".2", fmt.Sprintf("%08d00000003", streamIndex))
					if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
						t.Fatalf("unexpected third backup: %v", err)
					}
					for _, file := range []struct {
						path string
						mode os.FileMode
					}{{path, 0o640}, {path + ".1", 0o600}, {path + ".2", 0o600}} {
						info, err := os.Stat(file.path)
						if err != nil || info.Mode().Perm() != file.mode {
							t.Fatalf("log permissions: %v, %v", info, err)
						}
					}
				}
				for _, stream := range []*os.File{stdout, inherited} {
					if _, err := stream.WriteString("continued"); err != nil {
						t.Fatal(err)
					}
				}
				assertServiceLogText(t, outPath, "continued")
				assertServiceLogText(t, errPath, "continued")
			})
		})
	}
}

func TestServiceLogRetentionSkipsOtherOutput(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"manual", "journal", "different file", "replaced", "symlink", "hard link", "empty config"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, "global.yaml")
			path, _ := service.LogPaths(service.Config{ConfigPath: configPath})
			stream := openServiceLogFixture(t, path)
			defer stream.Close()
			if _, err := stream.WriteString("original output"); err != nil {
				t.Fatal(err)
			}
			manager := string(service.ManagerLaunchd)
			switch scenario {
			case "manual":
				manager = string(service.ManagerManual)
			case "journal":
				reader, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				defer writer.Close()
				stream = writer
			case "different file":
				stream = openServiceLogFixture(t, filepath.Join(root, "other.log"))
				defer stream.Close()
			case "replaced":
				if err := os.Rename(path, filepath.Join(root, "previous.log")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("original output"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(root, "source.go")
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "hard link":
				if err := os.Link(path, filepath.Join(root, "other-install.log")); err != nil {
					t.Fatal(err)
				}
			case "empty config":
				configPath = ""
			}
			stop := startServiceLogRetention(t.Context(), manager, configPath, logRotation{MaxSizeBytes: 1, MaxBackups: 2}, stream, nil)
			stop()
			assertServiceLogText(t, path, "original output")
			if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
				t.Fatalf("unexpected snapshot: %v", err)
			}
		})
	}
}

func TestServiceLogRetentionFiniteDefaults(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"unlimited size", "disabled history"} {
		t.Run(scenario, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "global.yaml")
			path, _ := service.LogPaths(service.Config{ConfigPath: configPath})
			stream := openServiceLogFixture(t, path)
			defer stream.Close()
			rotation := logRotation{MaxSizeBytes: 1}
			if scenario == "unlimited size" {
				rotation = logRotation{MaxBackups: 2}
				if err := stream.Truncate(int64(defaultRuntimeLogMaxSizeBytes) + 1); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := stream.WriteString("recent"); err != nil {
				t.Fatal(err)
			}
			stop := startServiceLogRetention(context.Background(), string(service.ManagerSystemd), configPath, rotation, stream, nil)
			stop()
			assertServiceLogText(t, path, "")
			info, err := os.Stat(path + ".1")
			wantSize := int64(1)
			if scenario == "unlimited size" {
				wantSize = int64(defaultRuntimeLogMaxSizeBytes)
			}
			if err != nil || info.Size() != wantSize {
				t.Fatalf("snapshot size: %v, %v", info, err)
			}
		})
	}
}

func TestServiceLogRetentionSnapshotFailurePreservesOutput(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"backup path", "symlink backup 1", "symlink backup 2", "hard link backup 1", "hard link backup 2", "copy", "copy dense slots", "copy dense slots second copy", "copy 65 slots", "copy 65 slots second copy", "close"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "service.err.log")
			stream := openServiceLogFixture(t, path)
			defer stream.Close()
			if _, err := stream.WriteString("diagnostic stderr"); err != nil {
				t.Fatal(err)
			}
			rotation := logRotation{MaxSizeBytes: 4, MaxBackups: 2}
			copySnapshot := io.Copy
			foreign := filepath.Join(t.TempDir(), "foreign.txt")
			var copyCalls int
			switch scenario {
			case "backup path":
				rotation.MaxBackups = 1
				if err := os.Mkdir(path+".1", 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path+".1", "unrelated"), []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "symlink backup 1":
				if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(foreign, rotatedLogPath(path, 1)); err != nil {
					t.Fatal(err)
				}
				seedOwnedServiceLogBackup(t, path, 2, "older")
			case "symlink backup 2":
				if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
				seedOwnedServiceLogBackup(t, path, 1, "newer")
				if err := os.Symlink(foreign, rotatedLogPath(path, 2)); err != nil {
					t.Fatal(err)
				}
			case "hard link backup 1":
				if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(foreign, rotatedLogPath(path, 1)); err != nil {
					t.Fatal(err)
				}
				seedOwnedServiceLogBackup(t, path, 2, "older")
			case "hard link backup 2":
				if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}
				seedOwnedServiceLogBackup(t, path, 1, "newer")
				if err := os.Link(foreign, rotatedLogPath(path, 2)); err != nil {
					t.Fatal(err)
				}
			case "copy dense slots", "copy dense slots second copy", "copy 65 slots", "copy 65 slots second copy":
				rotation.MaxBackups = 33
				if scenario == "copy 65 slots" || scenario == "copy 65 slots second copy" {
					rotation.MaxBackups = serviceLogExcessBackupPassLimit + 1
				}
				for index := 1; index <= rotation.MaxBackups; index++ {
					seedOwnedServiceLogBackup(t, path, index, fmt.Sprintf("b%02d", index))
				}
				copySnapshot = func(writer io.Writer, reader io.Reader) (int64, error) {
					copyCalls++
					if (scenario == "copy dense slots second copy" || scenario == "copy 65 slots second copy") && copyCalls == 1 {
						return io.Copy(writer, reader)
					}
					written, err := io.Copy(writer, io.LimitReader(reader, 2))
					if err != nil {
						return written, err
					}
					return written, io.ErrShortWrite
				}
			default:
				for index, text := range []string{"newer", "older"} {
					seedOwnedServiceLogBackup(t, path, index+1, text)
				}
				copySnapshot = func(writer io.Writer, reader io.Reader) (int64, error) {
					if scenario == "copy" {
						written, err := io.Copy(writer, io.LimitReader(reader, 2))
						if err != nil {
							return written, err
						}
						return written, io.ErrShortWrite
					}
					written, err := io.Copy(writer, reader)
					if err != nil {
						return written, err
					}
					return written, writer.(io.Closer).Close()
				}
			}
			log := serviceLog{path: path, stream: stream}
			defer func() {
				if err := log.close(); err != nil {
					t.Fatalf("close serviceLog: %v", err)
				}
			}()
			if scenario == "copy dense slots second copy" || scenario == "copy 65 slots second copy" {
				if err := log.retainWithCopy(rotation, copySnapshot); err != nil {
					t.Fatalf("pass 1 retainWithCopy() error = %v", err)
				}
				assertServiceLogText(t, path, "diagnostic stderr")
				for index := 1; index <= rotation.MaxBackups; index++ {
					assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index))
				}
				if err := log.retainWithCopy(rotation, copySnapshot); err != nil {
					t.Fatalf("pass 2 retainWithCopy() error = %v", err)
				}
				if scenario == "copy 65 slots second copy" {
					if err := log.retainWithCopy(rotation, copySnapshot); err != nil {
						t.Fatalf("pass 3 retainWithCopy() error = %v", err)
					}
				}
				if copyCalls != 1 {
					t.Fatalf("first rotation copyCalls = %d, want 1", copyCalls)
				}
				assertServiceLogText(t, path, "")
				assertServiceLogText(t, rotatedLogPath(path, 1), "derr")
				for index := 2; index <= rotation.MaxBackups; index++ {
					assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index-1))
				}
				if _, err := stream.WriteString("diagnostic stderr"); err != nil {
					t.Fatal(err)
				}
			}
			isForeignBackupSlot := scenario == "backup path" || scenario == "symlink backup 1" || scenario == "symlink backup 2" || scenario == "hard link backup 1" || scenario == "hard link backup 2"
			isDenseCopy := scenario == "copy dense slots" || scenario == "copy dense slots second copy" || scenario == "copy 65 slots" || scenario == "copy 65 slots second copy"
			is65SlotCopy := scenario == "copy 65 slots" || scenario == "copy 65 slots second copy"
			isSecondCopy := scenario == "copy dense slots second copy" || scenario == "copy 65 slots second copy"
			for attempt := range 3 {
				if is65SlotCopy {
					if attempt == 0 {
						for pass := 1; pass <= 2; pass++ {
							if err := log.retainWithCopy(rotation, copySnapshot); err != nil {
								t.Fatalf("pre-finish pass %d retainWithCopy() error = %v", pass, err)
							}
						}
					}
				} else if isDenseCopy {
					if err := log.retainWithCopy(rotation, copySnapshot); err != nil {
						t.Fatalf("probe pass retainWithCopy() error = %v", err)
					}
				}
				err := log.retainWithCopy(rotation, copySnapshot)
				if isForeignBackupSlot {
					if err != nil {
						t.Fatalf("retention with foreign backup slot %q error = %v, want compaction fallback", scenario, err)
					}
					assertServiceLogText(t, path, "derr")
				} else {
					if err == nil {
						t.Fatal("retention succeeded with a snapshot failure")
					}
					assertServiceLogText(t, path, "diagnostic stderr")
				}
				wantEntries := rotation.MaxBackups + 1
				switch scenario {
				case "backup path":
					assertServiceLogText(t, filepath.Join(path+".1", "unrelated"), "untouched")
				case "symlink backup 1":
					assertServiceLogSymlink(t, rotatedLogPath(path, 1), foreign)
					assertServiceLogText(t, rotatedLogPath(path, 2), "lder")
					assertServiceLogText(t, foreign, "untouched")
				case "symlink backup 2":
					assertServiceLogText(t, rotatedLogPath(path, 1), "ewer")
					assertServiceLogSymlink(t, rotatedLogPath(path, 2), foreign)
					assertServiceLogText(t, foreign, "untouched")
				case "hard link backup 1":
					assertServiceLogText(t, rotatedLogPath(path, 1), "untouched")
					assertServiceLogText(t, rotatedLogPath(path, 2), "lder")
					assertServiceLogText(t, foreign, "untouched")
				case "hard link backup 2":
					assertServiceLogText(t, rotatedLogPath(path, 1), "ewer")
					assertServiceLogText(t, rotatedLogPath(path, 2), "untouched")
					assertServiceLogText(t, foreign, "untouched")
				case "copy dense slots":
					for index := 1; index <= rotation.MaxBackups; index++ {
						assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index))
					}
				case "copy 65 slots":
					wantEntries = rotation.MaxBackups
					assertServiceLogText(t, rotatedLogPath(path, 1), "b01")
					assertServiceLogText(t, rotatedLogPath(path, 2), "b02")
					if _, err := os.Lstat(rotatedLogPath(path, 3)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected gap at slot 3 after multi-pass shift, got %v", err)
					}
					for index := 4; index <= rotation.MaxBackups; index++ {
						assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index-1))
					}
				case "copy dense slots second copy":
					assertServiceLogText(t, rotatedLogPath(path, 1), "derr")
					for index := 2; index <= rotation.MaxBackups; index++ {
						assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index-1))
					}
				case "copy 65 slots second copy":
					wantEntries = rotation.MaxBackups
					assertServiceLogText(t, rotatedLogPath(path, 1), "derr")
					assertServiceLogText(t, rotatedLogPath(path, 2), "b01")
					if _, err := os.Lstat(rotatedLogPath(path, 3)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected gap at slot 3 after multi-pass shift, got %v", err)
					}
					for index := 4; index <= rotation.MaxBackups; index++ {
						assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index-2))
					}
				default:
					assertServiceLogText(t, path+".1", "newer")
					assertServiceLogText(t, path+".2", "older")
				}
				entries := nonSlotMarkerEntries(t, filepath.Dir(path), filepath.Base(path))
				if len(entries) != wantEntries {
					t.Fatalf("files after failed retention = %v; want %d files", entries, wantEntries)
				}
			}
			if _, err := stream.WriteString(" still writable"); err != nil {
				t.Fatal(err)
			}
			if isForeignBackupSlot {
				assertServiceLogText(t, path, "derr still writable")
			} else {
				assertServiceLogText(t, path, "diagnostic stderr still writable")
			}
			if scenario == "copy" || scenario == "close" {
				if err := log.retain(rotation); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, path, "")
				assertServiceLogText(t, path+".1", "able")
				assertServiceLogText(t, path+".2", "ewer")
				if _, err := stream.WriteString("continued"); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, path, "continued")
			}
			if isDenseCopy {
				for range 4 {
					if err := log.retain(rotation); err != nil {
						t.Fatal(err)
					}
					active, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if len(active) == 0 {
						break
					}
				}
				assertServiceLogText(t, path, "")
				assertServiceLogText(t, rotatedLogPath(path, 1), "able")
				if isSecondCopy {
					assertServiceLogText(t, rotatedLogPath(path, 2), "derr")
					for index := 3; index <= rotation.MaxBackups; index++ {
						assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index-2))
					}
				} else {
					for index := 2; index <= rotation.MaxBackups; index++ {
						assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index-1))
					}
				}
				if _, err := os.Lstat(rotatedLogPath(path, rotation.MaxBackups+1)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected backup %d after recovery: %v", rotation.MaxBackups+1, err)
				}
				if _, err := stream.WriteString("continued"); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, path, "continued")
			}
		})
	}
}

func TestServiceLogRetentionSkipsPathReplacedDuringSnapshot(t *testing.T) {
	t.Parallel()
	scenarios := []string{
		"replaced",
		"symlink",
		"snapshot replaced",
		"snapshot symlink",
		"snapshot replaced on copy error",
		"backup 1 replaced",
		"backup 1 symlink",
		"backup 1 hard link",
		"backup 2 replaced",
		"backup 2 symlink",
		"backup 2 hard link",
		"backup 2 created",
		"backup 2 marker foreign",
		"active marker foreign stream",
		"dense shift source replaced",
		"dense shift active marker foreign stream",
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "service.err.log")
			stream := openServiceLogFixture(t, path)
			defer stream.Close()
			if _, err := stream.WriteString("diagnostic stderr"); err != nil {
				t.Fatal(err)
			}
			maxBackups := 2
			switch scenario {
			case "dense shift source replaced":
				maxBackups = 33
				for index := 1; index <= maxBackups; index++ {
					seedOwnedServiceLogBackup(t, path, index, fmt.Sprintf("b%02d", index))
				}
			case "dense shift active marker foreign stream":
				maxBackups = serviceLogExcessBackupPassLimit + 1
				for index := 1; index <= maxBackups; index++ {
					seedOwnedServiceLogBackup(t, path, index, fmt.Sprintf("b%02d", index))
				}
			default:
				seedOwnedServiceLogBackup(t, path, 1, "newer")
				if scenario != "backup 2 created" {
					seedOwnedServiceLogBackup(t, path, 2, "older")
				}
			}

			renamed := filepath.Join(dir, "renamed.log")
			replacedDir := t.TempDir()
			foreign := filepath.Join(t.TempDir(), "foreign.txt")
			if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			var snapshotPath string
			var (
				backup1Before       os.FileInfo
				backup2Before       os.FileInfo
				backup33Before      os.FileInfo
				foreignMarkerPath   string
				foreignMarkerBody   string
				foreignMarkerBefore os.FileInfo
			)
			if scenario == "backup 2 marker foreign" || scenario == "active marker foreign stream" {
				var err error
				backup1Before, err = os.Lstat(rotatedLogPath(path, 1))
				if err != nil {
					t.Fatal(err)
				}
				backup2Before, err = os.Lstat(rotatedLogPath(path, 2))
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "dense shift active marker foreign stream" {
				var err error
				backup1Before, err = os.Lstat(rotatedLogPath(path, 1))
				if err != nil {
					t.Fatal(err)
				}
				backup33Before, err = os.Lstat(rotatedLogPath(path, maxBackups))
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "backup 2 marker foreign" {
				dirRoot, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatal(err)
				}
				backup2ID, ok := service.FileIdentityInRoot(dirRoot, filepath.Base(rotatedLogPath(path, 2)), backup2Before)
				if closeErr := dirRoot.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
				if !ok || backup2ID == "" {
					t.Fatalf("resolve backup 2 identity")
				}
				foreignMarkerPath = filepath.Join(dir, serviceLogSlotMarkerName(filepath.Base(path), 2))
				foreignMarkerBody = fmt.Sprintf("owned foreign-install 2 %s %d %d\n", backup2ID, backup2Before.Size(), backup2Before.ModTime().UnixNano())
			}
			copySnapshot := func(writer io.Writer, reader io.Reader) (int64, error) {
				if file, ok := writer.(*os.File); ok {
					snapshotPath = filepath.Join(dir, filepath.Base(file.Name()))
				}
				switch scenario {
				case "snapshot replaced", "snapshot symlink", "snapshot replaced on copy error":
					var (
						written int64
						err     error
					)
					if scenario == "snapshot replaced on copy error" {
						written, err = io.Copy(writer, io.LimitReader(reader, 2))
					} else {
						written, err = io.Copy(writer, reader)
					}
					if err != nil {
						return written, err
					}
					if err := os.Remove(snapshotPath); err != nil {
						return written, err
					}
					if scenario == "snapshot symlink" {
						if err := os.Symlink(foreign, snapshotPath); err != nil {
							return written, err
						}
					} else {
						if err := os.WriteFile(snapshotPath, []byte("replacement snapshot"), 0o600); err != nil {
							return written, err
						}
					}
					if scenario == "snapshot replaced on copy error" {
						return written, io.ErrShortWrite
					}
					return written, nil
				case "backup 1 replaced", "backup 1 symlink", "backup 1 hard link",
					"backup 2 replaced", "backup 2 symlink", "backup 2 hard link", "backup 2 created":
					written, err := io.Copy(writer, reader)
					if err != nil {
						return written, err
					}
					slot := rotatedLogPath(path, 2)
					if strings.HasPrefix(scenario, "backup 1") {
						slot = rotatedLogPath(path, 1)
					}
					if scenario != "backup 2 created" {
						if err := os.Rename(slot, filepath.Join(replacedDir, filepath.Base(slot))); err != nil {
							return written, err
						}
					}
					switch {
					case strings.HasSuffix(scenario, "symlink"):
						if err := os.Symlink(foreign, slot); err != nil {
							return written, err
						}
					case strings.HasSuffix(scenario, "hard link"):
						if err := os.Link(foreign, slot); err != nil {
							return written, err
						}
					default:
						if err := os.WriteFile(slot, []byte("replacement backup"), 0o600); err != nil {
							return written, err
						}
					}
					return written, nil
				case "backup 2 marker foreign":
					written, err := io.Copy(writer, reader)
					if err != nil {
						return written, err
					}
					if err := os.Remove(foreignMarkerPath); err != nil {
						return written, err
					}
					if err := os.WriteFile(foreignMarkerPath, []byte(foreignMarkerBody), 0o600); err != nil {
						return written, err
					}
					foreignMarkerBefore, err = os.Lstat(foreignMarkerPath)
					if err != nil {
						return written, err
					}
					return written, nil
				case "active marker foreign stream":
					written, err := io.Copy(writer, reader)
					if err != nil {
						return written, err
					}
					activeMarkerPath := filepath.Join(dir, service.ActiveLogMarkerName(filepath.Base(path)))
					rawMarker, err := os.ReadFile(activeMarkerPath)
					if err != nil {
						return written, err
					}
					fields := strings.Fields(string(rawMarker))
					if len(fields) < 3 {
						return written, fmt.Errorf("unexpected active marker %q", string(rawMarker))
					}
					foreignMarkerPath = activeMarkerPath
					foreignMarkerBody = fmt.Sprintf("active %s foreign-stream\n", fields[1])
					if err := os.Remove(foreignMarkerPath); err != nil {
						return written, err
					}
					if err := os.WriteFile(foreignMarkerPath, []byte(foreignMarkerBody), 0o600); err != nil {
						return written, err
					}
					foreignMarkerBefore, err = os.Lstat(foreignMarkerPath)
					if err != nil {
						return written, err
					}
					return written, nil
				case "dense shift active marker foreign stream":
					return io.Copy(writer, reader)
				case "dense shift source replaced":
					written, err := io.Copy(writer, reader)
					if err != nil {
						return written, err
					}
					slot := rotatedLogPath(path, 32)
					if err := os.Rename(slot, renamed); err != nil {
						return written, err
					}
					if err := os.WriteFile(slot, []byte("replacement backup"), 0o600); err != nil {
						return written, err
					}
					return written, nil
				default:
					written, err := io.Copy(writer, reader)
					if err != nil {
						return written, err
					}
					if err := os.Rename(path, renamed); err != nil {
						return written, err
					}
					if scenario == "symlink" {
						if err := os.Symlink(renamed, path); err != nil {
							return written, err
						}
					} else {
						if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
							return written, err
						}
					}
					return written, nil
				}
			}

			log := serviceLog{path: path, stream: stream}
			denseShiftProbeCount := 0
			if scenario == "dense shift active marker foreign stream" {
				log.onBackupProbe = func(name string) {
					if name != rotatedLogPath(filepath.Base(path), maxBackups) {
						return
					}
					denseShiftProbeCount++
					if denseShiftProbeCount != 2 {
						return
					}
					activeMarkerPath := filepath.Join(dir, service.ActiveLogMarkerName(filepath.Base(path)))
					rawMarker, err := os.ReadFile(activeMarkerPath)
					if err != nil {
						t.Errorf("read active marker during dense shift: %v", err)
						return
					}
					fields := strings.Fields(string(rawMarker))
					if len(fields) < 3 {
						t.Errorf("unexpected active marker %q", string(rawMarker))
						return
					}
					foreignMarkerPath = activeMarkerPath
					foreignMarkerBody = fmt.Sprintf("active %s foreign-stream\n", fields[1])
					if err := os.Remove(foreignMarkerPath); err != nil {
						t.Errorf("remove active marker during dense shift: %v", err)
						return
					}
					if err := os.WriteFile(foreignMarkerPath, []byte(foreignMarkerBody), 0o600); err != nil {
						t.Errorf("write foreign active marker during dense shift: %v", err)
						return
					}
					foreignMarkerBefore, err = os.Lstat(foreignMarkerPath)
					if err != nil {
						t.Errorf("lstat foreign active marker during dense shift: %v", err)
					}
				}
			}
			defer func() {
				if err := log.close(); err != nil {
					t.Fatalf("close serviceLog: %v", err)
				}
			}()
			err := log.retainWithCopy(logRotation{MaxSizeBytes: 4, MaxBackups: maxBackups}, copySnapshot)
			if (scenario == "dense shift source replaced" || scenario == "dense shift active marker foreign stream") && err == nil {
				err = log.retainWithCopy(logRotation{MaxSizeBytes: 4, MaxBackups: maxBackups}, copySnapshot)
			}
			if scenario == "snapshot replaced on copy error" {
				if !errors.Is(err, io.ErrShortWrite) {
					t.Fatalf("retainWithCopy() error = %v, want %v", err, io.ErrShortWrite)
				}
			} else if err != nil {
				t.Fatalf("retainWithCopy() error = %v", err)
			}

			wantEntries := 4
			switch scenario {
			case "snapshot replaced", "snapshot replaced on copy error":
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, snapshotPath, "replacement snapshot")
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
			case "snapshot symlink":
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogSymlink(t, snapshotPath, foreign)
				assertServiceLogText(t, foreign, "untouched")
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
			case "backup 1 replaced":
				wantEntries = 3
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, rotatedLogPath(path, 1), "replacement backup")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
			case "backup 1 symlink":
				wantEntries = 3
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogSymlink(t, rotatedLogPath(path, 1), foreign)
				assertServiceLogText(t, foreign, "untouched")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
			case "backup 1 hard link":
				wantEntries = 3
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, rotatedLogPath(path, 1), "untouched")
				assertServiceLogText(t, foreign, "untouched")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
			case "backup 2 replaced", "backup 2 created":
				wantEntries = 3
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogText(t, rotatedLogPath(path, 2), "replacement backup")
			case "backup 2 symlink":
				wantEntries = 3
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogSymlink(t, rotatedLogPath(path, 2), foreign)
				assertServiceLogText(t, foreign, "untouched")
			case "backup 2 hard link":
				wantEntries = 3
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogText(t, rotatedLogPath(path, 2), "untouched")
				assertServiceLogText(t, foreign, "untouched")
			case "backup 2 marker foreign", "active marker foreign stream":
				wantEntries = 3
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
				assertServiceLogText(t, foreignMarkerPath, foreignMarkerBody)
				backup1After, err := os.Lstat(rotatedLogPath(path, 1))
				if err != nil {
					t.Fatalf("lstat backup 1 after: %v", err)
				}
				if !os.SameFile(backup1Before, backup1After) {
					t.Fatalf("backup 1 identity changed")
				}
				backup2After, err := os.Lstat(rotatedLogPath(path, 2))
				if err != nil {
					t.Fatalf("lstat backup 2 after: %v", err)
				}
				if !os.SameFile(backup2Before, backup2After) {
					t.Fatalf("backup 2 identity changed")
				}
				foreignMarkerAfter, err := os.Lstat(foreignMarkerPath)
				if err != nil {
					t.Fatalf("lstat foreign marker after: %v", err)
				}
				if !os.SameFile(foreignMarkerBefore, foreignMarkerAfter) {
					t.Fatalf("foreign marker identity changed")
				}
				if _, err := stream.WriteString("\nstill-appending"); err != nil {
					t.Fatalf("append through active descriptor: %v", err)
				}
				assertServiceLogText(t, path, "diagnostic stderr\nstill-appending")
			case "dense shift active marker foreign stream":
				if denseShiftProbeCount < 2 {
					t.Fatalf("expected multi-pass eviction probe for slot %d; got %d probes", maxBackups, denseShiftProbeCount)
				}
				wantEntries = maxBackups + 1
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, foreignMarkerPath, foreignMarkerBody)
				for index := 1; index <= maxBackups; index++ {
					assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index))
				}
				backup1After, err := os.Lstat(rotatedLogPath(path, 1))
				if err != nil {
					t.Fatalf("lstat backup 1 after: %v", err)
				}
				if !os.SameFile(backup1Before, backup1After) {
					t.Fatalf("backup 1 identity changed")
				}
				backup33After, err := os.Lstat(rotatedLogPath(path, maxBackups))
				if err != nil {
					t.Fatalf("lstat backup %d after: %v", maxBackups, err)
				}
				if !os.SameFile(backup33Before, backup33After) {
					t.Fatalf("backup %d identity changed", maxBackups)
				}
				foreignMarkerAfter, err := os.Lstat(foreignMarkerPath)
				if err != nil {
					t.Fatalf("lstat foreign marker after: %v", err)
				}
				if !os.SameFile(foreignMarkerBefore, foreignMarkerAfter) {
					t.Fatalf("foreign marker identity changed")
				}
				if _, err := stream.WriteString("\nstill-appending"); err != nil {
					t.Fatalf("append through active descriptor: %v", err)
				}
				assertServiceLogText(t, path, "diagnostic stderr\nstill-appending")
			case "dense shift source replaced":
				wantEntries = maxBackups + 2
				assertServiceLogText(t, path, "diagnostic stderr")
				assertServiceLogText(t, rotatedLogPath(path, 32), "replacement backup")
				assertServiceLogText(t, renamed, "b32")
				assertServiceLogText(t, rotatedLogPath(path, 33), "b33")
				for index := 1; index < 32; index++ {
					assertServiceLogText(t, rotatedLogPath(path, index), fmt.Sprintf("b%02d", index))
				}
			case "symlink":
				assertServiceLogText(t, renamed, "diagnostic stderr")
				assertServiceLogSymlink(t, path, renamed)
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
			default:
				assertServiceLogText(t, renamed, "diagnostic stderr")
				assertServiceLogText(t, path, "replacement")
				assertServiceLogText(t, rotatedLogPath(path, 1), "newer")
				assertServiceLogText(t, rotatedLogPath(path, 2), "older")
			}
			entries := nonSlotMarkerEntries(t, dir, filepath.Base(path))
			if len(entries) != wantEntries {
				t.Fatalf("files after replaced snapshot = %v; want %d files", entries, wantEntries)
			}
			if scenario == "snapshot replaced" || scenario == "snapshot replaced on copy error" {
				abandonedBeforeMaintenance := createAbandonedSnapshotFixture(t, path, stream, "abandoned-before-maintenance")
				if err := log.retain(logRotation{MaxSizeBytes: 4, MaxBackups: maxBackups}); err != nil {
					t.Fatalf("maintenance pass retain() error = %v", err)
				}
				if _, err := os.Lstat(abandonedBeforeMaintenance); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("abandoned snapshot after maintenance pass = %v, want not exist", err)
				}
				assertServiceLogText(t, snapshotPath, "replacement snapshot")
				assertServiceLogText(t, path, "")
				assertServiceLogText(t, rotatedLogPath(path, 1), "derr")
				assertServiceLogText(t, rotatedLogPath(path, 2), "ewer")

				if _, err := stream.WriteString("after-restart"); err != nil {
					t.Fatal(err)
				}
				abandonedBeforeRestart := createAbandonedSnapshotFixture(t, path, stream, "abandoned-before-restart")
				if err := log.close(); err != nil {
					t.Fatalf("close serviceLog before restart: %v", err)
				}
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}

				restartedStream := openServiceLogFixture(t, path)
				defer restartedStream.Close()
				restartedLog := serviceLog{path: path, stream: restartedStream}
				defer func() {
					if err := restartedLog.close(); err != nil {
						t.Fatalf("close restarted serviceLog: %v", err)
					}
				}()
				if err := restartedLog.retain(logRotation{MaxSizeBytes: 4, MaxBackups: maxBackups}); err != nil {
					t.Fatalf("post-restart retain() error = %v", err)
				}
				if _, err := os.Lstat(abandonedBeforeRestart); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("abandoned snapshot after restart = %v, want not exist", err)
				}
				assertServiceLogText(t, snapshotPath, "replacement snapshot")
				assertServiceLogText(t, path, "")
				assertServiceLogText(t, rotatedLogPath(path, 1), "tart")
				assertServiceLogText(t, rotatedLogPath(path, 2), "derr")
				if _, err := restartedStream.WriteString("live"); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, path, "live")
				afterRestartEntries := nonSlotMarkerEntries(t, dir, filepath.Base(path))
				if len(afterRestartEntries) != 4 {
					t.Fatalf("files after restart = %v; want 4 files", afterRestartEntries)
				}
			}
			if scenario == "backup 2 replaced" || scenario == "backup 2 created" || scenario == "backup 1 replaced" {
				if err := log.retain(logRotation{MaxSizeBytes: 4, MaxBackups: maxBackups}); err != nil {
					t.Fatalf("maintenance pass retain() error = %v", err)
				}
				assertServiceLogText(t, path, "derr")
				if scenario == "backup 1 replaced" {
					assertServiceLogText(t, rotatedLogPath(path, 1), "replacement backup")
					assertServiceLogText(t, rotatedLogPath(path, 2), "lder")
				} else {
					assertServiceLogText(t, rotatedLogPath(path, 1), "ewer")
					assertServiceLogText(t, rotatedLogPath(path, 2), "replacement backup")
				}

				if _, err := stream.WriteString("-after"); err != nil {
					t.Fatal(err)
				}
				if err := log.close(); err != nil {
					t.Fatalf("close serviceLog before restart: %v", err)
				}
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}

				restartedStream := openServiceLogFixture(t, path)
				defer restartedStream.Close()
				restartedLog := serviceLog{path: path, stream: restartedStream}
				defer func() {
					if err := restartedLog.close(); err != nil {
						t.Fatalf("close restarted serviceLog: %v", err)
					}
				}()
				if err := restartedLog.retain(logRotation{MaxSizeBytes: 4, MaxBackups: maxBackups}); err != nil {
					t.Fatalf("post-restart retain() error = %v", err)
				}
				assertServiceLogText(t, path, "fter")
				if scenario == "backup 1 replaced" {
					assertServiceLogText(t, rotatedLogPath(path, 1), "replacement backup")
					assertServiceLogText(t, rotatedLogPath(path, 2), "lder")
				} else {
					assertServiceLogText(t, rotatedLogPath(path, 1), "ewer")
					assertServiceLogText(t, rotatedLogPath(path, 2), "replacement backup")
				}
				if _, err := restartedStream.WriteString("-live"); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, path, "fter-live")

				if scenario == "backup 2 replaced" {
					if err := os.Remove(rotatedLogPath(path, 2)); err != nil {
						t.Fatal(err)
					}
					if err := restartedLog.retain(logRotation{MaxSizeBytes: 4, MaxBackups: maxBackups}); err != nil {
						t.Fatalf("post-removal retain() error = %v", err)
					}
					assertServiceLogText(t, path, "")
					assertServiceLogText(t, rotatedLogPath(path, 1), "live")
					assertServiceLogText(t, rotatedLogPath(path, 2), "ewer")
					afterRecoveryEntries := nonSlotMarkerEntries(t, dir, filepath.Base(path))
					if len(afterRecoveryEntries) != 3 {
						t.Fatalf("files after recovery = %v; want 3 files", afterRecoveryEntries)
					}
				}
			}
		})
	}
}

func createAbandonedSnapshotFixture(t *testing.T, logPath string, stream *os.File, content string) string {
	t.Helper()
	dir := filepath.Dir(logPath)
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	streamInfo, err := stream.Stat()
	if err != nil {
		t.Fatal(err)
	}
	streamID, ok := service.FileIdentity(stream, streamInfo)
	if !ok {
		t.Fatalf("service.FileIdentity(%s) returned false", logPath)
	}
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := dirRoot.Close(); err != nil {
			t.Fatalf("close dirRoot: %v", err)
		}
	}()
	name, file, _, owned, err := createSnapshotInRoot(dir, dirInfo, dirRoot, filepath.Base(logPath), streamID)
	if err != nil || !owned {
		t.Fatalf("createSnapshotInRoot() owned=%v err=%v", owned, err)
	}
	if _, err := file.WriteString(content); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, name)
}

func openServiceLogFixture(t *testing.T, path string) *os.File {
	t.Helper()
	stream, err := service.OpenRegularServiceLog(path)
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func seedOwnedServiceLogBackup(t *testing.T, logPath string, index int, body string) string {
	t.Helper()
	dir := filepath.Dir(logPath)
	base := filepath.Base(logPath)
	backupPath := rotatedLogPath(logPath, index)
	if err := os.WriteFile(backupPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backupName := filepath.Base(backupPath)
	info, err := root.Lstat(backupName)
	if err != nil {
		t.Fatal(err)
	}
	installID, err := service.ActiveLogInstallIdentity(dir, base)
	if err != nil {
		t.Fatal(err)
	}
	fileID, ok := service.FileIdentityInRoot(root, backupName, info)
	if !ok || fileID == "" {
		t.Fatalf("FileIdentityInRoot(%s) unavailable", backupName)
	}
	markerPath := filepath.Join(dir, serviceLogSlotMarkerName(base, index))
	content := fmt.Sprintf("owned %s %d %s %d %d\n", installID, index, fileID, info.Size(), info.ModTime().UnixNano())
	if err := os.WriteFile(markerPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return backupPath
}

func assertServiceLogText(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("log %s = %q, %v; want %q", filepath.Base(path), data, err, want)
	}
}

func assertServiceLogSymlink(t *testing.T, path, wantTarget string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat symlink %s: %v", filepath.Base(path), err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("path %s mode = %v, want symlink", filepath.Base(path), info.Mode())
	}
	gotTarget, err := os.Readlink(path)
	if err != nil || gotTarget != wantTarget {
		t.Fatalf("readlink %s = %q, %v; want %q", filepath.Base(path), gotTarget, err, wantTarget)
	}
}

func TestScheduledTaskBootLogs(t *testing.T) {
	t.Parallel()
	for _, manager := range []service.ManagerName{service.ManagerScheduledTask, service.ManagerManual} {
		t.Run(string(manager), func(t *testing.T) {
			t.Parallel()
			configPath := filepath.Join(t.TempDir(), "runner config", "global.yaml")
			if err := globalconfig.Write(configPath, globalconfig.Config{APIVersion: globalconfig.APIVersion, Kind: globalconfig.Kind, Global: globalconfig.Settings{MaxConcurrentAgents: 2, Scheduling: globalconfig.SchedulingWeighted}, Projects: []globalconfig.Project{}}); err != nil {
				t.Fatal(err)
			}
			outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
			for _, path := range []string{outPath, errPath} {
				stream := openServiceLogFixture(t, path)
				if _, err := stream.WriteString("prior\n"); err != nil {
					t.Fatal(err)
				}
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}
			}
			var consoleOut, consoleErr strings.Builder
			cmd := NewRootCommand(t.Context(), func(opts *options) {
				opts.lookupEnv = func(key string) string {
					if key == service.ManagerEnvironment {
						return string(manager)
					}
					return ""
				}
			}, WithLoggerFunc(func(_ RuntimeSettings, stdout, stderr io.Writer, _ bool) *slog.LevelVar {
				if _, err := io.WriteString(stdout, "stdout\n"); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(stderr, "stderr\n"); err != nil {
					t.Fatal(err)
				}
				return nil
			}), WithBootFunc(func(_ context.Context, cfg BootConfig) error {
				if _, err := io.WriteString(cfg.Output, "boot\n"); err != nil {
					t.Fatal(err)
				}
				if manager == service.ManagerScheduledTask {
					if cfg.Output != cfg.serviceStdout || cfg.serviceStderr == nil {
						t.Fatal("boot did not receive service streams")
					}
					stop := startServiceLogRetention(t.Context(), string(manager), configPath, logRotation{MaxSizeBytes: 7, MaxBackups: 1}, cfg.serviceStdout, cfg.serviceStderr)
					stop()
					assertServiceLogText(t, outPath, "")
					assertServiceLogText(t, outPath+".1", "t\nboot\n")
					assertServiceLogText(t, errPath, "")
					assertServiceLogText(t, errPath+".1", "stderr\n")
					if _, err := io.WriteString(cfg.Output, "after rotation\n"); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}))
			cmd.SetOut(&consoleOut)
			cmd.SetErr(&consoleErr)
			cmd.SetArgs([]string{"--config", configPath, "--headless"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if manager == service.ManagerScheduledTask {
				assertServiceLogText(t, outPath, "after rotation\n")
				if consoleOut.Len() != 0 || consoleErr.Len() != 0 {
					t.Fatalf("service output escaped to console: %q, %q", consoleOut.String(), consoleErr.String())
				}

				if err := os.Rename(errPath, filepath.Join(t.TempDir(), "orig-err.log")); err != nil {
					t.Fatal(err)
				}
				const foreignBody = "foreign replacement\n"
				if err := os.WriteFile(errPath, []byte(foreignBody), 0o600); err != nil {
					t.Fatal(err)
				}
				foreignInfo, err := os.Lstat(errPath)
				if err != nil {
					t.Fatal(err)
				}
				restartCmd := NewRootCommand(t.Context(), func(opts *options) {
					opts.lookupEnv = func(key string) string {
						if key == service.ManagerEnvironment {
							return string(manager)
						}
						return ""
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, stdout, stderr io.Writer, _ bool) *slog.LevelVar {
					t.Fatal("logger should not be configured after mismatched service log identity")
					return nil
				}), WithBootFunc(func(_ context.Context, _ BootConfig) error {
					t.Fatal("boot should not run after mismatched service log identity")
					return nil
				}))
				restartCmd.SilenceErrors = true
				restartCmd.SetOut(io.Discard)
				restartCmd.SetErr(io.Discard)
				restartCmd.SetArgs([]string{"--config", configPath, "--headless"})
				if err := restartCmd.Execute(); err == nil {
					t.Fatal("scheduled-task restart succeeded on foreign replacement stderr log, want error")
				}
				afterForeignInfo, err := os.Lstat(errPath)
				if err != nil || !os.SameFile(foreignInfo, afterForeignInfo) {
					t.Fatalf("foreign replacement stderr identity changed on refused restart: err=%v", err)
				}
				assertServiceLogText(t, errPath, foreignBody)
			} else {
				assertServiceLogText(t, outPath, "prior\n")
				assertServiceLogText(t, errPath, "prior\n")
				if consoleOut.String() != "stdout\nboot\n" || consoleErr.String() != "stderr\n" {
					t.Fatalf("manual output = %q, %q", consoleOut.String(), consoleErr.String())
				}
			}
		})
	}

	t.Run("truncate-active-in-root", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			replacement string
		}{
			{name: "owned-append-stream"},
			{name: "foreign-regular-replacement", replacement: "regular"},
			{name: "symlink-replacement", replacement: "symlink"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := filepath.Join(t.TempDir(), "logs")
				logPath := filepath.Join(dir, "service.err.log")
				stream, err := service.OpenRegularServiceLog(logPath)
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				if _, err := stream.WriteString("oversized-active-content\n"); err != nil {
					t.Fatal(err)
				}
				streamInfo, err := stream.Stat()
				if err != nil {
					t.Fatal(err)
				}
				dirInfo, err := os.Lstat(dir)
				if err != nil {
					t.Fatal(err)
				}
				dirRoot, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer dirRoot.Close()

				var targetPath string
				switch tc.replacement {
				case "regular":
					if err := os.Rename(logPath, filepath.Join(t.TempDir(), "orig.log")); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(logPath, []byte("foreign-untouched\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "symlink":
					targetPath = filepath.Join(t.TempDir(), "symlink-target.log")
					if err := os.WriteFile(targetPath, []byte("target-untouched\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(logPath, filepath.Join(t.TempDir(), "orig.log")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(targetPath, logPath); err != nil {
						t.Fatal(err)
					}
				}

				installID, err := service.ActiveLogInstallIdentity(dir, "service.err.log")
				if err != nil {
					t.Fatal(err)
				}
				streamID, ok := service.FileIdentity(stream, streamInfo)
				if !ok || streamID == "" {
					t.Fatal("FileIdentity returned empty")
				}
				slogEntry := serviceLog{path: logPath, stream: stream}
				owned, err := slogEntry.truncateActiveInRoot(dir, dirInfo, dirRoot, "service.err.log", installID, streamID, streamInfo)
				if err != nil {
					t.Fatalf("truncateActiveInRoot(%s) error = %v", tc.name, err)
				}
				switch tc.replacement {
				case "":
					if !owned {
						t.Fatalf("truncateActiveInRoot(%s) owned = false, want true", tc.name)
					}
					assertServiceLogText(t, logPath, "")
					if _, err := stream.WriteString("appended-after-truncate\n"); err != nil {
						t.Fatalf("append on original descriptor after truncate: %v", err)
					}
					assertServiceLogText(t, logPath, "appended-after-truncate\n")
				case "regular":
					if owned {
						t.Fatalf("truncateActiveInRoot(%s) owned = true, want false", tc.name)
					}
					assertServiceLogText(t, logPath, "foreign-untouched\n")
				case "symlink":
					if owned {
						t.Fatalf("truncateActiveInRoot(%s) owned = true, want false", tc.name)
					}
					assertServiceLogText(t, targetPath, "target-untouched\n")
				}
			})
		}
	})
}

func TestEnrolledRunnerServiceLogRetention(t *testing.T) {
	t.Setenv("DETENT_TEST_HUB_WORKER_TOKEN", "test-token")
	for _, manager := range []service.ManagerName{service.ManagerLaunchd, service.ManagerSystemd} {
		t.Run(string(manager), func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, "global.yaml")
			maxSize := 32
			maxBackups := 2
			if err := globalconfig.Write(configPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &maxSize,
				LogMaxBackups:   &maxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			outPath, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
			stdout := openServiceLogFixture(t, outPath)
			defer stdout.Close()
			stderr := openServiceLogFixture(t, errPath)
			defer stderr.Close()

			// Seed over-budget pre-existing logs, a gapped excess backup (.3 absent, .4 regular),
			// a symlinked excess slot (.5), and > serviceLogExcessBackupPassLimit excess backups.
			if _, err := stdout.WriteString(strings.Repeat("o", 96) + "INIT-OUT-TAIL-16"); err != nil {
				t.Fatal(err)
			}
			if _, err := stderr.WriteString(strings.Repeat("e", 96) + "INIT-ERR-TAIL-16"); err != nil {
				t.Fatal(err)
			}
			foreignPath := filepath.Join(filepath.Dir(errPath), "unrelated.log")
			if err := os.WriteFile(foreignPath, []byte("untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			defer assertServiceLogText(t, foreignPath, "untouched")
			var excessPaths []string
			seedExcess := func(idx int, body string) {
				t.Helper()
				excessPaths = append(excessPaths, seedOwnedServiceLogBackup(t, errPath, idx, body))
			}
			seedExcess(4, "gap-excess")
			if err := os.Symlink(foreignPath, rotatedLogPath(errPath, 5)); err != nil {
				t.Fatal(err)
			}
			seedExcess(6, "after-symlink-excess")
			for idx := 10; idx <= 80; idx++ {
				seedExcess(idx, "excess-backup")
			}
			seedExcess(105, "three-digit-excess-backup")

			startEnrolled := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", configPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("enrolled runner stopped before activation: %w", err)
					default:
						return errors.New("enrolled runner has not activated")
					}
				})
				return controller, done
			}

			// First run: startup maintenance brings over-budget logs and excess backups back within policy.
			ctx1, cancel1 := context.WithCancel(t.Context())
			_, done1 := startEnrolled(ctx1, stdout, stderr)
			t.Cleanup(func() {
				cancel1()
				<-done1
			})

			for _, check := range []struct {
				path string
				tail string
			}{
				{path: outPath, tail: "INIT-OUT-TAIL-16"},
				{path: errPath, tail: "INIT-ERR-TAIL-16"},
			} {
				assertServiceLogText(t, check.path, "")
				data, err := os.ReadFile(rotatedLogPath(check.path, 1))
				if err != nil {
					t.Fatalf("read %s.1: %v", filepath.Base(check.path), err)
				}
				if len(data) != maxSize || !strings.HasSuffix(string(data), check.tail) {
					t.Fatalf("%s.1 = %q (len %d), want len %d ending with %q", filepath.Base(check.path), string(data), len(data), maxSize, check.tail)
				}
			}
			assertServiceLogSymlink(t, rotatedLogPath(errPath, 5), foreignPath)

			// Write over budget while running and verify periodic local maintenance rotates it
			// and drains remaining gapped and >64 excess regular backups across pass boundaries.
			if _, err := stderr.WriteString(strings.Repeat("m", 64) + "MAINT-ERR-TAIL16"); err != nil {
				t.Fatal(err)
			}
			testenv.WaitUntil(t, ctx1, func() error {
				data, err := os.ReadFile(rotatedLogPath(errPath, 1))
				if err != nil {
					return err
				}
				if !strings.HasSuffix(string(data), "MAINT-ERR-TAIL16") {
					return fmt.Errorf("latest backup = %q, waiting for maintenance rotation", string(data))
				}
				active, err := os.ReadFile(errPath)
				if err != nil {
					return err
				}
				if len(active) != 0 {
					return fmt.Errorf("active err log size = %d, waiting for truncate", len(active))
				}
				for _, excessPath := range excessPaths {
					_, err := os.Lstat(excessPath)
					if err == nil {
						return fmt.Errorf("excess regular backup %s still exists", filepath.Base(excessPath))
					}
					if !errors.Is(err, os.ErrNotExist) {
						return err
					}
				}
				return nil
			})
			for _, excessPath := range excessPaths {
				if _, err := os.Lstat(excessPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("excess regular backup %s still exists or lstat failed: %v", filepath.Base(excessPath), err)
				}
			}
			assertServiceLogText(t, errPath, "")
			assertServiceLogSymlink(t, rotatedLogPath(errPath, 5), foreignPath)
			b2, err := os.ReadFile(rotatedLogPath(errPath, 2))
			if err != nil || !strings.HasSuffix(string(b2), "INIT-ERR-TAIL-16") {
				t.Fatalf("second backup after maintenance rotation = %q, %v; want suffix INIT-ERR-TAIL-16", string(b2), err)
			}
			if _, err := os.Stat(rotatedLogPath(errPath, 3)); !os.IsNotExist(err) {
				t.Fatalf("unexpected third backup after maintenance rotation: %v", err)
			}

			// Stop first run, seed a gapped excess backup (.3 absent, .4 regular) and write over budget before restart,
			// then restart with reopened descriptors.
			cancel1()
			if err := <-done1; !errors.Is(err, context.Canceled) {
				t.Fatalf("first run exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stdout.Close(), stderr.Close()); err != nil {
				t.Fatal(err)
			}

			stdout2 := openServiceLogFixture(t, outPath)
			defer stdout2.Close()
			stderr2 := openServiceLogFixture(t, errPath)
			defer stderr2.Close()
			foreignExcessPath := rotatedLogPath(errPath, 4)
			if err := os.WriteFile(foreignExcessPath, []byte("restart-gap-excess"), 0o600); err != nil {
				t.Fatal(err)
			}
			foreignExcessInfo, err := os.Lstat(foreignExcessPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, slotIdx := range []int{1, 2} {
				markerPath := filepath.Join(filepath.Dir(errPath), serviceLogSlotMarkerName(filepath.Base(errPath), slotIdx))
				if _, err := os.Lstat(markerPath); err != nil {
					t.Fatalf("expected owned slot marker %s before restart: %v", filepath.Base(markerPath), err)
				}
			}
			if _, err := stderr2.WriteString(strings.Repeat("r", 64) + "RESTART-TAIL-016"); err != nil {
				t.Fatal(err)
			}

			ctx2, cancel2 := context.WithCancel(t.Context())
			_, done2 := startEnrolled(ctx2, stdout2, stderr2)
			t.Cleanup(func() {
				cancel2()
				<-done2
			})

			data, err := os.ReadFile(rotatedLogPath(errPath, 1))
			if err != nil || !strings.HasSuffix(string(data), "RESTART-TAIL-016") {
				t.Fatalf("after restart err.1 = %q, %v; want suffix RESTART-TAIL-016", string(data), err)
			}
			b2Restart, err := os.ReadFile(rotatedLogPath(errPath, 2))
			if err != nil || !strings.HasSuffix(string(b2Restart), "MAINT-ERR-TAIL16") {
				t.Fatalf("after restart err.2 = %q, %v; want suffix MAINT-ERR-TAIL16", string(b2Restart), err)
			}
			if _, err := os.Stat(rotatedLogPath(errPath, 3)); !os.IsNotExist(err) {
				t.Fatalf("unexpected third backup after restart: %v", err)
			}
			afterForeignInfo, err := os.Lstat(foreignExcessPath)
			if err != nil || !os.SameFile(foreignExcessInfo, afterForeignInfo) {
				t.Fatalf("unmarked foreign excess backup %s identity changed after restart: err=%v", filepath.Base(foreignExcessPath), err)
			}
			assertServiceLogText(t, foreignExcessPath, "restart-gap-excess")
			assertServiceLogSymlink(t, rotatedLogPath(errPath, 5), foreignPath)

			// Verify subsequent appends continue cleanly on active descriptors.
			if _, err := stderr2.WriteString("after-restart"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "after-restart")

			// Lowered-budget case: active stream stays under budget while previously published backups
			// exceed the lowered budget. Lower LogMaxSizeBytes in global.yaml and restart to verify
			// retained backups are trimmed to the new bound while preserving diagnostic tails and active appends.
			cancel2()
			if err := <-done2; !errors.Is(err, context.Canceled) {
				t.Fatalf("second run exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stdout2.Close(), stderr2.Close()); err != nil {
				t.Fatal(err)
			}

			loweredMaxSize := 16
			if err := globalconfig.Write(configPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &loweredMaxSize,
				LogMaxBackups:   &maxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			stdout3 := openServiceLogFixture(t, outPath)
			defer stdout3.Close()
			stderr3 := openServiceLogFixture(t, errPath)
			defer stderr3.Close()
			errTrimInterrupt := errors.New("interrupted before marker update")
			interruptedTrimLog := serviceLog{
				path:   errPath,
				stream: stderr3,
				onTrimAfterRename: func(name string) error {
					if name == filepath.Base(rotatedLogPath(errPath, 1)) {
						return errTrimInterrupt
					}
					return nil
				},
			}
			if err := interruptedTrimLog.retain(logRotation{MaxSizeBytes: int64(loweredMaxSize), MaxBackups: maxBackups}); !errors.Is(err, errTrimInterrupt) {
				t.Fatalf("interrupted lowered-budget trim error = %v, want %v", err, errTrimInterrupt)
			}
			if err := interruptedTrimLog.close(); err != nil {
				t.Fatalf("close interruptedTrimLog: %v", err)
			}
			slot1MarkerPath := filepath.Join(filepath.Dir(errPath), serviceLogSlotMarkerName(filepath.Base(errPath), 1))
			pendingMarkerRaw, err := os.ReadFile(slot1MarkerPath)
			if err != nil {
				t.Fatalf("read pending slot-1 marker: %v", err)
			}
			if fields := strings.Fields(string(pendingMarkerRaw)); len(fields) != 9 || fields[0] != "owned" || fields[2] != "1" {
				t.Fatalf("pending slot-1 marker = %q, want 9-field transition marker for slot 1", string(pendingMarkerRaw))
			}

			ctx3, cancel3 := context.WithCancel(t.Context())
			_, done3 := startEnrolled(ctx3, stdout3, stderr3)
			t.Cleanup(func() {
				cancel3()
				<-done3
			})
			d1Restart, err := os.ReadFile(rotatedLogPath(errPath, 1))
			if err != nil || len(d1Restart) != loweredMaxSize || string(d1Restart) != "RESTART-TAIL-016" {
				t.Fatalf("after restart trimmed err.1 = %q (len %d), %v; want len %d == RESTART-TAIL-016", string(d1Restart), len(d1Restart), err, loweredMaxSize)
			}
			finalMarkerRaw, err := os.ReadFile(slot1MarkerPath)
			if err != nil {
				t.Fatalf("read reconciled slot-1 marker: %v", err)
			}
			if fields := strings.Fields(string(finalMarkerRaw)); len(fields) != 6 || fields[0] != "owned" || fields[2] != "1" {
				t.Fatalf("reconciled slot-1 marker = %q, want 6-field owned marker for slot 1", string(finalMarkerRaw))
			}
			d2Restart, err := os.ReadFile(rotatedLogPath(errPath, 2))
			if err != nil || len(d2Restart) != loweredMaxSize || string(d2Restart) != "MAINT-ERR-TAIL16" {
				t.Fatalf("after restart trimmed err.2 = %q (len %d), %v; want len %d == MAINT-ERR-TAIL16", string(d2Restart), len(d2Restart), err, loweredMaxSize)
			}
			afterTrimForeignInfo, err := os.Lstat(foreignExcessPath)
			if err != nil || !os.SameFile(foreignExcessInfo, afterTrimForeignInfo) {
				t.Fatalf("unmarked foreign excess backup %s identity changed after lowered-budget restart: err=%v", filepath.Base(foreignExcessPath), err)
			}
			assertServiceLogText(t, foreignExcessPath, "restart-gap-excess")
			assertServiceLogText(t, errPath, "after-restart")
			if _, err := stderr3.WriteString("-ok"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "after-restart-ok")
			if _, err := stderr3.WriteString(strings.Repeat("l", 32) + "LOWER-ROTATE-016"); err != nil {
				t.Fatal(err)
			}
			testenv.WaitUntil(t, ctx3, func() error {
				b1, err := os.ReadFile(rotatedLogPath(errPath, 1))
				if err != nil {
					return err
				}
				if string(b1) != "LOWER-ROTATE-016" {
					return fmt.Errorf("err.1 = %q, waiting for LOWER-ROTATE-016", string(b1))
				}
				active, err := os.ReadFile(errPath)
				if err != nil {
					return err
				}
				if len(active) != 0 {
					return fmt.Errorf("active err log size = %d, waiting for truncate", len(active))
				}
				return nil
			})
			assertServiceLogText(t, rotatedLogPath(errPath, 2), "RESTART-TAIL-016")
			cancel3()
			if err := <-done3; !errors.Is(err, context.Canceled) {
				t.Fatalf("third run exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stdout3.Close(), stderr3.Close()); err != nil {
				t.Fatal(err)
			}

			// Interrupted publication after moving snapshot to .1 and before truncating the active stream
			// on a sealed (post-legacy-adoption) installation: reopening descriptors and restarting
			// must recover, restore budget, preserve the diagnostic tail, and accept subsequent appends.
			stdout4 := openServiceLogFixture(t, outPath)
			stderr4 := openServiceLogFixture(t, errPath)
			if _, err := stderr4.WriteString(strings.Repeat("i", 32) + "INTR-PUBLISH-016"); err != nil {
				t.Fatal(err)
			}
			errPublishInterrupt := errors.New("interrupted after moving snapshot to .1")
			interruptedPublishLog := serviceLog{
				path:   errPath,
				stream: stderr4,
				onPublishAfterMove: func(name string) error {
					if name == filepath.Base(rotatedLogPath(errPath, 1)) {
						return errPublishInterrupt
					}
					return nil
				},
			}
			if err := interruptedPublishLog.retain(logRotation{MaxSizeBytes: int64(loweredMaxSize), MaxBackups: maxBackups}); !errors.Is(err, errPublishInterrupt) {
				t.Fatalf("interrupted publish retain error = %v, want %v", err, errPublishInterrupt)
			}
			if err := interruptedPublishLog.close(); err != nil {
				t.Fatalf("close interruptedPublishLog: %v", err)
			}
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "INTR-PUBLISH-016")
			assertServiceLogText(t, rotatedLogPath(errPath, 2), "LOWER-ROTATE-016")
			pendingPublishMarkerRaw, err := os.ReadFile(slot1MarkerPath)
			if err != nil {
				t.Fatalf("read pending-truncate slot-1 marker: %v", err)
			}
			if fields := strings.Fields(string(pendingPublishMarkerRaw)); len(fields) != 10 || fields[0] != "owned" || fields[2] != "1" || fields[6] != "truncate" {
				t.Fatalf("pending-truncate slot-1 marker = %q, want 10-field owned truncate marker for slot 1", string(pendingPublishMarkerRaw))
			}
			if preRestartInfo, err := os.Stat(errPath); err != nil || preRestartInfo.Size() <= int64(loweredMaxSize) {
				t.Fatalf("pre-restart active log size = %v, err = %v; want > %d", preRestartInfo, err, loweredMaxSize)
			}
			if err := errors.Join(stdout4.Close(), stderr4.Close()); err != nil {
				t.Fatal(err)
			}

			stdout5 := openServiceLogFixture(t, outPath)
			defer stdout5.Close()
			stderr5 := openServiceLogFixture(t, errPath)
			defer stderr5.Close()
			ctx5, cancel5 := context.WithCancel(t.Context())
			_, done5 := startEnrolled(ctx5, stdout5, stderr5)
			t.Cleanup(func() {
				cancel5()
				<-done5
			})
			assertServiceLogText(t, errPath, "")
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "INTR-PUBLISH-016")
			assertServiceLogText(t, rotatedLogPath(errPath, 2), "LOWER-ROTATE-016")
			reconciledPublishMarkerRaw, err := os.ReadFile(slot1MarkerPath)
			if err != nil {
				t.Fatalf("read reconciled publish slot-1 marker: %v", err)
			}
			if fields := strings.Fields(string(reconciledPublishMarkerRaw)); len(fields) != 6 || fields[0] != "owned" || fields[2] != "1" {
				t.Fatalf("reconciled publish slot-1 marker = %q, want 6-field owned marker for slot 1", string(reconciledPublishMarkerRaw))
			}
			if _, err := os.Stat(rotatedLogPath(errPath, 3)); !os.IsNotExist(err) {
				t.Fatalf("unexpected third backup after interrupted-publish recovery: %v", err)
			}
			if _, err := stderr5.WriteString("post-interrupt"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "post-interrupt")
			cancel5()
			if err := <-done5; !errors.Is(err, context.Canceled) {
				t.Fatalf("fifth run exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stdout5.Close(), stderr5.Close()); err != nil {
				t.Fatal(err)
			}

			// Interrupted publication followed by additional appends before restart must preserve
			// both the preceding backup (.2) and the newly appended carryover bytes in active.
			stdoutCarry := openServiceLogFixture(t, outPath)
			stderrCarry := openServiceLogFixture(t, errPath)
			if _, err := stderrCarry.WriteString(strings.Repeat("c", 32) + "CARRY-PUBLIS-016"); err != nil {
				t.Fatal(err)
			}
			interruptedCarryLog := serviceLog{
				path:   errPath,
				stream: stderrCarry,
				onPublishAfterMove: func(name string) error {
					if name == filepath.Base(rotatedLogPath(errPath, 1)) {
						return errPublishInterrupt
					}
					return nil
				},
			}
			if err := interruptedCarryLog.retain(logRotation{MaxSizeBytes: int64(loweredMaxSize), MaxBackups: maxBackups}); !errors.Is(err, errPublishInterrupt) {
				t.Fatalf("interrupted carry publish retain error = %v, want %v", err, errPublishInterrupt)
			}
			if err := interruptedCarryLog.close(); err != nil {
				t.Fatalf("close interruptedCarryLog: %v", err)
			}
			if _, err := stderrCarry.WriteString("TAIL-CARRY"); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(stdoutCarry.Close(), stderrCarry.Close()); err != nil {
				t.Fatal(err)
			}
			stdoutCarryRecover := openServiceLogFixture(t, outPath)
			defer stdoutCarryRecover.Close()
			stderrCarryRecover := openServiceLogFixture(t, errPath)
			defer stderrCarryRecover.Close()
			ctxCarry, cancelCarry := context.WithCancel(t.Context())
			_, doneCarry := startEnrolled(ctxCarry, stdoutCarryRecover, stderrCarryRecover)
			t.Cleanup(func() {
				cancelCarry()
				<-doneCarry
			})
			assertServiceLogText(t, errPath, "TAIL-CARRY")
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "CARRY-PUBLIS-016")
			assertServiceLogText(t, rotatedLogPath(errPath, 2), "INTR-PUBLISH-016")
			if _, err := stderrCarryRecover.WriteString("+ok"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "TAIL-CARRY+ok")
			cancelCarry()
			if err := <-doneCarry; !errors.Is(err, context.Canceled) {
				t.Fatalf("carryover recovery run exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stdoutCarryRecover.Close(), stderrCarryRecover.Close()); err != nil {
				t.Fatal(err)
			}

			stdoutTruncInterrupt := openServiceLogFixture(t, outPath)
			stderrTruncInterrupt := openServiceLogFixture(t, errPath)
			if _, err := stderrTruncInterrupt.WriteString(strings.Repeat("t", 32) + "TRUNC-PUBLIS-016"); err != nil {
				t.Fatal(err)
			}
			errPublishTruncateInterrupt := errors.New("interrupted immediately after active-file truncation")
			var publishTruncateSnapName string
			interruptedTruncateLog := serviceLog{
				path:   errPath,
				stream: stderrTruncInterrupt,
				onPublishAfterMove: func(name string) error {
					if name == filepath.Base(rotatedLogPath(errPath, 1)) {
						_, err := stderrTruncInterrupt.WriteString("POST-MOVE-10")
						return err
					}
					return nil
				},
				onPublishAfterTruncate: func(snapshotName string) error {
					publishTruncateSnapName = snapshotName
					return errPublishTruncateInterrupt
				},
			}
			if err := interruptedTruncateLog.retain(logRotation{MaxSizeBytes: int64(loweredMaxSize), MaxBackups: maxBackups}); !errors.Is(err, errPublishTruncateInterrupt) {
				t.Fatalf("interrupted post-truncate publish retain error = %v, want %v", err, errPublishTruncateInterrupt)
			}
			if err := interruptedTruncateLog.close(); err != nil {
				t.Fatalf("close interruptedTruncateLog: %v", err)
			}
			if publishTruncateSnapName == "" {
				t.Fatal("expected staged carryover snapshot before post-truncate interruption")
			}
			assertServiceLogText(t, errPath, "")
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "TRUNC-PUBLIS-016")
			assertServiceLogText(t, rotatedLogPath(errPath, 2), "CARRY-PUBLIS-016")
			publishCompactMarkerPath := filepath.Join(filepath.Dir(errPath), serviceLogCompactMarkerName(filepath.Base(errPath)))
			if _, err := os.Lstat(publishCompactMarkerPath); err != nil {
				t.Fatalf("compact marker missing after post-truncate interruption: %v", err)
			}
			publishTruncateSnapPath := filepath.Join(filepath.Dir(errPath), publishTruncateSnapName)
			if _, err := os.Lstat(publishTruncateSnapPath); err != nil {
				t.Fatalf("carryover snapshot missing after post-truncate interruption: %v", err)
			}
			if err := errors.Join(stdoutTruncInterrupt.Close(), stderrTruncInterrupt.Close()); err != nil {
				t.Fatal(err)
			}

			stdoutTruncRecover := openServiceLogFixture(t, outPath)
			defer stdoutTruncRecover.Close()
			stderrTruncRecover := openServiceLogFixture(t, errPath)
			defer stderrTruncRecover.Close()
			ctxTruncRecover, cancelTruncRecover := context.WithCancel(t.Context())
			_, doneTruncRecover := startEnrolled(ctxTruncRecover, stdoutTruncRecover, stderrTruncRecover)
			t.Cleanup(func() {
				cancelTruncRecover()
				<-doneTruncRecover
			})
			assertServiceLogText(t, errPath, "POST-MOVE-10")
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "TRUNC-PUBLIS-016")
			assertServiceLogText(t, rotatedLogPath(errPath, 2), "CARRY-PUBLIS-016")
			reconciledTruncMarkerRaw, err := os.ReadFile(slot1MarkerPath)
			if err != nil {
				t.Fatalf("read reconciled post-truncate slot-1 marker: %v", err)
			}
			if fields := strings.Fields(string(reconciledTruncMarkerRaw)); len(fields) != 6 || fields[0] != "owned" || fields[2] != "1" {
				t.Fatalf("reconciled post-truncate slot-1 marker = %q, want 6-field owned marker for slot 1", string(reconciledTruncMarkerRaw))
			}
			if _, err := os.Lstat(publishCompactMarkerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("compact marker lstat after post-truncate recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := os.Lstat(publishTruncateSnapPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("carryover snapshot lstat after post-truncate recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := stderrTruncRecover.WriteString("+ok"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "POST-MOVE-10+ok")
			cancelTruncRecover()
			if err := <-doneTruncRecover; !errors.Is(err, context.Canceled) {
				t.Fatalf("post-truncate carryover recovery run exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stdoutTruncRecover.Close(), stderrTruncRecover.Close()); err != nil {
				t.Fatal(err)
			}

			// Published .1 replaced before finishPendingTruncateInRoot clears the active stream
			// must leave the foreign .1 and active tail intact and keep the original descriptor appendable.
			stdoutReplacePublish := openServiceLogFixture(t, outPath)
			stderrReplacePublish := openServiceLogFixture(t, errPath)
			if _, err := stderrReplacePublish.WriteString(strings.Repeat("r", 32) + "REPL-PUBLISH-016"); err != nil {
				t.Fatal(err)
			}
			var replacedSlot1Info os.FileInfo
			replacedPublishLog := serviceLog{
				path:   errPath,
				stream: stderrReplacePublish,
				onPublishAfterMove: func(name string) error {
					if name != filepath.Base(rotatedLogPath(errPath, 1)) {
						return nil
					}
					slot1Path := rotatedLogPath(errPath, 1)
					if err := os.Remove(slot1Path); err != nil {
						return err
					}
					if err := os.WriteFile(slot1Path, []byte("replaced-after-publish"), 0o600); err != nil {
						return err
					}
					var statErr error
					replacedSlot1Info, statErr = os.Lstat(slot1Path)
					return statErr
				},
			}
			if err := replacedPublishLog.retain(logRotation{MaxSizeBytes: int64(loweredMaxSize), MaxBackups: maxBackups}); err != nil {
				t.Fatalf("replaced-publish retain error = %v, want nil", err)
			}
			if err := replacedPublishLog.close(); err != nil {
				t.Fatalf("close replacedPublishLog: %v", err)
			}
			if replacedSlot1Info == nil {
				t.Fatal("onPublishAfterMove did not replace .1")
			}
			afterReplacedSlot1Info, err := os.Lstat(rotatedLogPath(errPath, 1))
			if err != nil || !os.SameFile(replacedSlot1Info, afterReplacedSlot1Info) {
				t.Fatalf("replaced .1 identity changed: err=%v", err)
			}
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "replaced-after-publish")
			activeAfterReplacedPublish, err := os.ReadFile(errPath)
			if err != nil || !strings.HasSuffix(string(activeAfterReplacedPublish), "REPL-PUBLISH-016") {
				t.Fatalf("active log after .1 replacement = %q, %v; want untruncated suffix REPL-PUBLISH-016", string(activeAfterReplacedPublish), err)
			}
			if _, err := stderrReplacePublish.WriteString("+still-open"); err != nil {
				t.Fatal(err)
			}
			activeAfterReplacedAppend, err := os.ReadFile(errPath)
			if err != nil || !strings.HasSuffix(string(activeAfterReplacedAppend), "REPL-PUBLISH-016+still-open") {
				t.Fatalf("active log append after .1 replacement = %q, %v; want suffix REPL-PUBLISH-016+still-open", string(activeAfterReplacedAppend), err)
			}
			if err := errors.Join(stdoutReplacePublish.Close(), stderrReplacePublish.Close()); err != nil {
				t.Fatal(err)
			}

			for _, markerCase := range []struct {
				name           string
				replaceInstall bool
			}{
				{name: "active-marker-foreign-install", replaceInstall: true},
				{name: "active-marker-foreign-stream", replaceInstall: false},
			} {
				markerRoot := t.TempDir()
				markerConfigPath := filepath.Join(markerRoot, "global.yaml")
				_, markerErrPath := service.LogPaths(service.Config{ConfigPath: markerConfigPath})
				markerErrStream := openServiceLogFixture(t, markerErrPath)
				if _, err := markerErrStream.WriteString(strings.Repeat("a", 32) + "MARKER-CHANGE-16"); err != nil {
					t.Fatal(err)
				}
				markerDir := filepath.Dir(markerErrPath)
				markerBase := filepath.Base(markerErrPath)
				markerPath := filepath.Join(markerDir, service.ActiveLogMarkerName(markerBase))
				origInstallID, err := service.ActiveLogInstallIdentity(markerDir, markerBase)
				if err != nil {
					t.Fatal(err)
				}
				markerStreamInfo, err := markerErrStream.Stat()
				if err != nil {
					t.Fatal(err)
				}
				origStreamID, ok := service.FileIdentity(markerErrStream, markerStreamInfo)
				if !ok || origStreamID == "" {
					t.Fatal("FileIdentity returned empty")
				}
				replacementMarker := fmt.Sprintf("active %s %s\n", origInstallID, "foreign-stream-id")
				if markerCase.replaceInstall {
					replacementMarker = fmt.Sprintf("active %s %s\n", "foreign-install-id", origStreamID)
				}
				replacedMarker := false
				markerChangeLog := serviceLog{
					path:   markerErrPath,
					stream: markerErrStream,
					onPublishAfterMove: func(name string) error {
						if name != filepath.Base(rotatedLogPath(markerErrPath, 1)) {
							return nil
						}
						replacedMarker = true
						return os.WriteFile(markerPath, []byte(replacementMarker), 0o600)
					},
				}
				if err := markerChangeLog.retain(logRotation{MaxSizeBytes: int64(loweredMaxSize), MaxBackups: maxBackups}); err != nil {
					t.Fatalf("%s retain error = %v, want nil", markerCase.name, err)
				}
				if err := markerChangeLog.close(); err != nil {
					t.Fatalf("%s close error = %v", markerCase.name, err)
				}
				if !replacedMarker {
					t.Fatalf("%s: onPublishAfterMove did not replace active marker", markerCase.name)
				}
				activeAfterMarkerChange, err := os.ReadFile(markerErrPath)
				if err != nil || !strings.HasSuffix(string(activeAfterMarkerChange), "MARKER-CHANGE-16") {
					t.Fatalf("%s: active log after active-marker change = %q, %v; want untruncated suffix MARKER-CHANGE-16", markerCase.name, string(activeAfterMarkerChange), err)
				}
				if _, err := markerErrStream.WriteString("+still-open"); err != nil {
					t.Fatalf("%s: append after active-marker change: %v", markerCase.name, err)
				}
				activeAfterMarkerAppend, err := os.ReadFile(markerErrPath)
				if err != nil || !strings.HasSuffix(string(activeAfterMarkerAppend), "MARKER-CHANGE-16+still-open") {
					t.Fatalf("%s: active log append after active-marker change = %q, %v; want suffix MARKER-CHANGE-16+still-open", markerCase.name, string(activeAfterMarkerAppend), err)
				}
				if err := markerErrStream.Close(); err != nil {
					t.Fatal(err)
				}
			}

			// Genuinely foreign unmarked .1 on the same sealed installation must still be refused.
			if err := os.Remove(rotatedLogPath(errPath, 1)); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(slot1MarkerPath); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rotatedLogPath(errPath, 1), []byte("foreign-slot-one"), 0o600); err != nil {
				t.Fatal(err)
			}
			foreignSlot1Info, err := os.Lstat(rotatedLogPath(errPath, 1))
			if err != nil {
				t.Fatal(err)
			}
			stdout6 := openServiceLogFixture(t, outPath)
			defer stdout6.Close()
			stderr6 := openServiceLogFixture(t, errPath)
			defer stderr6.Close()
			if _, err := stderr6.WriteString(strings.Repeat("f", 32) + "FOREIGN-BLOCK-16"); err != nil {
				t.Fatal(err)
			}
			ctx6, cancel6 := context.WithCancel(t.Context())
			_, done6 := startEnrolled(ctx6, stdout6, stderr6)
			t.Cleanup(func() {
				cancel6()
				<-done6
			})
			afterForeignSlot1Info, err := os.Lstat(rotatedLogPath(errPath, 1))
			if err != nil || !os.SameFile(foreignSlot1Info, afterForeignSlot1Info) {
				t.Fatalf("genuinely foreign .1 identity changed: err=%v", err)
			}
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "foreign-slot-one")
			assertServiceLogText(t, errPath, "FOREIGN-BLOCK-16")
			if _, err := stderr6.WriteString("-kept"); err != nil {
				t.Fatal(err)
			}
			activeWithForeignAppended, err := os.ReadFile(errPath)
			if err != nil || !strings.HasSuffix(string(activeWithForeignAppended), "FOREIGN-BLOCK-16-kept") {
				t.Fatalf("active log append with foreign .1 = %q, %v; want suffix FOREIGN-BLOCK-16-kept", string(activeWithForeignAppended), err)
			}
			cancel6()
			if err := <-done6; !errors.Is(err, context.Canceled) {
				t.Fatalf("sixth run exit = %v, want context.Canceled", err)
			}

			// Published backup replaced between passes (maxBackups = 1):
			// verify periodic maintenance and restart keep the replacement's path, identity, and bytes intact.
			replaceRoot := t.TempDir()
			replaceConfigPath := filepath.Join(replaceRoot, "global.yaml")
			replaceMaxSize := 32
			replaceMaxBackups := 1
			if err := globalconfig.Write(replaceConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &replaceMaxSize,
				LogMaxBackups:   &replaceMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			replaceOutPath, replaceErrPath := service.LogPaths(service.Config{ConfigPath: replaceConfigPath})
			replaceStdout := openServiceLogFixture(t, replaceOutPath)
			defer replaceStdout.Close()
			replaceStderr := openServiceLogFixture(t, replaceErrPath)
			defer replaceStderr.Close()
			if _, err := replaceStderr.WriteString(strings.Repeat("p", 64) + "PUBLISHED-ERR-16"); err != nil {
				t.Fatal(err)
			}
			startReplaceEnrolled := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", replaceConfigPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("enrolled runner stopped before activation: %w", err)
					default:
						return errors.New("enrolled runner has not activated")
					}
				})
				return controller, done
			}

			rCtx1, rCancel1 := context.WithCancel(t.Context())
			_, rDone1 := startReplaceEnrolled(rCtx1, replaceStdout, replaceStderr)
			t.Cleanup(func() {
				rCancel1()
				<-rDone1
			})

			replaceBackup1 := rotatedLogPath(replaceErrPath, 1)
			assertServiceLogText(t, replaceErrPath, "")
			b1Data, err := os.ReadFile(replaceBackup1)
			if err != nil || len(b1Data) != replaceMaxSize || !strings.HasSuffix(string(b1Data), "PUBLISHED-ERR-16") {
				t.Fatalf("published err.1 = %q, %v; want len %d ending with PUBLISHED-ERR-16", string(b1Data), err, replaceMaxSize)
			}

			movedAside := filepath.Join(t.TempDir(), "moved-aside.log")
			if err := os.Rename(replaceBackup1, movedAside); err != nil {
				t.Fatal(err)
			}
			replacementBody := strings.Repeat("F", replaceMaxSize) + "-foreign-replacement-kept-intact"
			if err := os.WriteFile(replaceBackup1, []byte(replacementBody), 0o600); err != nil {
				t.Fatal(err)
			}
			replacementInfo, err := os.Lstat(replaceBackup1)
			if err != nil {
				t.Fatal(err)
			}
			overBudgetErr := strings.Repeat("x", 64) + "NEXT-OVER-ERR-16"
			if _, err := replaceStderr.WriteString(overBudgetErr); err != nil {
				t.Fatal(err)
			}
			// Drive two stdout rotations to guarantee at least one full periodic maintenance pass
			// ran retain() on stderr after the replacement and over-budget write.
			for tick, marker := range []string{"TICK-1-OUT-00016", "TICK-2-OUT-00016"} {
				if _, err := replaceStdout.WriteString(strings.Repeat("t", 64) + marker); err != nil {
					t.Fatal(err)
				}
				testenv.WaitUntil(t, rCtx1, func() error {
					out1, err := os.ReadFile(rotatedLogPath(replaceOutPath, 1))
					if err != nil {
						return err
					}
					if !strings.HasSuffix(string(out1), marker) {
						return fmt.Errorf("tick %d: out.1 = %q, waiting for %s", tick+1, string(out1), marker)
					}
					activeOut, err := os.ReadFile(replaceOutPath)
					if err != nil {
						return err
					}
					if len(activeOut) != 0 {
						return fmt.Errorf("tick %d: active out log size = %d, waiting for truncate", tick+1, len(activeOut))
					}
					return nil
				})
			}

			assertReplacementPreserved := func(stage string) {
				t.Helper()
				assertServiceLogText(t, replaceBackup1, replacementBody)
				gotInfo, err := os.Lstat(replaceBackup1)
				if err != nil {
					t.Fatalf("%s: lstat err.1: %v", stage, err)
				}
				if !os.SameFile(gotInfo, replacementInfo) {
					t.Fatalf("%s: replacement err.1 identity changed", stage)
				}
			}
			assertReplacementPreserved("after periodic maintenance")

			rCancel1()
			if err := <-rDone1; !errors.Is(err, context.Canceled) {
				t.Fatalf("replace run 1 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(replaceStdout.Close(), replaceStderr.Close()); err != nil {
				t.Fatal(err)
			}

			replaceStdout2 := openServiceLogFixture(t, replaceOutPath)
			defer replaceStdout2.Close()
			replaceStderr2 := openServiceLogFixture(t, replaceErrPath)
			defer replaceStderr2.Close()
			rCtx2, rCancel2 := context.WithCancel(t.Context())
			_, rDone2 := startReplaceEnrolled(rCtx2, replaceStdout2, replaceStderr2)
			t.Cleanup(func() {
				rCancel2()
				<-rDone2
			})
			assertReplacementPreserved("after restart")
			overBudgetErrTail := overBudgetErr[len(overBudgetErr)-replaceMaxSize:]
			assertServiceLogText(t, replaceErrPath, overBudgetErrTail)
			if _, err := replaceStderr2.WriteString("-still-writable"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, replaceErrPath, overBudgetErrTail+"-still-writable")
			rCancel2()
			if err := <-rDone2; !errors.Is(err, context.Canceled) {
				t.Fatalf("replace run 2 exit = %v, want context.Canceled", err)
			}
			prevErrInfo, err := os.Lstat(replaceErrPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(replaceStdout2.Close(), replaceStderr2.Close()); err != nil {
				t.Fatal(err)
			}

			activeAside := filepath.Join(t.TempDir(), "active-aside.log")
			if err := os.Rename(replaceErrPath, activeAside); err != nil {
				t.Fatal(err)
			}
			replaceStdout3 := openServiceLogFixture(t, replaceOutPath)
			defer replaceStdout3.Close()
			replaceStderr3, err := service.OpenRegularServiceLog(replaceErrPath)
			if err != nil {
				t.Fatal(err)
			}
			defer replaceStderr3.Close()
			newErrInfo, err := os.Lstat(replaceErrPath)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(prevErrInfo, newErrInfo) {
				t.Fatal("expected newly created active stderr inode after rename aside")
			}
			assertServiceLogText(t, replaceErrPath, "")
			rCtx3, rCancel3 := context.WithCancel(t.Context())
			_, rDone3 := startReplaceEnrolled(rCtx3, replaceStdout3, replaceStderr3)
			t.Cleanup(func() {
				rCancel3()
				<-rDone3
			})
			driveReplaceOutTicks := func(markers ...string) {
				t.Helper()
				for i, marker := range markers {
					if _, err := replaceStdout3.WriteString(strings.Repeat("t", 64) + marker); err != nil {
						t.Fatal(err)
					}
					testenv.WaitUntil(t, rCtx3, func() error {
						out1, err := os.ReadFile(rotatedLogPath(replaceOutPath, 1))
						if err != nil {
							return err
						}
						if !strings.HasSuffix(string(out1), marker) {
							return fmt.Errorf("tick %d: out.1 = %q, waiting for %s", i+1, string(out1), marker)
						}
						activeOut, err := os.ReadFile(replaceOutPath)
						if err != nil {
							return err
						}
						if len(activeOut) != 0 {
							return fmt.Errorf("tick %d: active out log size = %d, waiting for truncate", i+1, len(activeOut))
						}
						return nil
					})
				}
			}
			driveReplaceOutTicks("TICK-3-OUT-00016", "TICK-4-OUT-00016")
			assertReplacementPreserved("after restart with fresh empty active file")
			freshAppend := "fresh-active-append"
			if _, err := replaceStderr3.WriteString(freshAppend); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, replaceErrPath, freshAppend)
			recreatedOverBudgetErr := strings.Repeat("n", 64) + "NEW-INODE-ERR-16"
			if _, err := replaceStderr3.WriteString(recreatedOverBudgetErr); err != nil {
				t.Fatal(err)
			}
			driveReplaceOutTicks("TICK-5-OUT-00016", "TICK-6-OUT-00016")
			assertReplacementPreserved("after over-budget write on recreated active inode")
			recreatedTail := recreatedOverBudgetErr[len(recreatedOverBudgetErr)-replaceMaxSize:]
			assertServiceLogText(t, replaceErrPath, recreatedTail)
			if _, err := replaceStderr3.WriteString("-new-inode-writable"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, replaceErrPath, recreatedTail+"-new-inode-writable")
			if err := os.Remove(replaceBackup1); err != nil {
				t.Fatal(err)
			}
			testenv.WaitUntil(t, rCtx3, func() error {
				b1, err := os.ReadFile(replaceBackup1)
				if err != nil {
					return err
				}
				if !strings.HasSuffix(string(b1), "-new-inode-writable") {
					return fmt.Errorf("recovered err.1 = %q, waiting for rotation after replacement removal", string(b1))
				}
				activeErr, err := os.ReadFile(replaceErrPath)
				if err != nil {
					return err
				}
				if len(activeErr) != 0 {
					return fmt.Errorf("active err log size = %d, waiting for truncate after recovery", len(activeErr))
				}
				return nil
			})
			assertServiceLogText(t, replaceErrPath, "")
			rCancel3()
			if err := <-rDone3; !errors.Is(err, context.Canceled) {
				t.Fatalf("replace run 3 exit = %v, want context.Canceled", err)
			}

			preRotOneRoot := t.TempDir()
			preRotOneConfigPath := filepath.Join(preRotOneRoot, "global.yaml")
			preRotOneMaxSize := 32
			preRotOneMaxBackups := 1
			if err := globalconfig.Write(preRotOneConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &preRotOneMaxSize,
				LogMaxBackups:   &preRotOneMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			preRotOneOutPath, preRotOneErrPath := service.LogPaths(service.Config{ConfigPath: preRotOneConfigPath})
			preRotOneStdout, err := service.OpenRegularServiceLog(preRotOneOutPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(pre-rot-one out) error = %v", err)
			}
			defer preRotOneStdout.Close()
			preRotOneStderr, err := service.OpenRegularServiceLog(preRotOneErrPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(pre-rot-one err) error = %v", err)
			}
			defer preRotOneStderr.Close()
			if _, err := preRotOneStderr.WriteString("pre-rot-one-active"); err != nil {
				t.Fatal(err)
			}
			startPreRotOneEnrolled := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", preRotOneConfigPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("pre-rot-one enrolled runner stopped before activation: %w", err)
					default:
						return errors.New("pre-rot-one enrolled runner has not activated")
					}
				})
				return controller, done
			}
			drivePreRotOneOutTicks := func(runCtx context.Context, outStream *os.File, markers ...string) {
				t.Helper()
				for i, marker := range markers {
					if _, err := outStream.WriteString(strings.Repeat("t", 64) + marker); err != nil {
						t.Fatal(err)
					}
					testenv.WaitUntil(t, runCtx, func() error {
						out1, err := os.ReadFile(rotatedLogPath(preRotOneOutPath, 1))
						if err != nil {
							return err
						}
						if !strings.HasSuffix(string(out1), marker) {
							return fmt.Errorf("pre-rot-one tick %d: out.1 = %q, waiting for %s", i+1, string(out1), marker)
						}
						activeOut, err := os.ReadFile(preRotOneOutPath)
						if err != nil {
							return err
						}
						if len(activeOut) != 0 {
							return fmt.Errorf("pre-rot-one tick %d: active out log size = %d, waiting for truncate", i+1, len(activeOut))
						}
						return nil
					})
				}
			}

			poCtx1, poCancel1 := context.WithCancel(t.Context())
			_, poDone1 := startPreRotOneEnrolled(poCtx1, preRotOneStdout, preRotOneStderr)
			t.Cleanup(func() {
				poCancel1()
				<-poDone1
			})
			assertServiceLogText(t, preRotOneErrPath, "pre-rot-one-active")
			preRotOneBackup1 := rotatedLogPath(preRotOneErrPath, 1)
			if _, err := os.Lstat(preRotOneBackup1); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no first stderr rotation yet, got err=%v", err)
			}
			poCancel1()
			if err := <-poDone1; !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-rot-one run 1 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(preRotOneStdout.Close(), preRotOneStderr.Close()); err != nil {
				t.Fatal(err)
			}

			preRotOneForeignBody := strings.Repeat("F", 80) + "FOREIGN-96-BYTES"
			if err := os.WriteFile(preRotOneBackup1, []byte(preRotOneForeignBody), 0o600); err != nil {
				t.Fatal(err)
			}
			preRotOneForeignInfo, err := os.Lstat(preRotOneBackup1)
			if err != nil {
				t.Fatal(err)
			}

			preRotOneStdout2, err := service.OpenRegularServiceLog(preRotOneOutPath)
			if err != nil {
				t.Fatalf("reopen pre-rot-one out: %v", err)
			}
			defer preRotOneStdout2.Close()
			preRotOneStderr2, err := service.OpenRegularServiceLog(preRotOneErrPath)
			if err != nil {
				t.Fatalf("reopen pre-rot-one err: %v", err)
			}
			defer preRotOneStderr2.Close()
			preRotOneOverBudget := strings.Repeat("p", 64) + "PRE-ROT-ONE-0016"
			if _, err := preRotOneStderr2.WriteString(preRotOneOverBudget); err != nil {
				t.Fatal(err)
			}

			poCtx2, poCancel2 := context.WithCancel(t.Context())
			_, poDone2 := startPreRotOneEnrolled(poCtx2, preRotOneStdout2, preRotOneStderr2)
			t.Cleanup(func() {
				poCancel2()
				<-poDone2
			})
			drivePreRotOneOutTicks(poCtx2, preRotOneStdout2, "PREROT-1-OUT-016", "PREROT-2-OUT-016")
			assertServiceLogText(t, preRotOneBackup1, preRotOneForeignBody)
			gotPreRotOneForeignInfo, err := os.Lstat(preRotOneBackup1)
			if err != nil {
				t.Fatalf("lstat foreign err.1 after restart: %v", err)
			}
			if !os.SameFile(gotPreRotOneForeignInfo, preRotOneForeignInfo) {
				t.Fatal("foreign err.1 inode changed after active-marker loss restart")
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(preRotOneErrPath), serviceLogSlotMarkerName(filepath.Base(preRotOneErrPath), 1))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no slot-1 marker for foreign .1, got err=%v", err)
			}
			preRotOneTail := preRotOneOverBudget[len(preRotOneOverBudget)-preRotOneMaxSize:]
			assertServiceLogText(t, preRotOneErrPath, preRotOneTail)
			if _, err := preRotOneStderr2.WriteString("-writable"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, preRotOneErrPath, preRotOneTail+"-writable")
			poCancel2()
			if err := <-poDone2; !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-rot-one run 2 exit = %v, want context.Canceled", err)
			}

			// Upgrade case: an oversized active stream beside five unmarked, base-format rotations.
			// Preserve all five unmarked backups untouched while maintenance and restart keep the
			// verified active stream within budget, retain bounded diagnostics, and accept appends.
			upgradeRoot := t.TempDir()
			upgradeConfigPath := filepath.Join(upgradeRoot, "global.yaml")
			upgradeMaxSize := 32
			upgradeMaxBackups := 5
			if err := globalconfig.Write(upgradeConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &upgradeMaxSize,
				LogMaxBackups:   &upgradeMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			upgradeOutPath, upgradeErrPath := service.LogPaths(service.Config{ConfigPath: upgradeConfigPath})
			upgradeStdout := openServiceLogFixture(t, upgradeOutPath)
			defer upgradeStdout.Close()
			upgradeStderr := openServiceLogFixture(t, upgradeErrPath)
			defer upgradeStderr.Close()
			upgradeInitPayload := strings.Repeat("u", 96) + "UPGRADE-INIT-016"
			if _, err := upgradeStderr.WriteString(upgradeInitPayload); err != nil {
				t.Fatal(err)
			}
			type unmarkedBackupExpectation struct {
				index int
				path  string
				body  string
				info  os.FileInfo
			}
			unmarkedBackups := make([]unmarkedBackupExpectation, 0, upgradeMaxBackups)
			for idx := 1; idx <= upgradeMaxBackups; idx++ {
				backupPath := rotatedLogPath(upgradeErrPath, idx)
				body := fmt.Sprintf("%sBASE-ROTATION-%02d", strings.Repeat("b", 48), idx)
				if err := os.WriteFile(backupPath, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				info, err := os.Lstat(backupPath)
				if err != nil {
					t.Fatal(err)
				}
				unmarkedBackups = append(unmarkedBackups, unmarkedBackupExpectation{
					index: idx,
					path:  backupPath,
					body:  body,
					info:  info,
				})
			}
			assertUnmarkedBackupsPreserved := func(stage string) {
				t.Helper()
				for _, b := range unmarkedBackups {
					assertServiceLogText(t, b.path, b.body)
					gotInfo, err := os.Lstat(b.path)
					if err != nil {
						t.Fatalf("%s: lstat %s: %v", stage, filepath.Base(b.path), err)
					}
					if !os.SameFile(gotInfo, b.info) {
						t.Fatalf("%s: unmarked base-format backup %s identity changed", stage, filepath.Base(b.path))
					}
					markerPath := filepath.Join(filepath.Dir(upgradeErrPath), serviceLogSlotMarkerName(filepath.Base(upgradeErrPath), b.index))
					if _, err := os.Lstat(markerPath); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("%s: unexpected slot marker %s for unmarked backup: %v", stage, filepath.Base(markerPath), err)
					}
				}
			}
			startUpgradeEnrolled := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", upgradeConfigPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("upgrade enrolled runner stopped before activation: %w", err)
					default:
						return errors.New("upgrade enrolled runner has not activated")
					}
				})
				return controller, done
			}

			upCtx1, upCancel1 := context.WithCancel(t.Context())
			_, upDone1 := startUpgradeEnrolled(upCtx1, upgradeStdout, upgradeStderr)
			t.Cleanup(func() {
				upCancel1()
				<-upDone1
			})
			assertServiceLogText(t, upgradeErrPath, upgradeInitPayload[len(upgradeInitPayload)-upgradeMaxSize:])
			assertUnmarkedBackupsPreserved("after upgrade startup")

			upgradeMaintPayload := strings.Repeat("m", 64) + "UPGRADE-MAINT-16"
			if _, err := upgradeStderr.WriteString(upgradeMaintPayload); err != nil {
				t.Fatal(err)
			}
			testenv.WaitUntil(t, upCtx1, func() error {
				active, err := os.ReadFile(upgradeErrPath)
				if err != nil {
					return err
				}
				want := upgradeMaintPayload[len(upgradeMaintPayload)-upgradeMaxSize:]
				if string(active) != want {
					return fmt.Errorf("upgrade active err = %q (len %d), waiting for %q", string(active), len(active), want)
				}
				return nil
			})
			assertUnmarkedBackupsPreserved("after upgrade periodic maintenance")

			upCancel1()
			if err := <-upDone1; !errors.Is(err, context.Canceled) {
				t.Fatalf("upgrade run 1 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(upgradeStdout.Close(), upgradeStderr.Close()); err != nil {
				t.Fatal(err)
			}

			upgradeStdout2 := openServiceLogFixture(t, upgradeOutPath)
			defer upgradeStdout2.Close()
			upgradeStderr2 := openServiceLogFixture(t, upgradeErrPath)
			defer upgradeStderr2.Close()
			upgradeRestartPayload := strings.Repeat("r", 64) + "UPGRADE-RSTRT-16"
			if _, err := upgradeStderr2.WriteString(upgradeRestartPayload); err != nil {
				t.Fatal(err)
			}
			upCtx2, upCancel2 := context.WithCancel(t.Context())
			_, upDone2 := startUpgradeEnrolled(upCtx2, upgradeStdout2, upgradeStderr2)
			t.Cleanup(func() {
				upCancel2()
				<-upDone2
			})
			assertServiceLogText(t, upgradeErrPath, upgradeRestartPayload[len(upgradeRestartPayload)-upgradeMaxSize:])
			assertUnmarkedBackupsPreserved("after upgrade restart")
			if _, err := upgradeStderr2.WriteString("-post-restart"); err != nil {
				t.Fatal(err)
			}
			testenv.WaitUntil(t, upCtx2, func() error {
				active, err := os.ReadFile(upgradeErrPath)
				if err != nil {
					return err
				}
				if len(active) > upgradeMaxSize || !strings.HasSuffix(string(active), "-post-restart") {
					return fmt.Errorf("upgrade post-restart append = %q (len %d), waiting for <=%d ending with -post-restart", string(active), len(active), upgradeMaxSize)
				}
				return nil
			})
			assertUnmarkedBackupsPreserved("after upgrade post-restart append maintenance")
			upCancel2()
			if err := <-upDone2; !errors.Is(err, context.Canceled) {
				t.Fatalf("upgrade run 2 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(upgradeStdout2.Close(), upgradeStderr2.Close()); err != nil {
				t.Fatal(err)
			}

			upgradePostTruncateStderr := openServiceLogFixture(t, upgradeErrPath)
			upgradePostTruncatePayload := strings.Repeat("p", 64) + "PRE-TRUNCATE-016"
			postTruncateSuffix := "-POST-TRUNC"
			duringPublishSuffix := "-DURING-PUB"
			if _, err := upgradePostTruncateStderr.WriteString(upgradePostTruncatePayload); err != nil {
				t.Fatal(err)
			}
			postTruncateLog := &serviceLog{
				path:   upgradeErrPath,
				stream: upgradePostTruncateStderr,
				onCompactAfterTruncate: func(string) error {
					_, err := upgradePostTruncateStderr.WriteString(postTruncateSuffix)
					return err
				},
				onCompactAfterPublish: func(string) error {
					_, err := upgradePostTruncateStderr.WriteString(duringPublishSuffix)
					return err
				},
			}
			if err := postTruncateLog.retain(logRotation{MaxSizeBytes: int64(upgradeMaxSize), MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-truncate compact retain() error = %v", err)
			}
			postTruncateLog.onCompactAfterTruncate = nil
			postTruncateLog.onCompactAfterPublish = nil
			if err := postTruncateLog.retain(logRotation{MaxSizeBytes: int64(upgradeMaxSize), MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-truncate follow-up retain() error = %v", err)
			}
			if err := errors.Join(postTruncateLog.close(), upgradePostTruncateStderr.Close()); err != nil {
				t.Fatal(err)
			}
			postTruncateActive, err := os.ReadFile(upgradeErrPath)
			if err != nil {
				t.Fatal(err)
			}
			wantPostPublishSuffix := postTruncateSuffix + duringPublishSuffix
			if len(postTruncateActive) > upgradeMaxSize || !strings.HasSuffix(string(postTruncateActive), wantPostPublishSuffix) {
				t.Fatalf("post-truncate active err = %q (len %d), want <=%d ending with %q", string(postTruncateActive), len(postTruncateActive), upgradeMaxSize, wantPostPublishSuffix)
			}
			assertUnmarkedBackupsPreserved("after post-truncate compact write")

			upgradeInterruptStderr := openServiceLogFixture(t, upgradeErrPath)
			upgradeInterruptedPayload := strings.Repeat("x", 64) + "INFO:old-INTERRUPTED-0016-tail!!"
			wantInterruptedTail := upgradeInterruptedPayload[len(upgradeInterruptedPayload)-upgradeMaxSize:]
			if _, err := upgradeInterruptStderr.WriteString(upgradeInterruptedPayload); err != nil {
				t.Fatal(err)
			}
			var stagedSnapshotName string
			interruptErr := errors.New("simulated stop after compact truncate")
			interruptLog := &serviceLog{
				path:   upgradeErrPath,
				stream: upgradeInterruptStderr,
				onCompactAfterTruncate: func(snapshotName string) error {
					stagedSnapshotName = snapshotName
					return interruptErr
				},
			}
			if err := interruptLog.retain(logRotation{MaxSizeBytes: int64(upgradeMaxSize), MaxBackups: upgradeMaxBackups}); !errors.Is(err, interruptErr) {
				t.Fatalf("interrupted compact retain() error = %v, want %v", err, interruptErr)
			}
			if err := errors.Join(interruptLog.close(), upgradeInterruptStderr.Close()); err != nil {
				t.Fatal(err)
			}
			if stagedSnapshotName == "" {
				t.Fatal("expected staged compact snapshot before interruption")
			}
			assertServiceLogText(t, upgradeErrPath, "")
			upgradeLogDir := filepath.Dir(upgradeErrPath)
			compactMarkerPath := filepath.Join(upgradeLogDir, serviceLogCompactMarkerName(filepath.Base(upgradeErrPath)))
			if _, err := os.Lstat(compactMarkerPath); err != nil {
				t.Fatalf("compact marker missing after interruption: %v", err)
			}
			stagedSnapshotPath := filepath.Join(upgradeLogDir, stagedSnapshotName)
			if _, err := os.Lstat(stagedSnapshotPath); err != nil {
				t.Fatalf("staged compact snapshot missing after interruption: %v", err)
			}

			upgradeStdout3 := openServiceLogFixture(t, upgradeOutPath)
			upgradeStderr3 := openServiceLogFixture(t, upgradeErrPath)
			prefixStartupWrite := "INFO"
			if _, err := upgradeStderr3.WriteString(prefixStartupWrite); err != nil {
				t.Fatal(err)
			}
			wantRecoveredTail := wantInterruptedTail[len(prefixStartupWrite):] + prefixStartupWrite
			upCtx3, upCancel3 := context.WithCancel(t.Context())
			_, upDone3 := startUpgradeEnrolled(upCtx3, upgradeStdout3, upgradeStderr3)
			t.Cleanup(func() {
				upCancel3()
				<-upDone3
				_ = upgradeStdout3.Close()
				_ = upgradeStderr3.Close()
			})
			assertServiceLogText(t, upgradeErrPath, wantRecoveredTail)
			if _, err := os.Lstat(compactMarkerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("compact marker lstat after recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := os.Lstat(stagedSnapshotPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staged compact snapshot lstat after recovery = %v, want os.ErrNotExist", err)
			}
			assertUnmarkedBackupsPreserved("after interrupted compaction restart recovery")
			if _, err := upgradeStderr3.WriteString("-after-recovery"); err != nil {
				t.Fatal(err)
			}
			testenv.WaitUntil(t, upCtx3, func() error {
				active, err := os.ReadFile(upgradeErrPath)
				if err != nil {
					return err
				}
				if len(active) > upgradeMaxSize || !strings.HasSuffix(string(active), "-after-recovery") {
					return fmt.Errorf("upgrade post-recovery append = %q (len %d), waiting for <=%d ending with -after-recovery", string(active), len(active), upgradeMaxSize)
				}
				return nil
			})
			assertUnmarkedBackupsPreserved("after interrupted compaction post-recovery append")
			upCancel3()
			if err := <-upDone3; !errors.Is(err, context.Canceled) {
				t.Fatalf("upgrade run 3 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(upgradeStdout3.Close(), upgradeStderr3.Close()); err != nil {
				t.Fatal(err)
			}

			smallBudgetStderr := openServiceLogFixture(t, upgradeErrPath)
			if _, err := smallBudgetStderr.WriteString("prefix-INFO:old"); err != nil {
				t.Fatal(err)
			}
			smallInterruptLog := &serviceLog{
				path:   upgradeErrPath,
				stream: smallBudgetStderr,
				onCompactAfterTruncate: func(string) error {
					return interruptErr
				},
			}
			if err := smallInterruptLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); !errors.Is(err, interruptErr) {
				t.Fatalf("8-byte interrupted compact retain() error = %v, want %v", err, interruptErr)
			}
			if _, err := smallBudgetStderr.WriteString("INFO"); err != nil {
				t.Fatal(err)
			}
			smallInterruptLog.onCompactAfterTruncate = nil
			if err := smallInterruptLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("8-byte interrupted compact recovery retain() error = %v", err)
			}
			if err := errors.Join(smallInterruptLog.close(), smallBudgetStderr.Close()); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, ":oldINFO")
			assertUnmarkedBackupsPreserved("after 8-byte prefix-matching interrupted compact recovery")

			publishInterruptStderr := openServiceLogFixture(t, upgradeErrPath)
			if _, err := publishInterruptStderr.WriteString("prefix-INFO:old"); err != nil {
				t.Fatal(err)
			}
			var publishedSnapshotName string
			publishInterruptErr := errors.New("simulated stop after combined compact marker publish")
			publishInterruptLog := &serviceLog{
				path:   upgradeErrPath,
				stream: publishInterruptStderr,
				onCompactAfterTruncate: func(string) error {
					_, err := publishInterruptStderr.WriteString("INFO")
					return err
				},
				onCompactAfterPublish: func(snapshotName string) error {
					publishedSnapshotName = snapshotName
					return publishInterruptErr
				},
			}
			if err := publishInterruptLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); !errors.Is(err, publishInterruptErr) {
				t.Fatalf("post-publish interrupted compact retain() error = %v, want %v", err, publishInterruptErr)
			}
			if err := errors.Join(publishInterruptLog.close(), publishInterruptStderr.Close()); err != nil {
				t.Fatal(err)
			}
			if publishedSnapshotName == "" {
				t.Fatal("expected published combined compact snapshot before interruption")
			}
			assertServiceLogText(t, upgradeErrPath, "INFO")
			if _, err := os.Lstat(compactMarkerPath); err != nil {
				t.Fatalf("compact marker missing after post-publish interruption: %v", err)
			}
			publishedSnapshotPath := filepath.Join(upgradeLogDir, publishedSnapshotName)
			if _, err := os.Lstat(publishedSnapshotPath); err != nil {
				t.Fatalf("published combined snapshot missing after interruption: %v", err)
			}
			publishRecoverStderr := openServiceLogFixture(t, upgradeErrPath)
			publishRecoverLog := &serviceLog{
				path:   upgradeErrPath,
				stream: publishRecoverStderr,
			}
			if err := publishRecoverLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-publish interrupted compact recovery retain() error = %v", err)
			}
			assertServiceLogText(t, upgradeErrPath, ":oldINFO")
			if _, err := os.Lstat(compactMarkerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("compact marker lstat after post-publish recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := os.Lstat(publishedSnapshotPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published combined snapshot lstat after recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := publishRecoverStderr.WriteString("-next"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, ":oldINFO-next")
			if err := publishRecoverLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-publish recovery follow-up retain() error = %v", err)
			}
			if err := errors.Join(publishRecoverLog.close(), publishRecoverStderr.Close()); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "NFO-next")
			assertUnmarkedBackupsPreserved("after 8-byte post-publish interrupted compact recovery")

			secondTruncateStderr := openServiceLogFixture(t, upgradeErrPath)
			if _, err := secondTruncateStderr.WriteString("prefix-INFO:old"); err != nil {
				t.Fatal(err)
			}
			var secondTruncateSnapshotName string
			secondTruncateInterruptErr := errors.New("simulated stop after second compact truncate")
			secondTruncateLog := &serviceLog{
				path:   upgradeErrPath,
				stream: secondTruncateStderr,
				onCompactAfterTruncate: func(string) error {
					_, err := secondTruncateStderr.WriteString("INFO")
					return err
				},
				onCompactAfterPublish: func(string) error {
					_, err := secondTruncateStderr.WriteString("!")
					return err
				},
				onCompactAfterRestore: func(snapshotName string) error {
					secondTruncateSnapshotName = snapshotName
					return secondTruncateInterruptErr
				},
			}
			if err := secondTruncateLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); !errors.Is(err, secondTruncateInterruptErr) {
				t.Fatalf("second-truncate interrupted compact retain() error = %v, want %v", err, secondTruncateInterruptErr)
			}
			if err := errors.Join(secondTruncateLog.close(), secondTruncateStderr.Close()); err != nil {
				t.Fatal(err)
			}
			if secondTruncateSnapshotName == "" {
				t.Fatal("expected published compact snapshot before second-truncate interruption")
			}
			assertServiceLogText(t, upgradeErrPath, "oldINFO!")
			if _, err := os.Lstat(compactMarkerPath); err != nil {
				t.Fatalf("compact marker missing after second-truncate interruption: %v", err)
			}
			secondTruncateSnapshotPath := filepath.Join(upgradeLogDir, secondTruncateSnapshotName)
			if _, err := os.Lstat(secondTruncateSnapshotPath); err != nil {
				t.Fatalf("published compact snapshot missing after second-truncate interruption: %v", err)
			}
			secondTruncateRecoverStderr := openServiceLogFixture(t, upgradeErrPath)
			secondTruncateRecoverLog := &serviceLog{
				path:   upgradeErrPath,
				stream: secondTruncateRecoverStderr,
			}
			if err := secondTruncateRecoverLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("second-truncate interrupted compact recovery retain() error = %v", err)
			}
			assertServiceLogText(t, upgradeErrPath, "oldINFO!")
			if _, err := os.Lstat(compactMarkerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("compact marker lstat after second-truncate recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := os.Lstat(secondTruncateSnapshotPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published compact snapshot lstat after second-truncate recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := secondTruncateRecoverStderr.WriteString("-next"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "oldINFO!-next")
			if err := secondTruncateRecoverLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("second-truncate recovery follow-up retain() error = %v", err)
			}
			if err := errors.Join(secondTruncateRecoverLog.close(), secondTruncateRecoverStderr.Close()); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "FO!-next")
			assertUnmarkedBackupsPreserved("after 8-byte second-truncate interrupted compact recovery")

			postSecondTruncateStderr := openServiceLogFixture(t, upgradeErrPath)
			if _, err := postSecondTruncateStderr.WriteString("prefix-INFO:old"); err != nil {
				t.Fatal(err)
			}
			postSecondTruncateLog := &serviceLog{
				path:   upgradeErrPath,
				stream: postSecondTruncateStderr,
				onCompactAfterTruncate: func(string) error {
					_, err := postSecondTruncateStderr.WriteString("INFO")
					return err
				},
				onCompactAfterPublish: func(string) error {
					_, err := postSecondTruncateStderr.WriteString("!")
					return err
				},
				onCompactAfterRestore: func(string) error {
					_, err := postSecondTruncateStderr.WriteString("?")
					return err
				},
			}
			if err := postSecondTruncateLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-second-truncate append compact retain() error = %v", err)
			}
			assertServiceLogText(t, upgradeErrPath, "ldINFO!?")
			if _, err := os.Lstat(compactMarkerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("compact marker lstat after post-second-truncate append = %v, want os.ErrNotExist", err)
			}
			if err := postSecondTruncateLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-second-truncate append maintenance retain() error = %v", err)
			}
			if err := errors.Join(postSecondTruncateLog.close(), postSecondTruncateStderr.Close()); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "ldINFO!?")

			postSecondTruncateRestartStderr := openServiceLogFixture(t, upgradeErrPath)
			postSecondTruncateRestartLog := &serviceLog{
				path:   upgradeErrPath,
				stream: postSecondTruncateRestartStderr,
			}
			if err := postSecondTruncateRestartLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-second-truncate append restart retain() error = %v", err)
			}
			assertServiceLogText(t, upgradeErrPath, "ldINFO!?")
			if _, err := postSecondTruncateRestartStderr.WriteString("-next"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "ldINFO!?-next")
			if err := postSecondTruncateRestartLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("post-second-truncate append follow-up retain() error = %v", err)
			}
			if err := errors.Join(postSecondTruncateRestartLog.close(), postSecondTruncateRestartStderr.Close()); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "O!?-next")
			assertUnmarkedBackupsPreserved("after 8-byte post-second-truncate append compact recovery")

			repeatedSecondTruncateStderr := openServiceLogFixture(t, upgradeErrPath)
			if _, err := repeatedSecondTruncateStderr.WriteString("prefix-INFO:old"); err != nil {
				t.Fatal(err)
			}
			var repeatedSecondTruncateSnapshotName string
			repeatedSecondTruncateInterruptErr := errors.New("simulated stop after repeated write post second compact truncate")
			repeatedSecondTruncateLog := &serviceLog{
				path:   upgradeErrPath,
				stream: repeatedSecondTruncateStderr,
				onCompactAfterTruncate: func(string) error {
					_, err := repeatedSecondTruncateStderr.WriteString("INFO")
					return err
				},
				onCompactAfterPublish: func(string) error {
					_, err := repeatedSecondTruncateStderr.WriteString("!")
					return err
				},
				onCompactAfterRestore: func(snapshotName string) error {
					repeatedSecondTruncateSnapshotName = snapshotName
					return repeatedSecondTruncateInterruptErr
				},
			}
			if err := repeatedSecondTruncateLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); !errors.Is(err, repeatedSecondTruncateInterruptErr) {
				t.Fatalf("repeated-write second-truncate interrupted compact retain() error = %v, want %v", err, repeatedSecondTruncateInterruptErr)
			}
			if err := errors.Join(repeatedSecondTruncateLog.close(), repeatedSecondTruncateStderr.Close()); err != nil {
				t.Fatal(err)
			}
			if repeatedSecondTruncateSnapshotName == "" {
				t.Fatal("expected published compact snapshot before repeated-write second-truncate interruption")
			}
			assertServiceLogText(t, upgradeErrPath, "oldINFO!")
			markerRaw, err := os.ReadFile(compactMarkerPath)
			if err != nil {
				t.Fatalf("compact marker missing after repeated-write restore interruption: %v", err)
			}
			parsedMarker, ok := parseServiceLogCompactMarker(filepath.Base(upgradeErrPath), markerRaw)
			if !ok || parsedMarker.consumedEnd != 5 || parsedMarker.consumedLen != 5 || parsedMarker.consumedSHA256 == "" {
				t.Fatalf("compact marker before restart = %q (parsed=%+v, ok=%v), want consumed marker preserved", string(markerRaw), parsedMarker, ok)
			}
			repeatedSecondTruncateSnapshotPath := filepath.Join(upgradeLogDir, repeatedSecondTruncateSnapshotName)
			if _, err := os.Lstat(repeatedSecondTruncateSnapshotPath); err != nil {
				t.Fatalf("published compact snapshot missing after repeated-write restore interruption: %v", err)
			}
			repeatedSecondTruncateRecoverStderr := openServiceLogFixture(t, upgradeErrPath)
			if _, err := repeatedSecondTruncateRecoverStderr.WriteString("INFO!"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "oldINFO!INFO!")
			repeatedSecondTruncateRecoverLog := &serviceLog{
				path:   upgradeErrPath,
				stream: repeatedSecondTruncateRecoverStderr,
			}
			if err := repeatedSecondTruncateRecoverLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("repeated-write second-truncate recovery retain() error = %v", err)
			}
			assertServiceLogText(t, upgradeErrPath, "FO!INFO!")
			if _, err := os.Lstat(compactMarkerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("compact marker lstat after repeated-write second-truncate recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := os.Lstat(repeatedSecondTruncateSnapshotPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published compact snapshot lstat after repeated-write second-truncate recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := repeatedSecondTruncateRecoverStderr.WriteString("-next"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "FO!INFO!-next")
			if err := repeatedSecondTruncateRecoverLog.retain(logRotation{MaxSizeBytes: 8, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("repeated-write second-truncate follow-up retain() error = %v", err)
			}
			if err := errors.Join(repeatedSecondTruncateRecoverLog.close(), repeatedSecondTruncateRecoverStderr.Close()); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, upgradeErrPath, "FO!-next")
			assertUnmarkedBackupsPreserved("after 8-byte repeated-write second-truncate interrupted compact recovery")

			chunkBudget := int64(2 * serviceLogCompactOverwriteChunkSize)
			chunkA := bytes.Repeat([]byte("A"), serviceLogCompactOverwriteChunkSize)
			chunkB := bytes.Repeat([]byte("B"), serviceLogCompactOverwriteChunkSize-4)
			partialOverwriteStderr := openServiceLogFixture(t, upgradeErrPath)
			if err := partialOverwriteStderr.Truncate(0); err != nil {
				t.Fatal(err)
			}
			if _, err := partialOverwriteStderr.Seek(0, io.SeekEnd); err != nil {
				t.Fatal(err)
			}
			if _, err := partialOverwriteStderr.Write(append([]byte("OLD-PREFIX"), chunkA...)); err != nil {
				t.Fatal(err)
			}
			if _, err := partialOverwriteStderr.Write(chunkB); err != nil {
				t.Fatal(err)
			}
			if _, err := partialOverwriteStderr.WriteString("TAIL"); err != nil {
				t.Fatal(err)
			}
			var partialOverwriteSnapshotName string
			partialOverwriteInterruptErr := errors.New("simulated stop after first compact overwrite chunk")
			partialOverwriteLog := &serviceLog{
				path:   upgradeErrPath,
				stream: partialOverwriteStderr,
				onCompactAfterTruncate: func(string) error {
					_, err := partialOverwriteStderr.WriteString("INFO")
					return err
				},
				onCompactAfterOverwriteChunk: func(snapshotName string, written int64) error {
					if written != serviceLogCompactOverwriteChunkSize {
						return fmt.Errorf("unexpected partial overwrite offset %d", written)
					}
					partialOverwriteSnapshotName = snapshotName
					return partialOverwriteInterruptErr
				},
			}
			if err := partialOverwriteLog.retain(logRotation{MaxSizeBytes: chunkBudget, MaxBackups: upgradeMaxBackups}); !errors.Is(err, partialOverwriteInterruptErr) {
				t.Fatalf("partial-overwrite interrupted compact retain() error = %v, want %v", err, partialOverwriteInterruptErr)
			}
			if err := errors.Join(partialOverwriteLog.close(), partialOverwriteStderr.Close()); err != nil {
				t.Fatal(err)
			}
			if partialOverwriteSnapshotName == "" {
				t.Fatal("expected published compact snapshot before partial-overwrite interruption")
			}
			partialOverwriteSnapshotPath := filepath.Join(upgradeLogDir, partialOverwriteSnapshotName)
			if _, err := os.Lstat(partialOverwriteSnapshotPath); err != nil {
				t.Fatalf("published compact snapshot missing after partial-overwrite interruption: %v", err)
			}
			partialOverwriteRecoverStderr := openServiceLogFixture(t, upgradeErrPath)
			if _, err := partialOverwriteRecoverStderr.WriteString("NEW!"); err != nil {
				t.Fatal(err)
			}
			partialOverwriteRecoverLog := &serviceLog{
				path:   upgradeErrPath,
				stream: partialOverwriteRecoverStderr,
			}
			if err := partialOverwriteRecoverLog.retain(logRotation{MaxSizeBytes: chunkBudget, MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("partial-overwrite recovery retain() error = %v", err)
			}
			if err := errors.Join(partialOverwriteRecoverLog.close(), partialOverwriteRecoverStderr.Close()); err != nil {
				t.Fatal(err)
			}
			recoveredBytes, err := os.ReadFile(upgradeErrPath)
			if err != nil {
				t.Fatal(err)
			}
			wantRecovered := make([]byte, 0, chunkBudget)
			wantRecovered = append(wantRecovered, chunkA[8:]...)
			wantRecovered = append(wantRecovered, chunkB...)
			wantRecovered = append(wantRecovered, []byte("TAILINFONEW!")...)
			if !bytes.Equal(recoveredBytes, wantRecovered) {
				t.Fatalf("partial-overwrite recovered len=%d tail=%q, want len=%d tail=%q", len(recoveredBytes), string(recoveredBytes[max(0, len(recoveredBytes)-24):]), len(wantRecovered), string(wantRecovered[len(wantRecovered)-24:]))
			}
			if _, err := os.Lstat(compactMarkerPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("compact marker lstat after partial-overwrite recovery = %v, want os.ErrNotExist", err)
			}
			if _, err := os.Lstat(partialOverwriteSnapshotPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published compact snapshot lstat after partial-overwrite recovery = %v, want os.ErrNotExist", err)
			}
			assertUnmarkedBackupsPreserved("after multi-chunk partial-overwrite interrupted compact recovery")

			// Replacing only the active ownership marker after compaction truncates the stream
			// must prevent the empty-stream restore branch from writing back into the active file
			// and must preserve the replacement active marker.
			compactMarkerSwapStderr := openServiceLogFixture(t, upgradeErrPath)
			if err := compactMarkerSwapStderr.Truncate(0); err != nil {
				t.Fatal(err)
			}
			if _, err := compactMarkerSwapStderr.Seek(0, io.SeekEnd); err != nil {
				t.Fatal(err)
			}
			if _, err := compactMarkerSwapStderr.WriteString(strings.Repeat("m", 64) + "MARKER-SWAP-0016"); err != nil {
				t.Fatal(err)
			}
			upgradeActiveMarkerPath := filepath.Join(upgradeLogDir, service.ActiveLogMarkerName(filepath.Base(upgradeErrPath)))
			replacementActiveMarkerBody := "active other-install-id other-stream-id\n"
			var replacementActiveMarkerInfo os.FileInfo
			var compactMarkerSwapSnapshot string
			compactMarkerSwapLog := &serviceLog{
				path:   upgradeErrPath,
				stream: compactMarkerSwapStderr,
				onCompactAfterTruncate: func(snapshotName string) error {
					compactMarkerSwapSnapshot = snapshotName
					if err := os.Remove(upgradeActiveMarkerPath); err != nil {
						return err
					}
					if err := os.WriteFile(upgradeActiveMarkerPath, []byte(replacementActiveMarkerBody), 0o600); err != nil {
						return err
					}
					info, err := os.Lstat(upgradeActiveMarkerPath)
					if err != nil {
						return err
					}
					replacementActiveMarkerInfo = info
					return nil
				},
			}
			if err := compactMarkerSwapLog.retain(logRotation{MaxSizeBytes: int64(upgradeMaxSize), MaxBackups: upgradeMaxBackups}); err != nil {
				t.Fatalf("compact retain() after active marker replacement error = %v", err)
			}
			if err := errors.Join(compactMarkerSwapLog.close(), compactMarkerSwapStderr.Close()); err != nil {
				t.Fatal(err)
			}
			if compactMarkerSwapSnapshot == "" || replacementActiveMarkerInfo == nil {
				t.Fatal("expected onCompactAfterTruncate to replace active ownership marker")
			}
			assertServiceLogText(t, upgradeErrPath, "")
			gotReplacementMarkerInfo, err := os.Lstat(upgradeActiveMarkerPath)
			if err != nil || !os.SameFile(replacementActiveMarkerInfo, gotReplacementMarkerInfo) {
				t.Fatalf("replacement active marker identity changed after compact refusal: err=%v", err)
			}
			assertServiceLogText(t, upgradeActiveMarkerPath, replacementActiveMarkerBody)
			assertUnmarkedBackupsPreserved("after compact active marker replacement refusal")

			preRotRoot := t.TempDir()
			preRotConfigPath := filepath.Join(preRotRoot, "global.yaml")
			preRotMaxSize := 32
			preRotMaxBackups := 2
			if err := globalconfig.Write(preRotConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &preRotMaxSize,
				LogMaxBackups:   &preRotMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			preRotOutPath, preRotErrPath := service.LogPaths(service.Config{ConfigPath: preRotConfigPath})
			preRotStdout, err := service.OpenRegularServiceLog(preRotOutPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(pre-rot out) error = %v", err)
			}
			defer preRotStdout.Close()
			preRotStderr, err := service.OpenRegularServiceLog(preRotErrPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(pre-rot err) error = %v", err)
			}
			defer preRotStderr.Close()
			if _, err := preRotStderr.WriteString("pre-rot-under-budget"); err != nil {
				t.Fatal(err)
			}
			preRotForeign4 := rotatedLogPath(preRotErrPath, 4)
			if err := os.WriteFile(preRotForeign4, []byte("foreign-pre-first-rotation"), 0o600); err != nil {
				t.Fatal(err)
			}
			preRotForeign4Info, err := os.Lstat(preRotForeign4)
			if err != nil {
				t.Fatal(err)
			}

			startPreRotEnrolled := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", preRotConfigPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("pre-rot enrolled runner stopped before activation: %w", err)
					default:
						return errors.New("pre-rot enrolled runner has not activated")
					}
				})
				return controller, done
			}

			pCtx1, pCancel1 := context.WithCancel(t.Context())
			_, pDone1 := startPreRotEnrolled(pCtx1, preRotStdout, preRotStderr)
			t.Cleanup(func() {
				pCancel1()
				<-pDone1
			})
			assertServiceLogText(t, preRotErrPath, "pre-rot-under-budget")
			if _, err := os.Lstat(rotatedLogPath(preRotErrPath, 1)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no first stderr rotation yet, got err=%v", err)
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(preRotErrPath), serviceLogSlotMarkerName(filepath.Base(preRotErrPath), 1))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no stderr slot-1 marker before first rotation, got err=%v", err)
			}
			afterInitialForeign4, err := os.Lstat(preRotForeign4)
			if err != nil || !os.SameFile(preRotForeign4Info, afterInitialForeign4) {
				t.Fatalf("foreign .4 changed during initial pre-rotation maintenance: err=%v", err)
			}
			assertServiceLogText(t, preRotForeign4, "foreign-pre-first-rotation")

			pCancel1()
			if err := <-pDone1; !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-rot run 1 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(preRotStdout.Close(), preRotStderr.Close()); err != nil {
				t.Fatal(err)
			}

			preRotStdout2, err := service.OpenRegularServiceLog(preRotOutPath)
			if err != nil {
				t.Fatalf("reopen pre-rot out: %v", err)
			}
			defer preRotStdout2.Close()
			preRotStderr2, err := service.OpenRegularServiceLog(preRotErrPath)
			if err != nil {
				t.Fatalf("reopen pre-rot err: %v", err)
			}
			defer preRotStderr2.Close()
			if _, err := preRotStderr2.WriteString(strings.Repeat("p", 64) + "PRE-ROT-TAIL-016"); err != nil {
				t.Fatal(err)
			}

			pCtx2, pCancel2 := context.WithCancel(t.Context())
			_, pDone2 := startPreRotEnrolled(pCtx2, preRotStdout2, preRotStderr2)
			t.Cleanup(func() {
				pCancel2()
				<-pDone2
			})
			assertServiceLogText(t, preRotErrPath, "")
			preRotBackup1, err := os.ReadFile(rotatedLogPath(preRotErrPath, 1))
			if err != nil || len(preRotBackup1) != preRotMaxSize || !strings.HasSuffix(string(preRotBackup1), "PRE-ROT-TAIL-016") {
				t.Fatalf("pre-rot restart err.1 = %q (len %d), err=%v; want len %d ending with PRE-ROT-TAIL-016", string(preRotBackup1), len(preRotBackup1), err, preRotMaxSize)
			}
			afterRestartForeign4, err := os.Lstat(preRotForeign4)
			if err != nil || !os.SameFile(preRotForeign4Info, afterRestartForeign4) {
				t.Fatalf("foreign .4 inode changed after pre-rotation active-marker loss restart: err=%v", err)
			}
			assertServiceLogText(t, preRotForeign4, "foreign-pre-first-rotation")
			if _, err := preRotStderr2.WriteString("after-pre-rot-append"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, preRotErrPath, "after-pre-rot-append")
			pCancel2()
			if err := <-pDone2; !errors.Is(err, context.Canceled) {
				t.Fatalf("pre-rot run 2 exit = %v, want context.Canceled", err)
			}

			stoppedRoot := t.TempDir()
			stoppedConfigPath := filepath.Join(stoppedRoot, "global.yaml")
			stoppedMaxSize := 32
			stoppedMaxBackups := 1
			if err := globalconfig.Write(stoppedConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &stoppedMaxSize,
				LogMaxBackups:   &stoppedMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			stoppedOutPath, stoppedErrPath := service.LogPaths(service.Config{ConfigPath: stoppedConfigPath})
			for _, logPath := range []string{stoppedOutPath, stoppedErrPath} {
				created, err := service.OpenRegularServiceLog(logPath)
				if err != nil {
					t.Fatalf("install log creator OpenRegularServiceLog(%s) error = %v", filepath.Base(logPath), err)
				}
				if err := created.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(stoppedErrPath, filepath.Join(t.TempDir(), "installed-err-aside.log")); err != nil {
				t.Fatal(err)
			}
			foreignActiveBody := strings.Repeat("F", 80) + "FOREIGN-STOP-016"
			if len(foreignActiveBody) != 96 {
				t.Fatalf("len(foreignActiveBody) = %d, want 96", len(foreignActiveBody))
			}
			if err := os.WriteFile(stoppedErrPath, []byte(foreignActiveBody), 0o600); err != nil {
				t.Fatal(err)
			}
			foreignActiveInfo, err := os.Lstat(stoppedErrPath)
			if err != nil {
				t.Fatal(err)
			}
			startStoppedEnrolled := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", stoppedConfigPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("stopped-replacement enrolled runner stopped before activation: %w", err)
					default:
						return errors.New("stopped-replacement enrolled runner has not activated")
					}
				})
				return controller, done
			}
			driveStoppedOutTicks := func(runCtx context.Context, outStream *os.File, markers ...string) {
				t.Helper()
				for i, marker := range markers {
					if _, err := outStream.WriteString(strings.Repeat("t", 64) + marker); err != nil {
						t.Fatal(err)
					}
					testenv.WaitUntil(t, runCtx, func() error {
						out1, err := os.ReadFile(rotatedLogPath(stoppedOutPath, 1))
						if err != nil {
							return err
						}
						if !strings.HasSuffix(string(out1), marker) {
							return fmt.Errorf("stopped tick %d: out.1 = %q, waiting for %s", i+1, string(out1), marker)
						}
						curOut, err := os.ReadFile(stoppedOutPath)
						if err != nil {
							return err
						}
						if len(curOut) != 0 {
							return fmt.Errorf("stopped tick %d: active out log size = %d, waiting for truncate", i+1, len(curOut))
						}
						return nil
					})
				}
			}

			stoppedStdout1 := openServiceLogFixture(t, stoppedOutPath)
			defer stoppedStdout1.Close()
			stoppedStderr1, err := os.OpenFile(stoppedErrPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer stoppedStderr1.Close()
			sCtx1, sCancel1 := context.WithCancel(t.Context())
			_, sDone1 := startStoppedEnrolled(sCtx1, stoppedStdout1, stoppedStderr1)
			t.Cleanup(func() {
				sCancel1()
				<-sDone1
			})
			driveStoppedOutTicks(sCtx1, stoppedStdout1, "STOP-1-OUT-00016", "STOP-2-OUT-00016")
			assertForeignStoppedPreserved := func(stage, wantBody string) {
				t.Helper()
				assertServiceLogText(t, stoppedErrPath, wantBody)
				gotInfo, err := os.Lstat(stoppedErrPath)
				if err != nil {
					t.Fatalf("%s: lstat replaced active err: %v", stage, err)
				}
				if !os.SameFile(gotInfo, foreignActiveInfo) {
					t.Fatalf("%s: replaced active err inode changed", stage)
				}
				if _, err := os.Lstat(rotatedLogPath(stoppedErrPath, 1)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s: unexpected err.1 backup created from foreign active file: %v", stage, err)
				}
				entries, err := os.ReadDir(filepath.Dir(stoppedErrPath))
				if err != nil {
					t.Fatalf("%s: read stopped log dir: %v", stage, err)
				}
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), filepath.Base(stoppedErrPath)+".preserved-") {
						t.Fatalf("%s: unexpected preserved file created from foreign active file: %s", stage, entry.Name())
					}
				}
			}
			assertForeignStoppedPreserved("after startup and maintenance", foreignActiveBody)
			if _, err := stoppedStderr1.WriteString("-still-writable"); err != nil {
				t.Fatal(err)
			}
			assertForeignStoppedPreserved("after append to foreign active stream", foreignActiveBody+"-still-writable")
			sCancel1()
			if err := <-sDone1; !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped run 1 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stoppedStdout1.Close(), stoppedStderr1.Close()); err != nil {
				t.Fatal(err)
			}

			stoppedStdout2 := openServiceLogFixture(t, stoppedOutPath)
			defer stoppedStdout2.Close()
			stoppedStderr2, err := os.OpenFile(stoppedErrPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer stoppedStderr2.Close()
			sCtx2, sCancel2 := context.WithCancel(t.Context())
			_, sDone2 := startStoppedEnrolled(sCtx2, stoppedStdout2, stoppedStderr2)
			t.Cleanup(func() {
				sCancel2()
				<-sDone2
			})
			driveStoppedOutTicks(sCtx2, stoppedStdout2, "STOP-3-OUT-00016", "STOP-4-OUT-00016")
			assertForeignStoppedPreserved("after second restart with foreign active file", foreignActiveBody+"-still-writable")
			sCancel2()
			if err := <-sDone2; !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped run 2 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stoppedStdout2.Close(), stoppedStderr2.Close()); err != nil {
				t.Fatal(err)
			}

			stoppedActiveMarkerPath := filepath.Join(filepath.Dir(stoppedErrPath), service.ActiveLogMarkerName(filepath.Base(stoppedErrPath)))
			if err := os.Remove(stoppedActiveMarkerPath); err != nil {
				t.Fatalf("remove stopped active marker: %v", err)
			}
			if err := os.Rename(stoppedErrPath, filepath.Join(t.TempDir(), "first-foreign-err-aside.log")); err != nil {
				t.Fatal(err)
			}
			unmarkedLegacyBody := strings.Repeat("U", 80) + "UNMARKED-STOP-16"
			if err := os.WriteFile(stoppedErrPath, []byte(unmarkedLegacyBody), 0o600); err != nil {
				t.Fatal(err)
			}
			unmarkedLegacyInfo, err := os.Lstat(stoppedErrPath)
			if err != nil {
				t.Fatal(err)
			}
			stoppedStdoutUnmarked := openServiceLogFixture(t, stoppedOutPath)
			defer stoppedStdoutUnmarked.Close()
			stoppedStderrUnmarked, err := os.OpenFile(stoppedErrPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer stoppedStderrUnmarked.Close()
			sCtxUnmarked, sCancelUnmarked := context.WithCancel(t.Context())
			_, sDoneUnmarked := startStoppedEnrolled(sCtxUnmarked, stoppedStdoutUnmarked, stoppedStderrUnmarked)
			t.Cleanup(func() {
				sCancelUnmarked()
				<-sDoneUnmarked
			})
			driveStoppedOutTicks(sCtxUnmarked, stoppedStdoutUnmarked, "STOP-U1-OUT-0016", "STOP-U2-OUT-0016")
			stoppedEntries, err := os.ReadDir(filepath.Dir(stoppedErrPath))
			if err != nil {
				t.Fatal(err)
			}
			var preservedUnmarkedPath string
			for _, entry := range stoppedEntries {
				if strings.HasPrefix(entry.Name(), filepath.Base(stoppedErrPath)+".preserved-") {
					if preservedUnmarkedPath != "" {
						t.Fatalf("multiple preserved unmarked files created: %s and %s", preservedUnmarkedPath, entry.Name())
					}
					preservedUnmarkedPath = filepath.Join(filepath.Dir(stoppedErrPath), entry.Name())
				}
			}
			if preservedUnmarkedPath == "" {
				t.Fatal("expected unmarked legacy log to be preserved aside")
			}
			preservedUnmarkedInfo, err := os.Lstat(preservedUnmarkedPath)
			if err != nil || !os.SameFile(unmarkedLegacyInfo, preservedUnmarkedInfo) {
				t.Fatalf("preserved unmarked legacy log inode changed: err=%v", err)
			}
			assertServiceLogText(t, preservedUnmarkedPath, unmarkedLegacyBody)
			if _, err := os.Lstat(rotatedLogPath(stoppedErrPath, 1)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected err.1 backup created from unmarked legacy log: %v", err)
			}
			upgradedStoppedInfo, err := os.Lstat(stoppedErrPath)
			if err != nil || os.SameFile(unmarkedLegacyInfo, upgradedStoppedInfo) {
				t.Fatalf("expected new owned active file at %s after preserving unmarked legacy log: err=%v", stoppedErrPath, err)
			}
			assertServiceLogText(t, stoppedErrPath, "")
			if _, err := stoppedStderrUnmarked.WriteString("-still-open"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, preservedUnmarkedPath, unmarkedLegacyBody+"-still-open")
			assertServiceLogText(t, stoppedErrPath, "")
			if _, err := os.Lstat(stoppedActiveMarkerPath); err != nil {
				t.Fatalf("expected active marker for newly created stream after preserving unmarked legacy log: %v", err)
			}
			sCancelUnmarked()
			if err := <-sDoneUnmarked; !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped unmarked run exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(stoppedStdoutUnmarked.Close(), stoppedStderrUnmarked.Close()); err != nil {
				t.Fatal(err)
			}

			stoppedStdout3 := openServiceLogFixture(t, stoppedOutPath)
			defer stoppedStdout3.Close()
			stoppedStderr3, err := os.OpenFile(stoppedErrPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer stoppedStderr3.Close()
			if _, err := stoppedStderr3.WriteString(strings.Repeat("r", 64) + "RECOVER-STOP-016"); err != nil {
				t.Fatal(err)
			}
			sCtx3, sCancel3 := context.WithCancel(t.Context())
			_, sDone3 := startStoppedEnrolled(sCtx3, stoppedStdout3, stoppedStderr3)
			t.Cleanup(func() {
				sCancel3()
				<-sDone3
			})
			assertServiceLogText(t, stoppedErrPath, "")
			recoveredBackup1, err := os.ReadFile(rotatedLogPath(stoppedErrPath, 1))
			if err != nil || len(recoveredBackup1) != stoppedMaxSize || !strings.HasSuffix(string(recoveredBackup1), "RECOVER-STOP-016") {
				t.Fatalf("recovered err.1 = %q, %v; want len %d ending with RECOVER-STOP-016", string(recoveredBackup1), err, stoppedMaxSize)
			}
			if _, err := stoppedStderr3.WriteString("-recovered"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, stoppedErrPath, "-recovered")
			preservedAfterRestartInfo, err := os.Lstat(preservedUnmarkedPath)
			if err != nil || !os.SameFile(unmarkedLegacyInfo, preservedAfterRestartInfo) {
				t.Fatalf("preserved unmarked legacy log inode changed after restart rotation: err=%v", err)
			}
			assertServiceLogText(t, preservedUnmarkedPath, unmarkedLegacyBody+"-still-open")
			sCancel3()
			if err := <-sDone3; !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped run 3 exit = %v, want context.Canceled", err)
			}

			// Base installer's unmarked layout: ordinary append-open logs with no active, compact, or slot markers.
			// First startup after upgrade preserves the unproven files aside and creates new owned streams;
			// subsequent restart rotates within size and count policy while preserving the original files intact.
			baseUnmarkedRoot := t.TempDir()
			baseUnmarkedConfigPath := filepath.Join(baseUnmarkedRoot, "global.yaml")
			baseUnmarkedMaxSize := 32
			baseUnmarkedMaxBackups := 2
			if err := globalconfig.Write(baseUnmarkedConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &baseUnmarkedMaxSize,
				LogMaxBackups:   &baseUnmarkedMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			baseOutPath, baseErrPath := service.LogPaths(service.Config{ConfigPath: baseUnmarkedConfigPath})
			if err := os.MkdirAll(filepath.Dir(baseErrPath), 0o700); err != nil {
				t.Fatal(err)
			}
			baseOutBody := "BASE-OUT-PRE-UPGRADE\n"
			baseErrBody := strings.Repeat("b", 80) + "BASE-UNMARKED-16"
			if err := os.WriteFile(baseOutPath, []byte(baseOutBody), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(baseErrPath, []byte(baseErrBody), 0o600); err != nil {
				t.Fatal(err)
			}
			baseOutBeforeInfo, err := os.Lstat(baseOutPath)
			if err != nil {
				t.Fatal(err)
			}
			baseErrBeforeInfo, err := os.Lstat(baseErrPath)
			if err != nil {
				t.Fatal(err)
			}
			startBaseUnmarked := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", baseUnmarkedConfigPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("base-unmarked runner stopped before activation: %w", err)
					default:
						return errors.New("base-unmarked runner has not activated")
					}
				})
				return controller, done
			}
			baseOutRun1, err := os.OpenFile(baseOutPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer baseOutRun1.Close()
			baseErrRun1, err := os.OpenFile(baseErrPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer baseErrRun1.Close()
			bCtx1, bCancel1 := context.WithCancel(t.Context())
			_, bDone1 := startBaseUnmarked(bCtx1, baseOutRun1, baseErrRun1)
			t.Cleanup(func() {
				bCancel1()
				<-bDone1
			})
			findPreserved := func(logPath string) string {
				t.Helper()
				entries, readErr := os.ReadDir(filepath.Dir(logPath))
				if readErr != nil {
					t.Fatal(readErr)
				}
				prefix := filepath.Base(logPath) + ".preserved-"
				var found string
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), prefix) {
						if found != "" {
							t.Fatalf("multiple preserved files for %s: %s and %s", filepath.Base(logPath), found, entry.Name())
						}
						found = filepath.Join(filepath.Dir(logPath), entry.Name())
					}
				}
				return found
			}
			preservedBaseOutPath := findPreserved(baseOutPath)
			preservedBaseErrPath := findPreserved(baseErrPath)
			if preservedBaseOutPath == "" || preservedBaseErrPath == "" {
				t.Fatalf("expected preserved files for base unmarked layout, got out=%q err=%q", preservedBaseOutPath, preservedBaseErrPath)
			}
			preservedBaseOutInfo, err := os.Lstat(preservedBaseOutPath)
			if err != nil || !os.SameFile(baseOutBeforeInfo, preservedBaseOutInfo) {
				t.Fatalf("preserved base out inode changed: err=%v", err)
			}
			preservedBaseErrInfo, err := os.Lstat(preservedBaseErrPath)
			if err != nil || !os.SameFile(baseErrBeforeInfo, preservedBaseErrInfo) {
				t.Fatalf("preserved base err inode changed: err=%v", err)
			}
			assertServiceLogText(t, preservedBaseOutPath, baseOutBody)
			assertServiceLogText(t, preservedBaseErrPath, baseErrBody)
			if _, err := baseErrRun1.WriteString("-run1-open"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, preservedBaseErrPath, baseErrBody+"-run1-open")
			assertServiceLogText(t, baseErrPath, "")
			bCancel1()
			if err := <-bDone1; !errors.Is(err, context.Canceled) {
				t.Fatalf("base-unmarked run 1 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(baseOutRun1.Close(), baseErrRun1.Close()); err != nil {
				t.Fatal(err)
			}

			// Restart: service manager opens the newly owned streams by path.
			baseOutRun2, err := os.OpenFile(baseOutPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer baseOutRun2.Close()
			baseErrRun2, err := os.OpenFile(baseErrPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer baseErrRun2.Close()
			bCtx2, bCancel2 := context.WithCancel(t.Context())
			_, bDone2 := startBaseUnmarked(bCtx2, baseOutRun2, baseErrRun2)
			t.Cleanup(func() {
				bCancel2()
				<-bDone2
			})
			for i, tail := range []string{"BASE-ROT-1-00016", "BASE-ROT-2-00016", "BASE-ROT-3-00016"} {
				if _, err := baseErrRun2.WriteString(strings.Repeat("x", 64) + tail); err != nil {
					t.Fatal(err)
				}
				wantTail := tail
				testenv.WaitUntil(t, bCtx2, func() error {
					data, readErr := os.ReadFile(rotatedLogPath(baseErrPath, 1))
					if readErr != nil {
						return readErr
					}
					if len(data) != baseUnmarkedMaxSize || !strings.HasSuffix(string(data), wantTail) {
						return fmt.Errorf("rotation %d err.1 = %q (len %d), want len %d ending %q", i+1, string(data), len(data), baseUnmarkedMaxSize, wantTail)
					}
					active, activeErr := os.ReadFile(baseErrPath)
					if activeErr != nil {
						return activeErr
					}
					if len(active) != 0 {
						return fmt.Errorf("rotation %d active err size = %d, waiting for truncate", i+1, len(active))
					}
					return nil
				})
			}
			if _, err := os.Lstat(rotatedLogPath(baseErrPath, 3)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("base-unmarked err.3 exists after 3 rotations with MaxBackups=2: %v", err)
			}
			if _, err := baseErrRun2.WriteString("-post-upgrade-append"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, baseErrPath, "-post-upgrade-append")
			preservedBaseErrAfterInfo, err := os.Lstat(preservedBaseErrPath)
			if err != nil || !os.SameFile(baseErrBeforeInfo, preservedBaseErrAfterInfo) {
				t.Fatalf("preserved base err inode changed after restart rotations: err=%v", err)
			}
			assertServiceLogText(t, preservedBaseErrPath, baseErrBody+"-run1-open")
			bCancel2()
			if err := <-bDone2; !errors.Is(err, context.Canceled) {
				t.Fatalf("base-unmarked run 2 exit = %v, want context.Canceled", err)
			}

			// Marker removal after activation: an ordinary periodic maintenance tick must leave
			// the live log path and descriptor alone instead of renaming it to .preserved-*.
			liveLossRoot := t.TempDir()
			liveLossConfigPath := filepath.Join(liveLossRoot, "global.yaml")
			liveLossMaxSize := 32
			liveLossMaxBackups := 2
			if err := globalconfig.Write(liveLossConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &liveLossMaxSize,
				LogMaxBackups:   &liveLossMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			liveLossOutPath, liveLossErrPath := service.LogPaths(service.Config{ConfigPath: liveLossConfigPath})
			liveLossStdout, err := service.OpenRegularServiceLog(liveLossOutPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(live-loss out) error = %v", err)
			}
			defer liveLossStdout.Close()
			liveLossStderr, err := service.OpenRegularServiceLog(liveLossErrPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(live-loss err) error = %v", err)
			}
			defer liveLossStderr.Close()
			liveLossErrBeforeInfo, err := os.Lstat(liveLossErrPath)
			if err != nil {
				t.Fatal(err)
			}
			liveLossCtx, liveLossCancel := context.WithCancel(t.Context())
			liveLossController := NewShutdownController()
			liveLossCmd := NewRootCommand(liveLossCtx, func(opts *options) {
				opts.shutdown = liveLossController
				opts.serviceLogRetentionInterval = 10 * time.Millisecond
				opts.lookupEnv = func(key string) string {
					switch key {
					case service.ManagerEnvironment:
						return string(manager)
					case "DETENT_TEST_HUB_WORKER_TOKEN":
						return "test-token"
					default:
						return ""
					}
				}
			}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
				return nil
			}))
			liveLossCmd.SilenceErrors = true
			liveLossCmd.SetOut(liveLossStdout)
			liveLossCmd.SetErr(liveLossStderr)
			liveLossCmd.SetArgs([]string{"--config", liveLossConfigPath, "--headless"})
			liveLossDone := make(chan error, 1)
			go func() {
				defer close(liveLossDone)
				liveLossDone <- liveLossCmd.Execute()
			}()
			t.Cleanup(func() {
				liveLossCancel()
				<-liveLossDone
			})
			testenv.WaitUntil(t, liveLossCtx, func() error {
				if liveLossController.Active() {
					return nil
				}
				select {
				case err := <-liveLossDone:
					return fmt.Errorf("live-loss runner stopped before activation: %w", err)
				default:
					return errors.New("live-loss runner has not activated")
				}
			})
			liveLossActiveMarkerPath := filepath.Join(filepath.Dir(liveLossErrPath), service.ActiveLogMarkerName(filepath.Base(liveLossErrPath)))
			if err := os.Remove(liveLossActiveMarkerPath); err != nil {
				t.Fatalf("remove live active marker: %v", err)
			}
			liveLossBody := strings.Repeat("L", 64) + "LIVE-LOSS-000016"
			if _, err := liveLossStderr.WriteString(liveLossBody); err != nil {
				t.Fatal(err)
			}
			for _, outTail := range []string{"LIVE-TICK-1-0016", "LIVE-TICK-2-0016"} {
				if _, err := liveLossStdout.WriteString(strings.Repeat("o", 64) + outTail); err != nil {
					t.Fatal(err)
				}
				wantOutTail := outTail
				testenv.WaitUntil(t, liveLossCtx, func() error {
					data, readErr := os.ReadFile(rotatedLogPath(liveLossOutPath, 1))
					if readErr != nil {
						return readErr
					}
					if len(data) != liveLossMaxSize || !strings.HasSuffix(string(data), wantOutTail) {
						return fmt.Errorf("live-loss out.1 = %q, want suffix %q", string(data), wantOutTail)
					}
					active, activeErr := os.ReadFile(liveLossOutPath)
					if activeErr != nil {
						return activeErr
					}
					if len(active) != 0 {
						return fmt.Errorf("live-loss active out size = %d, waiting for truncate", len(active))
					}
					return nil
				})
			}
			liveLossEntries, err := os.ReadDir(filepath.Dir(liveLossErrPath))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range liveLossEntries {
				if strings.HasPrefix(entry.Name(), filepath.Base(liveLossErrPath)+".preserved-") {
					t.Fatalf("periodic tick unexpectedly preserved live log after marker removal: %s", entry.Name())
				}
			}
			if _, err := os.Lstat(rotatedLogPath(liveLossErrPath, 1)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected err.1 created after live marker removal: %v", err)
			}
			liveLossErrAfterInfo, err := os.Lstat(liveLossErrPath)
			if err != nil || !os.SameFile(liveLossErrBeforeInfo, liveLossErrAfterInfo) {
				t.Fatalf("live log pathname identity changed after marker removal during periodic tick: err=%v", err)
			}
			if _, err := liveLossStderr.WriteString("-still-at-path"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, liveLossErrPath, liveLossBody+"-still-at-path")
			liveLossCancel()
			if err := <-liveLossDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("live-loss runner exit = %v, want context.Canceled", err)
			}

			// Stale marker with reused (dev, ino) on restart: replacement file contents must survive.
			reuseRoot := t.TempDir()
			reuseConfigPath := filepath.Join(reuseRoot, "global.yaml")
			reuseMaxSize := 32
			reuseMaxBackups := 2
			if err := globalconfig.Write(reuseConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &reuseMaxSize,
				LogMaxBackups:   &reuseMaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			reuseOutPath, reuseErrPath := service.LogPaths(service.Config{ConfigPath: reuseConfigPath})
			reuseStdout, err := service.OpenRegularServiceLog(reuseOutPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(reuse out) error = %v", err)
			}
			defer reuseStdout.Close()
			reuseForeignBody := strings.Repeat("R", 80) + "REUSED-INODE-016"
			if err := os.WriteFile(reuseErrPath, []byte(reuseForeignBody), 0o600); err != nil {
				t.Fatal(err)
			}
			reuseStderr, err := os.OpenFile(reuseErrPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer reuseStderr.Close()
			reuseErrBeforeInfo, err := reuseStderr.Stat()
			if err != nil {
				t.Fatal(err)
			}
			reuseActualID, ok := service.FileIdentity(reuseStderr, reuseErrBeforeInfo)
			if !ok || reuseActualID == "" {
				t.Fatal("FileIdentity(reuseStderr) returned empty")
			}
			if parts := strings.Split(reuseActualID, "_"); len(parts) > 2 {
				reuseInstallID, err := service.ActiveLogInstallIdentity(filepath.Dir(reuseErrPath), filepath.Base(reuseErrPath))
				if err != nil {
					t.Fatal(err)
				}
				staleReuseID := strings.Join(parts[:len(parts)-2], "_") + "_1_1"
				if staleReuseID == reuseActualID {
					staleReuseID = strings.Join(parts[:len(parts)-2], "_") + "_2_2"
				}
				reuseMarkerPath := filepath.Join(filepath.Dir(reuseErrPath), service.ActiveLogMarkerName(filepath.Base(reuseErrPath)))
				if err := os.WriteFile(reuseMarkerPath, []byte("active "+reuseInstallID+" "+staleReuseID+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				reuseCtx, reuseCancel := context.WithCancel(t.Context())
				reuseController := NewShutdownController()
				reuseCmd := NewRootCommand(reuseCtx, func(opts *options) {
					opts.shutdown = reuseController
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				reuseCmd.SilenceErrors = true
				reuseCmd.SetOut(reuseStdout)
				reuseCmd.SetErr(reuseStderr)
				reuseCmd.SetArgs([]string{"--config", reuseConfigPath, "--headless"})
				reuseDone := make(chan error, 1)
				go func() {
					defer close(reuseDone)
					reuseDone <- reuseCmd.Execute()
				}()
				t.Cleanup(func() {
					reuseCancel()
					<-reuseDone
				})
				testenv.WaitUntil(t, reuseCtx, func() error {
					if reuseController.Active() {
						return nil
					}
					select {
					case err := <-reuseDone:
						return fmt.Errorf("reuse runner stopped before activation: %w", err)
					default:
						return errors.New("reuse runner has not activated")
					}
				})
				for _, outTail := range []string{"REUSE-TK-1-00016", "REUSE-TK-2-00016"} {
					if _, err := reuseStdout.WriteString(strings.Repeat("o", 64) + outTail); err != nil {
						t.Fatal(err)
					}
					wantOutTail := outTail
					testenv.WaitUntil(t, reuseCtx, func() error {
						data, readErr := os.ReadFile(rotatedLogPath(reuseOutPath, 1))
						if readErr != nil {
							return readErr
						}
						if len(data) != reuseMaxSize || !strings.HasSuffix(string(data), wantOutTail) {
							return fmt.Errorf("reuse out.1 = %q, want suffix %q", string(data), wantOutTail)
						}
						active, activeErr := os.ReadFile(reuseOutPath)
						if activeErr != nil {
							return activeErr
						}
						if len(active) != 0 {
							return fmt.Errorf("reuse active out size = %d, waiting for truncate", len(active))
						}
						return nil
					})
				}
				reuseErrAfterInfo, err := os.Lstat(reuseErrPath)
				if err != nil || !os.SameFile(reuseErrBeforeInfo, reuseErrAfterInfo) {
					t.Fatalf("replacement inode changed after restart with stale reused-inode marker: err=%v", err)
				}
				if _, err := os.Lstat(rotatedLogPath(reuseErrPath, 1)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected err.1 created from replacement with stale reused-inode marker: %v", err)
				}
				reuseEntries, err := os.ReadDir(filepath.Dir(reuseErrPath))
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range reuseEntries {
					if strings.HasPrefix(entry.Name(), filepath.Base(reuseErrPath)+".preserved-") {
						t.Fatalf("unexpected preserved file for replacement with stale reused-inode marker: %s", entry.Name())
					}
				}
				assertServiceLogText(t, reuseErrPath, reuseForeignBody)
				if _, err := reuseStderr.WriteString("-survived"); err != nil {
					t.Fatal(err)
				}
				assertServiceLogText(t, reuseErrPath, reuseForeignBody+"-survived")
				reuseCancel()
				if err := <-reuseDone; !errors.Is(err, context.Canceled) {
					t.Fatalf("reuse runner exit = %v, want context.Canceled", err)
				}
			}

			symlinkSlot1Root := t.TempDir()
			symlinkSlot1ConfigPath := filepath.Join(symlinkSlot1Root, "global.yaml")
			symlinkSlot1MaxSize := 32
			symlinkSlot1MaxBackups := 2
			if err := globalconfig.Write(symlinkSlot1ConfigPath, globalconfig.Config{
				APIVersion:      globalconfig.APIVersion,
				Kind:            globalconfig.Kind,
				Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
				Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
				LogMaxSizeBytes: &symlinkSlot1MaxSize,
				LogMaxBackups:   &symlinkSlot1MaxBackups,
			}); err != nil {
				t.Fatal(err)
			}
			symlinkSlot1OutPath, symlinkSlot1ErrPath := service.LogPaths(service.Config{ConfigPath: symlinkSlot1ConfigPath})
			symlinkSlot1Stdout1, err := service.OpenRegularServiceLog(symlinkSlot1OutPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(symlink-slot1 out) error = %v", err)
			}
			defer symlinkSlot1Stdout1.Close()
			symlinkSlot1Stderr1, err := service.OpenRegularServiceLog(symlinkSlot1ErrPath)
			if err != nil {
				t.Fatalf("OpenRegularServiceLog(symlink-slot1 err) error = %v", err)
			}
			defer symlinkSlot1Stderr1.Close()
			symlinkSlot1Target := filepath.Join(t.TempDir(), "foreign-slot1-target.log")
			const symlinkSlot1TargetBody = "foreign-symlink-target-untouched"
			if err := os.WriteFile(symlinkSlot1Target, []byte(symlinkSlot1TargetBody), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkSlot1TargetInfo, err := os.Lstat(symlinkSlot1Target)
			if err != nil {
				t.Fatal(err)
			}
			symlinkSlot1Path := rotatedLogPath(symlinkSlot1ErrPath, 1)
			if err := os.Symlink(symlinkSlot1Target, symlinkSlot1Path); err != nil {
				t.Fatal(err)
			}
			startSymlinkSlot1Enrolled := func(runCtx context.Context, outStream, errStream *os.File) (*ShutdownController, <-chan error) {
				controller := NewShutdownController()
				cmd := NewRootCommand(runCtx, func(opts *options) {
					opts.shutdown = controller
					opts.serviceLogRetentionInterval = 10 * time.Millisecond
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(manager)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				cmd.SilenceErrors = true
				cmd.SetOut(outStream)
				cmd.SetErr(errStream)
				cmd.SetArgs([]string{"--config", symlinkSlot1ConfigPath, "--headless"})
				done := make(chan error, 1)
				go func() {
					defer close(done)
					done <- cmd.Execute()
				}()
				testenv.WaitUntil(t, runCtx, func() error {
					if controller.Active() {
						return nil
					}
					select {
					case err := <-done:
						return fmt.Errorf("symlink-slot1 enrolled runner stopped before activation: %w", err)
					default:
						return errors.New("symlink-slot1 enrolled runner has not activated")
					}
				})
				return controller, done
			}
			assertSymlinkSlot1Untouched := func(stage string) {
				t.Helper()
				assertServiceLogSymlink(t, symlinkSlot1Path, symlinkSlot1Target)
				assertServiceLogText(t, symlinkSlot1Target, symlinkSlot1TargetBody)
				gotTargetInfo, err := os.Lstat(symlinkSlot1Target)
				if err != nil {
					t.Fatalf("%s: lstat symlink target: %v", stage, err)
				}
				if !os.SameFile(symlinkSlot1TargetInfo, gotTargetInfo) {
					t.Fatalf("%s: symlink target inode changed", stage)
				}
			}

			symCtx1, symCancel1 := context.WithCancel(t.Context())
			_, symDone1 := startSymlinkSlot1Enrolled(symCtx1, symlinkSlot1Stdout1, symlinkSlot1Stderr1)
			t.Cleanup(func() {
				symCancel1()
				<-symDone1
			})
			if _, err := symlinkSlot1Stderr1.WriteString(strings.Repeat("S", 48) + "SYMLINK-MAINT-16"); err != nil {
				t.Fatal(err)
			}
			wantMaintErr := strings.Repeat("S", 16) + "SYMLINK-MAINT-16"
			testenv.WaitUntil(t, symCtx1, func() error {
				body, err := os.ReadFile(symlinkSlot1ErrPath)
				if err != nil {
					return err
				}
				if string(body) != wantMaintErr {
					return fmt.Errorf("symlink-slot1 maintenance active err = %q (len %d), want %q", string(body), len(body), wantMaintErr)
				}
				return nil
			})
			assertSymlinkSlot1Untouched("after periodic maintenance with symlink at err.1")
			symCancel1()
			if err := <-symDone1; !errors.Is(err, context.Canceled) {
				t.Fatalf("symlink-slot1 run 1 exit = %v, want context.Canceled", err)
			}
			if err := errors.Join(symlinkSlot1Stdout1.Close(), symlinkSlot1Stderr1.Close()); err != nil {
				t.Fatal(err)
			}

			symlinkSlot1Stdout2 := openServiceLogFixture(t, symlinkSlot1OutPath)
			defer symlinkSlot1Stdout2.Close()
			symlinkSlot1Stderr2 := openServiceLogFixture(t, symlinkSlot1ErrPath)
			defer symlinkSlot1Stderr2.Close()
			if _, err := symlinkSlot1Stderr2.WriteString(strings.Repeat("R", 48) + "SYMLINK-RESTR-16"); err != nil {
				t.Fatal(err)
			}
			symCtx2, symCancel2 := context.WithCancel(t.Context())
			_, symDone2 := startSymlinkSlot1Enrolled(symCtx2, symlinkSlot1Stdout2, symlinkSlot1Stderr2)
			t.Cleanup(func() {
				symCancel2()
				<-symDone2
			})
			wantRestartErr := strings.Repeat("R", 16) + "SYMLINK-RESTR-16"
			assertServiceLogText(t, symlinkSlot1ErrPath, wantRestartErr)
			assertSymlinkSlot1Untouched("after restart with symlink at err.1")
			if _, err := symlinkSlot1Stderr2.WriteString("-after"); err != nil {
				t.Fatal(err)
			}
			wantAfterAppend := wantRestartErr[len("-after"):] + "-after"
			testenv.WaitUntil(t, symCtx2, func() error {
				body, err := os.ReadFile(symlinkSlot1ErrPath)
				if err != nil {
					return err
				}
				if string(body) != wantAfterAppend {
					return fmt.Errorf("symlink-slot1 post-restart append active err = %q (len %d), want %q", string(body), len(body), wantAfterAppend)
				}
				return nil
			})
			assertSymlinkSlot1Untouched("after post-restart append maintenance with symlink at err.1")
			symCancel2()
			if err := <-symDone2; !errors.Is(err, context.Canceled) {
				t.Fatalf("symlink-slot1 run 2 exit = %v, want context.Canceled", err)
			}
		})
	}

	t.Run("identity-bound", func(t *testing.T) {
		for _, scenario := range []string{"symlinked log directory", "symlinked active log", "hard-linked active log", "replaced log directory"} {
			t.Run(scenario, func(t *testing.T) {
				root := t.TempDir()
				installA := filepath.Join(root, "install-a")
				installB := filepath.Join(root, "install-b")
				configA := filepath.Join(installA, "global.yaml")
				configB := filepath.Join(installB, "global.yaml")
				maxSize := 32
				maxBackups := 2
				for _, path := range []string{configA, configB} {
					if err := globalconfig.Write(path, globalconfig.Config{
						APIVersion:      globalconfig.APIVersion,
						Kind:            globalconfig.Kind,
						Global:          globalconfig.Settings{MaxConcurrentAgents: 1, Scheduling: globalconfig.SchedulingWeighted},
						Client:          globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "DETENT_TEST_HUB_WORKER_TOKEN"},
						LogMaxSizeBytes: &maxSize,
						LogMaxBackups:   &maxBackups,
					}); err != nil {
						t.Fatal(err)
					}
				}

				outB, errB := service.LogPaths(service.Config{ConfigPath: configB})
				outStreamB, err := service.OpenRegularServiceLog(outB)
				if err != nil {
					t.Fatal(err)
				}
				defer outStreamB.Close()
				errStreamB, err := service.OpenRegularServiceLog(errB)
				if err != nil {
					t.Fatal(err)
				}
				defer errStreamB.Close()
				wantOutB := strings.Repeat("b", 64) + "INSTALL-B-OUT"
				wantErrB := strings.Repeat("e", 64) + "INSTALL-B-ERR"
				if _, err := outStreamB.WriteString(wantOutB); err != nil {
					t.Fatal(err)
				}
				if _, err := errStreamB.WriteString(wantErrB); err != nil {
					t.Fatal(err)
				}
				backupsB := map[string]string{
					rotatedLogPath(errB, 1): "b-backup-1",
					rotatedLogPath(errB, 2): "b-backup-2",
					rotatedLogPath(errB, 4): "b-backup-4",
				}
				for path, body := range backupsB {
					if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				outA, errA := service.LogPaths(service.Config{ConfigPath: configA})
				var streamOutA, streamErrA *os.File
				var infoOutB, infoErrB os.FileInfo
				switch scenario {
				case "symlinked log directory":
					if err := os.Symlink(filepath.Dir(errB), filepath.Join(installA, "logs")); err != nil {
						t.Fatal(err)
					}
					streamOutA, streamErrA = outStreamB, errStreamB
				case "replaced log directory":
					// Initialize installation A's own log directory first, then stop A and replace
					// its entire log directory with installation B's real log directory (valid markers + backups).
					initOutA, err := service.OpenRegularServiceLog(outA)
					if err != nil {
						t.Fatal(err)
					}
					initErrA, err := service.OpenRegularServiceLog(errA)
					if err != nil {
						_ = initOutA.Close()
						t.Fatal(err)
					}
					if err := errors.Join(initOutA.Close(), initErrA.Close()); err != nil {
						t.Fatal(err)
					}
					infoOutB, err = outStreamB.Stat()
					if err != nil {
						t.Fatal(err)
					}
					infoErrB, err = errStreamB.Stat()
					if err != nil {
						t.Fatal(err)
					}
					if err := errors.Join(outStreamB.Close(), errStreamB.Close()); err != nil {
						t.Fatal(err)
					}
					if err := os.RemoveAll(filepath.Dir(errA)); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(filepath.Dir(errB), filepath.Dir(errA)); err != nil {
						t.Fatal(err)
					}
					streamOutA, err = os.OpenFile(outA, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						t.Fatal(err)
					}
					defer streamOutA.Close()
					streamErrA, err = os.OpenFile(errA, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						t.Fatal(err)
					}
					defer streamErrA.Close()
				default:
					if err := os.MkdirAll(filepath.Dir(errA), 0o700); err != nil {
						t.Fatal(err)
					}
					if scenario == "symlinked active log" {
						if err := os.Symlink(outB, outA); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(errB, errA); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := os.Link(outB, outA); err != nil {
							t.Fatal(err)
						}
						if err := os.Link(errB, errA); err != nil {
							t.Fatal(err)
						}
					}
					var err error
					streamOutA, err = os.OpenFile(outA, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						t.Fatal(err)
					}
					defer streamOutA.Close()
					streamErrA, err = os.OpenFile(errA, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						t.Fatal(err)
					}
					defer streamErrA.Close()
				}

				if stdout, stderr, err := openScheduledTaskLogs(configA); err == nil {
					_ = errors.Join(stdout.Close(), stderr.Close())
					t.Fatalf("openScheduledTaskLogs() succeeded for %s, want error", scenario)
				}
				scheduledCmd := NewRootCommand(t.Context(), func(opts *options) {
					opts.lookupEnv = func(key string) string {
						switch key {
						case service.ManagerEnvironment:
							return string(service.ManagerScheduledTask)
						case "DETENT_TEST_HUB_WORKER_TOKEN":
							return "test-token"
						default:
							return ""
						}
					}
				}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
					return nil
				}))
				scheduledCmd.SilenceErrors = true
				scheduledCmd.SetArgs([]string{"--config", configA, "--headless"})
				if err := scheduledCmd.Execute(); err == nil {
					t.Fatalf("enrolled scheduled-task startup succeeded for %s, want error", scenario)
				}

				for _, manager := range []service.ManagerName{service.ManagerLaunchd, service.ManagerSystemd} {
					controller := NewShutdownController()
					runCtx, cancel := context.WithCancel(t.Context())
					cmd := NewRootCommand(runCtx, func(opts *options) {
						opts.shutdown = controller
						opts.serviceLogRetentionInterval = 10 * time.Millisecond
						opts.lookupEnv = func(key string) string {
							switch key {
							case service.ManagerEnvironment:
								return string(manager)
							case "DETENT_TEST_HUB_WORKER_TOKEN":
								return "test-token"
							default:
								return ""
							}
						}
					}, WithLoggerFunc(func(_ RuntimeSettings, _, _ io.Writer, _ bool) *slog.LevelVar {
						return nil
					}))
					cmd.SilenceErrors = true
					cmd.SetOut(streamOutA)
					cmd.SetErr(streamErrA)
					cmd.SetArgs([]string{"--config", configA, "--headless"})
					done := make(chan error, 1)
					go func() {
						defer close(done)
						done <- cmd.Execute()
					}()
					t.Cleanup(func() {
						cancel()
						<-done
					})
					testenv.WaitUntil(t, runCtx, func() error {
						if controller.Active() {
							return nil
						}
						select {
						case err := <-done:
							return fmt.Errorf("enrolled runner stopped before activation: %w", err)
						default:
							return errors.New("enrolled runner has not activated")
						}
					})
					cancel()
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Fatalf("identity-bound %s (%s) run exit = %v, want context.Canceled", scenario, manager, err)
					}
				}

				if scenario == "replaced log directory" {
					assertServiceLogText(t, outA, wantOutB)
					assertServiceLogText(t, errA, wantErrB)
					gotOutInfo, err := os.Lstat(outA)
					if err != nil || !os.SameFile(infoOutB, gotOutInfo) {
						t.Fatalf("replaced-dir stdout identity changed: err=%v", err)
					}
					gotErrInfo, err := os.Lstat(errA)
					if err != nil || !os.SameFile(infoErrB, gotErrInfo) {
						t.Fatalf("replaced-dir stderr identity changed: err=%v", err)
					}
					for _, check := range []struct {
						index int
						want  string
					}{
						{index: 1, want: "b-backup-1"},
						{index: 2, want: "b-backup-2"},
						{index: 4, want: "b-backup-4"},
					} {
						assertServiceLogText(t, rotatedLogPath(errA, check.index), check.want)
					}
					if _, err := streamErrA.WriteString("-still-writable"); err != nil {
						t.Fatal(err)
					}
					assertServiceLogText(t, errA, wantErrB+"-still-writable")
				} else {
					assertServiceLogText(t, outB, wantOutB)
					assertServiceLogText(t, errB, wantErrB)
					if scenario == "symlinked active log" {
						assertServiceLogSymlink(t, outA, outB)
						assertServiceLogSymlink(t, errA, errB)
					}
					for path, want := range backupsB {
						assertServiceLogText(t, path, want)
					}
				}
			})
		}

		t.Run("foreign backup moved with slot marker", func(t *testing.T) {
			for _, scenario := range []string{"other installation", "other stream", "other slot"} {
				t.Run(scenario, func(t *testing.T) {
					root := t.TempDir()
					installA := filepath.Join(root, "install-a")
					installB := filepath.Join(root, "install-b")
					outA, errA := service.LogPaths(service.Config{ConfigPath: filepath.Join(installA, "global.yaml")})
					_, errB := service.LogPaths(service.Config{ConfigPath: filepath.Join(installB, "global.yaml")})

					streamOutA := openServiceLogFixture(t, outA)
					defer streamOutA.Close()
					streamErrA := openServiceLogFixture(t, errA)
					defer streamErrA.Close()
					logOutA := serviceLog{path: outA, stream: streamOutA}
					defer func() { _ = logOutA.close() }()
					logErrA := serviceLog{path: errA, stream: streamErrA}
					defer func() { _ = logErrA.close() }()

					dirA := filepath.Dir(errA)
					baseErr := filepath.Base(errA)
					baseOut := filepath.Base(outA)

					var movedBackupInfo os.FileInfo
					var wantMovedBody string
					var wantMovedMarker string
					var excessPath, excessMarkerPath, wantExcessBody, wantExcessMarker string
					var orphanMarkerPath, wantOrphanMarker string

					switch scenario {
					case "other installation":
						streamErrB := openServiceLogFixture(t, errB)
						defer streamErrB.Close()
						logErrB := serviceLog{path: errB, stream: streamErrB}
						defer func() { _ = logErrB.close() }()
						for idx := 1; idx <= 4; idx++ {
							if _, err := fmt.Fprintf(streamErrB, "%sINSTALL-B-SLOT-%d", strings.Repeat("b", 48), idx); err != nil {
								t.Fatal(err)
							}
							if err := logErrB.retain(logRotation{MaxSizeBytes: 32, MaxBackups: 4}); err != nil {
								t.Fatalf("install-b retain(%d) error = %v", idx, err)
							}
						}
						dirB := filepath.Dir(errB)
						srcSlot1 := rotatedLogPath(errB, 1)
						srcMarker1 := filepath.Join(dirB, serviceLogSlotMarkerName(baseErr, 1))
						srcSlot4 := rotatedLogPath(errB, 4)
						srcMarker4 := filepath.Join(dirB, serviceLogSlotMarkerName(baseErr, 4))
						srcMarker3 := filepath.Join(dirB, serviceLogSlotMarkerName(baseErr, 3))

						wantMovedBytes, err := os.ReadFile(srcSlot1)
						if err != nil {
							t.Fatal(err)
						}
						wantMovedBody = string(wantMovedBytes)
						wantMovedMarkerBytes, err := os.ReadFile(srcMarker1)
						if err != nil {
							t.Fatal(err)
						}
						wantMovedMarker = string(wantMovedMarkerBytes)
						movedBackupInfo, err = os.Lstat(srcSlot1)
						if err != nil {
							t.Fatal(err)
						}

						wantExcessBytes, err := os.ReadFile(srcSlot4)
						if err != nil {
							t.Fatal(err)
						}
						wantExcessBody = string(wantExcessBytes)
						wantExcessMarkerBytes, err := os.ReadFile(srcMarker4)
						if err != nil {
							t.Fatal(err)
						}
						wantExcessMarker = string(wantExcessMarkerBytes)
						wantOrphanMarkerBytes, err := os.ReadFile(srcMarker3)
						if err != nil {
							t.Fatal(err)
						}
						wantOrphanMarker = string(wantOrphanMarkerBytes)

						if err := os.Rename(srcSlot1, rotatedLogPath(errA, 1)); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(srcMarker1, filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 1))); err != nil {
							t.Fatal(err)
						}
						excessPath = rotatedLogPath(errA, 4)
						excessMarkerPath = filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 4))
						if err := os.Rename(srcSlot4, excessPath); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(srcMarker4, excessMarkerPath); err != nil {
							t.Fatal(err)
						}
						orphanMarkerPath = filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 3))
						if err := os.Rename(srcMarker3, orphanMarkerPath); err != nil {
							t.Fatal(err)
						}
					case "other stream":
						if _, err := streamOutA.WriteString(strings.Repeat("o", 48) + "OUT-STREAM-TAIL1"); err != nil {
							t.Fatal(err)
						}
						if err := logOutA.retain(logRotation{MaxSizeBytes: 32, MaxBackups: 2}); err != nil {
							t.Fatalf("install-a stdout retain() error = %v", err)
						}
						srcSlot1 := rotatedLogPath(outA, 1)
						srcMarker1 := filepath.Join(dirA, serviceLogSlotMarkerName(baseOut, 1))
						wantMovedBytes, err := os.ReadFile(srcSlot1)
						if err != nil {
							t.Fatal(err)
						}
						wantMovedBody = string(wantMovedBytes)
						wantMovedMarkerBytes, err := os.ReadFile(srcMarker1)
						if err != nil {
							t.Fatal(err)
						}
						wantMovedMarker = string(wantMovedMarkerBytes)
						movedBackupInfo, err = os.Lstat(srcSlot1)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(srcSlot1, rotatedLogPath(errA, 1)); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(srcMarker1, filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 1))); err != nil {
							t.Fatal(err)
						}
					case "other slot":
						for idx := 1; idx <= 2; idx++ {
							if _, err := fmt.Fprintf(streamErrA, "%sERR-STREAM-SLOT%d", strings.Repeat("e", 48), idx); err != nil {
								t.Fatal(err)
							}
							if err := logErrA.retain(logRotation{MaxSizeBytes: 32, MaxBackups: 2}); err != nil {
								t.Fatalf("install-a stderr retain(%d) error = %v", idx, err)
							}
						}
						if err := os.Remove(rotatedLogPath(errA, 1)); err != nil {
							t.Fatal(err)
						}
						if err := os.Remove(filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 1))); err != nil {
							t.Fatal(err)
						}
						srcSlot2 := rotatedLogPath(errA, 2)
						srcMarker2 := filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 2))
						wantMovedBytes, err := os.ReadFile(srcSlot2)
						if err != nil {
							t.Fatal(err)
						}
						wantMovedBody = string(wantMovedBytes)
						wantMovedMarkerBytes, err := os.ReadFile(srcMarker2)
						if err != nil {
							t.Fatal(err)
						}
						wantMovedMarker = string(wantMovedMarkerBytes)
						movedBackupInfo, err = os.Lstat(srcSlot2)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(srcSlot2, rotatedLogPath(errA, 1)); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(srcMarker2, filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 1))); err != nil {
							t.Fatal(err)
						}
					}

					activeBody := strings.Repeat("a", 48) + "INSTALL-A-ACTIVE"
					if _, err := streamErrA.WriteString(activeBody); err != nil {
						t.Fatal(err)
					}
					if err := logErrA.retain(logRotation{MaxSizeBytes: 16, MaxBackups: 2}); err != nil {
						t.Fatalf("install-a retain(%s) error = %v", scenario, err)
					}

					assertServiceLogText(t, errA, "INSTALL-A-ACTIVE")
					assertServiceLogText(t, rotatedLogPath(errA, 1), wantMovedBody)
					gotMovedInfo, err := os.Lstat(rotatedLogPath(errA, 1))
					if err != nil || !os.SameFile(movedBackupInfo, gotMovedInfo) {
						t.Fatalf("moved backup identity changed for %s: err=%v", scenario, err)
					}
					assertServiceLogText(t, filepath.Join(dirA, serviceLogSlotMarkerName(baseErr, 1)), wantMovedMarker)
					if excessPath != "" {
						assertServiceLogText(t, excessPath, wantExcessBody)
						assertServiceLogText(t, excessMarkerPath, wantExcessMarker)
					}
					if orphanMarkerPath != "" {
						assertServiceLogText(t, orphanMarkerPath, wantOrphanMarker)
					}
				})
			}
		})
	})
}

func TestServiceLogRetentionResetsOffsetWithoutAppend(t *testing.T) {
	t.Parallel()
	configPath := filepath.Join(t.TempDir(), "global.yaml")
	_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	created, err := service.OpenRegularServiceLog(errPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := created.Close(); err != nil {
		t.Fatal(err)
	}
	stream, err := os.OpenFile(errPath, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.WriteString(strings.Repeat("x", 64) + "TAIL1234"); err != nil {
		t.Fatal(err)
	}
	stop := startServiceLogRetention(t.Context(), string(service.ManagerLaunchd), configPath, logRotation{MaxSizeBytes: 8, MaxBackups: 1}, nil, stream)
	stop()
	assertServiceLogText(t, errPath, "")
	assertServiceLogText(t, errPath+".1", "TAIL1234")
	if _, err := stream.WriteString("next"); err != nil {
		t.Fatal(err)
	}
	assertServiceLogText(t, errPath, "next")
}

func TestOpenScheduledTaskLogsRejectsSymlink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	configPath := filepath.Join(root, "global.yaml")
	_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
	if err := os.MkdirAll(filepath.Dir(errPath), 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, "foreign.txt")
	if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, errPath); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, err := openScheduledTaskLogs(configPath); err == nil {
		_ = errors.Join(stdout.Close(), stderr.Close())
		t.Fatal("openScheduledTaskLogs() succeeded on symlinked stderr log")
	}
	assertServiceLogText(t, foreign, "untouched")
}

func TestServiceLogRetentionRejectsSymlinkedLogDirectory(t *testing.T) {
	t.Parallel()
	for _, manager := range []service.ManagerName{service.ManagerLaunchd, service.ManagerSystemd} {
		t.Run(string(manager), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				installA := filepath.Join(root, "install-a")
				installB := filepath.Join(root, "install-b")
				if err := os.MkdirAll(installA, 0o700); err != nil {
					t.Fatal(err)
				}
				configA := filepath.Join(installA, "global.yaml")
				configB := filepath.Join(installB, "global.yaml")
				outB, errB := service.LogPaths(service.Config{ConfigPath: configB})
				outStreamB, err := service.OpenRegularServiceLog(outB)
				if err != nil {
					t.Fatal(err)
				}
				defer outStreamB.Close()
				errStreamB, err := service.OpenRegularServiceLog(errB)
				if err != nil {
					t.Fatal(err)
				}
				defer errStreamB.Close()

				wantOutB := strings.Repeat("b", 64) + "INSTALL-B-STDOUT"
				wantErrB := strings.Repeat("e", 64) + "INSTALL-B-STDERR"
				if _, err := outStreamB.WriteString(wantOutB); err != nil {
					t.Fatal(err)
				}
				if _, err := errStreamB.WriteString(wantErrB); err != nil {
					t.Fatal(err)
				}
				backupsB := map[string]string{
					rotatedLogPath(errB, 1): "b-backup-1",
					rotatedLogPath(errB, 2): "b-backup-2",
					rotatedLogPath(errB, 3): "b-backup-3",
					rotatedLogPath(errB, 4): "b-backup-4",
				}
				for path, body := range backupsB {
					if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				if err := os.Symlink(filepath.Dir(errB), filepath.Join(installA, "logs")); err != nil {
					t.Fatal(err)
				}

				if stdout, stderr, err := openScheduledTaskLogs(configA); err == nil {
					_ = errors.Join(stdout.Close(), stderr.Close())
					t.Fatal("openScheduledTaskLogs() succeeded on symlinked log directory")
				}

				outA, errA := service.LogPaths(service.Config{ConfigPath: configA})
				streamOutA, err := os.OpenFile(outA, os.O_WRONLY|os.O_APPEND, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer streamOutA.Close()
				streamErrA, err := os.OpenFile(errA, os.O_WRONLY|os.O_APPEND, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer streamErrA.Close()

				stop := startServiceLogRetention(t.Context(), string(manager), configA, logRotation{MaxSizeBytes: 16, MaxBackups: 2}, streamOutA, streamErrA)
				time.Sleep(2 * serviceLogRetentionInterval)
				synctest.Wait()
				stop()

				assertServiceLogText(t, outB, wantOutB)
				assertServiceLogText(t, errB, wantErrB)
				for path, want := range backupsB {
					assertServiceLogText(t, path, want)
				}
			})
		})
	}
}

func TestServiceLogRetentionPrunesExcessBackupsAcrossGapsAndPasses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		configPath := filepath.Join(root, "global.yaml")
		_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
		stream := openServiceLogFixture(t, errPath)
		defer stream.Close()

		foreign := filepath.Join(root, "foreign.txt")
		if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}
		seedOwnedServiceLogBackup(t, errPath, 1, "keep-1")
		seedOwnedServiceLogBackup(t, errPath, 2, "keep-2")
		const unrelatedCount = 150
		for i := range unrelatedCount {
			name := fmt.Sprintf("unrelated-%03d.log", i)
			if err := os.WriteFile(filepath.Join(filepath.Dir(errPath), name), []byte("unrelated"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var excessPaths []string
		seedExcess := func(idx int, body string) {
			t.Helper()
			excessPaths = append(excessPaths, seedOwnedServiceLogBackup(t, errPath, idx, body))
		}
		if err := os.Link(foreign, rotatedLogPath(errPath, 3)); err != nil {
			t.Fatal(err)
		}
		seedExcess(4, "gap")
		if err := os.Symlink(foreign, rotatedLogPath(errPath, 5)); err != nil {
			t.Fatal(err)
		}
		const totalGappedExtra = 80
		for i := range totalGappedExtra {
			seedExcess(6+(i*2), "excess")
		}

		countRegularExcess := func() int {
			t.Helper()
			count := 0
			for _, excessPath := range excessPaths {
				_, err := os.Lstat(excessPath)
				if err == nil {
					count++
					continue
				}
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			return count
		}

		stop := startServiceLogRetention(t.Context(), string(service.ManagerLaunchd), configPath, logRotation{MaxSizeBytes: 32, MaxBackups: 2}, nil, stream)
		defer stop()

		if remaining := countRegularExcess(); remaining == 0 {
			t.Fatal("initial pass removed all excess backups despite large directory; expected bounded per-pass pruning")
		}

		const maxTicks = 16
		ticks := 0
		for ticks < maxTicks && countRegularExcess() > 0 {
			ticks++
			time.Sleep(serviceLogRetentionInterval)
			synctest.Wait()
		}
		if ticks == 0 {
			t.Fatal("expected multi-tick pruning progress")
		}
		for _, excessPath := range excessPaths {
			if _, err := os.Lstat(excessPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("excess regular backup %s still exists after %d maintenance ticks: %v", filepath.Base(excessPath), ticks, err)
			}
		}
		assertServiceLogText(t, rotatedLogPath(errPath, 1), "keep-1")
		assertServiceLogText(t, rotatedLogPath(errPath, 2), "keep-2")
		assertServiceLogText(t, rotatedLogPath(errPath, 3), "untouched")
		assertServiceLogSymlink(t, rotatedLogPath(errPath, 5), foreign)
		assertServiceLogText(t, foreign, "untouched")
		for i := range unrelatedCount {
			name := fmt.Sprintf("unrelated-%03d.log", i)
			assertServiceLogText(t, filepath.Join(filepath.Dir(errPath), name), "unrelated")
		}
	})

	t.Run("directory replaced during pruning", func(t *testing.T) {
		t.Parallel()
		for _, scenario := range []string{"during remove", "entry replaced in place", "active file replaced during scan", "active file replaced before remove", "active marker replaced before remove", "between passes"} {
			t.Run(scenario, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				installA := filepath.Join(root, "install-a")
				installB := filepath.Join(root, "install-b")
				configA := filepath.Join(installA, "global.yaml")
				configB := filepath.Join(installB, "global.yaml")
				_, errA := service.LogPaths(service.Config{ConfigPath: configA})
				_, errB := service.LogPaths(service.Config{ConfigPath: configB})

				streamA := openServiceLogFixture(t, errA)
				defer streamA.Close()
				streamB := openServiceLogFixture(t, errB)
				defer streamB.Close()

				dirA := filepath.Dir(errA)
				dirB := filepath.Dir(errB)
				movedDirA := filepath.Join(installA, "logs-moved")

				backupsB := map[string]string{
					rotatedLogPath(errB, 4): "install-b-backup-4",
					rotatedLogPath(errB, 6): "install-b-backup-6",
				}
				for path, body := range backupsB {
					if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				seedOwnedServiceLogBackup(t, errA, 4, "install-a-backup-4")
				seedOwnedServiceLogBackup(t, errA, 6, "install-a-backup-6")

				log := serviceLog{path: errA, stream: streamA}
				defer func() {
					if err := log.close(); err != nil {
						t.Fatalf("close serviceLog: %v", err)
					}
				}()

				streamInfoA, err := streamA.Stat()
				if err != nil {
					t.Fatal(err)
				}

				if scenario == "during remove" {
					dirInfoA, err := os.Lstat(dirA)
					if err != nil {
						t.Fatal(err)
					}
					swapped := false
					var swappedName string
					_, err = log.scanAndPruneLogBackupsWithHook(dirInfoA, streamInfoA, logRotation{MaxSizeBytes: 32, MaxBackups: 2}, func(name string) {
						if swapped {
							return
						}
						swapped = true
						swappedName = name
						if err := os.Rename(dirA, movedDirA); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(dirB, dirA); err != nil {
							t.Fatal(err)
						}
					})
					if err != nil {
						t.Fatalf("scanAndPruneLogBackupsWithHook() error = %v", err)
					}
					if !swapped {
						t.Fatal("expected directory replacement hook to fire during pruning")
					}
					for path, want := range backupsB {
						assertServiceLogText(t, path, want)
					}
					if _, err := os.Lstat(filepath.Join(movedDirA, swappedName)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected pinned removal of %s in original directory, got %v", swappedName, err)
					}
					otherName := filepath.Base(rotatedLogPath(errA, 6))
					if swappedName == otherName {
						otherName = filepath.Base(rotatedLogPath(errA, 4))
					}
					if _, err := os.Lstat(filepath.Join(movedDirA, otherName)); err != nil {
						t.Fatalf("expected pruning to stop after directory replacement and preserve %s: %v", otherName, err)
					}
					if log.pruneDir != nil || log.pruneRoot != nil {
						t.Fatal("expected prune handles to be closed after directory replacement")
					}
					return
				}

				if scenario == "entry replaced in place" {
					dirInfoA, err := os.Lstat(dirA)
					if err != nil {
						t.Fatal(err)
					}
					target4 := rotatedLogPath(errA, 4)
					renamed4 := filepath.Join(dirA, "renamed-backup-4.log")
					replaced := false
					_, err = log.scanAndPruneLogBackupsWithHook(dirInfoA, streamInfoA, logRotation{MaxSizeBytes: 32, MaxBackups: 2}, func(name string) {
						if name != filepath.Base(target4) || replaced {
							return
						}
						replaced = true
						if err := os.Rename(target4, renamed4); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(target4, []byte("replacement-backup-4"), 0o600); err != nil {
							t.Fatal(err)
						}
					})
					if err != nil {
						t.Fatalf("scanAndPruneLogBackupsWithHook() error = %v", err)
					}
					if !replaced {
						t.Fatal("expected in-place entry replacement hook to fire for .4")
					}
					assertServiceLogText(t, target4, "replacement-backup-4")
					assertServiceLogText(t, renamed4, "install-a-backup-4")
					if _, err := os.Lstat(rotatedLogPath(errA, 6)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected unreplaced excess backup .6 to be pruned, got %v", err)
					}
					return
				}

				if scenario == "active file replaced during scan" || scenario == "active file replaced before remove" {
					dirInfoA, err := os.Lstat(dirA)
					if err != nil {
						t.Fatal(err)
					}
					movedActive := filepath.Join(dirA, "moved-active.log")
					replaced := false
					replaceActive := func(string) {
						if replaced {
							return
						}
						replaced = true
						if err := os.Rename(errA, movedActive); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(errA, []byte("new-runner-active"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					var hook func(string)
					if scenario == "active file replaced during scan" {
						log.onBackupProbe = replaceActive
					} else {
						hook = replaceActive
					}
					_, err = log.scanAndPruneLogBackupsWithHook(dirInfoA, streamInfoA, logRotation{MaxSizeBytes: 32, MaxBackups: 2}, hook)
					if err != nil {
						t.Fatalf("scanAndPruneLogBackupsWithHook() error = %v", err)
					}
					if !replaced {
						t.Fatalf("expected active-file replacement hook to fire for %s", scenario)
					}
					assertServiceLogText(t, errA, "new-runner-active")
					assertServiceLogText(t, rotatedLogPath(errA, 4), "install-a-backup-4")
					assertServiceLogText(t, rotatedLogPath(errA, 6), "install-a-backup-6")
					if log.pruneDir != nil || log.pruneRoot != nil {
						t.Fatal("expected prune handles to be closed after active file replacement")
					}
					return
				}

				if scenario == "active marker replaced before remove" {
					dirInfoA, err := os.Lstat(dirA)
					if err != nil {
						t.Fatal(err)
					}
					installID, err := service.ActiveLogInstallIdentity(dirA, filepath.Base(errA))
					if err != nil {
						t.Fatal(err)
					}
					markerPath := filepath.Join(dirA, service.ActiveLogMarkerName(filepath.Base(errA)))
					replacementMarker := fmt.Sprintf("active %s replaced-stream\n", installID)
					replaced := false
					var replacementInfo os.FileInfo
					_, err = log.scanAndPruneLogBackupsWithHook(dirInfoA, streamInfoA, logRotation{MaxSizeBytes: 32, MaxBackups: 2}, func(string) {
						if replaced {
							return
						}
						replaced = true
						if err := os.Remove(markerPath); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(markerPath, []byte(replacementMarker), 0o600); err != nil {
							t.Fatal(err)
						}
						replacementInfo, err = os.Lstat(markerPath)
						if err != nil {
							t.Fatal(err)
						}
					})
					if err != nil {
						t.Fatalf("scanAndPruneLogBackupsWithHook() error = %v", err)
					}
					if !replaced {
						t.Fatal("expected active-marker replacement hook to fire before removal")
					}
					assertServiceLogText(t, rotatedLogPath(errA, 4), "install-a-backup-4")
					assertServiceLogText(t, rotatedLogPath(errA, 6), "install-a-backup-6")
					assertServiceLogText(t, markerPath, replacementMarker)
					markerAfter, err := os.Lstat(markerPath)
					if err != nil {
						t.Fatalf("lstat replacement marker after: %v", err)
					}
					if !os.SameFile(replacementInfo, markerAfter) {
						t.Fatal("replacement active marker identity changed")
					}
					if log.pruneDir != nil || log.pruneRoot != nil {
						t.Fatal("expected prune handles to be closed after active marker replacement")
					}
					overBudget := strings.Repeat("m", 48)
					if _, err := streamA.WriteString(overBudget); err != nil {
						t.Fatal(err)
					}
					if err := log.retain(logRotation{MaxSizeBytes: 32, MaxBackups: 2}); err != nil {
						t.Fatalf("retain() after active marker replacement error = %v", err)
					}
					assertServiceLogText(t, errA, overBudget)
					assertServiceLogText(t, rotatedLogPath(errA, 4), "install-a-backup-4")
					assertServiceLogText(t, rotatedLogPath(errA, 6), "install-a-backup-6")
					assertServiceLogText(t, markerPath, replacementMarker)
					return
				}

				for i := range serviceLogExcessBackupPassLimit + 10 {
					name := fmt.Sprintf("unrelated-%03d.log", i)
					if err := os.WriteFile(filepath.Join(dirA, name), []byte("unrelated"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := log.retain(logRotation{MaxSizeBytes: 32, MaxBackups: 2}); err != nil {
					t.Fatalf("first retain() error = %v", err)
				}
				if log.pruneDir == nil || log.pruneRoot == nil {
					t.Fatal("expected multi-pass prune handles to stay open after first pass")
				}
				if err := os.Rename(dirA, movedDirA); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dirB, dirA); err != nil {
					t.Fatal(err)
				}
				if err := log.retain(logRotation{MaxSizeBytes: 32, MaxBackups: 2}); err != nil {
					t.Fatalf("second retain() error = %v", err)
				}
				for path, want := range backupsB {
					assertServiceLogText(t, path, want)
				}
				if log.pruneDir != nil || log.pruneRoot != nil {
					t.Fatal("expected prune handles to be closed after directory replacement between passes")
				}
			})
		}
	})

	t.Run("sparse directory with large backup limit", func(t *testing.T) {
		t.Parallel()
		const largeMaxBackups = 100000
		rotation := logRotation{MaxSizeBytes: 16, MaxBackups: largeMaxBackups}

		idleRoot := t.TempDir()
		_, idleErrPath := service.LogPaths(service.Config{ConfigPath: filepath.Join(idleRoot, "global.yaml")})
		idleStream := openServiceLogFixture(t, idleErrPath)
		defer idleStream.Close()
		idleProbes := 0
		idleLog := serviceLog{
			path:   idleErrPath,
			stream: idleStream,
			onBackupProbe: func(string) {
				idleProbes++
			},
		}
		defer func() {
			if err := idleLog.close(); err != nil {
				t.Fatalf("close idle serviceLog: %v", err)
			}
		}()
		if err := idleLog.retain(rotation); err != nil {
			t.Fatalf("idle retain() with no backups error = %v", err)
		}
		if idleProbes != 0 {
			t.Fatalf("idle retain() probed %d backup slots with no backups, want 0", idleProbes)
		}

		root := t.TempDir()
		configPath := filepath.Join(root, "global.yaml")
		_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
		stream := openServiceLogFixture(t, errPath)
		defer stream.Close()

		probes := 0
		log := serviceLog{
			path:   errPath,
			stream: stream,
			onBackupProbe: func(string) {
				probes++
			},
		}
		defer func() {
			if err := log.close(); err != nil {
				t.Fatalf("close serviceLog: %v", err)
			}
		}()

		oversized := strings.Repeat("z", 48) + "SPARSE-TAIL-0016"
		seedOwnedServiceLogBackup(t, errPath, 1, oversized)
		seedOwnedServiceLogBackup(t, errPath, 50000, "keep-50000")
		seedOwnedServiceLogBackup(t, errPath, largeMaxBackups+1, "excess")
		unrelated := filepath.Join(filepath.Dir(errPath), "unrelated.log")
		if err := os.WriteFile(unrelated, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}

		probes = 0
		if err := log.retain(rotation); err != nil {
			t.Fatalf("retain() on sparse directory error = %v", err)
		}
		if probes > 7 {
			t.Fatalf("retain() probed %d backup slots in sparse directory with MaxBackups=%d, want <= 7", probes, largeMaxBackups)
		}
		assertServiceLogText(t, rotatedLogPath(errPath, 1), "SPARSE-TAIL-0016")
		assertServiceLogText(t, rotatedLogPath(errPath, 50000), "keep-50000")
		assertServiceLogText(t, unrelated, "untouched")
		if _, err := os.Lstat(rotatedLogPath(errPath, largeMaxBackups+1)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected excess backup %d to be pruned, got %v", largeMaxBackups+1, err)
		}

		probes = 0
		if err := log.retain(rotation); err != nil {
			t.Fatalf("second idle retain() error = %v", err)
		}
		if probes > 4 {
			t.Fatalf("second idle retain() probed %d entries, want <= 4 (2 backups + 2 slot markers)", probes)
		}

		maxRotation := logRotation{MaxSizeBytes: 8, MaxBackups: math.MaxInt}
		if _, err := stream.WriteString(strings.Repeat("c", 32) + "ACTIVE-8"); err != nil {
			t.Fatal(err)
		}
		probes = 0
		if err := log.retain(maxRotation); err != nil {
			t.Fatalf("retain() with oversized active stream and MaxBackups=MaxInt error = %v", err)
		}
		if probes > 9 {
			t.Fatalf("active rotation with MaxBackups=MaxInt probed %d entries, want <= 9", probes)
		}
		assertServiceLogText(t, errPath, "")
		assertServiceLogText(t, rotatedLogPath(errPath, 1), "ACTIVE-8")
		assertServiceLogText(t, rotatedLogPath(errPath, 2), "AIL-0016")
		assertServiceLogText(t, rotatedLogPath(errPath, 50000), "ep-50000")
		assertServiceLogText(t, unrelated, "untouched")
	})

	t.Run("consecutive occupied slots with large backup limit", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		configPath := filepath.Join(root, "global.yaml")
		_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
		stream := openServiceLogFixture(t, errPath)
		defer stream.Close()

		const maxBackups = 200
		for i := 1; i <= maxBackups; i++ {
			seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
		}
		if _, err := stream.WriteString(strings.Repeat("x", 32) + "CONSECUTIVE-0016"); err != nil {
			t.Fatal(err)
		}

		probes := 0
		log := serviceLog{
			path:   errPath,
			stream: stream,
			onBackupProbe: func(string) {
				probes++
			},
		}
		defer func() {
			if err := log.close(); err != nil {
				t.Fatalf("close serviceLog: %v", err)
			}
		}()

		rotation := logRotation{MaxSizeBytes: 16, MaxBackups: maxBackups}
		const maxProbesPerPass = 2 * serviceLogExcessBackupPassLimit
		passes := 0
		const maxPasses = 16
		for passes < maxPasses {
			passes++
			probes = 0
			if err := log.retain(rotation); err != nil {
				t.Fatalf("pass %d retain() error = %v", passes, err)
			}
			if probes > maxProbesPerPass {
				t.Fatalf("pass %d probed %d backup slots, want <= %d", passes, probes, maxProbesPerPass)
			}
			active, err := os.ReadFile(errPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(active) == 0 {
				break
			}
		}
		if passes < 2 {
			t.Fatalf("rotation across %d consecutive slots completed in %d pass, expected bounded multi-pass progress", maxBackups, passes)
		}
		assertServiceLogText(t, errPath, "")
		assertServiceLogText(t, rotatedLogPath(errPath, 1), "CONSECUTIVE-0016")
		assertServiceLogText(t, rotatedLogPath(errPath, 2), "slot-001")
		assertServiceLogText(t, rotatedLogPath(errPath, maxBackups), fmt.Sprintf("slot-%03d", maxBackups-1))
		if _, err := os.Lstat(rotatedLogPath(errPath, maxBackups+1)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected backup %d after rotation: %v", maxBackups+1, err)
		}
		if _, err := stream.WriteString("continued"); err != nil {
			t.Fatal(err)
		}
		assertServiceLogText(t, errPath, "continued")
	})

	t.Run("startup with oversized active stream and maximum backup limit", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			root := t.TempDir()
			configPath := filepath.Join(root, "global.yaml")
			_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
			stream := openServiceLogFixture(t, errPath)
			defer stream.Close()

			if _, err := stream.WriteString(strings.Repeat("s", 48) + "STARTUP-TAIL-016"); err != nil {
				t.Fatal(err)
			}
			stop := startServiceLogRetention(t.Context(), string(service.ManagerLaunchd), configPath, logRotation{MaxSizeBytes: 16, MaxBackups: math.MaxInt}, nil, stream)
			defer stop()

			assertServiceLogText(t, errPath, "")
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "STARTUP-TAIL-016")
			if _, err := stream.WriteString("post-startup"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "post-startup")
		})
	})

	t.Run("oversized backup replaced before trim", func(t *testing.T) {
		t.Parallel()
		for _, withActiveRotate := range []bool{false, true} {
			name := "direct"
			if withActiveRotate {
				name = "after slot shift"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stream := openServiceLogFixture(t, errPath)
				defer stream.Close()

				originalBody := strings.Repeat("o", 48) + "ORIGINAL-TAIL-16"
				replacementBody := strings.Repeat("r", 48) + "REPLACE-TAIL-016"
				backup1 := seedOwnedServiceLogBackup(t, errPath, 1, originalBody)
				if withActiveRotate {
					if _, err := stream.WriteString(strings.Repeat("a", 32) + "ACTIVE-ROTATE-16"); err != nil {
						t.Fatal(err)
					}
				}

				targetSlot := backup1
				if withActiveRotate {
					targetSlot = rotatedLogPath(errPath, 2)
				}
				targetBase := filepath.Base(targetSlot)
				renamed := filepath.Join(filepath.Dir(errPath), "renamed-oversized.log")

				probeCounts := map[string]int{}
				replaced := false
				log := serviceLog{
					path:   errPath,
					stream: stream,
					onBackupProbe: func(probed string) {
						probeCounts[probed]++
						if replaced || probed != targetBase || probeCounts[probed] < 2 {
							return
						}
						replaced = true
						if err := os.Rename(targetSlot, renamed); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(targetSlot, []byte(replacementBody), 0o600); err != nil {
							t.Fatal(err)
						}
					},
				}
				defer func() {
					if err := log.close(); err != nil {
						t.Fatalf("close serviceLog: %v", err)
					}
				}()

				if err := log.retain(logRotation{MaxSizeBytes: 16, MaxBackups: 2}); err != nil {
					t.Fatalf("retain() error = %v", err)
				}
				if !replaced {
					t.Fatalf("expected replacement hook to fire for %s (probes: %v)", targetBase, probeCounts)
				}
				assertServiceLogText(t, renamed, originalBody)
				assertServiceLogText(t, targetSlot, replacementBody)
				if withActiveRotate {
					assertServiceLogText(t, backup1, "ACTIVE-ROTATE-16")
					assertServiceLogText(t, errPath, "")
				}
			})
		}
	})

	t.Run("dense slot replaced before eviction", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			maxBackups int
			acrossPass bool
		}{
			{name: "same pass eviction", maxBackups: serviceLogExcessBackupPassLimit + 1},
			{name: "next pass eviction", maxBackups: serviceLogExcessBackupPassLimit, acrossPass: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stream := openServiceLogFixture(t, errPath)
				defer stream.Close()

				for i := 1; i <= tc.maxBackups; i++ {
					seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
				}
				activeBody := strings.Repeat("a", 32) + "ACTIVE-EVICT-016"
				if _, err := stream.WriteString(activeBody); err != nil {
					t.Fatal(err)
				}

				targetSlot := rotatedLogPath(errPath, tc.maxBackups)
				targetBase := filepath.Base(targetSlot)
				renamed := filepath.Join(filepath.Dir(errPath), "renamed-evict-slot.log")
				originalBody := fmt.Sprintf("slot-%03d", tc.maxBackups)
				replacementBody := "replacement-slot"

				probeCounts := map[string]int{}
				replaced := false
				replaceTarget := func() {
					replaced = true
					if err := os.Rename(targetSlot, renamed); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(targetSlot, []byte(replacementBody), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				log := serviceLog{
					path:   errPath,
					stream: stream,
				}
				if !tc.acrossPass {
					log.onBackupProbe = func(probed string) {
						probeCounts[probed]++
						if replaced || probed != targetBase || probeCounts[probed] < 3 {
							return
						}
						replaceTarget()
					}
				}
				defer func() {
					if err := log.close(); err != nil {
						t.Fatalf("close serviceLog: %v", err)
					}
				}()

				rotation := logRotation{MaxSizeBytes: 16, MaxBackups: tc.maxBackups}
				if err := log.retain(rotation); err != nil {
					t.Fatalf("first retain() error = %v", err)
				}
				if !tc.acrossPass {
					if err := log.retain(rotation); err != nil {
						t.Fatalf("second retain() error = %v", err)
					}
				}
				if tc.acrossPass {
					assertServiceLogText(t, errPath, activeBody)
					assertServiceLogText(t, targetSlot, originalBody)
					replaceTarget()
					if err := log.retain(rotation); err != nil {
						t.Fatalf("second retain() error = %v", err)
					}
				}
				if !replaced {
					t.Fatalf("expected replacement hook to fire for %s (probes: %v)", targetBase, probeCounts)
				}
				assertServiceLogText(t, errPath, activeBody)
				assertServiceLogText(t, targetSlot, replacementBody)
				assertServiceLogText(t, renamed, originalBody)
				for i := 1; i < tc.maxBackups; i++ {
					assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i))
				}
				entries := nonSlotMarkerEntries(t, filepath.Dir(errPath), filepath.Base(errPath))
				wantEntries := tc.maxBackups + 2
				if len(entries) != wantEntries {
					t.Fatalf("files after replaced eviction = %v; want %d files", entries, wantEntries)
				}
			})
		}
	})

	t.Run("dense shift slot replaced between passes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name            string
			maxBackups      int
			replaceSlot     int
			passesBefore    int
			passesAfter     int
			expectEmptySlot int
		}{
			{
				name:         "final pass shift",
				maxBackups:   33,
				replaceSlot:  2,
				passesBefore: 1,
				passesAfter:  1,
			},
			{
				name:            "multi-pass final shift",
				maxBackups:      serviceLogExcessBackupPassLimit + 1,
				replaceSlot:     2,
				passesBefore:    2,
				passesAfter:     1,
				expectEmptySlot: 3,
			},
			{
				name:         "next pass pre-eviction shift slot",
				maxBackups:   serviceLogExcessBackupPassLimit,
				replaceSlot:  serviceLogExcessBackupPassLimit - 1,
				passesBefore: 1,
				passesAfter:  1,
			},
			{
				name:            "mid-pass shift",
				maxBackups:      130,
				replaceSlot:     50,
				passesBefore:    2,
				passesAfter:     2,
				expectEmptySlot: 51,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stream := openServiceLogFixture(t, errPath)
				defer stream.Close()

				for i := 1; i <= tc.maxBackups; i++ {
					seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
				}
				activeBody := strings.Repeat("a", 32) + "ACTIVE-SHIFT-016"
				if _, err := stream.WriteString(activeBody); err != nil {
					t.Fatal(err)
				}

				log := serviceLog{path: errPath, stream: stream}
				defer func() {
					if err := log.close(); err != nil {
						t.Fatalf("close serviceLog: %v", err)
					}
				}()

				rotation := logRotation{MaxSizeBytes: 16, MaxBackups: tc.maxBackups}
				for pass := 1; pass <= tc.passesBefore; pass++ {
					if err := log.retain(rotation); err != nil {
						t.Fatalf("pre-replace pass %d retain() error = %v", pass, err)
					}
					assertServiceLogText(t, errPath, activeBody)
				}

				targetSlot := rotatedLogPath(errPath, tc.replaceSlot)
				renamed := filepath.Join(filepath.Dir(errPath), "renamed-shift-slot.log")
				originalBody := fmt.Sprintf("slot-%03d", tc.replaceSlot)
				replacementBody := "replacement-slot"
				if err := os.Rename(targetSlot, renamed); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(targetSlot, []byte(replacementBody), 0o600); err != nil {
					t.Fatal(err)
				}

				for pass := 1; pass <= tc.passesAfter; pass++ {
					if err := log.retain(rotation); err != nil {
						t.Fatalf("post-replace pass %d retain() error = %v", pass, err)
					}
				}

				assertServiceLogText(t, errPath, activeBody)
				assertServiceLogText(t, targetSlot, replacementBody)
				assertServiceLogText(t, renamed, originalBody)
				for i := 1; i < tc.replaceSlot; i++ {
					assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i))
				}
				if tc.expectEmptySlot > 0 {
					if _, err := os.Lstat(rotatedLogPath(errPath, tc.expectEmptySlot)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("expected gap slot %d to remain empty, got %v", tc.expectEmptySlot, err)
					}
					for i := tc.expectEmptySlot + 1; i <= tc.maxBackups; i++ {
						assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i-1))
					}
				} else {
					assertServiceLogText(t, rotatedLogPath(errPath, tc.maxBackups), fmt.Sprintf("slot-%03d", tc.maxBackups))
				}
				entries, err := os.ReadDir(filepath.Dir(errPath))
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), filepath.Base(errPath)+".snapshot-") {
						t.Fatalf("abandoned snapshot left after replaced shift slot: %s", entry.Name())
					}
				}
			})
		}
	})

	t.Run("dense multi-pass preserves intervening writes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name           string
			maxBackups     int
			preWritePasses int
		}{
			{name: "33 occupied slots", maxBackups: 33, preWritePasses: 1},
			{name: "65 occupied slots", maxBackups: serviceLogExcessBackupPassLimit + 1, preWritePasses: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stream := openServiceLogFixture(t, errPath)
				defer stream.Close()

				for i := 1; i <= tc.maxBackups; i++ {
					seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
				}
				if _, err := stream.WriteString(strings.Repeat("a", 32) + "PASS1-DIAG-00016"); err != nil {
					t.Fatal(err)
				}

				log := serviceLog{path: errPath, stream: stream}
				defer func() {
					if err := log.close(); err != nil {
						t.Fatalf("close serviceLog: %v", err)
					}
				}()

				rotation := logRotation{MaxSizeBytes: 16, MaxBackups: tc.maxBackups}
				for pass := 1; pass <= tc.preWritePasses; pass++ {
					if err := log.retain(rotation); err != nil {
						t.Fatalf("pass %d retain() error = %v", pass, err)
					}
				}
				activeBeforeWrite, err := os.ReadFile(errPath)
				if err != nil {
					t.Fatal(err)
				}
				if len(activeBeforeWrite) == 0 {
					t.Fatalf("expected %d passes to return before truncating active log", tc.preWritePasses)
				}

				const marker = "BETWEEN-PASS-16!"
				if _, err := stream.WriteString(marker); err != nil {
					t.Fatal(err)
				}
				if err := log.retain(rotation); err != nil {
					t.Fatalf("final pass retain() error = %v", err)
				}

				assertServiceLogText(t, errPath, "")
				assertServiceLogText(t, rotatedLogPath(errPath, 1), marker)
				for i := 2; i <= tc.maxBackups; i++ {
					assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i-1))
				}
				entries := nonSlotMarkerEntries(t, filepath.Dir(errPath), filepath.Base(errPath))
				if len(entries) != tc.maxBackups+1 {
					t.Fatalf("files after multi-pass rotation = %v; want %d files", entries, tc.maxBackups+1)
				}
			})
		}
	})

	t.Run("preserves write appended during final snapshot copy", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			maxBackups int
		}{
			{name: "single pass", maxBackups: 2},
			{name: "65 occupied slots", maxBackups: serviceLogExcessBackupPassLimit + 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stream := openServiceLogFixture(t, errPath)
				defer stream.Close()

				for i := 1; i <= tc.maxBackups; i++ {
					seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
				}
				if _, err := stream.WriteString(strings.Repeat("a", 32) + "BEFORE-COPY-0016"); err != nil {
					t.Fatal(err)
				}

				log := serviceLog{path: errPath, stream: stream}
				defer func() {
					if err := log.close(); err != nil {
						t.Fatalf("close serviceLog: %v", err)
					}
				}()

				const marker = "DURING-COPY-16!!"
				appended := false
				copySnapshot := func(writer io.Writer, reader io.Reader) (int64, error) {
					n, err := io.Copy(writer, reader)
					if err == nil && !appended {
						appended = true
						if _, writeErr := stream.WriteString(marker); writeErr != nil {
							return n, writeErr
						}
					}
					return n, err
				}

				rotation := logRotation{MaxSizeBytes: 16, MaxBackups: tc.maxBackups}
				for range 4 {
					if err := log.retainWithCopy(rotation, copySnapshot); err != nil {
						t.Fatalf("retainWithCopy() error = %v", err)
					}
					if appended {
						break
					}
				}
				if !appended {
					t.Fatal("expected copySnapshot callback to append marker during final copy")
				}

				active, err := os.ReadFile(errPath)
				if err != nil {
					t.Fatal(err)
				}
				backup1, err := os.ReadFile(rotatedLogPath(errPath, 1))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(active), marker) && !strings.Contains(string(backup1), marker) {
					t.Fatalf("marker %q lost during final snapshot copy: active=%q backup1=%q", marker, string(active), string(backup1))
				}
				if int64(len(active)) > rotation.MaxSizeBytes {
					t.Fatalf("active log size = %d, want <= %d", len(active), rotation.MaxSizeBytes)
				}
				if int64(len(backup1)) > rotation.MaxSizeBytes {
					t.Fatalf("backup .1 size = %d, want <= %d", len(backup1), rotation.MaxSizeBytes)
				}
				for i := 2; i <= tc.maxBackups; i++ {
					assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i-1))
				}
				const followUp = "after-rotate"
				if _, err := stream.WriteString(followUp); err != nil {
					t.Fatalf("write after rotation failed: %v", err)
				}
				assertServiceLogText(t, errPath, string(active)+followUp)
			})
		}
	})

	t.Run("dense multi-pass shutdown and restart leaves no snapshot", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		configPath := filepath.Join(root, "global.yaml")
		_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
		stream := openServiceLogFixture(t, errPath)

		const maxBackups = 33
		for i := 1; i <= maxBackups; i++ {
			seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
		}
		if _, err := stream.WriteString(strings.Repeat("a", 32) + "SHUTDOWN-TAIL-16"); err != nil {
			t.Fatal(err)
		}

		rotation := logRotation{MaxSizeBytes: 16, MaxBackups: maxBackups}
		log := serviceLog{path: errPath, stream: stream}
		if err := log.retain(rotation); err != nil {
			t.Fatalf("pass 1 retain() error = %v", err)
		}
		activeAfterPass1, err := os.ReadFile(errPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(activeAfterPass1) == 0 {
			t.Fatal("expected pass 1 to return before truncating active log")
		}
		if err := log.close(); err != nil {
			t.Fatalf("close() between passes error = %v", err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}

		restartedStream := openServiceLogFixture(t, errPath)
		defer restartedStream.Close()
		restartedLog := serviceLog{path: errPath, stream: restartedStream}
		defer func() {
			if err := restartedLog.close(); err != nil {
				t.Fatalf("close restarted serviceLog: %v", err)
			}
		}()
		for pass := 1; pass <= 2; pass++ {
			if err := restartedLog.retain(rotation); err != nil {
				t.Fatalf("restart pass %d retain() error = %v", pass, err)
			}
		}

		assertServiceLogText(t, errPath, "")
		assertServiceLogText(t, rotatedLogPath(errPath, 1), "SHUTDOWN-TAIL-16")
		for i := 2; i <= maxBackups; i++ {
			assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i-1))
		}
		entries := nonSlotMarkerEntries(t, filepath.Dir(errPath), filepath.Base(errPath))
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), filepath.Base(errPath)+".snapshot-") {
				t.Fatalf("abandoned snapshot left after shutdown and restart: %s", entry.Name())
			}
		}
		if len(entries) != maxBackups+1 {
			t.Fatalf("files after shutdown and restart = %v; want %d files", entries, maxBackups+1)
		}
		if _, err := restartedStream.WriteString("post-restart"); err != nil {
			t.Fatal(err)
		}
		assertServiceLogText(t, errPath, "post-restart")
	})

	t.Run("dense oversized replacement preserves bytes and identity", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		configPath := filepath.Join(root, "global.yaml")
		_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
		stream := openServiceLogFixture(t, errPath)
		defer stream.Close()

		const maxBackups = 2*serviceLogExcessBackupPassLimit + 1
		for i := 1; i <= maxBackups; i++ {
			seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
		}
		activeBody := strings.Repeat("a", 32) + "ACTIVE-DENSE-016"
		if _, err := stream.WriteString(activeBody); err != nil {
			t.Fatal(err)
		}

		base := filepath.Base(errPath)
		pass1Scanned := map[int]bool{}
		probeCount := 0
		log := serviceLog{
			path:   errPath,
			stream: stream,
			onBackupProbe: func(name string) {
				probeCount++
				if probeCount <= serviceLogExcessBackupPassLimit {
					if idx, ok := parseRotatedLogIndex(base, name); ok {
						pass1Scanned[idx] = true
					}
				}
			},
		}
		defer func() {
			if err := log.close(); err != nil {
				t.Fatalf("close serviceLog: %v", err)
			}
		}()

		rotation := logRotation{MaxSizeBytes: 16, MaxBackups: maxBackups}
		if err := log.retain(rotation); err != nil {
			t.Fatalf("pass 1 retain() error = %v", err)
		}
		assertServiceLogText(t, errPath, activeBody)
		if len(log.rotateProbedSlots) != serviceLogExcessBackupPassLimit {
			t.Fatalf("probed slots after pass 1 = %d, want %d", len(log.rotateProbedSlots), serviceLogExcessBackupPassLimit)
		}

		replaceSlot := 1
		for idx := 1; idx <= serviceLogExcessBackupPassLimit; idx++ {
			if !pass1Scanned[idx] {
				replaceSlot = idx
				break
			}
		}
		targetSlot := rotatedLogPath(errPath, replaceSlot)
		targetBase := filepath.Base(targetSlot)
		renamed := filepath.Join(filepath.Dir(errPath), "renamed-oversized-slot.log")
		originalBody := fmt.Sprintf("slot-%03d", replaceSlot)
		replacementBody := strings.Repeat("R", 32) + "-KEEP-FULL-BYTES"
		if err := os.Rename(targetSlot, renamed); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetSlot, []byte(replacementBody), 0o600); err != nil {
			t.Fatal(err)
		}
		replacementInfo, err := os.Lstat(targetSlot)
		if err != nil {
			t.Fatal(err)
		}

		seenInScan := false
		log.onBackupProbe = func(name string) {
			if name == targetBase {
				seenInScan = true
			}
		}
		for pass := 2; pass <= 4 && !seenInScan; pass++ {
			if err := log.retain(rotation); err != nil {
				t.Fatalf("pass %d retain() error = %v", pass, err)
			}
		}
		if !seenInScan {
			t.Fatalf("expected directory scan to observe replaced slot %s", targetBase)
		}

		assertPreserved := func(stage, wantBody string, wantInfo os.FileInfo, wantActive string) {
			t.Helper()
			assertServiceLogText(t, targetSlot, wantBody)
			gotInfo, err := os.Lstat(targetSlot)
			if err != nil {
				t.Fatalf("%s: lstat %s: %v", stage, targetBase, err)
			}
			if !os.SameFile(gotInfo, wantInfo) {
				t.Fatalf("%s: replaced slot %s identity changed", stage, targetBase)
			}
			assertServiceLogText(t, renamed, originalBody)
			assertServiceLogText(t, errPath, wantActive)
		}
		assertPreserved("initial detection", replacementBody, replacementInfo, activeBody)

		log.onBackupProbe = nil
		for pass := 1; pass <= 4; pass++ {
			if err := log.retain(rotation); err != nil {
				t.Fatalf("follow-up pass %d retain() error = %v", pass, err)
			}
			assertServiceLogText(t, targetSlot, replacementBody)
			gotInfo, err := os.Lstat(targetSlot)
			if err != nil || !os.SameFile(gotInfo, replacementInfo) {
				t.Fatalf("follow-up pass %d: replaced slot %s identity changed: %v", pass, targetBase, err)
			}
			assertServiceLogText(t, renamed, originalBody)
		}
		assertPreserved("after follow-up passes", replacementBody, replacementInfo, "ACTIVE-DENSE-016")

		renamedSecond := filepath.Join(filepath.Dir(errPath), "renamed-oversized-slot-2.log")
		secondReplacementBody := strings.Repeat("S", 32) + "-KEEP-SECOND-FULL"
		if err := os.Rename(targetSlot, renamedSecond); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetSlot, []byte(secondReplacementBody), 0o600); err != nil {
			t.Fatal(err)
		}
		secondReplacementInfo, err := os.Lstat(targetSlot)
		if err != nil {
			t.Fatal(err)
		}
		for pass := 1; pass <= 4; pass++ {
			if err := log.retain(rotation); err != nil {
				t.Fatalf("second replacement pass %d retain() error = %v", pass, err)
			}
			assertPreserved(fmt.Sprintf("second replacement pass %d", pass), secondReplacementBody, secondReplacementInfo, "ACTIVE-DENSE-016")
			assertServiceLogText(t, renamedSecond, replacementBody)
		}

		if err := log.close(); err != nil {
			t.Fatalf("close serviceLog before restart: %v", err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}

		restartedStream := openServiceLogFixture(t, errPath)
		defer restartedStream.Close()
		restartedLog := serviceLog{path: errPath, stream: restartedStream}
		defer func() {
			if err := restartedLog.close(); err != nil {
				t.Fatalf("close restarted serviceLog: %v", err)
			}
		}()
		for pass := 1; pass <= 4; pass++ {
			if err := restartedLog.retain(rotation); err != nil {
				t.Fatalf("post-restart pass %d retain() error = %v", pass, err)
			}
			assertPreserved(fmt.Sprintf("post-restart pass %d", pass), secondReplacementBody, secondReplacementInfo, "ACTIVE-DENSE-016")
			assertServiceLogText(t, renamedSecond, replacementBody)
		}

		prevErrInfo, err := os.Lstat(errPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := restartedLog.close(); err != nil {
			t.Fatalf("close restarted serviceLog before active inode recreate: %v", err)
		}
		if err := restartedStream.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(errPath, filepath.Join(t.TempDir(), "err-aside.log")); err != nil {
			t.Fatal(err)
		}
		recreatedStream, err := service.OpenRegularServiceLog(errPath)
		if err != nil {
			t.Fatal(err)
		}
		defer recreatedStream.Close()
		newErrInfo, err := os.Lstat(errPath)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(prevErrInfo, newErrInfo) {
			t.Fatal("expected newly created active stderr inode after rename aside")
		}
		if _, err := recreatedStream.WriteString(activeBody); err != nil {
			t.Fatal(err)
		}
		recreatedLog := serviceLog{path: errPath, stream: recreatedStream}
		defer func() {
			if err := recreatedLog.close(); err != nil {
				t.Fatalf("close recreated serviceLog: %v", err)
			}
		}()
		for pass := 1; pass <= 4; pass++ {
			if err := recreatedLog.retain(rotation); err != nil {
				t.Fatalf("post-recreate pass %d retain() error = %v", pass, err)
			}
			assertPreserved(fmt.Sprintf("post-recreate pass %d", pass), secondReplacementBody, secondReplacementInfo, "ACTIVE-DENSE-016")
			assertServiceLogText(t, renamedSecond, replacementBody)
		}

		if err := os.Remove(targetSlot); err != nil {
			t.Fatal(err)
		}
		if _, err := recreatedStream.WriteString(activeBody); err != nil {
			t.Fatal(err)
		}
		rotated := false
		for pass := 1; pass <= 8; pass++ {
			if err := recreatedLog.retain(rotation); err != nil {
				t.Fatalf("recovery pass %d retain() error = %v", pass, err)
			}
			active, err := os.ReadFile(errPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(active) == 0 {
				rotated = true
				break
			}
		}
		if !rotated {
			t.Fatalf("expected rotation to recover after removing replaced slot %s", targetBase)
		}
		assertServiceLogText(t, errPath, "")
		assertServiceLogText(t, rotatedLogPath(errPath, 1), "ACTIVE-DENSE-016")
		for pass := 1; pass <= 4; pass++ {
			if err := recreatedLog.retain(rotation); err != nil {
				t.Fatalf("stale marker cleanup pass %d retain() error = %v", pass, err)
			}
		}
		entries, err := os.ReadDir(filepath.Dir(errPath))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if idx, isMarker := parseServiceLogSlotMarkerName(base, entry.Name()); isMarker {
				raw, readErr := os.ReadFile(filepath.Join(filepath.Dir(errPath), entry.Name()))
				if readErr != nil {
					t.Fatalf("read slot marker %s: %v", entry.Name(), readErr)
				}
				marker, ok := parseServiceLogSlotMarker(raw)
				if !ok || marker.kind != "owned" {
					t.Fatalf("stale mismatch marker %s (%q) remained after recovery", entry.Name(), string(raw))
				}
				if _, statErr := os.Lstat(rotatedLogPath(errPath, idx)); statErr != nil {
					t.Fatalf("orphaned slot marker %s for missing slot %d: %v", entry.Name(), idx, statErr)
				}
			}
		}
	})

	t.Run("multi-pass shift refuses occupied destination", func(t *testing.T) {
		t.Parallel()
		for _, sentinelKind := range []string{"regular file", "symlink"} {
			t.Run(sentinelKind, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stream := openServiceLogFixture(t, errPath)
				defer stream.Close()

				const maxBackups = serviceLogExcessBackupPassLimit + 1
				for i := 1; i <= maxBackups; i++ {
					seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
				}
				activeBody := strings.Repeat("a", 32) + "ACTIVE-SENTINEL!"
				if _, err := stream.WriteString(activeBody); err != nil {
					t.Fatal(err)
				}

				foreign := filepath.Join(t.TempDir(), "foreign.txt")
				if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
					t.Fatal(err)
				}

				destSlot := rotatedLogPath(errPath, maxBackups)
				sourceSlot := rotatedLogPath(errPath, maxBackups-1)
				sourceBase := filepath.Base(sourceSlot)
				placed := false
				log := serviceLog{
					path:   errPath,
					stream: stream,
					onBackupProbe: func(probed string) {
						if placed || probed != sourceBase {
							return
						}
						if _, err := os.Lstat(destSlot); !errors.Is(err, os.ErrNotExist) {
							return
						}
						placed = true
						if sentinelKind == "symlink" {
							if err := os.Symlink(foreign, destSlot); err != nil {
								t.Fatal(err)
							}
							return
						}
						if err := os.WriteFile(destSlot, []byte("sentinel"), 0o600); err != nil {
							t.Fatal(err)
						}
					},
				}
				defer func() {
					if err := log.close(); err != nil {
						t.Fatalf("close serviceLog: %v", err)
					}
				}()

				rotation := logRotation{MaxSizeBytes: 16, MaxBackups: maxBackups}
				for pass := 1; pass <= 2; pass++ {
					if err := log.retain(rotation); err != nil {
						t.Fatalf("pass %d retain() error = %v", pass, err)
					}
				}
				if !placed {
					t.Fatalf("expected sentinel hook to fire while checking %s", sourceBase)
				}

				assertServiceLogText(t, errPath, activeBody)
				assertServiceLogText(t, sourceSlot, fmt.Sprintf("slot-%03d", maxBackups-1))
				if sentinelKind == "symlink" {
					assertServiceLogSymlink(t, destSlot, foreign)
					assertServiceLogText(t, foreign, "untouched")
				} else {
					assertServiceLogText(t, destSlot, "sentinel")
				}
				for i := 1; i < maxBackups-1; i++ {
					assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i))
				}
				entries, err := os.ReadDir(filepath.Dir(errPath))
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), filepath.Base(errPath)+".snapshot-") {
						t.Fatalf("abandoned snapshot left after occupied destination refusal: %s", entry.Name())
					}
				}
			})
		}
	})

	t.Run("atomic no-replace move and restart recovery at shift boundary", func(t *testing.T) {
		t.Parallel()
		t.Run("moveFileNoReplaceInRoot", func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			if err := os.WriteFile(filepath.Join(dir, "service.err.log.1"), []byte("backup-1"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := moveFileNoReplaceInRoot(root, "service.err.log.1", "service.err.log.2"); err != nil {
				t.Fatalf("moveFileNoReplaceInRoot() error = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "service.err.log.1")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("source still exists after atomic move: %v", err)
			}
			destInfo, err := os.Lstat(filepath.Join(dir, "service.err.log.2"))
			if err != nil {
				t.Fatal(err)
			}
			if !service.SingleLinkInRoot(root, "service.err.log.2", destInfo) {
				t.Fatal("moved destination does not have link count 1")
			}
			assertServiceLogText(t, filepath.Join(dir, "service.err.log.2"), "backup-1")

			if err := os.WriteFile(filepath.Join(dir, "service.err.log.1"), []byte("newer"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := moveFileNoReplaceInRoot(root, "service.err.log.1", "service.err.log.2"); !errors.Is(err, os.ErrExist) {
				t.Fatalf("occupied regular destination error = %v, want os.ErrExist", err)
			}
			assertServiceLogText(t, filepath.Join(dir, "service.err.log.1"), "newer")
			assertServiceLogText(t, filepath.Join(dir, "service.err.log.2"), "backup-1")

			foreign := filepath.Join(t.TempDir(), "foreign.txt")
			if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(foreign, filepath.Join(dir, "service.err.log.3")); err != nil {
				t.Fatal(err)
			}
			if err := moveFileNoReplaceInRoot(root, "service.err.log.1", "service.err.log.3"); !errors.Is(err, os.ErrExist) {
				t.Fatalf("occupied symlink destination error = %v, want os.ErrExist", err)
			}
			assertServiceLogText(t, filepath.Join(dir, "service.err.log.1"), "newer")
			assertServiceLogSymlink(t, filepath.Join(dir, "service.err.log.3"), foreign)
			assertServiceLogText(t, foreign, "untouched")

			dangling := filepath.Join(t.TempDir(), "missing.txt")
			if err := os.Symlink(dangling, filepath.Join(dir, "service.err.log.4")); err != nil {
				t.Fatal(err)
			}
			if err := moveFileNoReplaceInRoot(root, "service.err.log.1", "service.err.log.4"); !errors.Is(err, os.ErrExist) {
				t.Fatalf("occupied dangling symlink destination error = %v, want os.ErrExist", err)
			}
			assertServiceLogText(t, filepath.Join(dir, "service.err.log.1"), "newer")
			assertServiceLogSymlink(t, filepath.Join(dir, "service.err.log.4"), dangling)

			if err := moveFileNoReplaceInRoot(root, "missing", "service.err.log.5"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing source error = %v, want os.ErrNotExist", err)
			}
			for _, bad := range []string{"", ".", "..", "a/b", `a\b`} {
				if err := moveFileNoReplaceInRoot(root, bad, "service.err.log.5"); !errors.Is(err, os.ErrInvalid) {
					t.Fatalf("invalid source %q error = %v, want os.ErrInvalid", bad, err)
				}
				if err := moveFileNoReplaceInRoot(root, "service.err.log.1", bad); !errors.Is(err, os.ErrInvalid) {
					t.Fatalf("invalid dest %q error = %v, want os.ErrInvalid", bad, err)
				}
			}
		})

		t.Run("restart mid-shift recovers size and count policy", func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			configPath := filepath.Join(root, "global.yaml")
			_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
			stream := openServiceLogFixture(t, errPath)

			const maxBackups = serviceLogExcessBackupPassLimit + 1
			for i := 1; i <= maxBackups; i++ {
				seedOwnedServiceLogBackup(t, errPath, i, fmt.Sprintf("slot-%03d", i))
			}
			unrelatedPath := filepath.Join(filepath.Dir(errPath), "unrelated.log")
			if err := os.WriteFile(unrelatedPath, []byte("keep-unrelated"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := stream.WriteString(strings.Repeat("a", 32) + "MIDSHIFT-TAIL-16"); err != nil {
				t.Fatal(err)
			}

			rotation := logRotation{MaxSizeBytes: 16, MaxBackups: maxBackups}
			log := serviceLog{path: errPath, stream: stream}
			for pass := 1; pass <= 2; pass++ {
				if err := log.retain(rotation); err != nil {
					t.Fatalf("pre-restart pass %d retain() error = %v", pass, err)
				}
			}
			if _, err := os.Lstat(rotatedLogPath(errPath, 3)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected mid-shift gap at slot 3 before restart, got %v", err)
			}
			stagedSnapshotPath := createAbandonedSnapshotFixture(t, errPath, stream, "staged-before-crash")
			foreignSnapshotPath := filepath.Join(filepath.Dir(errPath), filepath.Base(errPath)+".snapshot-foreign")
			if err := os.WriteFile(foreignSnapshotPath, []byte("keep-foreign-snapshot"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}

			restartedStream := openServiceLogFixture(t, errPath)
			defer restartedStream.Close()
			restartedLog := serviceLog{path: errPath, stream: restartedStream}
			defer func() {
				if err := restartedLog.close(); err != nil {
					t.Fatalf("close restarted serviceLog: %v", err)
				}
			}()
			for pass := 1; pass <= 4; pass++ {
				if err := restartedLog.retain(rotation); err != nil {
					t.Fatalf("post-restart pass %d retain() error = %v", pass, err)
				}
			}
			assertServiceLogText(t, errPath, "")
			assertServiceLogText(t, rotatedLogPath(errPath, 1), "MIDSHIFT-TAIL-16")
			for i := 2; i <= maxBackups; i++ {
				assertServiceLogText(t, rotatedLogPath(errPath, i), fmt.Sprintf("slot-%03d", i-1))
			}
			assertServiceLogText(t, unrelatedPath, "keep-unrelated")
			assertServiceLogText(t, foreignSnapshotPath, "keep-foreign-snapshot")
			if _, err := os.Lstat(stagedSnapshotPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("abandoned snapshot after mid-shift restart = %v, want not exist", err)
			}
			entries := nonSlotMarkerEntries(t, filepath.Dir(errPath), filepath.Base(errPath))
			if len(entries) != maxBackups+3 {
				t.Fatalf("files after mid-shift restart = %d, want %d", len(entries), maxBackups+3)
			}
			if _, err := restartedStream.WriteString("post-restart-append"); err != nil {
				t.Fatal(err)
			}
			assertServiceLogText(t, errPath, "post-restart-append")
		})
	})

	t.Run("published backup replaced between passes preserves replacement across passes and restart", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		configPath := filepath.Join(root, "global.yaml")
		_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
		stream := openServiceLogFixture(t, errPath)
		defer stream.Close()

		rotation := logRotation{MaxSizeBytes: 16, MaxBackups: 1}
		firstBody := strings.Repeat("a", 24) + "FIRST-BACKUP-016"
		if _, err := stream.WriteString(firstBody); err != nil {
			t.Fatal(err)
		}
		log := serviceLog{path: errPath, stream: stream}
		defer func() {
			if err := log.close(); err != nil {
				t.Fatalf("close serviceLog: %v", err)
			}
		}()
		if err := log.retain(rotation); err != nil {
			t.Fatalf("initial retain() error = %v", err)
		}
		backup1 := rotatedLogPath(errPath, 1)
		assertServiceLogText(t, errPath, "")
		assertServiceLogText(t, backup1, "FIRST-BACKUP-016")

		aside := filepath.Join(t.TempDir(), "moved-aside.log")
		if err := os.Rename(backup1, aside); err != nil {
			t.Fatal(err)
		}
		replacementBody := "foreign-replacement-bytes"
		if err := os.WriteFile(backup1, []byte(replacementBody), 0o600); err != nil {
			t.Fatal(err)
		}
		replacementInfo, err := os.Lstat(backup1)
		if err != nil {
			t.Fatal(err)
		}

		secondBody := strings.Repeat("b", 24) + "SECOND-OVER-0016"
		if _, err := stream.WriteString(secondBody); err != nil {
			t.Fatal(err)
		}

		assertPreserved := func(stage string) {
			t.Helper()
			assertServiceLogText(t, backup1, replacementBody)
			gotInfo, err := os.Lstat(backup1)
			if err != nil {
				t.Fatalf("%s: lstat %s: %v", stage, filepath.Base(backup1), err)
			}
			if !os.SameFile(gotInfo, replacementInfo) {
				t.Fatalf("%s: replacement %s identity changed", stage, filepath.Base(backup1))
			}
			assertServiceLogText(t, aside, "FIRST-BACKUP-016")
			assertServiceLogText(t, errPath, "SECOND-OVER-0016")
		}

		for pass := 1; pass <= 3; pass++ {
			if err := log.retain(rotation); err != nil {
				t.Fatalf("pass %d retain() error = %v", pass, err)
			}
			assertPreserved(fmt.Sprintf("pass %d", pass))
		}

		if err := log.close(); err != nil {
			t.Fatalf("close serviceLog before restart: %v", err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}

		restartedStream := openServiceLogFixture(t, errPath)
		defer restartedStream.Close()
		restartedLog := serviceLog{path: errPath, stream: restartedStream}
		defer func() {
			if err := restartedLog.close(); err != nil {
				t.Fatalf("close restarted serviceLog: %v", err)
			}
		}()
		for pass := 1; pass <= 3; pass++ {
			if err := restartedLog.retain(rotation); err != nil {
				t.Fatalf("post-restart pass %d retain() error = %v", pass, err)
			}
			assertPreserved(fmt.Sprintf("post-restart pass %d", pass))
		}

		if err := os.Remove(backup1); err != nil {
			t.Fatal(err)
		}
		if _, err := restartedStream.WriteString(secondBody); err != nil {
			t.Fatal(err)
		}
		if err := restartedLog.retain(rotation); err != nil {
			t.Fatalf("recovery retain() error = %v", err)
		}
		assertServiceLogText(t, errPath, "")
		assertServiceLogText(t, backup1, "SECOND-OVER-0016")
	})

	t.Run("trim interrupted before marker update recovers on maintenance and restart", func(t *testing.T) {
		t.Parallel()
		for _, scenario := range []string{
			"after rename",
			"after rename with external replacement",
			"before rename",
			"before rename with foreign slot marker",
			"before rename with foreign active marker",
		} {
			t.Run(scenario, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				configPath := filepath.Join(root, "global.yaml")
				_, errPath := service.LogPaths(service.Config{ConfigPath: configPath})
				stream := openServiceLogFixture(t, errPath)
				defer stream.Close()

				if _, err := stream.WriteString(strings.Repeat("a", 48) + "TRIM-FIRST-00016"); err != nil {
					t.Fatal(err)
				}
				initialLog := serviceLog{path: errPath, stream: stream}
				defer func() {
					if err := initialLog.close(); err != nil {
						t.Fatalf("close initialLog: %v", err)
					}
				}()
				if err := initialLog.retain(logRotation{MaxSizeBytes: 32, MaxBackups: 2}); err != nil {
					t.Fatalf("initial retain() error = %v", err)
				}
				backup1 := rotatedLogPath(errPath, 1)
				backup2 := rotatedLogPath(errPath, 2)
				origBackup1Body := strings.Repeat("a", 16) + "TRIM-FIRST-00016"
				assertServiceLogText(t, errPath, "")
				assertServiceLogText(t, backup1, origBackup1Body)
				origBackup1Info, err := os.Lstat(backup1)
				if err != nil {
					t.Fatal(err)
				}

				errInterrupted := errors.New("simulated trim interruption")
				interruptedLog := serviceLog{path: errPath, stream: stream}
				defer func() {
					if err := interruptedLog.close(); err != nil {
						t.Fatalf("close interruptedLog: %v", err)
					}
				}()
				switch scenario {
				case "before rename":
					interruptedLog.onTrimBeforeRename = func(name string) error {
						if name == filepath.Base(backup1) {
							return errInterrupted
						}
						return nil
					}
				case "before rename with foreign slot marker":
					backupDirRoot, err := os.OpenRoot(filepath.Dir(errPath))
					if err != nil {
						t.Fatal(err)
					}
					defer backupDirRoot.Close()
					backup1ID, ok := service.FileIdentityInRoot(backupDirRoot, filepath.Base(backup1), origBackup1Info)
					if !ok || backup1ID == "" {
						t.Fatal("FileIdentityInRoot(backup1) returned empty")
					}
					slot1MarkerPath := filepath.Join(filepath.Dir(errPath), serviceLogSlotMarkerName(filepath.Base(errPath), 1))
					foreignSlotMarker := fmt.Sprintf("owned foreign-install 1 %s %d %d\n", backup1ID, origBackup1Info.Size(), origBackup1Info.ModTime().UnixNano())
					interruptedLog.onTrimBeforeRename = func(name string) error {
						if name != filepath.Base(backup1) {
							return nil
						}
						return os.WriteFile(slot1MarkerPath, []byte(foreignSlotMarker), 0o600)
					}
				case "before rename with foreign active marker":
					streamInfo, err := stream.Stat()
					if err != nil {
						t.Fatal(err)
					}
					streamID, ok := service.FileIdentity(stream, streamInfo)
					if !ok || streamID == "" {
						t.Fatal("FileIdentity(stream) returned empty")
					}
					activeMarkerPath := filepath.Join(filepath.Dir(errPath), service.ActiveLogMarkerName(filepath.Base(errPath)))
					foreignActiveMarker := fmt.Sprintf("active foreign-install %s\n", streamID)
					interruptedLog.onTrimBeforeRename = func(name string) error {
						if name != filepath.Base(backup1) {
							return nil
						}
						return os.WriteFile(activeMarkerPath, []byte(foreignActiveMarker), 0o600)
					}
				default:
					interruptedLog.onTrimAfterRename = func(name string) error {
						if name == filepath.Base(backup1) {
							return errInterrupted
						}
						return nil
					}
				}
				lowered := logRotation{MaxSizeBytes: 16, MaxBackups: 2}
				retainErr := interruptedLog.retain(lowered)
				if scenario == "before rename with foreign slot marker" || scenario == "before rename with foreign active marker" {
					if retainErr != nil {
						t.Fatalf("retain() with %s error = %v, want nil", scenario, retainErr)
					}
					assertServiceLogText(t, backup1, origBackup1Body)
					gotBackup1Info, err := os.Lstat(backup1)
					if err != nil || !os.SameFile(gotBackup1Info, origBackup1Info) {
						t.Fatalf("backup1 identity changed after %s: %v", scenario, err)
					}
					if _, err := stream.WriteString("STILL-USABLE-16!"); err != nil {
						t.Fatalf("append after %s: %v", scenario, err)
					}
					assertServiceLogText(t, errPath, "STILL-USABLE-16!")
					return
				}
				if !errors.Is(retainErr, errInterrupted) {
					t.Fatalf("interrupted retain() error = %v, want %v", retainErr, errInterrupted)
				}

				if scenario == "before rename" {
					assertServiceLogText(t, backup1, origBackup1Body)
				} else {
					assertServiceLogText(t, backup1, "TRIM-FIRST-00016")
				}

				if scenario == "after rename with external replacement" {
					movedAside := filepath.Join(t.TempDir(), "moved-aside.log")
					if err := os.Rename(backup1, movedAside); err != nil {
						t.Fatal(err)
					}
					foreignBody := "foreign-replacement-during-interrupted-trim"
					if err := os.WriteFile(backup1, []byte(foreignBody), 0o600); err != nil {
						t.Fatal(err)
					}
					foreignInfo, err := os.Lstat(backup1)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := stream.WriteString(strings.Repeat("b", 32) + "NEXT-ACTIVE-0016"); err != nil {
						t.Fatal(err)
					}
					recoveredLog := serviceLog{path: errPath, stream: stream}
					defer func() {
						if err := recoveredLog.close(); err != nil {
							t.Fatalf("close recoveredLog: %v", err)
						}
					}()
					if err := recoveredLog.retain(lowered); err != nil {
						t.Fatalf("recovered retain() error = %v", err)
					}
					assertServiceLogText(t, backup1, foreignBody)
					gotInfo, err := os.Lstat(backup1)
					if err != nil || !os.SameFile(gotInfo, foreignInfo) {
						t.Fatalf("foreign replacement identity changed: %v", err)
					}
					assertServiceLogText(t, errPath, "NEXT-ACTIVE-0016")
					return
				}

				if err := initialLog.close(); err != nil {
					t.Fatalf("close initialLog before restart: %v", err)
				}
				if err := interruptedLog.close(); err != nil {
					t.Fatalf("close interruptedLog before restart: %v", err)
				}
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}

				restartedStream := openServiceLogFixture(t, errPath)
				defer restartedStream.Close()
				restartedLog := serviceLog{path: errPath, stream: restartedStream}
				defer func() {
					if err := restartedLog.close(); err != nil {
						t.Fatalf("close restartedLog: %v", err)
					}
				}()

				if err := restartedLog.retain(lowered); err != nil {
					t.Fatalf("post-restart retain() error = %v", err)
				}
				assertServiceLogText(t, backup1, "TRIM-FIRST-00016")
				markerRaw, err := os.ReadFile(filepath.Join(filepath.Dir(errPath), serviceLogSlotMarkerName(filepath.Base(errPath), 1)))
				if err != nil {
					t.Fatalf("read finalized slot-1 marker: %v", err)
				}
				if fields := strings.Fields(string(markerRaw)); len(fields) != 6 || fields[0] != "owned" || fields[2] != "1" {
					t.Fatalf("finalized slot-1 marker = %q, want 6-field owned marker for slot 1", string(markerRaw))
				}

				if _, err := restartedStream.WriteString(strings.Repeat("b", 32) + "AFTER-RECOVER-16"); err != nil {
					t.Fatal(err)
				}
				if err := restartedLog.retain(lowered); err != nil {
					t.Fatalf("post-recovery rotation retain() error = %v", err)
				}
				assertServiceLogText(t, errPath, "")
				assertServiceLogText(t, backup1, "AFTER-RECOVER-16")
				assertServiceLogText(t, backup2, "TRIM-FIRST-00016")
			})
		}
	})
}

func TestRotatingLogWriterRemainsUsableAfterSymlinkBackupRefusal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "detent.log")
	foreign := filepath.Join(t.TempDir(), "foreign.txt")
	if err := os.WriteFile(foreign, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}

	writer, err := newRotatingLogWriter(path, logRotation{MaxSizeBytes: 8, MaxBackups: 2})
	if err != nil {
		t.Fatalf("newRotatingLogWriter() error = %v", err)
	}
	defer func() {
		if closeErr := writer.Close(); closeErr != nil {
			t.Errorf("writer.Close() error = %v", closeErr)
		}
	}()

	if _, err := writer.Write([]byte("first123")); err != nil {
		t.Fatalf("initial Write() error = %v", err)
	}
	symlinkBackup := rotatedLogPath(path, 1)
	if err := os.Symlink(foreign, symlinkBackup); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("second12")); err == nil {
		t.Fatal("Write() with symlink backup succeeded, want error")
	}
	assertServiceLogText(t, foreign, "untouched")
	assertServiceLogText(t, path, "first123")

	if err := os.Remove(symlinkBackup); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("second12")); err != nil {
		t.Fatalf("Write() after clearing symlink backup error = %v", err)
	}
	assertServiceLogText(t, symlinkBackup, "first123")
	assertServiceLogText(t, path, "second12")

	t.Run("sparse directory at MaxInt", func(t *testing.T) {
		t.Parallel()
		sparseDir := t.TempDir()
		sparsePath := filepath.Join(sparseDir, "detent.log")
		sparseForeign := filepath.Join(t.TempDir(), "foreign.txt")
		if err := os.WriteFile(sparseForeign, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}

		sparseWriter, err := newRotatingLogWriter(sparsePath, logRotation{MaxSizeBytes: 8, MaxBackups: math.MaxInt})
		if err != nil {
			t.Fatalf("newRotatingLogWriter(MaxInt) error = %v", err)
		}
		defer func() {
			if closeErr := sparseWriter.Close(); closeErr != nil {
				t.Errorf("sparseWriter.Close() error = %v", closeErr)
			}
		}()

		if _, err := sparseWriter.Write([]byte("first123")); err != nil {
			t.Fatalf("initial Write() error = %v", err)
		}
		if _, err := sparseWriter.Write([]byte("second12")); err != nil {
			t.Fatalf("Write() rotation in empty backup dir error = %v", err)
		}
		assertServiceLogText(t, rotatedLogPath(sparsePath, 1), "first123")
		assertServiceLogText(t, sparsePath, "second12")

		if err := os.WriteFile(rotatedLogPath(sparsePath, 100), []byte("sparse100"), 0o600); err != nil {
			t.Fatal(err)
		}
		sparseSymlink := rotatedLogPath(sparsePath, 500)
		if err := os.Symlink(sparseForeign, sparseSymlink); err != nil {
			t.Fatal(err)
		}
		if _, err := sparseWriter.Write([]byte("third123")); err != nil {
			t.Fatalf("Write() rotation in sparse backup dir error = %v", err)
		}
		assertServiceLogText(t, rotatedLogPath(sparsePath, 100), "sparse100")
		if _, err := os.Lstat(rotatedLogPath(sparsePath, 101)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sparse .101 lstat = %v, want os.ErrNotExist", err)
		}
		assertServiceLogText(t, sparseForeign, "untouched")
		assertServiceLogText(t, rotatedLogPath(sparsePath, 2), "first123")
		assertServiceLogText(t, rotatedLogPath(sparsePath, 1), "second12")
		assertServiceLogText(t, sparsePath, "third123")

		contiguousSymlink := rotatedLogPath(sparsePath, 3)
		if err := os.Symlink(sparseForeign, contiguousSymlink); err != nil {
			t.Fatal(err)
		}
		if _, err := sparseWriter.Write([]byte("fourth12")); err == nil {
			t.Fatal("Write() with contiguous symlink backup succeeded, want error")
		}
		assertServiceLogText(t, sparseForeign, "untouched")
		assertServiceLogText(t, sparsePath, "third123")
	})
}

func TestServiceLogRetentionIdentityUnavailablePreservesReplacement(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "service.err.log")
	const replacementBody = "over-budget-replacement-contents-must-not-be-truncated-or-preserved"
	if err := os.WriteFile(logPath, []byte(replacementBody), 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stream.Close()
	}()
	beforeInfo, err := stream.Stat()
	if err != nil {
		t.Fatal(err)
	}
	installID, err := service.ActiveLogInstallIdentity(dir, filepath.Base(logPath))
	if err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(dir, service.ActiveLogMarkerName(filepath.Base(logPath)))
	if err := os.WriteFile(markerPath, []byte("active "+installID+" 1_2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	log := serviceLog{
		path:   logPath,
		stream: stream,
		fileIdentity: func(*os.File, os.FileInfo) (string, bool) {
			return "", false
		},
	}
	rotation := logRotation{MaxSizeBytes: 16, MaxBackups: 2}
	for _, allowUnmarkedUpgrade := range []bool{true, false} {
		if err := log.retainWithOptions(rotation, io.Copy, allowUnmarkedUpgrade); err != nil {
			t.Fatalf("retainWithOptions(allowUnmarkedUpgrade=%t) error = %v", allowUnmarkedUpgrade, err)
		}
	}

	afterInfo, err := os.Lstat(logPath)
	if err != nil || !os.SameFile(beforeInfo, afterInfo) {
		t.Fatalf("replacement identity changed when file identity unavailable: err=%v", err)
	}
	if _, err := os.Lstat(rotatedLogPath(logPath, 1)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected backup .1 created when file identity unavailable: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), filepath.Base(logPath)+".preserved-") {
			t.Fatalf("unexpected preserved file when file identity unavailable: %s", entry.Name())
		}
	}
	assertServiceLogText(t, logPath, replacementBody)
	if _, err := stream.WriteString("-tail"); err != nil {
		t.Fatal(err)
	}
	assertServiceLogText(t, logPath, replacementBody+"-tail")
}

func TestCreateSnapshotInRootStatFailurePreservesReplacement(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		preCloseFile   bool
		wantCloseError bool
	}{
		{
			name: "stat failure leaves replaced staging entry intact",
		},
		{
			name:           "stat and close failures both returned and replacement survives",
			preCloseFile:   true,
			wantCloseError: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			dirInfo, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			dirRoot, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := dirRoot.Close(); err != nil {
					t.Fatalf("close dirRoot: %v", err)
				}
			}()

			const (
				base            = "service.err.log"
				replacementBody = "replacement-file-must-survive-stat-failure"
			)
			statBoom := errors.New("injected stat failure")
			var (
				stagingPath     string
				replacementInfo os.FileInfo
			)

			name, file, info, owned, err := createSnapshotInRootWithStat(
				dir,
				dirInfo,
				dirRoot,
				base,
				"stream-id",
				func(f *os.File) (os.FileInfo, error) {
					entries, readErr := os.ReadDir(dir)
					if readErr != nil {
						t.Fatalf("read staging dir: %v", readErr)
					}
					for _, entry := range entries {
						if strings.HasPrefix(entry.Name(), base+".staging-") {
							stagingPath = filepath.Join(dir, entry.Name())
							break
						}
					}
					if stagingPath == "" {
						t.Fatalf("expected staging file under %s", dir)
					}
					replacementTmp := filepath.Join(dir, "replacement.tmp")
					if writeErr := os.WriteFile(replacementTmp, []byte(replacementBody), 0o600); writeErr != nil {
						t.Fatalf("write replacement: %v", writeErr)
					}
					if renameErr := os.Rename(replacementTmp, stagingPath); renameErr != nil {
						t.Fatalf("replace staging entry: %v", renameErr)
					}
					var lstatErr error
					replacementInfo, lstatErr = os.Lstat(stagingPath)
					if lstatErr != nil {
						t.Fatalf("lstat replacement: %v", lstatErr)
					}
					if tc.preCloseFile {
						if closeErr := f.Close(); closeErr != nil {
							t.Fatalf("pre-close staging file: %v", closeErr)
						}
					}
					return nil, statBoom
				},
			)
			if name != "" || file != nil || info != nil || !owned {
				if file != nil {
					_ = file.Close()
				}
				t.Fatalf("createSnapshotInRootWithStat() = (%q, %v, %v, %v, %v), want empty result with error", name, file, info, owned, err)
			}
			if !errors.Is(err, statBoom) {
				t.Fatalf("createSnapshotInRootWithStat() error = %v, want errors.Is(_, %v)", err, statBoom)
			}
			if tc.wantCloseError && !errors.Is(err, os.ErrClosed) {
				t.Fatalf("createSnapshotInRootWithStat() error = %v, want close error %v joined", err, os.ErrClosed)
			}

			afterInfo, lstatErr := os.Lstat(stagingPath)
			if lstatErr != nil {
				t.Fatalf("replacement staging entry %s was removed or inaccessible: %v", stagingPath, lstatErr)
			}
			if !os.SameFile(replacementInfo, afterInfo) {
				t.Fatalf("replacement staging entry %s identity changed", stagingPath)
			}
			assertServiceLogText(t, stagingPath, replacementBody)
		})
	}
}

func nonSlotMarkerEntries(t *testing.T, dir, base string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read log dir %s: %v", dir, err)
	}
	filtered := make([]os.DirEntry, 0, len(entries))
	activeMarker := service.ActiveLogMarkerName(base)
	for _, entry := range entries {
		if entry.Name() == activeMarker {
			continue
		}
		if _, ok := parseServiceLogSlotMarkerName(base, entry.Name()); ok {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
