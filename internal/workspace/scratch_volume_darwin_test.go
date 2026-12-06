package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

type cancelAfterMountContext struct {
	context.Context
	scratch   string
	triggered bool
}

func (c *cancelAfterMountContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	if isMountedDirectory(c.scratch, filepath.Join(c.scratch, scratchVolumeMount)) {
		c.triggered = true
		return context.Canceled
	}
	return nil
}

func isMountedDirectory(parent, mount string) bool {
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return false
	}
	mountInfo, err := os.Lstat(mount)
	if err != nil {
		return false
	}
	parentStat, okParent := parentInfo.Sys().(*syscall.Stat_t)
	mountStat, okMount := mountInfo.Sys().(*syscall.Stat_t)
	return okParent && okMount && parentStat.Dev != mountStat.Dev
}

func registerScratchVolumeCleanup(t testing.TB, root string) {
	t.Helper()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()
		if err := CleanupScratchVolumes(cleanup, root); err != nil {
			t.Error(err)
		}
	})
}

func assertNoScratchVolumesUnder(t testing.TB, root string) {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve scratch root %s: %v", root, err)
	}
	var remainingImages []string
	if err := filepath.WalkDir(canonical, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && entry.Name() == scratchVolumeImage {
			remainingImages = append(remainingImages, path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk scratch root %s: %v", canonical, err)
	}
	if len(remainingImages) != 0 {
		t.Fatalf("remaining %s files under %s: %v", scratchVolumeImage, canonical, remainingImages)
	}
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		t.Fatalf("count mounts: %v", err)
	}
	mounts := make([]unix.Statfs_t, count+16)
	listed, err := unix.Getfsstat(mounts, unix.MNT_NOWAIT)
	if err != nil {
		t.Fatalf("list mounts: %v", err)
	}
	var lingering []string
	for _, mount := range mounts[:listed] {
		path := unix.ByteSliceToString(mount.Mntonname[:])
		if pathWithin(canonical, path) && path != canonical {
			lingering = append(lingering, path)
		}
	}
	if len(lingering) != 0 {
		t.Fatalf("lingering mounts under %s: %v", canonical, lingering)
	}
	if has, err := hasScratchVolume(canonical); err != nil || has {
		t.Fatalf("hasScratchVolume(%s) = %t, %v; want false, nil", canonical, has, err)
	}
}

func TestReleasedScratchVolumePreservesIndependentAllocation(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
	registerScratchVolumeCleanup(t, root)
	const budget = 64 << 20
	volumes := make(map[AttemptWorkspace]string)
	first := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
	second := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_22222222222222222222222222222222"}
	for _, owner := range []AttemptWorkspace{first, second} {
		outer, err := owner.PrepareScratch(root)
		if err != nil {
			t.Fatal(err)
		}
		mount, err := prepareIsolatedScratchVolume(ctx, root, outer, budget)
		if err != nil {
			t.Fatal(err)
		}
		volumes[owner] = mount
		for _, name := range []string{"checkout", "temp"} {
			path := filepath.Join(mount, name)
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if size, err := toolcache.CapacityBytes(path); err != nil || size == 0 || size > budget {
				t.Fatalf("%s disk capacity = %d, %v", name, size, err)
			}
		}
	}
	const body = "export fixture"
	file := filepath.Join(volumes[first], "temp", "export")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(root, "host-alias")); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("link out of the scratch volume = %v, want EXDEV", err)
	}
	version := filepath.Join(volumes[second], "temp", "export")
	if err := os.WriteFile(version, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var reclaimer toolcache.ReleasedScratchReclaimer
	t.Cleanup(func() { _ = reclaimer.Close() })
	if done, err := first.RetireReleasedScratchBatch(ctx, root, &reclaimer); err != nil || !done {
		t.Fatalf("retire released scratch volume = %t, %v", done, err)
	}
	if _, err := os.Lstat(volumes[first]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released volume remains: %v", err)
	}
	if data, err := os.ReadFile(version); err != nil || string(data) != body {
		t.Fatalf("other scratch volume lost its export: %q, %v", data, err)
	}
}

