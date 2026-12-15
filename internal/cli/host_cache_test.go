package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestProjectCacheStartupWaitsForPreviousRunner(t *testing.T) {
	for _, test := range []struct {
		name             string
		workers          []runnerauth.AttemptWorker
		retiring         []runnerauth.AttemptTermination
		ownedAttempts    map[string]struct{}
		workerErr        error
		providersStopped bool
		wantError        bool
	}{
		{name: "empty authoritative inventory"},
		{name: "verified prior worker has exited", workers: []runnerauth.AttemptWorker{{AttemptID: "attempt_example"}}, providersStopped: true},
		{name: "prior worker is still live", workers: []runnerauth.AttemptWorker{{AttemptID: "attempt_example"}}, workerErr: errors.New("worker still live"), wantError: true},
		{name: "provider outlived its worker", retiring: []runnerauth.AttemptTermination{{AttemptID: "attempt_example"}}, wantError: true},
		{name: "current runner native worker is skipped", workers: []runnerauth.AttemptWorker{{AttemptID: "attempt_current"}}, ownedAttempts: map[string]struct{}{"attempt_current": {}}, workerErr: errors.New("worker still live")},
		{name: "prior worker still fails alongside current runner worker", workers: []runnerauth.AttemptWorker{{AttemptID: "attempt_current"}, {AttemptID: "attempt_example"}}, ownedAttempts: map[string]struct{}{"attempt_current": {}}, workerErr: errors.New("worker still live"), wantError: true},
		{name: "pending termination is never skipped", retiring: []runnerauth.AttemptTermination{{AttemptID: "attempt_example"}}, ownedAttempts: map[string]struct{}{"attempt_example": {}}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := verifyCacheWorkersWithOwned(t.Context(), func(context.Context, string) (runnerauth.AttemptWorkerPage, error) {
				return runnerauth.AttemptWorkerPage{Workers: test.workers, PendingTerminations: test.retiring}, nil
			}, func(_ context.Context, attempt string) (bool, error) {
				if attempt != "attempt_example" {
					t.Fatalf("unexpected provider attempt %q", attempt)
				}
				return test.providersStopped, nil
			}, func(tracker.NativeAttemptWorker) error { return test.workerErr }, test.ownedAttempts)
			if (err != nil) != test.wantError {
				t.Fatalf("project cache startup = %v, want refusal=%t", err, test.wantError)
			}
		})
	}
}

