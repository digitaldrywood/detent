package scratchvol

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func makeStatfsEntry(mountPoint, device string) unix.Statfs_t {
	var entry unix.Statfs_t
	copy(entry.Mntonname[:], mountPoint)
	copy(entry.Mntfromname[:], device)
	return entry
}

func TestListMounts(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ownedMount := filepath.Join(root, "attempt-1", MountName)
	unrelatedMount := filepath.Join(root, "other")

	origLimit := mountTableLimit
	origGet := getMountTable
	t.Cleanup(func() {
		mountTableLimit = origLimit
		getMountTable = origGet
	})

	t.Run("concurrent unrelated mount does not report overflow", func(t *testing.T) {
		mountTableLimit = 8
		entries := []unix.Statfs_t{
			makeStatfsEntry("/", "/dev/disk1s1"),
			makeStatfsEntry(ownedMount, "/dev/disk9s1"),
			makeStatfsEntry(unrelatedMount, "/dev/disk10s1"),
		}
		getMountTable = func(buf []unix.Statfs_t, _ int) (int, error) {
			if buf == nil {
				t.Fatal("listMounts should not make a separate count Getfsstat call")
			}
			n := copy(buf, entries)
			return n, nil
		}
		got, overflow, err := listMounts(root)
		if err != nil || overflow {
			t.Fatalf("listMounts() = %+v, overflow=%t, err=%v; want no overflow and nil error", got, overflow, err)
		}
		if len(got) != 1 || got[0].Mount != ownedMount || got[0].Device != "/dev/disk9s1" {
			t.Fatalf("listMounts() = %+v, want single match for %s on /dev/disk9s1", got, ownedMount)
		}
	})

	t.Run("genuine overflow fails closed and preserves backing file", func(t *testing.T) {
		scratchDir := filepath.Join(root, "attempt-overflow")
		if err := os.MkdirAll(filepath.Join(scratchDir, MountName), 0o700); err != nil {
			t.Fatal(err)
		}
		imagePath := filepath.Join(scratchDir, ImageName)
		if err := os.WriteFile(imagePath, []byte("backing"), 0o600); err != nil {
			t.Fatal(err)
		}
		mountTableLimit = 2
		getMountTable = func(buf []unix.Statfs_t, _ int) (int, error) {
			buf[0] = makeStatfsEntry("/", "/dev/disk1s1")
			buf[1] = makeStatfsEntry(filepath.Join(scratchDir, MountName), "/dev/disk11s1")
			return len(buf), nil
		}
		origRun := RunImageCommand
		t.Cleanup(func() { RunImageCommand = origRun })
		RunImageCommand = func(_ context.Context, plist []byte, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "info" {
				return []byte("<plist/>"), nil
			}
			if len(args) == 0 && len(plist) > 0 {
				return []byte(`{"images":[]}`), nil
			}
			t.Fatalf("unexpected RunImageCommand call: %v", args)
			return nil, nil
		}

		err := Cleanup(t.Context(), root)
		if err == nil || !strings.Contains(err.Error(), "mount table truncated") {
			t.Fatalf("Cleanup() error = %v, want mount table truncated", err)
		}
		if _, statErr := os.Lstat(imagePath); statErr != nil {
			t.Fatalf("overflow cleanup removed backing file: %v", statErr)
		}
	})
}

