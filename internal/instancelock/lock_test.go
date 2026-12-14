package instancelock

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestAcquireExcludesAnotherProcessAndReleases(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "detent.db.lock")
	lock, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}

	command := exec.CommandContext(t.Context(), os.Args[0])
	command.Env = append(os.Environ(), "DETENT_INSTANCE_LOCK_HELPER="+path, "GOCOVERDIR="+t.TempDir())
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		input.Close()
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		input.Close()
		t.Fatal(err)
	}
	finished := false
	t.Cleanup(func() {
		input.Close()
		if !finished {
			command.Process.Kill()
			command.Wait()
		}
	})
	marker, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		waitErr := command.Wait()
		finished = true
		t.Fatalf("helper readiness: %v; exit = %v, stderr = %s", err, waitErr, &stderr)
	}
	if !strings.HasPrefix(marker, "held\n") {
		t.Fatalf("helper output = %q, want held marker", marker)
	}
	if _, err := io.WriteString(input, "exit\n"); err != nil {
		t.Fatal(err)
	}
	err = command.Wait()
	finished = true
	if err != nil {
		t.Fatalf("helper process error = %v, stderr = %s", err, &stderr)
	}

	if err := lock.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	reacquired, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire() after Close error = %v", err)
	}
	if err := reacquired.Close(); err != nil {
		t.Fatalf("reacquired Close() error = %v", err)
	}
}

func TestAcquireReportsLiveOwner(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "detent.db.lock")
	lock, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	})

	_, err = Acquire(path)
	var heldErr *HeldError
	if !errors.As(err, &heldErr) {
		t.Fatalf("Acquire() error = %v, want HeldError", err)
	}
	if heldErr.Owner.PID != os.Getpid() {
		t.Fatalf("holder PID = %d, want %d", heldErr.Owner.PID, os.Getpid())
	}
	if heldErr.Owner.Hostname == "" || heldErr.Owner.StartedAt.IsZero() {
		t.Fatalf("holder = %+v, want hostname and start time", heldErr.Owner)
	}
}

func TestAcquireRecoversStaleOwnerAndClearsOnClose(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "detent.db.lock")
	startedAt := time.Date(2026, 7, 15, 12, 30, 0, 0, time.UTC)
	contents := "pid=987654\nhostname=old-host\nstarted_at=" + startedAt.Format(time.RFC3339Nano) + "\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	inspection, err := Inspect(path)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if inspection.Status != StatusStale || inspection.Owner.PID != 987654 {
		t.Fatalf("inspection = %+v, want stale owner", inspection)
	}

	lock, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	recovery, ok := lock.Recovery()
	if !ok || recovery.Owner.PID != 987654 || !recovery.Owner.StartedAt.Equal(startedAt) {
		t.Fatalf("Recovery() = %+v, %v, want stale owner", recovery, ok)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	inspection, err = Inspect(path)
	if err != nil {
		t.Fatalf("Inspect() after Close error = %v", err)
	}
	if inspection.Status != StatusClear {
		t.Fatalf("inspection after Close = %+v, want clear", inspection)
	}
}

