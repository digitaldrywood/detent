package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace/internal/scratchvol"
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
		cleanup := testenv.WaitContext(t, context.WithoutCancel(t.Context()))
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
	if testing.Short() {
		t.Skip("skipping Darwin hdiutil scratch volume integration test in -short mode")
	}
	root, err := filepath.EvalSymlinks(privateTempDir(t))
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
	if testing.Short() {
		t.Skip("skipping Darwin hdiutil scratch volume integration test in -short mode")
	}
	t.Parallel()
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
			t.Parallel()
			rawRoot := privateTempDir(t)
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
				siblingRoot, err = filepath.EvalSymlinks(privateTempDir(t))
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
				failRoot, err := filepath.EvalSymlinks(privateTempDir(t))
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

			cleanupCtx := testenv.WaitContext(t, context.WithoutCancel(ctx))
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

func TestCleanupScratchVolumesOmittedMounts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Darwin hdiutil scratch volume integration test in -short mode")
	}
	const budget = 64 << 20
	tests := []struct {
		name              string
		failFirst         bool
		failSecond        bool
		uncertainSecond   bool
		wantErr           bool
		wantFirstRemoved  bool
		wantSecondRemoved bool
	}{
		{
			name:              "omitted mount is detached via kernel mount table",
			wantFirstRemoved:  true,
			wantSecondRemoved: true,
		},
		{
			name:              "partial detach failure preserves omitted mount backing file when detach fails",
			failFirst:         true,
			failSecond:        true,
			wantErr:           true,
			wantFirstRemoved:  false,
			wantSecondRemoved: false,
		},
		{
			name:              "partial detach failure detaches omitted mount while preserving failed backing file",
			failFirst:         true,
			failSecond:        false,
			wantErr:           true,
			wantFirstRemoved:  false,
			wantSecondRemoved: true,
		},
		{
			name:              "uncertain ownership preserves omitted mount and backing file",
			uncertainSecond:   true,
			wantErr:           true,
			wantFirstRemoved:  true,
			wantSecondRemoved: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			registerScratchVolumeCleanup(t, root)
			ctx := t.Context()
			firstOwner := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_55555555555555555555555555555555"}
			secondOwner := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_66666666666666666666666666666666"}
			firstOuter, err := firstOwner.PrepareScratch(root)
			if err != nil {
				t.Fatal(err)
			}
			secondOuter, err := secondOwner.PrepareScratch(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := prepareIsolatedScratchVolume(ctx, root, firstOuter, budget); err != nil {
				t.Fatal(err)
			}
			secondMount, err := prepareIsolatedScratchVolume(ctx, root, secondOuter, budget)
			if err != nil {
				t.Fatal(err)
			}
			firstImage := filepath.Join(firstOuter, scratchVolumeImage)
			secondImage := filepath.Join(secondOuter, scratchVolumeImage)

			origRun := scratchvol.RunImageCommand
			origLookup := scratchvol.LookupDeviceImages
			t.Cleanup(func() {
				scratchvol.RunImageCommand = origRun
				scratchvol.LookupDeviceImages = origLookup
			})
			if tc.uncertainSecond {
				scratchvol.LookupDeviceImages = func(lookupCtx context.Context) (scratchvol.DeviceImageRegistry, error) {
					registry, err := origLookup(lookupCtx)
					if err != nil {
						return scratchvol.DeviceImageRegistry{}, err
					}
					for dev, owner := range registry.Devices {
						if owner == secondImage {
							delete(registry.Devices, dev)
						}
					}
					delete(registry.Images, secondImage)
					return registry, nil
				}
			}
			scratchvol.RunImageCommand = func(cmdCtx context.Context, plist []byte, args ...string) ([]byte, error) {
				if len(args) == 0 && len(plist) > 0 {
					decoded, err := origRun(cmdCtx, plist)
					if err != nil {
						return nil, err
					}
					var payload map[string]any
					if err := json.Unmarshal(decoded, &payload); err != nil {
						return nil, err
					}
					if images, ok := payload["images"].([]any); ok {
						filtered := make([]any, 0, len(images))
						for _, raw := range images {
							entry, ok := raw.(map[string]any)
							if !ok {
								continue
							}
							imagePath, _ := entry["image-path"].(string)
							if imagePath == secondImage {
								continue
							}
							if !tc.failFirst && imagePath == firstImage {
								continue
							}
							filtered = append(filtered, raw)
						}
						payload["images"] = filtered
					}
					return json.Marshal(payload)
				}
				if len(args) > 0 && args[0] == "detach" {
					target := args[len(args)-1]
					if tc.failSecond && target == secondMount {
						return nil, errors.New("injected second detach failure")
					}
					if tc.failFirst && target != secondMount && !slices.Contains(args, secondMount) {
						return nil, errors.New("injected first detach failure")
					}
				}
				return origRun(cmdCtx, plist, args...)
			}

			cleanupCtx := testenv.WaitContext(t, context.WithoutCancel(ctx))
			err = CleanupScratchVolumes(cleanupCtx, root)
			if tc.wantErr && err == nil {
				t.Fatal("CleanupScratchVolumes() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("CleanupScratchVolumes() = %v, want nil", err)
			}
			_, firstStatErr := os.Lstat(firstImage)
			if tc.wantFirstRemoved && !errors.Is(firstStatErr, os.ErrNotExist) {
				t.Fatalf("first image stat = %v, want ErrNotExist", firstStatErr)
			}
			if !tc.wantFirstRemoved && firstStatErr != nil {
				t.Fatalf("first image stat = %v, want preserved backing file", firstStatErr)
			}
			_, secondStatErr := os.Lstat(secondImage)
			if tc.wantSecondRemoved && !errors.Is(secondStatErr, os.ErrNotExist) {
				t.Fatalf("second image stat = %v, want ErrNotExist", secondStatErr)
			}
			if !tc.wantSecondRemoved && secondStatErr != nil {
				t.Fatalf("second image stat = %v, want preserved backing file", secondStatErr)
			}

			if tc.uncertainSecond && !isMountedDirectory(secondOuter, secondMount) {
				t.Fatal("uncertain ownership detached omitted mount")
			}

			scratchvol.RunImageCommand = origRun
			scratchvol.LookupDeviceImages = origLookup
			if err := CleanupScratchVolumes(cleanupCtx, root); err != nil {
				t.Fatalf("final CleanupScratchVolumes() = %v", err)
			}
			assertNoScratchVolumesUnder(t, root)
		})
	}
}