func TestCleanupFallbackOwnership(t *testing.T) {
	tests := []struct {
		name               string
		hdiutilImage       string
		hdiutilNested      bool
		enclosingMountName string
		iokitOwners        map[string]string
		iokitErr           error
		wantDetach         bool
		wantErr            bool
		wantRemoved        bool
	}{
		{
			name:         "foreign image reported by hdiutil is preserved",
			hdiutilImage: "/tmp/other.dmg",
			wantDetach:   false,
			wantErr:      true,
			wantRemoved:  false,
		},
		{
			name:        "foreign image omitted by hdiutil is rejected via IOKit",
			iokitOwners: map[string]string{"/dev/disk20s1": "/tmp/other.dmg"},
			wantDetach:  false,
			wantErr:     true,
			wantRemoved: false,
		},
		{
			name:          "foreign outer mount omitted by hdiutil protects hdiutil-listed nested image",
			hdiutilNested: true,
			iokitOwners:   map[string]string{"/dev/disk20s1": "/tmp/other.dmg"},
			wantDetach:    false,
			wantErr:       true,
			wantRemoved:   false,
		},
		{
			name:          "uncertain outer mount omitted by hdiutil protects hdiutil-listed nested image",
			hdiutilNested: true,
			iokitOwners:   map[string]string{},
			wantDetach:    false,
			wantErr:       true,
			wantRemoved:   false,
		},
		{
			name:               "foreign non-scratch enclosing mount omitted by hdiutil protects omitted nested image",
			enclosingMountName: "external",
			iokitOwners:        map[string]string{},
			wantDetach:         false,
			wantErr:            true,
			wantRemoved:        false,
		},
		{
			name:        "uncertain device ownership is preserved",
			iokitOwners: map[string]string{},
			wantDetach:  false,
			wantErr:     true,
			wantRemoved: false,
		},
		{
			name:        "IOKit lookup error preserves mount and backing file",
			iokitErr:    errors.New("ioreg unavailable"),
			wantDetach:  false,
			wantErr:     true,
			wantRemoved: false,
		},
		{
			name:        "verified omitted image is detached and removed",
			iokitOwners: nil,
			wantDetach:  true,
			wantErr:     false,
			wantRemoved: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			scratchDir := filepath.Join(root, "attempt-1")
			mountPoint := filepath.Join(scratchDir, MountName)
			if tc.enclosingMountName != "" {
				mountPoint = filepath.Join(root, tc.enclosingMountName)
			}
			if err := os.MkdirAll(mountPoint, 0o700); err != nil {
				t.Fatal(err)
			}
			imagePath := filepath.Join(scratchDir, ImageName)
			if tc.enclosingMountName == "" {
				if err := os.WriteFile(imagePath, []byte("stale-or-owned"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var nestedImagePath string
			var nestedMountPoint string
			const nestedContent = "foreign-mounted-file"
			if !tc.wantRemoved {
				nestedDir := filepath.Join(mountPoint, "nested")
				nestedMountPoint = filepath.Join(nestedDir, MountName)
				nestedImagePath = filepath.Join(nestedDir, ImageName)
				if err := os.MkdirAll(nestedMountPoint, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(nestedImagePath, []byte(nestedContent), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			independentDir := filepath.Join(root, "attempt-2")
			independentMountPoint := filepath.Join(independentDir, MountName)
			if err := os.MkdirAll(independentMountPoint, 0o700); err != nil {
				t.Fatal(err)
			}
			independentImagePath := filepath.Join(independentDir, ImageName)
			if err := os.WriteFile(independentImagePath, []byte("independent-owned"), 0o600); err != nil {
				t.Fatal(err)
			}

			origLimit := mountTableLimit
			origGet := getMountTable
			origRun := RunImageCommand
			origLookup := LookupDeviceImages
			t.Cleanup(func() {
				mountTableLimit = origLimit
				getMountTable = origGet
				RunImageCommand = origRun
				LookupDeviceImages = origLookup
			})

			mountTableLimit = 8
			getMountTable = func(buf []unix.Statfs_t, _ int) (int, error) {
				n := 0
				if nestedMountPoint != "" {
					buf[n] = makeStatfsEntry(nestedMountPoint, "/dev/disk21s1")
					n++
				}
				buf[n] = makeStatfsEntry(mountPoint, "/dev/disk20s1")
				n++
				return n, nil
			}

			var detachTargets []string
			RunImageCommand = func(_ context.Context, plist []byte, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "info" {
					return []byte("<plist/>"), nil
				}
				if len(args) == 0 && len(plist) > 0 {
					images := []map[string]any{}
					if tc.hdiutilImage != "" {
						images = append(images, map[string]any{
							"image-path": tc.hdiutilImage,
							"system-entities": []map[string]any{
								{"dev-entry": "/dev/disk20s1", "mount-point": mountPoint},
							},
						})
					}
					if tc.hdiutilNested && nestedImagePath != "" {
						images = append(images, map[string]any{
							"image-path": nestedImagePath,
							"system-entities": []map[string]any{
								{"dev-entry": "/dev/disk21"},
								{"dev-entry": "/dev/disk21s1", "mount-point": nestedMountPoint},
							},
						})
					}
					return json.Marshal(map[string]any{"images": images})
				}
				if len(args) > 0 && args[0] == "detach" {
					detachTargets = append(detachTargets, args[len(args)-1])
					return nil, nil
				}
				t.Fatalf("unexpected RunImageCommand call: %v", args)
				return nil, nil
			}

			LookupDeviceImages = func(context.Context) (DeviceImageRegistry, error) {
				if tc.iokitErr != nil {
					return DeviceImageRegistry{}, tc.iokitErr
				}
				devices := make(map[string]string)
				if tc.iokitOwners == nil {
					devices["/dev/disk20s1"] = imagePath
				} else {
					for dev, owner := range tc.iokitOwners {
						devices[dev] = owner
					}
				}
				if nestedImagePath != "" {
					devices["/dev/disk21s1"] = nestedImagePath
				}
				images := make(map[string]struct{}, len(devices))
				for _, owner := range devices {
					images[owner] = struct{}{}
				}
				return DeviceImageRegistry{Devices: devices, Images: images}, nil
			}

			err = Cleanup(t.Context(), root)
			if tc.wantErr && err == nil {
				t.Fatal("Cleanup() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Cleanup() = %v, want nil", err)
			}
			detached := len(detachTargets) > 0
			if detached != tc.wantDetach {
				t.Fatalf("detached = %t (targets=%v), want %t", detached, detachTargets, tc.wantDetach)
			}
			for _, target := range detachTargets {
				if target == nestedMountPoint || target == "/dev/disk21" || target == "/dev/disk21s1" {
					t.Fatalf("nested mount beneath foreign/failed mount was detached: %v", detachTargets)
				}
			}
			if tc.enclosingMountName == "" {
				_, statErr := os.Lstat(imagePath)
				if tc.wantRemoved && !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("backing file stat = %v, want ErrNotExist", statErr)
				}
				if !tc.wantRemoved && statErr != nil {
					t.Fatalf("backing file stat = %v, want preserved backing file", statErr)
				}
			}
			if nestedImagePath != "" {
				got, readErr := os.ReadFile(nestedImagePath)
				if readErr != nil {
					t.Fatalf("nested file inside preserved mount = %v, want surviving file", readErr)
				}
				if string(got) != nestedContent {
					t.Fatalf("nested file content = %q, want %q", string(got), nestedContent)
				}
			}
			if _, indErr := os.Lstat(independentImagePath); !errors.Is(indErr, os.ErrNotExist) {
				t.Fatalf("independent backing file stat = %v, want ErrNotExist", indErr)
			}
		})
	}
}

func TestParseIOKitDeviceImages(t *testing.T) {
	first := "/private/tmp/a/.detent-scratch.dmg"
	second := "/private/tmp/b/other.dmg"
	third := "/private/tmp/c/.detent-scratch.dmg"
	firstEncoded := base64.StdEncoding.EncodeToString([]byte(first + "\x00"))
	secondEncoded := base64.StdEncoding.EncodeToString([]byte(second))
	thirdEncoded := base64.StdEncoding.EncodeToString([]byte(third + "\x00"))
	plist := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<array>
	<dict>
		<key>image-path</key>
		<data>
			` + firstEncoded[:12] + `
			` + firstEncoded[12:] + `
		</data>
		<key>IORegistryEntryChildren</key>
		<array>
			<dict>
				<key>BSD Name</key>
				<string>disk12</string>
				<key>IORegistryEntryChildren</key>
				<array>
					<dict>
						<key>BSD Name</key>
						<string>disk13s1</string>
					</dict>
				</array>
			</dict>
		</array>
	</dict>
	<dict>
		<key>image-path</key>
		<data>` + secondEncoded + `</data>
		<key>IORegistryEntryChildren</key>
		<array>
			<dict>
				<key>BSD Name</key>
				<string>disk14s1</string>
			</dict>
		</array>
	</dict>
	<dict>
		<key>image-path</key>
		<data>` + thirdEncoded + `</data>
	</dict>
</array>
</plist>`)

	got, err := parseIOKitDeviceImages(plist)
	if err != nil {
		t.Fatalf("parseIOKitDeviceImages() error = %v", err)
	}
	if got.Devices["/dev/disk12"] != first || got.Devices["/dev/disk13s1"] != first || got.Devices["/dev/disk14s1"] != second {
		t.Fatalf("parseIOKitDeviceImages().Devices = %+v", got.Devices)
	}
	for _, want := range []string{first, second, third} {
		if _, ok := got.Images[want]; !ok {
			t.Fatalf("parseIOKitDeviceImages().Images missing %q: %+v", want, got.Images)
		}
	}
}

func TestDetachReconcilesAlreadyDetachedTarget(t *testing.T) {
	tests := []struct {
		name              string
		stillMounted      bool
		stillAttached     bool
		stillAttachedPath bool
		wantErr           bool
		wantRemoved       bool
	}{
		{
			name:        "already detached target reconciles cleanly after force-detach error",
			wantErr:     false,
			wantRemoved: true,
		},
		{
			name:         "still mounted target fails closed and preserves backing file",
			stillMounted: true,
			wantErr:      true,
			wantRemoved:  false,
		},
		{
			name:          "still attached target fails closed and preserves backing file",
			stillAttached: true,
			wantErr:       true,
			wantRemoved:   false,
		},
		{
			name:              "still attached image without BSD name fails closed and preserves backing file",
			stillAttachedPath: true,
			wantErr:           true,
			wantRemoved:       false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			scratchDir := filepath.Join(root, "attempt-1")
			mountPoint := filepath.Join(scratchDir, MountName)
			if err := os.MkdirAll(mountPoint, 0o700); err != nil {
				t.Fatal(err)
			}
			imagePath := filepath.Join(scratchDir, ImageName)
			if err := os.WriteFile(imagePath, []byte("backing"), 0o600); err != nil {
				t.Fatal(err)
			}

			origLimit := mountTableLimit
			origGet := getMountTable
			origRun := RunImageCommand
			origLookup := LookupDeviceImages
			t.Cleanup(func() {
				mountTableLimit = origLimit
				getMountTable = origGet
				RunImageCommand = origRun
				LookupDeviceImages = origLookup
			})

			mountTableLimit = 8
			getMountTable = func(buf []unix.Statfs_t, _ int) (int, error) {
				if tc.stillMounted {
					buf[0] = makeStatfsEntry(mountPoint, "/dev/disk25s1")
					return 1, nil
				}
				return 0, nil
			}
			LookupDeviceImages = func(context.Context) (DeviceImageRegistry, error) {
				if tc.stillAttachedPath {
					encoded := base64.StdEncoding.EncodeToString([]byte(imagePath + "\x00"))
					return parseIOKitDeviceImages([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><array><dict><key>image-path</key><data>` + encoded + `</data></dict></array></plist>`))
				}
				if tc.stillAttached {
					return DeviceImageRegistry{
						Devices: map[string]string{"/dev/disk25": imagePath},
						Images:  map[string]struct{}{imagePath: {}},
					}, nil
				}
				return DeviceImageRegistry{}, nil
			}
			RunImageCommand = func(_ context.Context, plist []byte, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "info" {
					return []byte("<plist/>"), nil
				}
				if len(args) == 0 && len(plist) > 0 {
					return json.Marshal(map[string]any{
						"images": []map[string]any{
							{
								"image-path": imagePath,
								"system-entities": []map[string]any{
									{"dev-entry": "/dev/disk25", "mount-point": mountPoint},
								},
							},
						},
					})
				}
				if len(args) > 0 && args[0] == "detach" {
					return nil, errors.New("signal: terminated / exit status 3")
				}
				t.Fatalf("unexpected RunImageCommand call: %v", args)
				return nil, nil
			}

			err = Cleanup(t.Context(), scratchDir)
			if tc.wantErr && err == nil {
				t.Fatal("Cleanup() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Cleanup() = %v, want nil", err)
			}
			_, statErr := os.Lstat(imagePath)
			if tc.wantRemoved && !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("backing file stat = %v, want ErrNotExist", statErr)
			}
			if !tc.wantRemoved && statErr != nil {
				t.Fatalf("backing file stat = %v, want preserved backing file", statErr)
			}
		})
	}
}

