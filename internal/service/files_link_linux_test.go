//go:build linux

package service

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxFileIdentityRequiresBirthTime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "service.err.log")
	const replacementBody = "replacement-file-contents"
	if err := os.WriteFile(logPath, []byte(replacementBody), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = file.Close()
	})
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("unexpected Stat_t type %T", info.Sys())
	}

	closedFile, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	closedInfo, err := closedFile.Stat()
	if err != nil {
		_ = closedFile.Close()
		t.Fatal(err)
	}
	if err := closedFile.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name            string
		file            *os.File
		info            os.FileInfo
		statx           func(int, string, int, int, *unix.Statx_t) error
		wantID          string
		wantOK          bool
		wantStatxCalled bool
	}{
		{
			name: "btime-unavailable",
			file: file,
			info: info,
			statx: func(_ int, _ string, _ int, _ int, stx *unix.Statx_t) error {
				stx.Mask = unix.STATX_INO
				return nil
			},
			wantID:          "",
			wantOK:          false,
			wantStatxCalled: true,
		},
		{
			name: "statx-error",
			file: file,
			info: info,
			statx: func(_ int, _ string, _ int, _ int, _ *unix.Statx_t) error {
				return unix.ENOSYS
			},
			wantID:          "",
			wantOK:          false,
			wantStatxCalled: true,
		},
		{
			name: "syscallconn-error",
			file: closedFile,
			info: closedInfo,
			statx: func(_ int, _ string, _ int, _ int, stx *unix.Statx_t) error {
				stx.Mask = unix.STATX_BTIME
				stx.Btime = unix.StatxTimestamp{Sec: 100, Nsec: 200}
				return nil
			},
			wantID:          "",
			wantOK:          false,
			wantStatxCalled: false,
		},
		{
			name: "btime-available",
			file: file,
			info: info,
			statx: func(_ int, _ string, _ int, _ int, stx *unix.Statx_t) error {
				stx.Mask = unix.STATX_BTIME
				stx.Btime = unix.StatxTimestamp{Sec: 0x1234, Nsec: 0x5678}
				return nil
			},
			wantID:          fmt.Sprintf("%x_%x_%x_%x", stat.Dev, stat.Ino, int64(0x1234), uint32(0x5678)),
			wantOK:          true,
			wantStatxCalled: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			statxCalled := false
			gotID, gotOK := fileIdentityWithStatx(tc.file, tc.info, func(dirfd int, path string, flags int, mask int, stx *unix.Statx_t) error {
				statxCalled = true
				return tc.statx(dirfd, path, flags, mask, stx)
			})
			if statxCalled != tc.wantStatxCalled {
				t.Fatalf("statx called = %t, want %t", statxCalled, tc.wantStatxCalled)
			}
			if gotOK != tc.wantOK || gotID != tc.wantID {
				t.Fatalf("fileIdentityWithStatx() = (%q, %t), want (%q, %t)", gotID, gotOK, tc.wantID, tc.wantOK)
			}
		})
	}

	installID, err := ActiveLogInstallIdentity(dir, "service.err.log")
	if err != nil {
		t.Fatal(err)
	}
	staleDevInoID := fmt.Sprintf("%x_%x", stat.Dev, stat.Ino)
	markerPath := filepath.Join(dir, ActiveLogMarkerName("service.err.log"))
	if err := os.WriteFile(markerPath, []byte("active "+installID+" "+staleDevInoID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noBtimeIdentity := func(f *os.File, fi os.FileInfo) (string, bool) {
		return fileIdentityWithStatx(f, fi, func(_ int, _ string, _ int, _ int, stx *unix.Statx_t) error {
			stx.Mask = unix.STATX_INO
			return nil
		})
	}
	if opened, err := openRegularServiceLogWithHooks(logPath, nil, nil, noBtimeIdentity); err == nil {
		_ = opened.Close()
		t.Fatal("openRegularServiceLogWithHooks succeeded without birth time")
	}
	afterInfo, err := os.Lstat(logPath)
	if err != nil || !os.SameFile(info, afterInfo) {
		t.Fatalf("replacement file identity changed without birth time: err=%v", err)
	}
	gotBody, err := os.ReadFile(logPath)
	if err != nil || string(gotBody) != replacementBody {
		t.Fatalf("replacement file contents = %q, %v; want %q", gotBody, err, replacementBody)
	}
}