func TestSweepScratchParentsDetachesScratchVolumes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Darwin hdiutil scratch volume integration test in -short mode")
	}
	base, err := filepath.EvalSymlinks(privateTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	registerScratchVolumeCleanup(t, base)
	parent := "001"
	attemptDir := filepath.Join(base, parent, "attempt-11111111-1111-1111-1111-111111111111")
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const budget = 64 << 20
	if _, err := prepareIsolatedScratchVolume(t.Context(), base, attemptDir, budget); err != nil {
		t.Fatalf("prepareIsolatedScratchVolume() = %v", err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	ctx := WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
	local := &LocalGit{
		scanWorkspacePaths: func(context.Context, string) ([]int, error) { return nil, nil },
	}
	var total RemovalTotal
	req := RetentionRequest{
		ScratchState: func(context.Context, string) (bool, bool, error) {
			return false, true, nil
		},
	}
	err = local.retentionHost(req).SweepScratchParents(ctx, root, base, []string{parent}, retentionRequestFromWorkspace(req), &total)
	if err != nil {
		t.Fatalf("sweepScratchParents() = %v, want nil", err)
	}
	if total.Count != 1 {
		t.Fatalf("total.Count = %d, want 1", total.Count)
	}
	if _, statErr := os.Lstat(attemptDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("attemptDir stat = %v, want ErrNotExist", statErr)
	}
	assertNoScratchVolumesUnder(t, base)
}