func TestAcquireRecoversLegacyPIDOnlyLock(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "detent.db.lock")
	if err := os.WriteFile(path, []byte("pid=987654\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	lock, err := Acquire(path)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	recovery, ok := lock.Recovery()
	if !ok || recovery.Owner.PID != 987654 || recovery.MetadataError == nil {
		t.Fatalf("Recovery() = %+v, %v, want legacy stale owner", recovery, ok)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestMain(m *testing.M) {
	if path := os.Getenv("DETENT_INSTANCE_LOCK_HELPER"); path != "" {
		if err := acquireHelperProcess(path); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if err := testenv.ClearGitEnvironment(); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func acquireHelperProcess(path string) error {
	lock, err := Acquire(path)
	if errors.Is(err, ErrHeld) {
		if _, err := os.Stdout.WriteString("held\n"); err != nil {
			return fmt.Errorf("write held marker: %w", err)
		}
		if _, err := io.ReadFull(os.Stdin, make([]byte, len("exit\n"))); err != nil {
			return fmt.Errorf("wait for exit: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("acquire lock: %w", err)
	}
	if err := lock.Close(); err != nil {
		return fmt.Errorf("close acquired lock: %w", err)
	}
	return errors.New("Acquire() succeeded while parent held lock")
}

func TestDashboardAddressMetadata(t *testing.T) {
	for _, tt := range []struct {
		address string
		invalid bool
	}{
		{"100.111.222.33:4303", false}, {"[::1]:4303", false}, {"127.0.0.1:0", true}, {"host:65536", true}, {"host:123\npid=1", true}, {"missing-port", true},
	} {
		t.Run(tt.address, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "detent.db.lock")
			lock, err := Acquire(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := lock.Close(); err != nil {
					t.Error(err)
				}
			})
			err = lock.SetDashboardAddress(tt.address)
			if (err != nil) != tt.invalid {
				t.Fatalf("SetDashboardAddress = %v", err)
			}
			inspection, err := Inspect(path)
			if err != nil || inspection.MetadataError != nil {
				t.Fatalf("Inspect = %+v, %v", inspection, err)
			}
			want := ""
			if !tt.invalid {
				want = tt.address
			}
			if inspection.Owner.DashboardAddress != want {
				t.Fatalf("address=%q want %q", inspection.Owner.DashboardAddress, want)
			}
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			inspection, err = Inspect(path)
			if err != nil || inspection.Status != StatusClear || inspection.Owner.DashboardAddress != "" {
				t.Fatalf("released: %+v %v", inspection, err)
			}
		})
	}
}

func TestAcquireExistingWithoutCreating(t *testing.T) {
	t.Parallel()

	t.Run("missing lock is not created", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "missing.lock")
		_, err := AcquireExisting(path)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("AcquireExisting(missing) error = %v, want os.ErrNotExist", err)
		}
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("AcquireExisting(missing) created file: %v", statErr)
		}
	})

	t.Run("symlink lock is rejected", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "target.lock")
		if err := os.WriteFile(target, []byte("pid=999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link.lock")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		_, err := AcquireExisting(link)
		if !errors.Is(err, ErrIdentityChanged) {
			t.Fatalf("AcquireExisting(symlink) error = %v, want ErrIdentityChanged", err)
		}
	})

	t.Run("existing stale lock succeeds and preserves validated owner metadata", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "stale.lock")
		origBody := []byte("\npid=987654\nhostname=old-host\nstarted_at=2026-01-01T00:00:00Z\n")
		if err := os.WriteFile(path, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		wantInfo, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		lock, err := AcquireExistingSameFile(path, wantInfo)
		if err != nil {
			t.Fatalf("AcquireExistingSameFile(stale) error = %v", err)
		}
		gotInfo, err := lock.Stat()
		if err != nil {
			_ = lock.ClosePreservingOwner()
			t.Fatalf("lock.Stat() error = %v", err)
		}
		if !os.SameFile(wantInfo, gotInfo) {
			_ = lock.ClosePreservingOwner()
			t.Fatalf("lock.Stat() does not match original file identity")
		}
		if _, err := AcquireExisting(path); !errors.Is(err, ErrHeld) {
			_ = lock.ClosePreservingOwner()
			t.Fatalf("AcquireExisting(held) error = %v, want ErrHeld", err)
		}
		if err := lock.ClosePreservingOwner(); err != nil {
			t.Fatalf("ClosePreservingOwner() error = %v", err)
		}
		gotBody, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read lock after ClosePreservingOwner: %v", err)
		}
		if !bytes.Equal(gotBody, origBody) {
			t.Fatalf("lock metadata after AcquireExistingSameFile = %q, want %q", string(gotBody), string(origBody))
		}
		inspection, err := Inspect(path)
		if err != nil {
			t.Fatalf("Inspect() after ClosePreservingOwner error = %v", err)
		}
		if inspection.Status != StatusStale || inspection.MetadataError != nil || inspection.Owner.PID != 987654 {
			t.Fatalf("Inspect() = %+v, want StatusStale with preserved PID 987654", inspection)
		}
	})

	t.Run("metadata persists across ClosePreservingOwner and clears cleanly", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "metadata.lock")
		lock, err := Acquire(path)
		if err != nil {
			t.Fatalf("Acquire() error = %v", err)
		}
		if err := lock.SetMetadata("bad\nline"); err == nil {
			_ = lock.Close()
			t.Fatalf("SetMetadata(newline) succeeded, want error")
		}
		const wantMeta = "deleting/.install-0123456789abcdef-fedcba9876543210-a.rm-0123456789abcdef/.install-0123456789abcdef-fedcba9876543210-a/1/2"
		if err := lock.SetMetadata(wantMeta); err != nil {
			_ = lock.Close()
			t.Fatalf("SetMetadata() error = %v", err)
		}
		if got := lock.Metadata(); got != wantMeta {
			_ = lock.Close()
			t.Fatalf("Metadata() = %q, want %q", got, wantMeta)
		}
		if err := lock.ClosePreservingOwner(); err != nil {
			t.Fatalf("ClosePreservingOwner() error = %v", err)
		}
		reopened, err := AcquireExisting(path)
		if err != nil {
			t.Fatalf("AcquireExisting() error = %v", err)
		}
		if got := reopened.Metadata(); got != wantMeta {
			_ = reopened.Close()
			t.Fatalf("reopened Metadata() = %q, want %q", got, wantMeta)
		}
		if err := reopened.SetMetadata(""); err != nil {
			_ = reopened.Close()
			t.Fatalf("SetMetadata(clear) error = %v", err)
		}
		if err := reopened.ClosePreservingOwner(); err != nil {
			t.Fatalf("ClosePreservingOwner() error = %v", err)
		}
		inspection, err := Inspect(path)
		if err != nil || inspection.MetadataError != nil {
			t.Fatalf("Inspect() = %+v, %v", inspection, err)
		}
		if inspection.Status != StatusStale || inspection.Owner.Metadata != "" {
			t.Fatalf("Inspect() after clear = %+v, want stale with empty metadata", inspection)
		}
	})

	t.Run("expected identity mismatch leaves replacement file intact", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "replaced.lock")
		if err := os.WriteFile(path, []byte("pid=987654\nhostname=old-host\nstarted_at=2026-01-01T00:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		sentinel := []byte("sentinel-replacement-bytes\n")
		if err := os.WriteFile(path, sentinel, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquireExistingSameFile(path, origInfo); !errors.Is(err, ErrIdentityChanged) {
			t.Fatalf("AcquireExistingSameFile(replaced) error = %v, want ErrIdentityChanged", err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read replacement file: %v", err)
		}
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("replacement contents = %q, want %q", string(got), string(sentinel))
		}
	})

	t.Run("non-lock and oversized files are rejected without overwriting", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			body        []byte
			wantMetaErr bool
			wantStatus  Status
			wantErr     error
		}{
			{
				name:        "sentinel_bytes",
				body:        []byte("sentinel-not-a-lock\n"),
				wantMetaErr: true,
				wantStatus:  StatusStale,
				wantErr:     ErrIdentityChanged,
			},
			{
				name:        "whitespace_only",
				body:        []byte("  \t\n  "),
				wantMetaErr: true,
				wantStatus:  StatusStale,
				wantErr:     ErrIdentityChanged,
			},
			{
				name:        "empty_file",
				body:        []byte{},
				wantMetaErr: false,
				wantStatus:  StatusClear,
				wantErr:     ErrIdentityChanged,
			},
			{
				name: "oversized_many_keys",
				body: func() []byte {
					var buf bytes.Buffer
					for i := range 2000 {
						fmt.Fprintf(&buf, "k%06d=v\n", i)
					}
					return buf.Bytes()
				}(),
				wantMetaErr: true,
				wantStatus:  StatusStale,
				wantErr:     ErrMetadataTooLarge,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				path := filepath.Join(t.TempDir(), tc.name+".lock")
				if err := os.WriteFile(path, tc.body, 0o600); err != nil {
					t.Fatal(err)
				}
				inspection, err := Inspect(path)
				if err != nil {
					t.Fatalf("Inspect() error = %v", err)
				}
				if inspection.Status != tc.wantStatus {
					t.Fatalf("Inspect() Status = %q, want %q", inspection.Status, tc.wantStatus)
				}
				if (inspection.MetadataError != nil) != tc.wantMetaErr {
					t.Fatalf("Inspect() MetadataError = %v, wantMetaErr=%v", inspection.MetadataError, tc.wantMetaErr)
				}
				if _, err := AcquireExisting(path); !errors.Is(err, tc.wantErr) {
					t.Fatalf("AcquireExisting() error = %v, want %v", err, tc.wantErr)
				}
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read preserved file: %v", err)
				}
				if !bytes.Equal(got, tc.body) {
					t.Fatalf("preserved file length = %d, want %d", len(got), len(tc.body))
				}
			})
		}
	})
}