func TestRunnerPressureReclaimsInactiveCache(t *testing.T) {
	if !managedProjectCacheSupported {
		t.Skip("managed project caches require Unix ownership checks")
	}
	namespace := t.TempDir()
	newCache := func(name string) (*toolcache.Managed, string, string) {
		t.Helper()
		root := filepath.Join(namespace, strings.Repeat(name, 64))
		cache, err := toolcache.NewManaged(t.Context(), root, filepath.Join(namespace, "identity"))
		if err != nil {
			t.Fatal(err)
		}
		entry := filepath.Join(root, "00", strings.Repeat("a", 64)+"-d")
		if err := os.Mkdir(filepath.Dir(entry), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(entry, make([]byte, 2048), 0o600); err != nil {
			t.Fatal(err)
		}
		return cache, root, entry
	}
	current, root, _ := newCache("1")
	live, liveRoot, liveEntry := newCache("2")
	_, _, retiredEntry := newCache("3")
	ctx, release, err := live.Use(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	script := "printf 'ready\\n'; IFS= read -r release"
	if runtime.GOOS == "darwin" {
		script = `/usr/bin/chflags uchg "$1"` + "\n" + script
		t.Cleanup(func() {
			if _, err := os.Lstat(liveEntry); errors.Is(err, os.ErrNotExist) {
				return
			}
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
			defer cancel()
			if output, err := exec.CommandContext(ctx, "/usr/bin/chflags", "nouchg", liveEntry).CombinedOutput(); err != nil {
				t.Errorf("clear fixture file flag: %v\n%s", err, output)
			}
		})
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-ec", script, "worker", liveEntry)
	toolcache.InheritConsumerLock(ctx, cmd)
	procgroup.Configure(t.Context(), cmd)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = input.Close()
			_ = cmd.Wait()
		}
	})
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("worker readiness = %q, %v", line, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	var reclaimer toolcache.InactiveReclaimer
	t.Cleanup(func() { _ = reclaimer.Close() })
	if removed, _, err := reclaimer.Reclaim(t.Context(), liveRoot, 2048); err != nil || removed != 0 {
		t.Fatalf("inactive reclamation entered a worker-owned cache: %d bytes, %v", removed, err)
	}
	var scan inactiveBuildCaches
	t.Cleanup(func() { _ = scan.close() })
	cache := newRunnerBuildCache(current, root, &scan)
	volume := func(string) (uint64, uint64, error) {
		if _, err := os.Stat(retiredEntry); errors.Is(err, os.ErrNotExist) {
			return 3000, 10000, nil
		}
		return 500, 10000, nil
	}
	for range 6 {
		if err := cache.trimForVolume(t.Context(), toolcache.Policy{}, time.Now(), volume); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(retiredEntry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recent cache output without consumers was retained: %v", err)
	}
	if _, err := os.Stat(liveEntry); err != nil {
		t.Fatalf("worker's inherited ownership did not preserve its cache: %v", err)
	}
	if _, err := input.Write([]byte("release\n")); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatal(err)
	}
	if removed, _, err := reclaimer.Reclaim(t.Context(), liveRoot, 2048); err != nil || removed != 2048 {
		t.Fatalf("worker exit did not release cache ownership: %d bytes, %v", removed, err)
	}
}

func TestRunnerPressureReclaimsCurrentCacheAfterRelease(t *testing.T) {
	if !managedProjectCacheSupported {
		t.Skip("managed project caches require Unix ownership checks")
	}
	namespace := t.TempDir()
	root := filepath.Join(namespace, strings.Repeat("a", 64))
	managed, err := toolcache.NewManaged(t.Context(), root, filepath.Join(namespace, "identity"))
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(root, "ordinary-file")
	if err := os.WriteFile(entry, make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	var scan inactiveBuildCaches
	t.Cleanup(func() { _ = scan.close() })
	cache := newRunnerBuildCache(managed, root, &scan)
	volume := func(string) (uint64, uint64, error) {
		_, err := os.Stat(entry)
		if errors.Is(err, os.ErrNotExist) {
			return 3000, 10000, nil
		}
		return 500, 10000, err
	}
	_, release, err := managed.Use(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	if err := cache.trimForVolume(t.Context(), toolcache.Policy{}, time.Now(), volume); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entry); err != nil {
		t.Fatalf("cache file was touched with a live consumer: %v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := cache.trimForVolume(t.Context(), toolcache.Policy{}, time.Now(), volume); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(entry); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current cache retained ordinary file under disk pressure: %v", err)
	}
}

func TestRunnerPressureRotatesUnfinishedCacheScans(t *testing.T) {
	t.Parallel()
	if !managedProjectCacheSupported {
		t.Skip("managed project caches require Unix ownership checks")
	}
	namespace := t.TempDir()
	current := filepath.Join(namespace, strings.Repeat("a", 64))
	for _, root := range []string{current, filepath.Join(namespace, strings.Repeat("b", 64)), filepath.Join(namespace, strings.Repeat("c", 64))} {
		if _, err := toolcache.NewManaged(t.Context(), root, filepath.Join(namespace, "owner")); err != nil {
			t.Fatal(err)
		}
	}
	var discovery inactiveBuildCaches
	slow, err := discovery.next(current)
	if err != nil || slow == "" {
		t.Fatalf("select first cache: %q, %v", slow, err)
	}
	fast, err := discovery.next(current)
	if err != nil || fast == "" || fast == slow {
		t.Fatalf("select second cache: %q, %v", fast, err)
	}
	if err := discovery.close(); err != nil {
		t.Fatal(err)
	}
	for i := range 1024 {
		if err := os.WriteFile(filepath.Join(slow, fmt.Sprintf("empty-%04d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	output := filepath.Join(fast, "output")
	if err := os.WriteFile(output, []byte("reclaimable"), 0o600); err != nil {
		t.Fatal(err)
	}
	var scan inactiveBuildCaches
	t.Cleanup(func() { _ = scan.close() })
	if err := scan.reclaim(t.Context(), current, 1); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadDir(slow)
	if err != nil || len(first) == 0 || len(first) == 1024 {
		t.Fatalf("first pass did not partially reclaim the slow cache: %d entries, %v", len(first), err)
	}
	if err := scan.reclaim(t.Context(), current, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unfinished cache starved another candidate: %v", err)
	}
	if err := scan.reclaim(t.Context(), current, 1); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(slow)
	if err != nil || len(entries) == 0 || len(entries) >= len(first) {
		t.Fatalf("first cache did not resume from its retained scan: %d entries, %v", len(entries), err)
	}
}

func TestRunnerBuildCacheMaintenanceResumesDispatch(t *testing.T) {
	for _, tt := range []struct {
		name           string
		maxBytes       int64
		freeAfter      uint64
		separateVolume bool
		wantEvicted    int64
		wantAdmission  bool
		recent         bool
	}{
		{name: "over budget", maxBytes: 1000, freeAfter: 2500, wantEvicted: 2000, wantAdmission: true},
		{name: "within budget below reserve", maxBytes: 4000, freeAfter: 2500, wantEvicted: 2000, wantAdmission: true},
		{name: "insufficient reclaimable cache", maxBytes: 4000, freeAfter: 700, wantEvicted: 2000},
		{name: "separate workspace filesystem", maxBytes: 4000, separateVolume: true},
		{name: "recent above budget", maxBytes: 1000, recent: true},
		{name: "recent under pressure", maxBytes: 4000, recent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			cache, err := toolcache.NewManaged(t.Context(), root, filepath.Join(root, "runtime.db"))
			if err != nil {
				t.Fatal(err)
			}
			_, release, err := cache.Use(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			other, err := toolcache.NewManaged(t.Context(), root, filepath.Join(root, "other.db"))
			if err != nil {
				t.Fatal(err)
			}
			_, secondRelease, err := other.Use(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer secondRelease()
			if err := os.WriteFile(filepath.Join(root, "README"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "00"), 0o700); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(root, "00", strings.Repeat("a", 64)+"-d")
			if err := os.WriteFile(output, make([]byte, 2000), 0o600); err != nil {
				t.Fatal(err)
			}
			if !tt.recent {
				old := time.Now().Add(-26 * time.Hour)
				if err := os.Chtimes(output, old, old); err != nil {
					t.Fatal(err)
				}
			}
			pin := filepath.Join(t.TempDir(), "active-output")
			if err := os.Link(output, pin); err != nil {
				t.Fatal(err)
			}
			warm := filepath.Join(root, "00", strings.Repeat("d", 64)+"-d")
			if err := os.WriteFile(warm, []byte("warm output"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(warm, time.Now().Add(time.Hour), time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			warmPin := filepath.Join(t.TempDir(), "active-warm-output")
			if err := os.Link(warm, warmPin); err != nil {
				t.Fatal(err)
			}
			candidate := scheduler.ProjectCandidate{ID: "example-project"}
			gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 2}}}, []scheduler.ProjectCandidate{candidate})
			if err != nil {
				t.Fatal(err)
			}
			first, acquired, err := gate.TryAcquire(t.Context(), candidate, scheduler.SlotRequest{State: "Todo"}, time.Now())
			if err != nil || !acquired {
				t.Fatalf("first dispatch: %t %v", acquired, err)
			}
			defer gate.Release(first)
			managed := newRunnerBuildCache(cache, root, nil)
			workspace := root
			if tt.separateVolume {
				workspace = filepath.Join(t.TempDir(), "workspace")
			}
			volume := func(path string) (uint64, uint64, error) {
				if path != root && path != workspace {
					t.Fatalf("observed unrelated filesystem: %s", path)
				}
				if tt.separateVolume {
					if path == root {
						return 2500, 10000, nil
					}
					return 500, 10000, nil
				}
				if _, err := os.Stat(output); err == nil {
					return 500, 10000, nil
				}
				return tt.freeAfter, 10000, nil
			}
			storageConstraint := func() string {
				return runnerStorageConstraintForPaths(globalconfig.Config{WorkspaceRoot: workspace}, toolcache.Paths{Build: root}, volume)
			}
			if got := storageConstraint(); !strings.Contains(got, "reserve") {
				t.Fatalf("low free disk did not constrain capacity: %q", got)
			}
			for _, active := range []int{2, 1, 0} {
				err := managed.trimForVolume(t.Context(), toolcache.Policy{MaxBytes: tt.maxBytes}, time.Now(), volume)
				if active > 0 {
					if err != nil {
						t.Fatalf("maintenance with %d active consumers did not yield: %v", active, err)
					}
					if report := managed.observe(); report == nil || report.Deferred || report.SizeEvictedBytes != 0 {
						t.Fatalf("busy maintenance did not retain pinned output: %#v", report)
					}
					if data, err := os.ReadFile(output); err != nil || len(data) != 2000 {
						t.Fatalf("active cache changed: bytes=%d err=%v", len(data), err)
					}
					if got := storageConstraint(); !strings.Contains(got, "reserve") {
						t.Fatalf("active cache pressure lost its reserve constraint: %q", got)
					}
					if active == 2 {
						if err := release(); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := secondRelease(); err != nil {
							t.Fatal(err)
						}
						if err := os.Remove(pin); err != nil {
							t.Fatal(err)
						}
						if err := os.Remove(warmPin); err != nil {
							t.Fatal(err)
						}
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if report := managed.observe(); report == nil || report.Deferred || report.SizeEvictedBytes != tt.wantEvicted || !tt.recent && report.RetainedBytes > tt.maxBytes {
					t.Fatalf("maintenance result: %+v, want evicted=%d", report, tt.wantEvicted)
				}
				if _, err := os.Stat(output); os.IsNotExist(err) != (tt.wantEvicted != 0) {
					t.Fatalf("cache reclamation: stat=%v, want evicted=%d", err, tt.wantEvicted)
				}
			}
			if got := storageConstraint(); (got == "") != tt.wantAdmission {
				t.Fatalf("admission after reclamation: %q, want available=%v", got, tt.wantAdmission)
			}
			if !tt.wantAdmission {
				return
			}
			_, nextRelease, err := cache.Use(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer nextRelease()
			if data, err := os.ReadFile(warm); err != nil || string(data) != "warm output" {
				t.Fatalf("retained output not reusable: %q %v", data, err)
			}
			slot, acquired, err := gate.TryAcquire(t.Context(), candidate, scheduler.SlotRequest{State: "Todo"}, time.Now())
			if err != nil || !acquired {
				t.Fatalf("second dispatch: %t %v", acquired, err)
			}
			defer gate.Release(slot)
		})
	}
}

func TestProjectCacheNamespaceRespectsDirectoryIdentity(t *testing.T) {
	if !managedProjectCacheSupported {
		t.Skip("managed project caches require Unix ownership checks")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	namespace := filepath.Join(base, ".detent", "project-go-cache")
	directory := filepath.Join(base, "shared")
	alias := filepath.Join(base, "mounted", "paths", "shared")
	for _, path := range []string{directory, alias} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lstat := func(path string) (os.FileInfo, error) {
		if path == alias {
			return os.Lstat(directory)
		}
		return os.Lstat(path)
	}
	for _, tt := range []struct {
		name      string
		paths     toolcache.Paths
		workspace string
		want      string
	}{
		{name: "module alias", paths: toolcache.Paths{Build: filepath.Join(directory, "build"), Modules: alias}, want: namespace},
		{name: "workspace alias", paths: toolcache.Paths{Build: filepath.Join(directory, "build")}, workspace: alias},
		{name: "missing module directory below an alias", paths: toolcache.Paths{Build: filepath.Join(directory, "modules", "build"), Modules: filepath.Join(alias, "modules")}, want: namespace},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := projectCacheNamespace(tt.paths, tt.workspace, nil, lstat)
			if tt.want == "" {
				if err == nil {
					t.Fatalf("accepted namespace %q inside workspace", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("namespace = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

func privateTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRunnerBuildCacheSelection(t *testing.T) {
	for _, tt := range []struct {
		name                                                                  string
		environment, program, persistedProgram, persisted, existing, disabled bool
		moduleAncestor, moduleAlias, moduleEquivalentName                     bool
		linkedBuild, linkedBuildParent, workspaceBuild                        bool
		permissiveNamespace, replaceableParent, stickyParent                  bool
		temporaryBuild, temporaryAlias, temporaryHome                         bool
		aclTarget, aclEntry                                                   string
		rejectACL                                                             bool
	}{
		{name: "Go default"},
		{name: "operator environment", environment: true},
		{name: "operator GOENV", persisted: true},
		{name: "environment overrides GOENV", persisted: true, environment: true},
		{name: "module cache encloses build cache", moduleAncestor: true},
		{name: "module cache aliases build cache ancestor", moduleAncestor: true, moduleAlias: true},
		{name: "module cache uses an equivalent directory spelling", moduleAncestor: true, moduleEquivalentName: true},
		{name: "linked build cache uses its module cache namespace", moduleAncestor: true, linkedBuild: true},
		{name: "linked build cache recognizes an aliased module root", moduleAncestor: true, moduleAlias: true, linkedBuild: true},
		{name: "linked build cache parent resolves to the module root", moduleAncestor: true, linkedBuild: true, linkedBuildParent: true},
		{name: "standalone build cache follows its configured link", linkedBuild: true},
		{name: "build cache under workspace root", workspaceBuild: true},
		{name: "permissive namespace", permissiveNamespace: true},
		{name: "replaceable namespace ancestor", replaceableParent: true},
		{name: "sticky shared ancestor", stickyParent: true},
		{name: "nested temporary cache uses the private home", temporaryBuild: true},
		{name: "aliased temporary root uses the private home", temporaryBuild: true, temporaryAlias: true},
		{name: "temporary cache rejects a temporary home", temporaryBuild: true, temporaryHome: true},
		{name: "namespace ACL permits directory changes", aclTarget: "namespace", aclEntry: "everyone allow add_subdirectory,delete_child", rejectACL: true},
		{name: "ancestor ACL permits child removal", aclTarget: "ancestor", aclEntry: "everyone allow delete_child", rejectACL: true},
		{name: "inheritable ACL grants writes to cache children", aclTarget: "namespace", aclEntry: "everyone allow write,delete,only_inherit,file_inherit,directory_inherit", rejectACL: true},
		{name: "existing project directory ACL permits writes", aclTarget: "project", aclEntry: "everyone allow add_file,delete_child"},
		{name: "existing project directory ACL permits reads", aclTarget: "project", aclEntry: "everyone allow readattr"},
		{name: "existing project directory ACL denies access", aclTarget: "project", aclEntry: "everyone deny list,search"},
		{name: "existing maintenance directory ACL permits writes", aclTarget: "maintenance", aclEntry: "everyone allow add_file,delete_child", rejectACL: true},
		{name: "ancestor read-only ACL", aclTarget: "ancestor", aclEntry: "everyone allow readattr"},
		{name: "ancestor deny ACL", aclTarget: "ancestor", aclEntry: "everyone deny delete"},
		{name: "operator program", program: true},
		{name: "operator GOENV program", persistedProgram: true},
		{name: "leave previous managed directory", existing: true},
		{name: "cache off", disabled: true},
	} {
		if (tt.aclTarget != "" || tt.moduleEquivalentName) && runtime.GOOS != "darwin" {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			telemetry := t.TempDir()
			t.Setenv("TEST_TELEMETRY_DIR", telemetry)
			if err := os.WriteFile(filepath.Join(telemetry, "mode"), []byte("off\n"), 0600); err != nil {
				t.Fatal(err)
			}
			base := privateTempDir(t)
			t.Setenv("HOME", base)
			t.Setenv("USERPROFILE", base)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
			t.Setenv("LocalAppData", filepath.Join(base, "cache"))
			t.Setenv("GOENV", filepath.Join(base, "goenv"))
			t.Setenv("GOCACHE", "")
			t.Setenv("GOCACHEPROG", "")
			t.Setenv("GOTOOLCHAIN", "local")
			var temporaryRoots []string
			if tt.temporaryBuild && managedProjectCacheSupported {
				temporaryRoot := filepath.Join(base, "shared-temp")
				build := filepath.Join(temporaryRoot, "runner", "build")
				if err := os.MkdirAll(build, 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("GOCACHE", build)
				if tt.temporaryHome {
					t.Setenv("HOME", filepath.Join(temporaryRoot, "home"))
				}
				if tt.temporaryAlias {
					alias := filepath.Join(base, "temp-alias")
					if err := os.Symlink(temporaryRoot, alias); err != nil {
						t.Fatal(err)
					}
					temporaryRoot = alias
				}
				temporaryRoots = []string{temporaryRoot}
			}
			if tt.permissiveNamespace || tt.replaceableParent || tt.stickyParent {
				parent := filepath.Join(base, ".detent")
				if err := os.Mkdir(parent, 0o700); err != nil {
					t.Fatal(err)
				}
				build := filepath.Join(parent, "build")
				t.Setenv("GOCACHE", build)
				if managedProjectCacheSupported {
					if tt.permissiveNamespace {
						namespace := filepath.Join(parent, "project-go-cache")
						if err := os.Mkdir(namespace, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.Chmod(namespace, 0o777); err != nil {
							t.Fatal(err)
						}
					} else {
						mode := os.FileMode(0o777)
						if tt.stickyParent {
							mode |= os.ModeSticky
							if err := os.Mkdir(filepath.Join(parent, "project-go-cache"), 0o700); err != nil {
								t.Fatal(err)
							}
						}
						if err := os.Chmod(parent, mode); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			modules := filepath.Join(base, "modules")
			workspaceRoot := filepath.Join(base, "workspaces")
			if tt.workspaceBuild {
				t.Setenv("GOCACHE", filepath.Join(workspaceRoot, "checkout", "build"))
			}
			if tt.moduleAncestor {
				t.Setenv("GOCACHE", filepath.Join(modules, "build"))
			}
			if tt.moduleEquivalentName {
				modules = filepath.Join(base, "cach\u00e9")
				alternate := filepath.Join(base, "cache\u0301")
				if err := os.Mkdir(modules, 0o700); err != nil {
					t.Fatal(err)
				}
				first, err := os.Stat(modules)
				if err != nil {
					t.Fatal(err)
				}
				second, err := os.Stat(alternate)
				if errors.Is(err, os.ErrNotExist) {
					t.Skip("fixture volume distinguishes Unicode normalization forms")
				}
				if err != nil || !os.SameFile(first, second) {
					t.Fatalf("resolve equivalent directory spelling: %v", err)
				}
				t.Setenv("GOCACHE", filepath.Join(alternate, "build"))
			}
			modulePath := modules
			if tt.moduleAlias {
				if err := os.Mkdir(modules, 0o700); err != nil {
					t.Fatal(err)
				}
				modulePath = filepath.Join(base, "module-alias")
				if err := os.Symlink(modules, modulePath); err != nil {
					t.Fatal(err)
				}
			}
			buildLinkTarget := filepath.Join(base, "configured-cache-volume")
			if tt.linkedBuild && managedProjectCacheSupported {
				link := filepath.Join(base, "configured-build-cache")
				if tt.moduleAncestor {
					link = filepath.Join(modules, "build")
				}
				if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(buildLinkTarget, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(buildLinkTarget, link); err != nil {
					t.Fatal(err)
				}
				if tt.linkedBuildParent {
					alias := filepath.Join(base, "configured-cache-parent")
					if err := os.Symlink(filepath.Base(modules), alias); err != nil {
						t.Fatal(err)
					}
					link = filepath.Join(alias, filepath.Base(link))
				}
				t.Setenv("GOCACHE", link)
			}
			t.Setenv("GOMODCACHE", modulePath)
			goEnv := func(args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "go", append([]string{"env"}, args...)...)
				cmd.Dir = base
				output, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("go env: %v\n%s", err, output)
				}
				return strings.TrimSpace(string(output))
			}
			if tt.persisted {
				goEnv("-w", "GOCACHE="+filepath.Join(base, "persisted-cache"))
			}
			if tt.environment {
				t.Setenv("GOCACHE", filepath.Join(base, "environment-cache"))
			}
			if tt.program {
				t.Setenv("GOCACHEPROG", "operator-program")
			}
			if tt.persistedProgram {
				goEnv("-w", "GOCACHEPROG=operator-program")
			}
			if tt.disabled {
				t.Setenv("GOCACHE", "off")
			}
			root := goEnv("GOCACHE")
			userCache, err := os.UserCacheDir()
			if err != nil {
				t.Fatal(err)
			}
			legacy := filepath.Join(userCache, "detent", "go-build")
			if tt.existing {
				if err := os.MkdirAll(legacy, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(legacy, "operator-data"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := BootConfig{Global: globalconfig.Config{WorkspaceRoot: workspaceRoot, Client: globalconfig.HubClient{URL: "https://hub.example.test", IdentityFile: filepath.Join(base, "identity.json")}}}
			hub, err := api.New(api.Config{URL: cfg.Global.Client.URL, TokenSource: func() string { return "fixture" }})
			if err != nil {
				t.Fatal(err)
			}
			project, err := hub.Native("org_example", "prj_first")
			if err != nil {
				t.Fatal(err)
			}
			var cachedOutput string
			if tt.aclTarget != "" {
				namespace := filepath.Join(base, ".detent", "project-go-cache")
				scope := sha256.Sum256([]byte(cfg.Global.Client.URL + "\x00" + project.Scope()))
				cachePath := filepath.Join(namespace, fmt.Sprintf("%x", scope))
				path := map[string]string{"namespace": namespace, "ancestor": filepath.Dir(namespace), "project": cachePath, "maintenance": cachePath + ".maintenance"}[tt.aclTarget]
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
				if tt.aclTarget == "project" {
					cachedOutput = filepath.Join(path, "cached-output")
					if err := os.WriteFile(cachedOutput, []byte("warm output"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.CommandContext(t.Context(), "/bin/chmod", "+a", tt.aclEntry, path)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("set fixture ACL: %v\n%s", err, output)
				}
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
					defer cancel()
					if output, err := exec.CommandContext(ctx, "/bin/chmod", "-N", path).CombinedOutput(); err != nil {
						t.Errorf("clear fixture ACL: %v\n%s", err, output)
					}
				})
			}
			cache, err := resolveRunnerBuildCache(t.Context(), cfg, project, temporaryRoots, func(context.Context) (toolcache.Paths, error) {
				return toolcache.Paths{Build: root, Modules: goEnv("GOMODCACHE"), Program: goEnv("GOCACHEPROG")}, nil
			})
			if !managedProjectCacheSupported || tt.program || tt.persistedProgram || tt.disabled {
				if cache != nil || !errors.Is(err, errNativeBuildCache) {
					t.Fatalf("operator cache bypass: cache=%+v err=%v", cache, err)
				}
				return
			}
			if tt.permissiveNamespace || tt.replaceableParent || tt.rejectACL || tt.workspaceBuild || tt.temporaryHome {
				if cache != nil || err == nil {
					t.Fatalf("runner accepted an unsafe cache namespace: managed=%t err=%v", cache != nil, err)
				}
				return
			}
			if cachedOutput != "" {
				if err != nil {
					t.Fatalf("reopen project cache: %v", err)
				}
				aclListing, err := exec.CommandContext(t.Context(), "/bin/ls", "-lde", filepath.Dir(cachedOutput)).CombinedOutput()
				if err != nil || strings.Count(string(aclListing), "\n") != 1 {
					t.Fatalf("reopened cache still has an ACL or could not be listed: %s %v", aclListing, err)
				}
				if data, err := os.ReadFile(cachedOutput); err != nil || string(data) != "warm output" {
					t.Fatalf("reopened cache output = %q, %v", data, err)
				}
			}
			wantNamespace := filepath.Join(base, ".detent", "project-go-cache")
			if err != nil || cache == nil || filepath.Dir(cache.root) != wantNamespace {
				t.Fatalf("cache=%+v err=%v, want project directory under %s", cache, err, wantNamespace)
			}
			environment := toolcache.ManagedEnvironment(cache.current().WithContext(t.Context()))
			if environment["GOCACHE"] != cache.root || !strings.Contains(environment["GOCACHEPROG"], toolcache.ProgramArgument) {
				t.Fatalf("worker cache environment = %v", environment)
			}
			secondProject, err := hub.Native("org_example", "prj_second")
			if err != nil {
				t.Fatal(err)
			}
			secondCache, err := resolveRunnerBuildCache(t.Context(), cfg, secondProject, temporaryRoots, func(context.Context) (toolcache.Paths, error) {
				return toolcache.Paths{Build: root, Modules: modulePath}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			secondEnvironment := toolcache.ManagedEnvironment(secondCache.current().WithContext(t.Context()))
			if secondEnvironment["GOCACHE"] == environment["GOCACHE"] {
				t.Fatal("distinct Hub projects share a writable Go build cache")
			}
			if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
				for _, variables := range []map[string]string{environment, secondEnvironment} {
					if modules := variables["GOMODCACHE"]; filepath.Dir(modules) != variables["GOCACHE"] || modules == modulePath {
						t.Fatalf("Go module cache escaped its project build cache: %q", modules)
					}
				}
			}
			entryName := filepath.Join("00", strings.Repeat("a", 64)+"-d")
			secondEntry := filepath.Join(secondEnvironment["GOCACHE"], entryName)
			if err := os.MkdirAll(filepath.Dir(secondEntry), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(secondEntry, []byte("other project output"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-26 * time.Hour)
			if err := os.Chtimes(secondEntry, old, old); err != nil {
				t.Fatal(err)
			}
			for _, identity := range []string{"identity.json", "second.json", "replacement.json"} {
				t.Run(identity, func(t *testing.T) {
					cfg.Global.Client.IdentityFile = filepath.Join(base, identity)
					participant, err := resolveRunnerBuildCache(t.Context(), cfg, project, temporaryRoots, func(context.Context) (toolcache.Paths, error) {
						return toolcache.Paths{Build: root, Modules: modulePath}, nil
					})
					if err != nil || participant == nil || participant.root != cache.root {
						t.Fatalf("runner identity could not share cache: cache=%+v err=%v", participant, err)
					}
					environment := toolcache.ManagedEnvironment(participant.current().WithContext(t.Context()))
					if environment["GOCACHE"] != cache.root || !strings.Contains(environment["GOCACHEPROG"], toolcache.ProgramArgument) {
						t.Fatalf("participant cache program missing: %v", environment)
					}
					entry := filepath.Join(environment["GOCACHE"], entryName)
					if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(entry, make([]byte, 2048), 0600); err != nil {
						t.Fatal(err)
					}
					now := time.Now()
					old := now.Add(-26 * time.Hour)
					if err := os.Chtimes(entry, old, old); err != nil {
						t.Fatal(err)
					}
					if err := participant.trimForVolume(t.Context(), toolcache.Policy{MaxBytes: 1024}, now, func(string) (uint64, uint64, error) { return 5000, 10000, nil }); err != nil {
						t.Fatal(err)
					}
					if report := participant.observe(); report == nil || report.SizeEvictedBytes != 2048 || report.RetainedBytes > 1024 {
						t.Fatalf("participant maintenance = %+v", report)
					}
				})
			}
			if data, err := os.ReadFile(secondEntry); err != nil || string(data) != "other project output" {
				t.Fatalf("maintenance changed the other project's cache entry: %q %v", data, err)
			}
			if tt.existing {
				if data, err := os.ReadFile(filepath.Join(legacy, "operator-data")); err != nil || string(data) != "keep" {
					t.Fatalf("previous cache changed: %q %v", data, err)
				}
			} else if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("previous managed cache created: %v", err)
			}
		})
	}
}

func TestRunnerBuildCacheRecoversAfterStartupRefusal(t *testing.T) {
	if !managedProjectCacheSupported {
		t.Skip("managed project caches require Unix ownership checks")
	}
	for _, tc := range []struct {
		name               string
		activeCurrentLease bool
		activeCurrentRun   bool
	}{
		{name: "idle runner recovers after prior providers stop"},
		{name: "busy runner recovers while holding its own native lease and attempt", activeCurrentLease: true, activeCurrentRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			nativeRoot := filepath.Join(base, "native-go-build")
			if err := os.MkdirAll(filepath.Join(nativeRoot, "00"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nativeRoot, "README"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			nativeEntry := filepath.Join(nativeRoot, "00", strings.Repeat("b", 64)+"-d")
			if err := os.WriteFile(nativeEntry, make([]byte, 2048), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-26 * time.Hour)
			if err := os.Chtimes(nativeEntry, old, old); err != nil {
				t.Fatal(err)
			}

			namespace := filepath.Join(base, "project-go-cache")
			inactiveRoot := filepath.Join(namespace, strings.Repeat("1", 64))
			if _, err := toolcache.NewManaged(t.Context(), inactiveRoot, filepath.Join(base, "identity")); err != nil {
				t.Fatal(err)
			}
			inactiveEntry := filepath.Join(inactiveRoot, "00", strings.Repeat("c", 64)+"-d")
			if err := os.MkdirAll(filepath.Dir(inactiveEntry), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inactiveEntry, make([]byte, 2048), 0o600); err != nil {
				t.Fatal(err)
			}

			projectOneRoot := filepath.Join(namespace, strings.Repeat("2", 64))
			projectTwoRoot := filepath.Join(namespace, strings.Repeat("3", 64))

			priorStopped := false
			verifyCalls := 0
			var seenOwnership cacheStartupOwnership
			verifier := &cacheStartupVerifier{
				verify: func(_ context.Context, ownership cacheStartupOwnership, _ *cacheStartupProgress, _ int) error {
					verifyCalls++
					seenOwnership = ownership
					if !priorStopped {
						return errors.New("prior cache rollout providers are still active or unverified")
					}
					if tc.activeCurrentLease {
						if _, ok := ownership.leases["lease_current"]; !ok {
							return errors.New("missing current runner lease ownership")
						}
					}
					if tc.activeCurrentRun {
						if _, ok := ownership.attempts["attempt_current"]; !ok {
							return errors.New("missing current runner attempt ownership")
						}
					}
					return nil
				},
				leases: func() map[tracker.LeaseID]struct{} {
					if !tc.activeCurrentLease {
						return nil
					}
					return map[tracker.LeaseID]struct{}{"lease_current": {}}
				},
			}

			if verifier.tryVerify(t.Context(), true) {
				t.Fatal("initial startup verification unexpectedly succeeded")
			}
			if verifier.verified.Load() {
				t.Fatal("verifier latched verified after initial failure")
			}

			var scan inactiveBuildCaches
			t.Cleanup(func() { _ = scan.close() })

			makeProjectCache := func(root string) *runnerBuildCache {
				return &runnerBuildCache{
					inactive:          &scan,
					inactiveNamespace: func() (string, error) { return namespace, nil },
					startup:           verifier,
					resolveNative:     func(context.Context) (toolcache.Paths, error) { return toolcache.Paths{Build: nativeRoot}, nil },
					activate: func(ctx context.Context) (*toolcache.Managed, string, error) {
						if !verifier.tryVerify(ctx, false) {
							return nil, "", errNativeBuildCache
						}
						managed, err := toolcache.NewManaged(ctx, root, filepath.Join(base, "identity"))
						if err != nil {
							return nil, "", err
						}
						return managed, root, nil
					},
				}
			}

			projectOne := makeProjectCache(projectOneRoot)
			projectTwo := makeProjectCache(projectTwoRoot)

			releaseAttempt := func() {}
			if tc.activeCurrentRun {
				releaseAttempt = projectOne.trackAttempt("attempt_current")
			}
			defer releaseAttempt()

			volume := func(string) (uint64, uint64, error) {
				if _, err := os.Stat(inactiveEntry); errors.Is(err, os.ErrNotExist) {
					return 3000, 10000, nil
				}
				return 500, 10000, nil
			}
			if err := projectOne.trimForVolume(t.Context(), toolcache.Policy{MaxBytes: 4000}, time.Now(), volume); err != nil {
				t.Fatalf("native fallback trim failed: %v", err)
			}
			if projectOne.current() != nil {
				t.Fatal("managed cache activated before prior providers stopped")
			}
			if _, err := os.Stat(nativeEntry); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("native fallback did not evict under disk pressure: %v", err)
			}
			if _, err := os.Stat(inactiveEntry); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("native fallback did not reclaim inactive managed cache under disk pressure: %v", err)
			}
			if report := projectOne.observe(); report == nil || report.SizeEvictedBytes != 2048 {
				t.Fatalf("native fallback report = %+v, want 2048 evicted", report)
			}

			priorStopped = true
			if err := projectOne.trimForVolume(t.Context(), toolcache.Policy{MaxBytes: 4000}, time.Now(), func(string) (uint64, uint64, error) { return 5000, 10000, nil }); err != nil {
				t.Fatalf("recovery trim failed: %v", err)
			}
			if projectOne.current() == nil {
				t.Fatal("project one did not activate managed cache after prior providers stopped")
			}
			if projectOne.root != projectOneRoot {
				t.Fatalf("project one root = %q, want %q", projectOne.root, projectOneRoot)
			}
			if !verifier.verified.Load() {
				t.Fatal("verifier did not latch verified after recovery")
			}
			callsAfterFirstRecovery := verifyCalls
			if tc.activeCurrentLease {
				if _, ok := seenOwnership.leases["lease_current"]; !ok {
					t.Fatalf("ownership leases = %v, want lease_current", seenOwnership.leases)
				}
			}
			if tc.activeCurrentRun {
				if _, ok := seenOwnership.attempts["attempt_current"]; !ok {
					t.Fatalf("ownership attempts = %v, want attempt_current", seenOwnership.attempts)
				}
			}

			if err := projectTwo.trimForVolume(t.Context(), toolcache.Policy{MaxBytes: 4000}, time.Now(), func(string) (uint64, uint64, error) { return 5000, 10000, nil }); err != nil {
				t.Fatalf("project two recovery trim failed: %v", err)
			}
			if projectTwo.current() == nil {
				t.Fatal("project two did not activate managed cache after verifier latched")
			}
			if verifyCalls != callsAfterFirstRecovery {
				t.Fatalf("verify called %d times after latch, want %d", verifyCalls, callsAfterFirstRecovery)
			}
		})
	}
}

func TestCacheStartupVerificationResumesAcrossBoundedTicks(t *testing.T) {
	t.Parallel()
	pages := map[string]runnerauth.AttemptWorkerPage{
		"": {
			Workers: []runnerauth.AttemptWorker{
				{AttemptID: "attempt_1"},
				{AttemptID: "attempt_2"},
				{AttemptID: "attempt_3"},
			},
			PendingTerminations: []runnerauth.AttemptTermination{
				{AttemptID: "attempt_4"},
			},
			Next: "page_2",
		},
		"page_2": {
			Workers: []runnerauth.AttemptWorker{
				{AttemptID: "attempt_5"},
				{AttemptID: "attempt_6"},
			},
		},
	}

	var providerChecks []string
	var maxCallsPerTick int
	verifier := &cacheStartupVerifier{
		budget: 3,
		verify: func(ctx context.Context, ownership cacheStartupOwnership, progress *cacheStartupProgress, budget int) error {
			remaining := budget
			callsThisTick := 0
			inventory := func(_ context.Context, after string) (runnerauth.AttemptWorkerPage, error) {
				callsThisTick++
				return pages[after], nil
			}
			providersStopped := func(_ context.Context, attempt string) (bool, error) {
				callsThisTick++
				providerChecks = append(providerChecks, attempt)
				return true, nil
			}
			err := verifyCacheWorkersBounded(ctx, inventory, providersStopped, func(tracker.NativeAttemptWorker) error { return nil }, ownership.attempts, progress, &remaining)
			if callsThisTick > maxCallsPerTick {
				maxCallsPerTick = callsThisTick
			}
			return err
		},
	}

	ticks := 0
	for !verifier.tryVerify(t.Context(), ticks == 0) {
		ticks++
		if ticks > 10 {
			t.Fatalf("bounded startup verification did not converge after %d ticks", ticks)
		}
	}
	ticks++

	if ticks < 3 {
		t.Fatalf("expected multi-tick bounded progress, completed in %d ticks", ticks)
	}
	if maxCallsPerTick > 3 {
		t.Fatalf("tick exceeded RPC budget: max=%d want<=3", maxCallsPerTick)
	}
	wantChecks := []string{"attempt_1", "attempt_2", "attempt_3", "attempt_4", "attempt_5", "attempt_6"}
	if len(providerChecks) != len(wantChecks) {
		t.Fatalf("provider checks = %v, want %v", providerChecks, wantChecks)
	}
	for i, want := range wantChecks {
		if providerChecks[i] != want {
			t.Fatalf("provider check[%d] = %q, want %q (all=%v)", i, providerChecks[i], want, providerChecks)
		}
	}
	if !verifier.verified.Load() {
		t.Fatal("verifier did not latch verified after completing bounded ticks")
	}
	if len(verifier.progress.verifiedIDs) != 0 || verifier.progress.after != "" {
		t.Fatalf("progress not reset after completion: %+v", verifier.progress)
	}
}

func TestRunnerBuildCacheActivationDoesNotHoldLocksDuringNetwork(t *testing.T) {
	if !managedProjectCacheSupported {
		t.Skip("managed project caches require Unix ownership checks")
	}
	base := t.TempDir()
	nativeRoot := filepath.Join(base, "native-go-build")
	if err := os.MkdirAll(nativeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nativeRoot, "README"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	managedRoot := filepath.Join(base, "project-go-cache", strings.Repeat("4", 64))

	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	verifier := &cacheStartupVerifier{
		verify: func(_ context.Context, _ cacheStartupOwnership, _ *cacheStartupProgress, _ int) error {
			close(entered)
			<-release
			return nil
		},
	}

	cache := &runnerBuildCache{
		startup:       verifier,
		resolveNative: func(context.Context) (toolcache.Paths, error) { return toolcache.Paths{Build: nativeRoot}, nil },
		activate: func(ctx context.Context) (*toolcache.Managed, string, error) {
			if !verifier.tryVerify(ctx, false) {
				return nil, "", errNativeBuildCache
			}
			managed, err := toolcache.NewManaged(ctx, managedRoot, filepath.Join(base, "identity"))
			if err != nil {
				return nil, "", err
			}
			return managed, managedRoot, nil
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- cache.trimForVolume(t.Context(), toolcache.Policy{MaxBytes: 4000}, time.Now(), func(string) (uint64, uint64, error) { return 5000, 10000, nil })
	}()

	<-entered

	if verifier.tryVerify(t.Context(), false) {
		t.Fatal("concurrent tryVerify succeeded while another verification was in flight")
	}
	if !cache.mu.TryLock() {
		t.Fatal("cache.mu was held while activation network verification was in flight")
	}
	cache.mu.Unlock()

	if err := cache.trimForVolume(t.Context(), toolcache.Policy{MaxBytes: 4000}, time.Now(), func(string) (uint64, uint64, error) { return 5000, 10000, nil }); err != nil {
		t.Fatalf("concurrent native maintenance blocked or failed while activation was in flight: %v", err)
	}
	if cache.observe() == nil {
		t.Fatal("concurrent native maintenance did not run while activation was in flight")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("activation trim failed: %v", err)
	}
	if cache.current() == nil {
		t.Fatal("managed cache did not activate after verification unblocked")
	}
}