func TestScratchVolumeLifecycleCleanup(t *testing.T) {
	const budget = 64 << 20
	tests := []struct {
		name            string
		simulateFailure bool
		useRawTempDir   bool
		preserveSibling bool
	}{
		{
			name:          "normal completion detaches and removes image via raw tempdir",
			useRawTempDir: true,
		},
		{
			name:            "simulated failure path detaches mounted volume and removes orphan image",
			simulateFailure: true,
		},
		{
			name:            "cleanup stays scoped to its own scratch root",
			preserveSibling: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawRoot := t.TempDir()
			canonicalRoot, err := filepath.EvalSymlinks(rawRoot)
			if err != nil {
				t.Fatal(err)
			}
			cleanupRoot := canonicalRoot
			if tc.useRawTempDir {
				cleanupRoot = rawRoot
			}
			registerScratchVolumeCleanup(t, cleanupRoot)

			ctx := t.Context()
			owner := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_33333333333333333333333333333333"}
			outer, err := owner.PrepareScratch(canonicalRoot)
			if err != nil {
				t.Fatal(err)
			}
			mount, err := prepareIsolatedScratchVolume(ctx, canonicalRoot, outer, budget)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(mount, "marker")
			if err := os.WriteFile(marker, []byte("active"), 0o600); err != nil {
				t.Fatal(err)
			}

			var siblingRoot, siblingMarker string
			if tc.preserveSibling {
				siblingRoot, err = filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				registerScratchVolumeCleanup(t, siblingRoot)
				siblingOwner := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_44444444444444444444444444444444"}
				siblingOuter, err := siblingOwner.PrepareScratch(siblingRoot)
				if err != nil {
					t.Fatal(err)
				}
				siblingMount, err := prepareIsolatedScratchVolume(ctx, siblingRoot, siblingOuter, budget)
				if err != nil {
					t.Fatal(err)
				}
				siblingMarker = filepath.Join(siblingMount, "marker")
				if err := os.WriteFile(siblingMarker, []byte("sibling"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if tc.simulateFailure {
				orphanDir := filepath.Join(canonicalRoot, "aborted-attempt")
				if err := os.Mkdir(orphanDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(orphanDir, scratchVolumeImage), []byte("unmounted-orphan"), 0o600); err != nil {
					t.Fatal(err)
				}
				failRoot, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				registerScratchVolumeCleanup(t, failRoot)
				failOuter, err := owner.PrepareScratch(failRoot)
				if err != nil {
					t.Fatal(err)
				}
				failCtx := &cancelAfterMountContext{Context: ctx, scratch: failOuter}
				if _, err := prepareIsolatedScratchVolume(failCtx, failRoot, failOuter, budget); !errors.Is(err, context.Canceled) {
					t.Fatalf("prepareIsolatedScratchVolume post-attach cancel error = %v, want %v", err, context.Canceled)
				}
				if !failCtx.triggered {
					t.Fatal("post-attach cancellation did not observe mounted scratch volume")
				}
				assertNoScratchVolumesUnder(t, failRoot)

				canceledCtx, cancelNow := context.WithCancel(ctx)
				cancelNow()
				if err := CleanupScratchVolumes(canceledCtx, cleanupRoot); !errors.Is(err, context.Canceled) {
					t.Fatalf("CleanupScratchVolumes(canceled) error = %v, want %v", err, context.Canceled)
				}
				if _, err := os.Lstat(filepath.Join(outer, scratchVolumeImage)); err != nil {
					t.Fatalf("failed detach removed backing image: %v", err)
				}
			}

			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if err := CleanupScratchVolumes(cleanupCtx, cleanupRoot); err != nil {
				t.Fatalf("CleanupScratchVolumes(%s) error = %v", cleanupRoot, err)
			}

			assertNoScratchVolumesUnder(t, canonicalRoot)

			if tc.preserveSibling {
				data, err := os.ReadFile(siblingMarker)
				if err != nil || string(data) != "sibling" {
					t.Fatalf("sibling scratch volume affected by cleanup: %q, %v", data, err)
				}
			}
		})
	}
}

func TestCleanupScratchVolumesVerifiesKernelMounts(t *testing.T) {
	detachErr := errors.New("detach busy")
	listErr := errors.New("mount table busy")
	tests := []struct {
		name         string
		reportA      bool
		failDetachA  bool
		postListErr  error
		wantSurviveA bool
		wantSurviveB bool
		wantRemoveC  bool
	}{
		{
			name:         "omitted mounted image preserves backing file without retrying",
			wantSurviveA: true,
			wantSurviveB: true,
			wantRemoveC:  true,
		},
		{
			name:         "partial detach failure still verifies kernel mounts and preserves omitted image B",
			reportA:      true,
			failDetachA:  true,
			wantSurviveA: true,
			wantSurviveB: true,
			wantRemoveC:  true,
		},
		{
			name:         "uncertain kernel mount verification preserves all backing files",
			reportA:      true,
			failDetachA:  true,
			postListErr:  listErr,
			wantSurviveA: true,
			wantSurviveB: true,
			wantRemoveC:  false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			makeImage := func(name string) (string, string) {
				dir := filepath.Join(root, name)
				mount := filepath.Join(dir, scratchVolumeMount)
				image := filepath.Join(dir, scratchVolumeImage)
				if err := os.MkdirAll(mount, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(image, []byte("dmg"), 0o600); err != nil {
					t.Fatal(err)
				}
				return image, mount
			}
			imageA, mountA := makeImage("a")
			imageB, mountB := makeImage("b")
			imageC, _ := makeImage("orphan")

			infoCalls := 0
			imageCmd := func(_ context.Context, plist []byte, args ...string) ([]byte, error) {
				if len(args) == 0 {
					if tc.reportA {
						return json.Marshal(map[string]any{
							"images": []map[string]any{{
								"image-path": imageA,
								"system-entities": []map[string]any{{
									"dev-entry":   "/dev/disk99",
									"mount-point": mountA,
								}},
							}},
						})
					}
					return []byte(`{"images":[]}`), nil
				}
				switch args[0] {
				case "info":
					infoCalls++
					return []byte("plist"), nil
				case "detach":
					if tc.failDetachA {
						return nil, detachErr
					}
					return nil, nil
				default:
					t.Fatalf("unexpected hdiutil command %v", args)
					return nil, nil
				}
			}
			listCalls := 0
			listMounts := func(string) ([]string, error) {
				listCalls++
				if listCalls > 1 && tc.postListErr != nil {
					return nil, tc.postListErr
				}
				return []string{mountA, mountB}, nil
			}
			err = cleanupScratchVolumesWith(t.Context(), root, imageCmd, listMounts)
			if err == nil {
				t.Fatal("cleanupScratchVolumesWith() succeeded with active kernel mounts")
			}
			if infoCalls != 1 {
				t.Fatalf("hdiutil info calls = %d, want 1 (no retry loop)", infoCalls)
			}
			for _, check := range []struct {
				label   string
				path    string
				survive bool
			}{
				{"image A", imageA, tc.wantSurviveA},
				{"image B", imageB, tc.wantSurviveB},
				{"orphan C", imageC, !tc.wantRemoveC},
			} {
				_, statErr := os.Lstat(check.path)
				if check.survive && statErr != nil {
					t.Fatalf("%s backing file did not survive: %v", check.label, statErr)
				}
				if !check.survive && !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("%s backing file was not removed: %v", check.label, statErr)
				}
			}
		})
	}
}