func TestDetachForceFallback(t *testing.T) {
	tests := []struct {
		name           string
		callerTimeout  time.Duration
		gracefulAction func(t *testing.T, cmdCtx context.Context) error
		wantForce      bool
	}{
		{
			name:          "signaled failure falls back to force within caller budget",
			callerTimeout: 10 * time.Second,
			gracefulAction: func(t *testing.T, cmdCtx context.Context) error {
				t.Helper()
				if deadline, ok := cmdCtx.Deadline(); !ok || time.Until(deadline) < 9*time.Second {
					t.Errorf("graceful deadline shortened: ok=%v remaining=%v", ok, time.Until(deadline))
				}
				return errors.New("resource busy")
			},
			wantForce: true,
		},
		{
			name:          "graceful timeout falls back to force when caller has remaining budget",
			callerTimeout: 30 * time.Second,
			gracefulAction: func(_ *testing.T, cmdCtx context.Context) error {
				<-cmdCtx.Done()
				return cmdCtx.Err()
			},
			wantForce: true,
		},
		{
			name:          "graceful detach completes within ten second caller budget without force",
			callerTimeout: 10 * time.Second,
			gracefulAction: func(_ *testing.T, cmdCtx context.Context) error {
				timer := time.NewTimer(7 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					return nil
				case <-cmdCtx.Done():
					return cmdCtx.Err()
				}
			},
			wantForce: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				origRun := RunImageCommand
				origReap := reapMountHolders
				t.Cleanup(func() {
					RunImageCommand = origRun
					reapMountHolders = origReap
				})

				var steps []string
				var calls [][]string
				reapMountHolders = func(_ context.Context, _, _ string) {
					steps = append(steps, "reap")
				}
				RunImageCommand = func(cmdCtx context.Context, _ []byte, args ...string) ([]byte, error) {
					calls = append(calls, slices.Clone(args))
					if slices.Contains(args, "-force") {
						steps = append(steps, "force")
						return nil, nil
					}
					steps = append(steps, "graceful")
					return nil, tc.gracefulAction(t, cmdCtx)
				}

				ctx, cancel := context.WithTimeout(t.Context(), tc.callerTimeout)
				defer cancel()

				if err := detachTarget(ctx, "/root", "/root/.detent-scratch.dmg", "/dev/disk25"); err != nil {
					t.Fatalf("detachTarget() = %v, want nil", err)
				}
				if tc.wantForce {
					if len(calls) != 2 || slices.Contains(calls[0], "-force") || !slices.Contains(calls[1], "-force") {
						t.Fatalf("RunImageCommand calls = %v, want graceful detach followed by -force detach", calls)
					}
					if !slices.Equal(steps, []string{"graceful", "reap", "force"}) {
						t.Fatalf("detach steps = %v, want [graceful reap force]", steps)
					}
					return
				}
				if len(calls) != 1 || slices.Contains(calls[0], "-force") {
					t.Fatalf("RunImageCommand calls = %v, want single graceful detach", calls)
				}
				if !slices.Equal(steps, []string{"graceful"}) {
					t.Fatalf("detach steps = %v, want [graceful]", steps)
				}
			})
		})
	}
}

func TestTerminateMountHoldersReapsEscapedGroups(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ownedMount := filepath.Join(root, "attempt-1", MountName)
	selfPID := os.Getpid()
	selfPPID := os.Getppid()
	selfPGID, err := syscall.Getpgid(selfPID)
	if err != nil {
		t.Fatal(err)
	}
	selfUID := os.Getuid()
	basePID := max(selfPID, selfPPID, selfPGID) + 1000
	leaderA := basePID + 1
	nonLeader := basePID + 2
	sameGroup := basePID + 3
	foreignUser := basePID + 4
	nonOrphan := basePID + 5
	leaderB := basePID + 6
	startedAt := time.Date(2026, 12, 14, 1, 30, 0, 0, time.UTC)

	type inspectedHolder struct {
		identity procgroup.Identity
		uid      int
		ppid     int
	}
	tests := []struct {
		name           string
		mounted        bool
		expiredCtx     bool
		mountPoint     string
		holderPIDs     []int
		holders        map[int]inspectedHolder
		wantTerminated []int
	}{
		{
			name:       "reaps orphaned same-UID escaped group leaders and skips non-orphans shared groups and foreign UID",
			mounted:    true,
			mountPoint: ownedMount,
			holderPIDs: []int{1, selfPID, selfPPID, leaderA, nonLeader, sameGroup, foreignUser, nonOrphan, leaderB, leaderA},
			holders: map[int]inspectedHolder{
				leaderA:     {identity: procgroup.Identity{PID: leaderA, GroupID: leaderA, StartedAt: startedAt}, uid: selfUID, ppid: 1},
				nonLeader:   {identity: procgroup.Identity{PID: nonLeader, GroupID: basePID + 99, StartedAt: startedAt}, uid: selfUID, ppid: 1},
				sameGroup:   {identity: procgroup.Identity{PID: sameGroup, GroupID: selfPGID, StartedAt: startedAt}, uid: selfUID, ppid: 1},
				foreignUser: {identity: procgroup.Identity{PID: foreignUser, GroupID: foreignUser, StartedAt: startedAt}, uid: selfUID + 1, ppid: 1},
				nonOrphan:   {identity: procgroup.Identity{PID: nonOrphan, GroupID: nonOrphan, StartedAt: startedAt}, uid: selfUID, ppid: basePID + 50},
				leaderB:     {identity: procgroup.Identity{PID: leaderB, GroupID: leaderB, StartedAt: startedAt}, uid: selfUID, ppid: 1},
			},
			wantTerminated: []int{leaderA, leaderB},
		},
		{
			name:       "skips signaling when caller context is already canceled",
			mounted:    true,
			expiredCtx: true,
			mountPoint: ownedMount,
			holderPIDs: []int{leaderA},
			holders: map[int]inspectedHolder{
				leaderA: {identity: procgroup.Identity{PID: leaderA, GroupID: leaderA, StartedAt: startedAt}, uid: selfUID, ppid: 1},
			},
		},
		{
			name:       "skips unmounted directory",
			mounted:    false,
			mountPoint: ownedMount,
			holderPIDs: []int{leaderA},
			holders: map[int]inspectedHolder{
				leaderA: {identity: procgroup.Identity{PID: leaderA, GroupID: leaderA, StartedAt: startedAt}, uid: selfUID, ppid: 1},
			},
		},
		{
			name:       "skips path outside scratch root",
			mounted:    true,
			mountPoint: "/",
			holderPIDs: []int{leaderA},
			holders: map[int]inspectedHolder{
				leaderA: {identity: procgroup.Identity{PID: leaderA, GroupID: leaderA, StartedAt: startedAt}, uid: selfUID, ppid: 1},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origGet := getMountTable
			origList := listMountHolders
			origInspect := inspectHolderPID
			origTerminate := terminateProcess
			t.Cleanup(func() {
				getMountTable = origGet
				listMountHolders = origList
				inspectHolderPID = origInspect
				terminateProcess = origTerminate
			})

			getMountTable = func(buf []unix.Statfs_t, _ int) (int, error) {
				if !tc.mounted {
					return 0, nil
				}
				entries := []unix.Statfs_t{makeStatfsEntry(ownedMount, "/dev/disk25s1")}
				if buf == nil {
					return len(entries), nil
				}
				return copy(buf, entries), nil
			}
			listMountHolders = func(_ context.Context, _ string) []int {
				return tc.holderPIDs
			}
			inspectHolderPID = func(pid int) (procgroup.Identity, int, int, error) {
				holder, ok := tc.holders[pid]
				if !ok {
					return procgroup.Identity{}, 0, 0, procgroup.ErrProcessNotRunning
				}
				return holder.identity, holder.uid, holder.ppid, nil
			}
			var terminated []int
			terminateProcess = func(termCtx context.Context, identity procgroup.Identity, _ time.Duration) (procgroup.TerminationOutcome, error) {
				if termCtx.Err() != nil {
					t.Errorf("terminateProcess called with canceled context: %v", termCtx.Err())
				}
				terminated = append(terminated, identity.GroupID)
				return procgroup.TerminationOutcomeTerminated, nil
			}

			ctx := t.Context()
			if tc.expiredCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			terminateMountHolders(ctx, root, tc.mountPoint)
			if !slices.Equal(terminated, tc.wantTerminated) {
				t.Fatalf("terminated groups = %v, want %v", terminated, tc.wantTerminated)
			}
		})
	}
}
