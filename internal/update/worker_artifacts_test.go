package update

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/instancelock"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type workerReleaseFixture struct {
	mu sync.Mutex
	staticReleaseClient
	listErr        error
	downloadsByURL map[string]int
	list           func()
}

func TestWorkerArtifactsRoutineUpdatePaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"startup", "authenticated startup", "startup critical", "startup incompatible", "automatic", "explicit", "enrolled", "enrolled advanced target", "pending", "download failure", "protocol incompatible", "critical", "windows"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			artifacts, fixture, publish := workerArtifactFixture(t)
			if path == "windows" {
				artifacts.service.cfg.GOOS = "windows"
			}
			publish("1.0.0")
			active, err := artifacts.Acquire(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := active.Release(); err != nil {
					t.Error(err)
				}
			})
			published := publish("1.0.1")
			if path == "authenticated startup" {
				clientConfig := GitHubClientConfig{HTTPClient: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					recorder := httptest.NewRecorder()
					if request.URL.Host == "api.github.com" {
						if request.Header.Get("Authorization") != "Bearer configured-token" {
							recorder.WriteHeader(http.StatusForbidden)
						} else if err := json.NewEncoder(recorder).Encode(fixture.releases); err != nil {
							return nil, err
						}
					} else {
						data, err := fixture.Download(request.Context(), request.URL.String())
						if err != nil {
							return nil, err
						}
						if _, err := recorder.Write(data); err != nil {
							return nil, err
						}
					}
					return recorder.Result(), nil
				})}}
				artifacts.service.cfg.Client = NewGitHubClient(clientConfig)
				if _, err := artifacts.PrepareLaunch(t.Context(), nil, nil); err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
					t.Fatalf("anonymous discovery = %v, want 403 Forbidden", err)
				}
				clientConfig.Token = "configured-token"
				artifacts.service.cfg.Client = NewGitHubClient(clientConfig)
			}
			updater := &schedulerUpdaterStub{checkStatus: Status{UpdateAvailable: true, LatestVersion: "1.0.1", InstallSource: InstallSourceRelease}, applyStatus: Status{Action: ActionUpdated, LatestVersion: "1.0.1", LatestCommit: testUpdatedCommit, Binary: "verified-controller", BinarySHA256: strings.Repeat("c", 64), VerifiedRelease: true}}
			var drains, restarts int
			preflight := BinaryPreflight(nil)
			if path == "download failure" {
				delete(fixture.downloads, published.Assets[0].BrowserDownloadURL)
			}
			if path == "protocol incompatible" || path == "startup incompatible" {
				preflight = func(context.Context, string) error { return ErrWorkerProtocolIncompatible }
			}
			if path == "critical" || path == "startup critical" {
				fixture.releases[len(fixture.releases)-1].Body = "[detent-critical]"
			}
			now := time.Now().UTC()
			scheduler, err := NewScheduler(SchedulerConfig{WorkerArtifacts: artifacts, WorkerPreflight: preflight, Now: func() time.Time { return now },
				Updater: updater, Enabled: path != "enrolled" && path != "enrolled advanced target", AutoApplyEnabled: true, CheckInterval: time.Hour,
				StatePath: filepath.Join(t.TempDir(), "update.json"), RunningBuild: runnerauth.BuildEvidence{Version: "1.0.0", Commit: testPreviousCommit, Source: "release", SHA256: strings.Repeat("a", 64), OS: "linux", Architecture: "amd64", ObservedAt: now},
				ReserveIdle:    func(context.Context) (func(), bool) { return nil, false },
				ReserveDrain:   func(context.Context) (func(), error) { drains++; return func() {}, nil },
				RequestRestart: func(string) bool { restarts++; return true },
			})
			if err != nil {
				t.Fatal(err)
			}
			switch path {
			case "startup", "authenticated startup", "startup critical", "startup incompatible":
				err = scheduler.PrepareWorkers(t.Context())
			case "automatic":
				_, err = scheduler.CheckNow(t.Context())
			case "pending":
				scheduler.updateStatus(func(status *AutoStatus) { status.State, status.AvailableVersion = "pending_idle", "1.0.1" })
				_, err = scheduler.ApplyPending(t.Context())
			case "enrolled", "enrolled advanced target":
				observed := scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil)
				request := &runnerauth.UpdateRequest{ID: "update-1", Service: "detent", Release: true, FollowHub: true, Version: "1.0.1", ExpectedBuildRevision: observed.Revision, RequestedAt: time.Now().UTC()}
				if path == "enrolled advanced target" {
					publish("1.0.2")
					observed = scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), request)
					if observed == nil || observed.Validate() != nil || observed.Receipt == nil || observed.Receipt.Status != "refused" || observed.Receipt.Applied != nil {
						t.Fatalf("stale target installed an unauthorized release: %+v", observed)
					}
					resumed, err := NewScheduler(scheduler.cfg)
					if err != nil {
						t.Fatal(err)
					}
					after := resumed.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil)
					if !after.Supported || after.Validate() != nil || after.Receipt == nil || after.Receipt.Status != "refused" || after.Receipt.Request != *request {
						t.Fatalf("stale target refusal did not survive restart: %+v", after)
					}
					break
				}
				observed = scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), request)
				if observed.Receipt == nil || observed.Receipt.Status != "restart_requested" || !observed.Receipt.ExecutionArtifact || observed.Running.Version != "1.0.0" || observed.Receipt.Applied == nil || !observed.Receipt.Applied.VerifiedRelease || observed.Receipt.FailureReason != "" || observed.Receipt.Applied.Version != "1.0.1" || observed.Receipt.Applied.SHA256 != updater.applyStatus.BinarySHA256 {
					t.Fatalf("untruthful mixed-version update receipt: %+v", observed)
				}
				resumed, resumeErr := NewScheduler(scheduler.cfg)
				if resumeErr != nil {
					t.Fatal(resumeErr)
				}
				if receipt := resumed.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil).Receipt; receipt == nil || !receipt.ExecutionReady() {
					t.Fatalf("execution preparation required controller restart after reload: %+v", receipt)
				}
				publish("1.0.2")
				now = now.Add(time.Hour)
				updater.checkStatus.LatestVersion = "1.0.2"
				updater.applyStatus.LatestVersion = "1.0.2"
				if _, err := scheduler.CheckNow(t.Context()); err != nil {
					t.Fatal(err)
				}
				observed = scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil)
				if observed.AvailableVersion != "1.0.2" || observed.Discovery != "available" {
					t.Fatalf("later release discovery stalled: %+v", observed)
				}
				request.FollowHub = false
				request.ID, request.Version, request.ExpectedBuildRevision = "update-2", "1.0.2", observed.Revision
				observed = scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), request)
				if observed.Receipt == nil || observed.Receipt.Status != "restart_requested" || !observed.Receipt.ExecutionArtifact || observed.Receipt.Applied == nil || !observed.Receipt.Applied.VerifiedRelease || observed.Receipt.FailureReason != "" || observed.Receipt.Applied.Version != "1.0.2" || observed.Running.Version != "1.0.0" || observed.Validate() != nil {
					t.Fatalf("consecutive execution preparation failed: %+v", observed)
				}
			default:
				_, err = scheduler.ApplyRelease(t.Context(), true)
			}
			wantControllerInstalls := 1
			wantState := "restart_requested"
			wantRestarts := 1
			switch path {
			case "startup", "authenticated startup":
				wantControllerInstalls, wantState = 0, "scheduled"
				wantRestarts = 0
			case "enrolled advanced target":
				wantControllerInstalls, wantState = 0, "failed"
				wantRestarts = 0
			case "enrolled":
				wantControllerInstalls = 2
				wantRestarts = 2
			}
			if path == "download failure" {
				if err == nil || drains != 0 || restarts != 0 {
					t.Fatalf("artifact failure drained or appeared successful: %v, drains=%d restarts=%d", err, drains, restarts)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if path == "protocol incompatible" || path == "critical" || path == "startup critical" || path == "startup incompatible" {
				if drains != 1 || restarts != 1 || updater.applyCalls != 1 {
					t.Fatalf("exceptional update did not use existing replacement: drains=%d restarts=%d applies=%d", drains, restarts, updater.applyCalls)
				}
			} else if drains != 0 || restarts != wantRestarts || updater.applyCalls != wantControllerInstalls || scheduler.Status().State != wantState {
				t.Fatalf("routine controller adoption: drains=%d restarts=%d want %d applies=%d want %d state=%q want %q", drains, restarts, wantRestarts, updater.applyCalls, wantControllerInstalls, scheduler.Status().State, wantState)
			}
			if path == "critical" || path == "protocol incompatible" || path == "startup critical" || path == "startup incompatible" {
				fixture.listErr = errors.New("discovery unavailable")
				if _, err := artifacts.Acquire(t.Context(), nil); err == nil {
					t.Fatal("discovery unexpectedly succeeded")
				}
				if _, err := artifacts.AcquireLaunch(t.Context(), nil, nil); err == nil {
					t.Fatal("known exceptional update allowed new launch")
				}
			} else if path != "download failure" {
				launch, err := artifacts.AcquireLaunch(t.Context(), nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				wantVersion := "1.0.1"
				if path == "enrolled advanced target" {
					wantVersion = "1.0.0"
				}
				if launch.Status.LatestVersion != wantVersion && path != "enrolled" {
					t.Fatal("prepared selection lost")
				}
				if err := launch.Release(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(active.Status.Binary); err != nil {
				t.Fatalf("update removed active worker artifact: %v", err)
			}
		})
	}
}

func TestSchedulerRestartsControllerBehindAppliedRelease(t *testing.T) {
	t.Parallel()
	type heartbeat struct {
		advance time.Duration
		idle    bool
		accept  bool
	}
	for _, test := range []struct {
		name         string
		applyErr     error
		heartbeats   []heartbeat
		wantRestarts []string
		restore      bool
		wantState    string
		wantReserved int
	}{
		{name: "busy controller requests adoption on next tick", heartbeats: []heartbeat{{advance: time.Minute, accept: true}, {advance: time.Minute, accept: true}}, wantRestarts: []string{"verified-controller"}, wantState: "restart_requested"},
		{name: "idle controller restarts into installed binary", heartbeats: []heartbeat{{advance: time.Minute}, {advance: time.Minute, idle: true, accept: true}, {advance: time.Minute, idle: true, accept: true}}, wantRestarts: []string{"verified-controller", "verified-controller"}, wantState: "restart_requested"},
		{name: "old launcher recovers applied release at startup", restore: true, heartbeats: []heartbeat{{accept: true}, {idle: true, accept: true}}, wantRestarts: []string{"verified-controller"}, wantState: "restart_requested"},
		{name: "declined idle restart retries", heartbeats: []heartbeat{{idle: true}, {idle: true, accept: true}}, wantRestarts: []string{"verified-controller", "verified-controller"}, wantState: "restart_requested"},
		{name: "controller install refused never restarts", applyErr: ErrRefused, heartbeats: []heartbeat{{idle: true, accept: true}, {advance: 7 * time.Hour, accept: true}}, wantState: "applied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			artifacts, _, publish := workerArtifactFixture(t)
			publish("1.0.0")
			publish("1.0.1")
			updater := &schedulerUpdaterStub{checkStatus: Status{UpdateAvailable: true, LatestVersion: "1.0.1", InstallSource: InstallSourceRelease}, applyErr: test.applyErr,
				applyStatus: Status{Action: ActionUpdated, LatestVersion: "1.0.1", LatestCommit: testUpdatedCommit, Binary: "verified-controller", BinarySHA256: strings.Repeat("c", 64), VerifiedRelease: true}}
			if test.applyErr != nil {
				updater.applyStatus = Status{Action: ActionRefused}
			}
			now := time.Now().UTC()
			current := heartbeat{}
			var restarts []string
			reserved := 0
			scheduler, err := NewScheduler(SchedulerConfig{WorkerArtifacts: artifacts, Now: func() time.Time { return now }, Updater: updater, AutoApplyEnabled: true, CheckInterval: time.Hour, MaxDeferral: 6 * time.Hour,
				StatePath: filepath.Join(t.TempDir(), "update.json"), RunningBuild: runnerauth.BuildEvidence{Version: "1.0.0", Commit: testPreviousCommit, Source: "release", SHA256: strings.Repeat("a", 64), OS: "linux", Architecture: "amd64", ObservedAt: now},
				ReserveIdle: func(context.Context) (func(), bool) {
					reserved++
					return func() { reserved-- }, current.idle
				},
				ReserveDrain: func(context.Context) (func(), error) { return nil, errors.New("routine update must not drain") },
				RequestRestart: func(binary string) bool {
					restarts = append(restarts, binary)
					return current.accept
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			observed := scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil)
			request := &runnerauth.UpdateRequest{ID: "update-1", Service: "detent", Release: true, FollowHub: true, Version: "1.0.1", ExpectedBuildRevision: observed.Revision, RequestedAt: now}
			observed = scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), request)
			if observed.Receipt == nil || observed.Receipt.Applied == nil || !observed.Receipt.Applied.VerifiedRelease || !observed.Receipt.ExecutionArtifact {
				t.Fatalf("routine update lost execution readiness: %+v restarts=%v", observed.Receipt, restarts)
			}
			if reserved != 0 || test.applyErr == nil && !slices.Equal(restarts, []string{"verified-controller"}) || test.applyErr != nil && len(restarts) != 0 {
				t.Fatalf("initial controller adoption request = %v reserved = %d", restarts, reserved)
			}
			restarts = nil
			wantInstalls := 1
			if test.restore {
				scheduler, err = NewScheduler(scheduler.cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err := scheduler.PrepareWorkers(t.Context()); err != nil {
					t.Fatal(err)
				}
				wantInstalls++
			}
			for _, beat := range test.heartbeats {
				current = beat
				now = now.Add(beat.advance)
				scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil)
			}
			if !slices.Equal(restarts, test.wantRestarts) || scheduler.Status().State != test.wantState {
				t.Fatalf("restarts = %v state = %q, want %v %q", restarts, scheduler.Status().State, test.wantRestarts, test.wantState)
			}
			if updater.applyCalls != wantInstalls {
				t.Fatalf("controller binary installs = %d, want %d", updater.applyCalls, wantInstalls)
			}
			if reserved != test.wantReserved {
				t.Fatalf("held idle reservations = %d, want %d", reserved, test.wantReserved)
			}
		})
	}
}

func (f *workerReleaseFixture) ListReleases(ctx context.Context) ([]Release, error) {
	f.mu.Lock()
	releases := append([]Release(nil), f.releases...)
	list := f.list
	listErr := f.listErr
	f.mu.Unlock()
	if list != nil {
		list()
	}
	return releases, listErr
}

func (f *workerReleaseFixture) Download(ctx context.Context, url string) ([]byte, error) {
	f.mu.Lock()
	f.downloadsByURL[url]++
	data, err := f.staticReleaseClient.Download(ctx, url)
	f.mu.Unlock()
	return data, err
}

func workerArtifactFixture(t *testing.T) (*WorkerArtifacts, *workerReleaseFixture, func(string) Release) {
	t.Helper()
	return workerArtifactFixtureWithPayload(t, func(version string) string {
		return "version: v" + version + "\ncommit: " + testUpdatedCommit + "\n"
	})
}

func runnableWorkerArtifactFixture(t *testing.T) (*WorkerArtifacts, *workerReleaseFixture, func(string) Release) {
	t.Helper()
	return workerArtifactFixtureWithPayload(t, workerArtifactFixturePayload)
}

func workerArtifactFixtureWithPayload(t *testing.T, payload func(string) string) (*WorkerArtifacts, *workerReleaseFixture, func(string) Release) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	keyID := []byte("12345678")
	publicKey := testMinisignPublicKey(public, keyID)
	f := &workerReleaseFixture{staticReleaseClient: staticReleaseClient{downloads: make(map[string][]byte)}, downloadsByURL: make(map[string]int)}
	service := NewService(Config{CurrentVersion: "1.0.0", GOOS: "linux", GOARCH: "amd64", Client: f,
		ChecksumSignatureVerifier: func(_ context.Context, message, signature []byte) error {
			return VerifyMinisignSignature(publicKey, message, signature)
		},
		BinaryVerifier: func(_ context.Context, path string) (string, error) {
			data, err := os.ReadFile(path)
			return string(data), err
		},
	})
	a, err := NewWorkerArtifacts(service, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	publish := func(version string) Release {
		platform := a.service.cfg.GOOS
		archiveName := "detent_" + version + "_" + platform + "_amd64.tar.gz"
		if platform == "windows" {
			archiveName = "detent_" + version + "_windows_amd64.zip"
		}
		checksumName := "detent_" + version + "_checksums.txt"
		root := "https://releases.example.test/" + version + "/"
		content := payload(version)
		archive := detentUpdateArchive(t, content)
		if platform == "windows" {
			archive = detentWindowsUpdateArchive(t, content)
		}
		manifest := testReleaseProvenance(t, "v"+version, testUpdatedCommit)
		checksums := fmt.Appendf(nil, "%x  %s\n%x  %s\n", sha256.Sum256(archive), archiveName, sha256.Sum256(manifest), provenanceAssetName)
		f.mu.Lock()
		f.downloads[root+archiveName] = archive
		f.downloads[root+provenanceAssetName] = manifest
		f.downloads[root+checksumName] = checksums
		f.downloads[root+checksumName+".minisig"] = testMinisignSignature(t, private, keyID, checksums, "worker release")
		release := Release{TagName: "v" + version, Assets: []Asset{
			{Name: archiveName, BrowserDownloadURL: root + archiveName},
			{Name: checksumName, BrowserDownloadURL: root + checksumName},
			{Name: checksumName + ".minisig", BrowserDownloadURL: root + checksumName + ".minisig"},
			{Name: provenanceAssetName, BrowserDownloadURL: root + provenanceAssetName},
		}}
		f.releases = append(f.releases, release)
		f.mu.Unlock()
		return release
	}
	return a, f, publish
}

func workerArtifactFixturePayload(version string) string {
	return "#!/bin/sh\ncat <<'EOF'\nversion: v" + version + "\ncommit: " + testUpdatedCommit + "\nEOF\n"
}

func stagingLockPathForEntry(t *testing.T, root, stagingPath string) string {
	t.Helper()
	info, err := os.Lstat(stagingPath)
	if err != nil {
		t.Fatalf("Lstat(%s) error = %v", stagingPath, err)
	}
	_, installID, genID, _, ok := parseStagingEntry(filepath.Base(stagingPath), info.Mode().Type())
	if !ok {
		t.Fatalf("staging path %s does not carry installation and generation binding", stagingPath)
	}
	return stagingLockPath(root, installID, genID)
}

func TestWorkerArtifactsSelectionAndRetention(t *testing.T) {
	t.Parallel()
	a, f, publish := workerArtifactFixture(t)
	if _, err := a.AcquireLaunch(t.Context(), nil, nil); err == nil {
		t.Fatal("cold launch accepted an unprepared artifact")
	}
	first := publish("1.0.0")
	a1, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	oldArchive := a.latestArchive
	oldBytes, err := os.ReadFile(a1.Status.Binary)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if a1.Status.Binary != a2.Status.Binary || f.downloadsByURL[first.Assets[0].BrowserDownloadURL] != 1 {
		t.Fatal("matching verified artifact was not reused")
	}
	publish("1.0.1")
	b, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	intermediateArchive := a.latestArchive
	publish("1.0.2")
	c, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status.LatestVersion != "1.0.1" || c.Status.LatestVersion != "1.0.2" || !c.Status.VerifiedRelease || c.Status.LatestCommit != testUpdatedCommit || c.Status.BinarySHA256 == "" {
		t.Fatalf("new worker selection did not advance independently of controller: %+v, %+v", b.Status, c.Status)
	}
	if err := b.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.Status.Binary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired worker artifact remains: %v", err)
	}
	if _, err := os.Stat(intermediateArchive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired archive remains: %v", err)
	}
	pinned, err := a1.Retain()
	if err != nil {
		t.Fatal(err)
	}
	if err := a1.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := a1.Retain(); err == nil {
		t.Fatal("released handle could acquire a new artifact owner")
	}
	if current, err := os.ReadFile(a1.Status.Binary); err != nil || string(current) != string(oldBytes) {
		t.Fatalf("live old worker artifact changed: %v", err)
	}
	if err := a2.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pinned.Status.Binary); err != nil {
		t.Fatalf("captured continuation lost its artifact: %v", err)
	}
	if _, err := os.Stat(oldArchive); err != nil {
		t.Fatalf("live old archive removed: %v", err)
	}
	if err := pinned.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a1.Status.Binary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old artifact retained after final owner exit: %v", err)
	}
	if _, err := os.Stat(oldArchive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old archive retained after final owner: %v", err)
	}
	if err := a2.Release(); err != nil {
		t.Fatal(err)
	}
	if err := c.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.Status.Binary); err != nil {
		t.Fatalf("latest verified artifact unavailable: %v", err)
	}
	archives, err := filepath.Glob(filepath.Join(a.root, "archive-*"))
	if err != nil || len(archives) != 1 || archives[0] != a.latestArchive {
		t.Fatalf("latest archive unavailable or obsolete archives retained: %v %v", archives, err)
	}
	f.listErr = errors.New("release source unavailable")
	f.list = func() { t.Error("launch performed release discovery") }
	launch, err := a.AcquireLaunch(t.Context(), nil, nil)
	if err != nil {
		t.Fatalf("prepared launch during discovery outage: %v", err)
	}
	if launch.Status.Binary != c.Status.Binary {
		t.Fatal("launch lost the latest prepared artifact")
	}
	if err := launch.Release(); err != nil {
		t.Fatal(err)
	}
	f.list = nil
	if _, err := a.Acquire(t.Context(), nil); err == nil {
		t.Fatal("unavailable release selection silently reused an obsolete artifact")
	}
}

func TestWorkerArtifactsRejectInvalidLaunch(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"download", "signature", "provenance", "checksum", "identity", "protocol", "cached executable", "cached archive", "platform"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			a, f, publish := workerArtifactFixture(t)
			publish("1.0.0")
			active, err := a.Acquire(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			activeBytes, err := os.ReadFile(active.Status.Binary)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := active.Release(); err != nil {
					t.Error(err)
				}
			}()
			release := publish("1.0.1")
			archive := f.downloads[release.Assets[0].BrowserDownloadURL]
			var preflight BinaryPreflight
			switch failure {
			case "download":
				delete(f.downloads, release.Assets[0].BrowserDownloadURL)
			case "signature":
				f.downloads[release.Assets[2].BrowserDownloadURL] = []byte("invalid signature")
			case "provenance":
				f.downloads[release.Assets[3].BrowserDownloadURL] = testReleaseProvenance(t, "v2.0.0", testUpdatedCommit)
			case "checksum":
				f.downloads[release.Assets[0].BrowserDownloadURL] = []byte("invalid archive")
			case "identity":
				a.service.cfg.BinaryVerifier = func(context.Context, string) (string, error) {
					return "version: v1.0.0\ncommit: " + testPreviousCommit + "\n", nil
				}
			case "protocol":
				preflight = func(context.Context, string) error { return errors.New("incompatible execution protocol") }
			case "cached executable":
				f.releases = f.releases[:1]
				if err := os.WriteFile(active.Status.Binary, []byte("corrupt"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "cached archive":
				f.releases = f.releases[:1]
				release = f.releases[0]
				archive = f.downloads[release.Assets[0].BrowserDownloadURL]
				f.downloads[release.Assets[0].BrowserDownloadURL] = []byte("corrupt source")
				entries, err := os.ReadDir(a.root)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), "archive-") {
						if err := os.WriteFile(filepath.Join(a.root, entry.Name()), []byte("corrupt"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
			case "platform":
				a.service.cfg.GOARCH = "unsupported"
			}
			if _, err := a.Acquire(t.Context(), preflight); err == nil {
				t.Fatal("invalid selected launch accepted")
			}
			if _, err := os.Stat(active.Status.Binary); err != nil {
				t.Fatalf("failed launch removed live old artifact: %v", err)
			}
			if failure != "cached executable" {
				current, err := os.ReadFile(active.Status.Binary)
				if err != nil || string(current) != string(activeBytes) {
					t.Fatalf("failed launch modified live old artifact: %v", err)
				}
			}
			if failure == "download" || failure == "checksum" || failure == "cached archive" {
				f.downloads[release.Assets[0].BrowserDownloadURL] = archive
				retried, err := a.Acquire(t.Context(), nil)
				if err != nil {
					t.Fatalf("failed download poisoned subsequent verified launch: %v", err)
				}
				if retried.Status.LatestVersion != strings.TrimPrefix(release.TagName, "v") {
					t.Fatalf("replacement selected obsolete release %s", retried.Status.LatestVersion)
				}
				if err := retried.Release(); err != nil {
					t.Fatal(err)
				}
			}
			entries, err := os.ReadDir(a.root)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".") {
					t.Fatalf("failed launch leaked staging artifact %s", entry.Name())
				}
			}
		})
	}
}

func TestWorkerArtifactsConcurrentOwners(t *testing.T) {
	t.Parallel()
	a, f, publish := workerArtifactFixture(t)
	publish("1.0.0")
	old, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	discovering, resume := make(chan struct{}), make(chan struct{})
	f.list = func() { close(discovering); <-resume }
	preparedResult := make(chan error, 1)
	go func() {
		prepared, err := a.Acquire(t.Context(), nil)
		if err == nil {
			err = prepared.Release()
		}
		preparedResult <- err
	}()
	<-discovering
	launchResult := make(chan error, 1)
	go func() {
		launch, err := a.AcquireLaunch(t.Context(), nil, nil)
		if err == nil {
			err = launch.Release()
		}
		launchResult <- err
	}()
	select {
	case err := <-launchResult:
		if err != nil {
			t.Error(err)
		}
	case <-t.Context().Done():
		t.Error("prepared launch blocked on discovery")
	}
	close(resume)
	if err := <-preparedResult; err != nil {
		t.Fatal(err)
	}
	f.list = nil
	release := publish("1.0.1")
	prepared, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Release(); err != nil {
		t.Fatal(err)
	}
	f.listErr = errors.New("GitHub returned 403 Forbidden")
	f.list = func() { t.Error("concurrent launch performed discovery") }
	const count = 8
	var owners [count]*WorkerArtifact
	var failures [count]error
	var workers sync.WaitGroup
	for i := range count {
		workers.Go(func() {
			owners[i], failures[i] = a.AcquireLaunch(t.Context(), nil, nil)
		})
	}
	workers.Wait()
	for i, failure := range failures {
		if failure != nil {
			t.Fatalf("acquire %d: %v", i, failure)
		}
		if owners[i].Status.LatestVersion != "1.0.1" || owners[i].Status.Binary != owners[0].Status.Binary {
			t.Fatalf("concurrent owner %d has wrong artifact: %+v", i, owners[i].Status)
		}
	}
	if f.downloadsByURL[release.Assets[0].BrowserDownloadURL] != 1 {
		t.Fatal("concurrent owners downloaded the verified archive repeatedly")
	}
	for range count {
		workers.Go(func() {
			if err := owners[0].Release(); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	f.listErr, f.list = nil, nil
	publish("1.0.2")
	latest, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(owners[1].Status.Binary); err != nil {
		t.Fatalf("repeated release deleted another owner's artifact: %v", err)
	}
	for i := 1; i < count; i++ {
		workers.Go(func() {
			if err := owners[i].Release(); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	if _, err := os.Stat(owners[0].Status.Binary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("concurrent final releases did not remove retired artifact: %v", err)
	}
	if _, err := os.Stat(old.Status.Binary); err != nil {
		t.Fatalf("concurrent releases removed unrelated live artifact: %v", err)
	}
	if err := old.Release(); err != nil {
		t.Fatal(err)
	}
	if err := latest.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerArtifactsReleaseSelectionBoundary(t *testing.T) {
	t.Parallel()
	a, f, publish := workerArtifactFixture(t)
	publish("1.0.0")
	f.list = func() { publish("1.0.1"); f.list = nil }
	first, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Acquire(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status.LatestVersion != "1.0.0" || second.Status.LatestVersion != "1.0.1" {
		t.Fatalf("publication after release snapshot changed captured selection: %s, %s", first.Status.LatestVersion, second.Status.LatestVersion)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerDiscoveryRunsOutsideHeartbeat(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"none", "manual apply", "prerelease controller", "discovery outage", "bad signature", "no stable release"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			artifacts, fixture, publish := workerArtifactFixture(t)
			publish("1.0.0")
			active, err := artifacts.Acquire(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := active.Release(); err != nil {
					t.Error(err)
				}
			})
			release := publish("1.0.2")
			publish("1.0.1")
			publish("2.0.0-rc.1")
			switch failure {
			case "discovery outage":
				fixture.listErr = errors.New("discovery unavailable")
			case "bad signature":
				fixture.downloads[release.Assets[2].BrowserDownloadURL] = []byte("invalid signature")
			case "no stable release":
				fixture.releases = nil
			}
			if failure == "prerelease controller" {
				artifacts.service.cfg.CurrentVersion = "1.0.0-rc.1"
			}
			now := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
			checks, waits := 0, 0
			fixture.list = func() { checks++ }
			scheduler, err := NewScheduler(SchedulerConfig{WorkerArtifacts: artifacts, Updater: artifacts.service,
				Enabled: failure == "manual apply", CheckInterval: time.Hour, Now: func() time.Time { return now },
				NextDelay: func(interval time.Duration) time.Duration { return interval },
				Wait: func(_ context.Context, delay time.Duration) bool {
					waits++
					now = now.Add(delay)
					return waits == 1
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil)
			if checks != 0 {
				t.Errorf("heartbeat performed %d release discoveries", checks)
			}
			scheduler.Run(t.Context())
			if checks == 0 {
				t.Fatal("disabled automatic apply stopped background worker discovery")
			}
			selected, err := artifacts.AcquireLaunch(t.Context(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := selected.Release(); err != nil {
					t.Error(err)
				}
			}()
			want := "1.0.0"
			if failure == "none" || failure == "manual apply" || failure == "prerelease controller" {
				want = "1.0.2"
			}
			if selected.Status.LatestVersion != want || !selected.Status.VerifiedRelease {
				t.Fatalf("selected worker = %+v, want verified %s", selected.Status, want)
			}
			if want == "1.0.0" && scheduler.Status().LastError == "" {
				t.Fatal("discovery failure was not exposed")
			}
			before := checks
			scheduler.EnrolledUpdate(t.Context(), scheduler.RunningBuild(), nil)
			if checks != before {
				t.Fatal("heartbeat retried failed discovery")
			}
		})
	}
}

func TestWorkerArtifactsReclaimInterruptedStaging(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		stage          string
		replaceArchive bool
	}{
		{name: "install", stage: "install"},
		{name: "archive", stage: "archive"},
		{name: "archive_replaced_before_restart", stage: "archive", replaceArchive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base, fixture, publish := runnableWorkerArtifactFixture(t)
			t.Cleanup(func() { _ = base.Close() })
			installationRoot := base.root

			gen1Service := *base.service
			gen1, err := NewControllerWorkerArtifacts(&gen1Service, installationRoot, filepath.Join(installationRoot, "controller-1001"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = gen1.Close() })
			root := gen1.root

			publish("1.0.0")
			retained, err := gen1.Acquire(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := retained.Release(); err != nil {
					t.Error(err)
				}
			})
			retainedArchive := gen1.latestArchive

			rollbackPath := filepath.Join(root, ".detent.rollback-keep")
			if err := os.WriteFile(rollbackPath, []byte("rollback-binary"), 0o600); err != nil {
				t.Fatal(err)
			}
			siblingPath := filepath.Join(root, "sibling", "keep.txt")
			if err := os.MkdirAll(filepath.Dir(siblingPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(siblingPath, []byte("sibling-data"), 0o600); err != nil {
				t.Fatal(err)
			}
			legacyInstallDir := filepath.Join(root, ".install-legacy123")
			if err := os.MkdirAll(legacyInstallDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(legacyInstallDir, "detent"), []byte("unbound"), 0o600); err != nil {
				t.Fatal(err)
			}
			legacyArchiveFile := filepath.Join(root, ".archive-legacy123")
			if err := os.WriteFile(legacyArchiveFile, []byte("unbound-archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			foreignInstallID := strings.Repeat("0", stagingIDHexLen)
			if foreignInstallID == gen1.installationID {
				foreignInstallID = strings.Repeat("1", stagingIDHexLen)
			}
			foreignGenID := strings.Repeat("a", stagingIDHexLen)
			foreignDir := filepath.Join(root, stagingInstallNamePrefix(foreignInstallID, foreignGenID)+"foreign")
			if err := os.MkdirAll(foreignDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(foreignDir, "detent"), []byte("foreign-binary"), 0o600); err != nil {
				t.Fatal(err)
			}
			foreignLock := stagingLockPath(root, foreignInstallID, foreignGenID)
			if err := os.WriteFile(foreignLock, []byte("pid=999999\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			missingLockGenID := strings.Repeat("b", stagingIDHexLen)
			missingLockDir := filepath.Join(root, stagingInstallNamePrefix(gen1.installationID, missingLockGenID)+"nolock")
			if err := os.MkdirAll(missingLockDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(missingLockDir, "detent"), []byte("no-lock"), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkTarget := filepath.Join(root, "sibling")
			symlinkGenID := strings.Repeat("c", stagingIDHexLen)
			symlinkStage := filepath.Join(root, stagingInstallNamePrefix(gen1.installationID, symlinkGenID)+"sym")
			symlinkLock := stagingLockPath(root, gen1.installationID, symlinkGenID)
			if err := os.WriteFile(symlinkLock, []byte("pid=999999\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkCreated := os.Symlink(symlinkTarget, symlinkStage) == nil

			gen2Service := *gen1.service
			gen2, err := NewControllerWorkerArtifacts(&gen2Service, installationRoot, filepath.Join(installationRoot, "controller-1002"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = gen2.Close() })
			publish("1.0.2")

			activeStaged := make(chan string, 1)
			resumeGen2 := make(chan struct{})
			var resumeOnce sync.Once
			releaseGen2 := func() { resumeOnce.Do(func() { close(resumeGen2) }) }
			t.Cleanup(releaseGen2)
			gen2.beforeInstallRename = func(staging string) error {
				activeStaged <- staging
				<-resumeGen2
				return nil
			}
			type gen2Result struct {
				artifact *WorkerArtifact
				err      error
			}
			gen2Done := make(chan gen2Result, 1)
			go func() {
				art, launchErr := gen2.PrepareLaunch(t.Context(), nil, nil)
				gen2Done <- gen2Result{artifact: art, err: launchErr}
			}()
			var activeStagingPath string
			select {
			case activeStagingPath = <-activeStaged:
			case res := <-gen2Done:
				t.Fatalf("active generation PrepareLaunch exited before staging: artifact=%v err=%v", res.artifact, res.err)
			}
			gen2LockPath := stagingLockPathForEntry(t, gen2.root, activeStagingPath)

			publish("1.0.3")
			var abandonedPath string
			var expectedBytes int64
			interruptedErr := errors.New("simulated crash before rename")
			if tc.stage == "install" {
				gen1.beforeInstallRename = func(staging string) error {
					abandonedPath = staging
					info, statErr := os.Stat(filepath.Join(staging, projectName))
					if statErr != nil {
						return statErr
					}
					expectedBytes = info.Size()
					return interruptedErr
				}
			} else {
				gen1.beforeArchiveRename = func(staging string) error {
					abandonedPath = staging
					info, statErr := os.Stat(staging)
					if statErr != nil {
						return statErr
					}
					expectedBytes = info.Size()
					return interruptedErr
				}
			}
			if _, err := gen1.PrepareLaunch(t.Context(), nil, nil); !errors.Is(err, interruptedErr) {
				t.Fatalf("interrupted PrepareLaunch = %v, want %v", err, interruptedErr)
			}
			if abandonedPath == "" || expectedBytes <= 0 {
				t.Fatalf("interrupted staging not captured: path=%q bytes=%d", abandonedPath, expectedBytes)
			}
			if tc.stage == "install" {
				wantPayloadBytes := int64(len(workerArtifactFixturePayload("1.0.3")))
				if expectedBytes != wantPayloadBytes {
					t.Fatalf("staged binary size = %d, want payload size %d", expectedBytes, wantPayloadBytes)
				}
			}
			if _, err := os.Stat(abandonedPath); err != nil {
				t.Fatalf("interrupted staging missing before retention: %v", err)
			}
			gen1LockPath := stagingLockPathForEntry(t, root, abandonedPath)
			if _, err := os.Stat(gen1LockPath); err != nil {
				t.Fatalf("interrupted generation lock missing before retention: %v", err)
			}
			var movedArchivePath string
			var replacementArchiveBody []byte
			if tc.replaceArchive {
				movedArchivePath = filepath.Join(t.TempDir(), "moved-archive")
				if err := os.Rename(abandonedPath, movedArchivePath); err != nil {
					t.Fatalf("rename interrupted archive: %v", err)
				}
				replacementArchiveBody = []byte("unrelated-replacement-archive-payload")
				if err := os.WriteFile(abandonedPath, replacementArchiveBody, 0o600); err != nil {
					t.Fatalf("write replacement archive file: %v", err)
				}
				if _, err := os.Stat(gen1LockPath); err != nil {
					t.Fatalf("generation lock missing after replacement: %v", err)
				}
			}

			offlineClient := &workerReleaseFixture{listErr: errors.New("offline after restart")}
			restartedService := *gen1.service
			restartedService.cfg.Client = offlineClient
			gen3, err := NewControllerWorkerArtifacts(&restartedService, installationRoot, filepath.Join(installationRoot, "controller-1003"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = gen3.Close() })

			var totalReport StagingReclaimReport
			for range 10 {
				report, reclaimErr := gen3.ReclaimStaging(t.Context())
				if reclaimErr != nil {
					t.Fatalf("ReclaimStaging() error = %v", reclaimErr)
				}
				totalReport.ScannedEntries += report.ScannedEntries
				totalReport.ReclaimedItems += report.ReclaimedItems
				totalReport.ReclaimedBytes += report.ReclaimedBytes
				totalReport.SkippedActive += report.SkippedActive
				totalReport.SkippedForeign += report.SkippedForeign
				if report.Complete {
					totalReport.Complete = true
					break
				}
			}
			if !totalReport.Complete {
				t.Fatal("bounded local retention did not complete scan")
			}
			if tc.replaceArchive {
				if totalReport.ReclaimedItems != 0 || totalReport.ReclaimedBytes != 0 {
					t.Fatalf("replaced archive reclaimed = %+v, want 0 items and 0 bytes", totalReport)
				}
			} else if totalReport.ReclaimedItems != 1 || totalReport.ReclaimedBytes != expectedBytes {
				t.Fatalf("reclaimed = %+v, want 1 item and %d bytes", totalReport, expectedBytes)
			}
			if totalReport.SkippedActive == 0 {
				t.Fatalf("expected active generation staging to be skipped: %+v", totalReport)
			}
			if totalReport.SkippedForeign == 0 {
				t.Fatalf("expected foreign/unowned staging to be skipped: %+v", totalReport)
			}

			if tc.replaceArchive {
				gotReplacement, readErr := os.ReadFile(abandonedPath)
				if readErr != nil {
					t.Fatalf("replacement archive file missing after retention: %v", readErr)
				}
				if string(gotReplacement) != string(replacementArchiveBody) {
					t.Fatalf("replacement archive body = %q, want %q", gotReplacement, replacementArchiveBody)
				}
				if _, err := os.Stat(movedArchivePath); err != nil {
					t.Fatalf("moved original archive missing: %v", err)
				}
			} else if _, err := os.Stat(abandonedPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("abandoned staging still exists: %v", err)
			}
			if _, err := os.Stat(gen1LockPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("abandoned generation lock still exists: %v", err)
			}
			for _, mustKeep := range []string{
				activeStagingPath,
				gen2LockPath,
				retained.Status.Binary,
				retainedArchive,
				rollbackPath,
				siblingPath,
				legacyInstallDir,
				legacyArchiveFile,
				foreignDir,
				foreignLock,
				missingLockDir,
			} {
				if _, err := os.Stat(mustKeep); err != nil {
					t.Fatalf("required path %s was removed: %v", mustKeep, err)
				}
			}

			if symlinkCreated {
				if _, err := os.Lstat(symlinkStage); err != nil {
					t.Fatalf("symlink staging entry was removed: %v", err)
				}
			}

			releaseGen2()
			res := <-gen2Done
			if res.err != nil {
				t.Fatalf("active generation PrepareLaunch failed after retention: %v", res.err)
			}
			if err := res.artifact.Release(); err != nil {
				t.Fatalf("active generation Release() failed: %v", err)
			}
			launched, err := gen2.AcquireLaunch(t.Context(), nil, nil)
			if err != nil {
				t.Fatalf("AcquireLaunch after retention failed: %v", err)
			}
			t.Cleanup(func() {
				if err := launched.Release(); err != nil {
					t.Error(err)
				}
			})
			cmd, err := launched.Command(t.Context(), "--version")
			if err != nil || cmd.Path != launched.Status.Binary {
				t.Fatalf("Command() = (%v, %v), want binary %s", cmd, err, launched.Status.Binary)
			}
			retainedCmd, err := retained.Command(t.Context(), "--version")
			if err != nil || retainedCmd.Path != retained.Status.Binary {
				t.Fatalf("retained Command() = (%v, %v), want binary %s", retainedCmd, err, retained.Status.Binary)
			}
			if runtime.GOOS != "windows" {
				out, runErr := retainedCmd.CombinedOutput()
				wantRetained := "version: v1.0.0\ncommit: " + testUpdatedCommit + "\n"
				if runErr != nil || string(out) != wantRetained {
					t.Fatalf("retained worker execution = (%q, %v), want (%q, nil)", string(out), runErr, wantRetained)
				}
				launchedOut, launchedErr := cmd.CombinedOutput()
				wantLaunched := "version: v1.0.2\ncommit: " + testUpdatedCommit + "\n"
				if launchedErr != nil || string(launchedOut) != wantLaunched {
					t.Fatalf("launched worker execution = (%q, %v), want (%q, nil)", string(launchedOut), launchedErr, wantLaunched)
				}
			}
			if _, err := os.Stat(retained.Status.Binary); err != nil {
				t.Fatalf("in-use retained worker binary missing: %v", err)
			}
			_ = fixture
		})
	}
}

func TestWorkerArtifactsReclaimStagingBoundedBudgetAndSchedulerWithoutDownload(t *testing.T) {
	t.Parallel()
	base, _, publish := workerArtifactFixture(t)
	t.Cleanup(func() { _ = base.Close() })
	root := base.root
	publish("1.0.0")

	interruptedErr := errors.New("simulated crash")
	const abandonedCount = 5
	var bytesMu sync.Mutex
	var wantTotalBytes int64
	var stagedWG sync.WaitGroup
	var doneWG sync.WaitGroup
	crashNow := make(chan struct{})
	releaseCrash := sync.OnceFunc(func() { close(crashNow) })
	t.Cleanup(func() {
		releaseCrash()
		doneWG.Wait()
	})
	errCh := make(chan error, abandonedCount)
	stagedWG.Add(abandonedCount)
	for range abandonedCount {
		svc := *base.service
		gen, err := NewWorkerArtifacts(&svc, root)
		if err != nil {
			t.Fatal(err)
		}
		var stagedOnce sync.Once
		markStaged := func() { stagedOnce.Do(stagedWG.Done) }
		gen.beforeInstallRename = func(staging string) error {
			info, statErr := os.Stat(filepath.Join(staging, projectName))
			if statErr != nil {
				markStaged()
				releaseCrash()
				return statErr
			}
			bytesMu.Lock()
			wantTotalBytes += info.Size()
			bytesMu.Unlock()
			markStaged()
			<-crashNow
			return interruptedErr
		}
		doneWG.Add(1)
		go func() {
			defer doneWG.Done()
			defer markStaged()
			defer func() { _ = gen.Close() }()
			_, err := gen.PrepareLaunch(t.Context(), nil, nil)
			if !errors.Is(err, interruptedErr) {
				releaseCrash()
				errCh <- fmt.Errorf("PrepareLaunch = %v, want %v", err, interruptedErr)
			}
		}()
	}
	stagedWG.Wait()
	releaseCrash()
	doneWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	offlineService := *base.service
	offlineService.cfg.Client = &workerReleaseFixture{listErr: errors.New("release source offline")}
	restarted, err := NewWorkerArtifacts(&offlineService, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	restarted.stageScanBudget = 4
	restarted.stageReclaimBudget = 2

	scheduler, err := NewScheduler(SchedulerConfig{
		WorkerArtifacts:  restarted,
		Updater:          &schedulerUpdaterStub{checkStatus: Status{CurrentVersion: "1.0.0", LatestVersion: "1.0.0", UpdateAvailable: false}},
		Enabled:          true,
		AutoApplyEnabled: true,
		CheckInterval:    time.Hour,
		StatePath:        filepath.Join(t.TempDir(), "update.json"),
		ReserveIdle:      func(context.Context) (func(), bool) { return func() {}, true },
		ReserveDrain:     func(context.Context) (func(), error) { return func() {}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := scheduler.PrepareWorkers(t.Context()); err == nil {
		t.Fatal("PrepareWorkers() unexpectedly succeeded while offline")
	}

	var totalItems int
	var totalBytes int64
	passes := 0
	for range 20 {
		report, err := restarted.ReclaimStaging(t.Context())
		if err != nil {
			t.Fatalf("ReclaimStaging() error = %v", err)
		}
		passes++
		if report.ScannedEntries > restarted.stageScanBudget {
			t.Fatalf("pass %d scanned %d entries, exceeded budget %d", passes, report.ScannedEntries, restarted.stageScanBudget)
		}
		if report.ReclaimedItems > restarted.stageReclaimBudget {
			t.Fatalf("pass %d reclaimed %d items, exceeded budget %d", passes, report.ReclaimedItems, restarted.stageReclaimBudget)
		}
		totalItems += report.ReclaimedItems
		totalBytes += report.ReclaimedBytes
		if report.Complete {
			break
		}
	}
	if passes < 2 {
		t.Fatalf("expected bounded reclamation to span multiple passes, got %d", passes)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("abandoned staging or lock remained after bounded retention: %s", entry.Name())
		}
	}
	minRemainingAfterOnePass := abandonedCount - restarted.stageReclaimBudget
	if totalItems < minRemainingAfterOnePass || totalItems > abandonedCount || totalBytes == 0 || totalBytes > wantTotalBytes {
		t.Fatalf("unexpected reclaimed totals after startup pass: items=%d want=[%d,%d] bytes=%d max=%d", totalItems, minRemainingAfterOnePass, abandonedCount, totalBytes, wantTotalBytes)
	}

	svc := *base.service
	gen, err := NewWorkerArtifacts(&svc, root)
	if err != nil {
		t.Fatal(err)
	}
	var oneStage string
	gen.beforeInstallRename = func(staging string) error {
		oneStage = staging
		return interruptedErr
	}
	if _, err := gen.PrepareLaunch(t.Context(), nil, nil); !errors.Is(err, interruptedErr) {
		t.Fatalf("PrepareLaunch = %v, want %v", err, interruptedErr)
	}
	_ = gen.Close()
	restarted.stageScanBudget = defaultStagingScanBudget
	restarted.stageReclaimBudget = defaultStagingReclaimBudget
	if _, err := scheduler.CheckNow(t.Context()); err != nil {
		t.Fatalf("CheckNow() error = %v", err)
	}
	if _, err := os.Stat(oneStage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CheckNow() did not reclaim abandoned staging %s: %v", oneStage, err)
	}
}

func TestWorkerArtifactsReclaimPreservesLockAcrossLaterSuccessAndConcurrentRetirement(t *testing.T) {
	t.Parallel()

	t.Run("failed cleanup followed by later success on same instance and restart", func(t *testing.T) {
		t.Parallel()
		gen, _, publish := runnableWorkerArtifactFixture(t)
		t.Cleanup(func() { _ = gen.Close() })
		root := gen.root
		publish("1.0.0")

		var leftoverStage string
		failedErr := errors.New("interrupted before rename")
		gen.beforeInstallRename = func(staging string) error {
			leftoverStage = staging
			return failedErr
		}
		if _, err := gen.prepareLaunch(t.Context(), nil, nil, false); !errors.Is(err, failedErr) {
			t.Fatalf("interrupted prepareLaunch = %v, want %v", err, failedErr)
		}
		leftoverLock := stagingLockPathForEntry(t, root, leftoverStage)
		wantBytes := int64(len(workerArtifactFixturePayload("1.0.0")))

		gen.beforeInstallRename = nil
		publish("1.0.1")
		succeeded, err := gen.prepareLaunch(t.Context(), nil, nil, false)
		if err != nil {
			t.Fatalf("later prepareLaunch on same instance failed: %v", err)
		}
		t.Cleanup(func() {
			if err := succeeded.Release(); err != nil {
				t.Error(err)
			}
		})
		if _, err := os.Stat(leftoverLock); err != nil {
			t.Fatalf("later successful preparation removed earlier stage lock %s: %v", leftoverLock, err)
		}

		offlineSvc := *gen.service
		offlineSvc.cfg.Client = &workerReleaseFixture{listErr: errors.New("offline after restart")}
		restarted, err := NewWorkerArtifacts(&offlineSvc, root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = restarted.Close() })

		var reclaimedItems int
		var reclaimedBytes int64
		for range 10 {
			report, reclaimErr := restarted.ReclaimStaging(t.Context())
			if reclaimErr != nil {
				t.Fatalf("ReclaimStaging() error = %v", reclaimErr)
			}
			reclaimedItems += report.ReclaimedItems
			reclaimedBytes += report.ReclaimedBytes
			if report.Complete {
				break
			}
		}
		if reclaimedItems != 1 || reclaimedBytes != wantBytes {
			t.Fatalf("reclaimed = (%d items, %d bytes), want (1, %d)", reclaimedItems, reclaimedBytes, wantBytes)
		}
		if _, err := os.Stat(leftoverStage); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover stage still exists: %v", err)
		}
		if _, err := os.Stat(leftoverLock); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover lock still exists: %v", err)
		}
	})

	t.Run("concurrent lock acquisition during stale lock retirement", func(t *testing.T) {
		t.Parallel()
		gen, _, publish := workerArtifactFixture(t)
		t.Cleanup(func() { _ = gen.Close() })
		root := gen.root
		publish("1.0.0")

		staleGenID, err := newStagingGenerationID()
		if err != nil {
			t.Fatal(err)
		}
		staleLockPath := stagingLockPath(root, gen.installationID, staleGenID)
		if err := os.WriteFile(staleLockPath, []byte("pid=999999\nhostname=test\nstarted_at=2026-01-01T00:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var heldLock *instancelock.Lock
		t.Cleanup(func() {
			if heldLock != nil {
				_ = heldLock.Close()
			}
		})
		gen.beforeStaleLockRemove = func(path string) {
			if path != staleLockPath {
				return
			}
			lock, lockErr := instancelock.Acquire(path)
			if lockErr != nil {
				t.Errorf("concurrent Acquire(%s) error = %v", path, lockErr)
				return
			}
			heldLock = lock
		}
		report, err := gen.ReclaimStaging(t.Context())
		if err != nil {
			t.Fatalf("ReclaimStaging() error = %v", err)
		}
		if !report.Complete {
			t.Fatalf("expected scan to complete: %+v", report)
		}
		if _, err := os.Stat(staleLockPath); err != nil {
			t.Fatalf("held lock was unlinked during concurrent retirement: %v", err)
		}
	})

	t.Run("bounded scan and unexpected contents preservation inside install stage", func(t *testing.T) {
		t.Parallel()
		gen, _, _ := workerArtifactFixture(t)
		t.Cleanup(func() { _ = gen.Close() })
		root := gen.root

		stageGenID, err := newStagingGenerationID()
		if err != nil {
			t.Fatal(err)
		}
		stageDir := filepath.Join(root, stagingInstallNamePrefix(gen.installationID, stageGenID)+"populated")
		if err := os.MkdirAll(filepath.Join(stageDir, "nested"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeInstallStageBinding(stageDir, gen.installationID, stageGenID); err != nil {
			t.Fatal(err)
		}
		knownPayload := []byte("known-worker-binary-payload")
		if err := os.WriteFile(filepath.Join(stageDir, projectName), knownPayload, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "nested", "keep.txt"), []byte("nested-keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		const unexpectedCount = 12
		for i := range unexpectedCount {
			name := fmt.Sprintf("unexpected-%02d.dat", i)
			if err := os.WriteFile(filepath.Join(stageDir, name), []byte("preserve"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		stageLock := stagingLockPath(root, gen.installationID, stageGenID)
		if err := os.WriteFile(stageLock, []byte("pid=999999\nhostname=test\nstarted_at=2026-01-01T00:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		gen.stageScanBudget = 4
		gen.stageReclaimBudget = 4
		var passes int
		var reclaimedBytes int64
		var complete bool
		for range 20 {
			report, reclaimErr := gen.ReclaimStaging(t.Context())
			if reclaimErr != nil {
				t.Fatalf("ReclaimStaging() error = %v", reclaimErr)
			}
			passes++
			if report.ScannedEntries > gen.stageScanBudget {
				t.Fatalf("pass %d scanned %d entries inside populated dir, exceeded budget %d", passes, report.ScannedEntries, gen.stageScanBudget)
			}
			reclaimedBytes += report.ReclaimedBytes
			if report.Complete {
				complete = true
				break
			}
		}
		if !complete || passes < 3 {
			t.Fatalf("populated stage did not span bounded passes: passes=%d complete=%v", passes, complete)
		}
		if reclaimedBytes != int64(len(knownPayload)) {
			t.Fatalf("reclaimedBytes = %d, want %d", reclaimedBytes, len(knownPayload))
		}
		if _, err := os.Stat(filepath.Join(stageDir, projectName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("known file was not reclaimed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stageDir, "nested", "keep.txt")); err != nil {
			t.Fatalf("nested unexpected file was removed: %v", err)
		}
		for i := range unexpectedCount {
			name := fmt.Sprintf("unexpected-%02d.dat", i)
			if _, err := os.Stat(filepath.Join(stageDir, name)); err != nil {
				t.Fatalf("unexpected file %s was removed: %v", name, err)
			}
		}
		if _, err := os.Stat(stageLock); err != nil {
			t.Fatalf("lock for stage with unexpected contents was removed: %v", err)
		}

		cancelledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := gen.ReclaimStaging(cancelledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled ReclaimStaging() error = %v, want context.Canceled", err)
		}
	})

	t.Run("directory replacement between passes preserves replacement payload and directory", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name                string
			initialFiles        map[string]string
			replacementPayload  map[string]string
			restartBeforeResume bool
		}{
			{
				name: "replacement_with_payload",
				initialFiles: map[string]string{
					projectName:        "original-binary",
					".detent.update-1": "original-temp",
				},
				replacementPayload: map[string]string{
					projectName:        "replacement-binary",
					".detent.update-1": "replacement-temp",
				},
			},
			{
				name: "empty_replacement_before_final_rmdir",
				initialFiles: map[string]string{
					projectName: "original-binary",
				},
				replacementPayload: nil,
			},
			{
				name: "replacement_with_payload_after_restart",
				initialFiles: map[string]string{
					projectName:        "original-binary",
					".detent.update-1": "original-temp",
				},
				replacementPayload: map[string]string{
					projectName:        "replacement-binary",
					".detent.update-1": "replacement-temp",
				},
				restartBeforeResume: true,
			},
			{
				name: "empty_replacement_before_final_rmdir_after_restart",
				initialFiles: map[string]string{
					projectName: "original-binary",
				},
				replacementPayload:  nil,
				restartBeforeResume: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				gen, _, _ := workerArtifactFixture(t)
				t.Cleanup(func() { _ = gen.Close() })
				root := gen.root
				staleLockBody := []byte("pid=999999\nhostname=test\nstarted_at=2026-01-01T00:00:00Z\n")

				stageGenID, err := newStagingGenerationID()
				if err != nil {
					t.Fatal(err)
				}
				stageDir := filepath.Join(root, stagingInstallNamePrefix(gen.installationID, stageGenID)+"swap")
				if err := os.MkdirAll(stageDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := writeInstallStageBinding(stageDir, gen.installationID, stageGenID); err != nil {
					t.Fatal(err)
				}
				for name, body := range tc.initialFiles {
					if err := os.WriteFile(filepath.Join(stageDir, name), []byte(body), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				stageLock := stagingLockPath(root, gen.installationID, stageGenID)
				if err := os.WriteFile(stageLock, staleLockBody, 0o600); err != nil {
					t.Fatal(err)
				}

				gen.stageScanBudget = 2
				gen.stageReclaimBudget = 4
				paused := false
				for range 10 {
					report, err := gen.ReclaimStaging(t.Context())
					if err != nil {
						t.Fatalf("pass 1 ReclaimStaging() error = %v", err)
					}
					if gen.stageChildScan != nil {
						paused = true
						break
					}
					if report.Complete {
						break
					}
				}
				if !paused {
					t.Fatalf("expected scan to pause mid-stage with open child scan")
				}

				movedDir := filepath.Join(t.TempDir(), "moved-stage")
				if err := os.Rename(stageDir, movedDir); err != nil {
					t.Fatalf("rename stage dir: %v", err)
				}
				if err := os.MkdirAll(stageDir, 0o700); err != nil {
					t.Fatalf("create replacement dir: %v", err)
				}
				for name, body := range tc.replacementPayload {
					if err := os.WriteFile(filepath.Join(stageDir, name), []byte(body), 0o700); err != nil {
						t.Fatalf("write replacement %s: %v", name, err)
					}
				}

				activeScanner := gen
				if tc.restartBeforeResume {
					if err := gen.Close(); err != nil {
						t.Fatalf("close first scanner after replacement: %v", err)
					}
					fresh, err := NewWorkerArtifacts(gen.service, root)
					if err != nil {
						t.Fatalf("NewWorkerArtifacts() after replacement: %v", err)
					}
					t.Cleanup(func() { _ = fresh.Close() })
					fresh.stageScanBudget = 2
					fresh.stageReclaimBudget = 4
					activeScanner = fresh
				}

				var reclaimedItems int
				var reclaimedBytes int64
				var skippedForeign int
				completed := false
				for range 20 {
					report, err := activeScanner.ReclaimStaging(t.Context())
					if err != nil {
						t.Fatalf("resumed ReclaimStaging() error = %v", err)
					}
					reclaimedItems += report.ReclaimedItems
					reclaimedBytes += report.ReclaimedBytes
					skippedForeign += report.SkippedForeign
					if report.Complete {
						completed = true
						break
					}
				}
				if !completed {
					t.Fatalf("resumed scan did not complete")
				}
				if tc.restartBeforeResume && (reclaimedItems != 0 || reclaimedBytes != 0) {
					t.Fatalf("restarted scan reclaimed=(%d items, %d bytes), want (0, 0)", reclaimedItems, reclaimedBytes)
				}
				if skippedForeign == 0 {
					t.Fatalf("expected SkippedForeign > 0 on replaced directory")
				}
				if info, err := os.Lstat(stageDir); err != nil || !info.IsDir() {
					t.Fatalf("replacement directory was removed or altered: info=%v err=%v", info, err)
				}
				for name, wantBody := range tc.replacementPayload {
					got, err := os.ReadFile(filepath.Join(stageDir, name))
					if err != nil {
						t.Fatalf("replacement payload %s missing: %v", name, err)
					}
					if string(got) != wantBody {
						t.Fatalf("replacement payload %s = %q, want %q", name, string(got), wantBody)
					}
				}
				if _, err := os.Stat(movedDir); err != nil {
					t.Fatalf("moved original directory missing: %v", err)
				}
				if _, err := os.Stat(stageLock); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stale sibling lock was not retired after ownership mismatch: %v", err)
				}

				var nextReclaimedItems int
				var nextReclaimedBytes int64
				var nextSkippedForeign int
				nextCompleted := false
				for range 20 {
					report, err := activeScanner.ReclaimStaging(t.Context())
					if err != nil {
						t.Fatalf("next scan ReclaimStaging() error = %v", err)
					}
					nextReclaimedItems += report.ReclaimedItems
					nextReclaimedBytes += report.ReclaimedBytes
					nextSkippedForeign += report.SkippedForeign
					if report.Complete {
						nextCompleted = true
						break
					}
				}
				if !nextCompleted {
					t.Fatalf("next scan did not complete")
				}
				if nextReclaimedItems != 0 || nextReclaimedBytes != 0 || nextSkippedForeign == 0 {
					t.Fatalf("next scan reclaimed=(%d items, %d bytes) skippedForeign=%d, want (0, 0) and SkippedForeign>0", nextReclaimedItems, nextReclaimedBytes, nextSkippedForeign)
				}
				if info, err := os.Lstat(stageDir); err != nil || !info.IsDir() {
					t.Fatalf("replacement directory was removed or altered on next scan: info=%v err=%v", info, err)
				}
				for name, wantBody := range tc.replacementPayload {
					got, err := os.ReadFile(filepath.Join(stageDir, name))
					if err != nil {
						t.Fatalf("replacement payload %s missing after next scan: %v", name, err)
					}
					if string(got) != wantBody {
						t.Fatalf("replacement payload %s after next scan = %q, want %q", name, string(got), wantBody)
					}
				}

				restarted, err := NewWorkerArtifacts(gen.service, root)
				if err != nil {
					t.Fatalf("NewWorkerArtifacts() error = %v", err)
				}
				t.Cleanup(func() { _ = restarted.Close() })
				restartedReport, err := restarted.ReclaimStaging(t.Context())
				if err != nil {
					t.Fatalf("restarted ReclaimStaging() error = %v", err)
				}
				if !restartedReport.Complete || restartedReport.ReclaimedItems != 0 || restartedReport.ReclaimedBytes != 0 || restartedReport.SkippedForeign == 0 {
					t.Fatalf("restarted report = %+v, want Complete=true ReclaimedItems=0 ReclaimedBytes=0 SkippedForeign>0", restartedReport)
				}
				if info, err := os.Lstat(stageDir); err != nil || !info.IsDir() {
					t.Fatalf("replacement directory was removed or altered after restart: info=%v err=%v", info, err)
				}
				for name, wantBody := range tc.replacementPayload {
					got, err := os.ReadFile(filepath.Join(stageDir, name))
					if err != nil {
						t.Fatalf("replacement payload %s missing after restart: %v", name, err)
					}
					if string(got) != wantBody {
						t.Fatalf("replacement payload %s after restart = %q, want %q", name, string(got), wantBody)
					}
				}
			})
		}
	})

	t.Run("missing or replaced lock during acquisition preserves stage without creating lock", func(t *testing.T) {
		t.Parallel()

		t.Run("lock_disappears_before_acquire", func(t *testing.T) {
			t.Parallel()
			gen, _, _ := workerArtifactFixture(t)
			t.Cleanup(func() { _ = gen.Close() })
			root := gen.root

			stageGenID, err := newStagingGenerationID()
			if err != nil {
				t.Fatal(err)
			}
			stageDir := filepath.Join(root, stagingInstallNamePrefix(gen.installationID, stageGenID)+"vanish")
			if err := os.MkdirAll(stageDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeInstallStageBinding(stageDir, gen.installationID, stageGenID); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stageDir, projectName), []byte("preserve-me"), 0o700); err != nil {
				t.Fatal(err)
			}
			stageLock := stagingLockPath(root, gen.installationID, stageGenID)
			if err := os.WriteFile(stageLock, []byte("pid=999999\nhostname=test\nstarted_at=2026-01-01T00:00:00Z\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var removedOnce sync.Once
			gen.beforeStageLockAcquire = func(path string) {
				if path != stageLock {
					return
				}
				removedOnce.Do(func() {
					if err := os.Remove(path); err != nil {
						t.Errorf("remove lock before acquire: %v", err)
					}
				})
			}

			report, err := gen.ReclaimStaging(t.Context())
			if err != nil {
				t.Fatalf("ReclaimStaging() error = %v", err)
			}
			if !report.Complete {
				t.Fatalf("expected scan to complete: %+v", report)
			}
			if report.ReclaimedItems != 0 || report.SkippedForeign == 0 {
				t.Fatalf("report = %+v, want ReclaimedItems=0 SkippedForeign>0", report)
			}
			if _, err := os.Lstat(stageLock); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("lock file was recreated during acquire: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(stageDir, projectName))
			if err != nil || string(got) != "preserve-me" {
				t.Fatalf("stage payload = (%q, %v), want preserved", string(got), err)
			}
		})

		t.Run("lock_replaced_between_passes", func(t *testing.T) {
			t.Parallel()
			gen, _, _ := workerArtifactFixture(t)
			t.Cleanup(func() { _ = gen.Close() })
			root := gen.root
			staleLockBody := []byte("pid=999999\nhostname=test\nstarted_at=2026-01-01T00:00:00Z\n")

			stageGenID, err := newStagingGenerationID()
			if err != nil {
				t.Fatal(err)
			}
			stageDir := filepath.Join(root, stagingInstallNamePrefix(gen.installationID, stageGenID)+"relock")
			if err := os.MkdirAll(stageDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeInstallStageBinding(stageDir, gen.installationID, stageGenID); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stageDir, projectName), []byte("payload-a"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stageDir, ".detent.update-1"), []byte("payload-b"), 0o700); err != nil {
				t.Fatal(err)
			}
			stageLock := stagingLockPath(root, gen.installationID, stageGenID)
			if err := os.WriteFile(stageLock, staleLockBody, 0o600); err != nil {
				t.Fatal(err)
			}

			gen.stageScanBudget = 2
			gen.stageReclaimBudget = 4
			paused := false
			for range 10 {
				report, err := gen.ReclaimStaging(t.Context())
				if err != nil {
					t.Fatalf("pass 1 ReclaimStaging() error = %v", err)
				}
				if gen.stageChildScan != nil {
					paused = true
					break
				}
				if report.Complete {
					break
				}
			}
			if !paused {
				t.Fatalf("expected scan to pause mid-stage")
			}

			if err := os.Remove(stageLock); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stageLock, staleLockBody, 0o600); err != nil {
				t.Fatal(err)
			}

			var skippedForeign int
			completed := false
			for range 20 {
				report, err := gen.ReclaimStaging(t.Context())
				if err != nil {
					t.Fatalf("resumed ReclaimStaging() error = %v", err)
				}
				skippedForeign += report.SkippedForeign
				if report.Complete {
					completed = true
					break
				}
			}
			if !completed {
				t.Fatalf("resumed scan did not complete")
			}
			if skippedForeign == 0 {
				t.Fatalf("expected SkippedForeign > 0 when lock identity changed between passes")
			}
			if _, err := os.Stat(stageLock); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("mismatched lock was not retired after lock identity change: %v", err)
			}
			if info, err := os.Lstat(stageDir); err != nil || !info.IsDir() {
				t.Fatalf("stage directory was removed or altered despite lock identity change: info=%v err=%v", info, err)
			}
			entries, err := os.ReadDir(stageDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) == 0 {
				t.Fatalf("remaining stage file was removed despite lock identity change")
			}
			expectedPayloads := map[string]string{
				projectName:        "payload-a",
				".detent.update-1": "payload-b",
			}
			remainingPayloads := make(map[string]string, len(entries))
			for _, entry := range entries {
				if entry.Name() == stageBindingFileName {
					continue
				}
				wantBody, ok := expectedPayloads[entry.Name()]
				if !ok {
					t.Fatalf("unexpected remaining stage file %q", entry.Name())
				}
				got, err := os.ReadFile(filepath.Join(stageDir, entry.Name()))
				if err != nil {
					t.Fatalf("read remaining stage file %s: %v", entry.Name(), err)
				}
				if string(got) != wantBody {
					t.Fatalf("remaining stage file %s = %q, want %q", entry.Name(), string(got), wantBody)
				}
				remainingPayloads[entry.Name()] = wantBody
			}
			if len(remainingPayloads) == 0 {
				t.Fatalf("remaining stage payload was removed despite lock identity change")
			}

			var nextReclaimedItems int
			var nextReclaimedBytes int64
			var nextSkippedForeign int
			nextCompleted := false
			for range 20 {
				report, err := gen.ReclaimStaging(t.Context())
				if err != nil {
					t.Fatalf("next scan ReclaimStaging() error = %v", err)
				}
				nextReclaimedItems += report.ReclaimedItems
				nextReclaimedBytes += report.ReclaimedBytes
				nextSkippedForeign += report.SkippedForeign
				if report.Complete {
					nextCompleted = true
					break
				}
			}
			if !nextCompleted {
				t.Fatalf("next scan did not complete")
			}
			if nextReclaimedItems != 0 || nextReclaimedBytes != 0 || nextSkippedForeign == 0 {
				t.Fatalf("next scan reclaimed=(%d items, %d bytes) skippedForeign=%d, want (0, 0) and SkippedForeign>0", nextReclaimedItems, nextReclaimedBytes, nextSkippedForeign)
			}
			if info, err := os.Lstat(stageDir); err != nil || !info.IsDir() {
				t.Fatalf("stage directory was removed or altered on next scan: info=%v err=%v", info, err)
			}
			for name, wantBody := range remainingPayloads {
				got, err := os.ReadFile(filepath.Join(stageDir, name))
				if err != nil {
					t.Fatalf("remaining payload %s missing after next scan: %v", name, err)
				}
				if string(got) != wantBody {
					t.Fatalf("remaining payload %s after next scan = %q, want %q", name, string(got), wantBody)
				}
			}

			restarted, err := NewWorkerArtifacts(gen.service, root)
			if err != nil {
				t.Fatalf("NewWorkerArtifacts() error = %v", err)
			}
			t.Cleanup(func() { _ = restarted.Close() })
			restartedReport, err := restarted.ReclaimStaging(t.Context())
			if err != nil {
				t.Fatalf("restarted ReclaimStaging() error = %v", err)
			}
			if !restartedReport.Complete || restartedReport.ReclaimedItems != 0 || restartedReport.ReclaimedBytes != 0 || restartedReport.SkippedForeign == 0 {
				t.Fatalf("restarted report = %+v, want Complete=true ReclaimedItems=0 ReclaimedBytes=0 SkippedForeign>0", restartedReport)
			}
			if info, err := os.Lstat(stageDir); err != nil || !info.IsDir() {
				t.Fatalf("stage directory was removed or altered after restart: info=%v err=%v", info, err)
			}
			for name, wantBody := range remainingPayloads {
				got, err := os.ReadFile(filepath.Join(stageDir, name))
				if err != nil {
					t.Fatalf("remaining payload %s missing after restart: %v", name, err)
				}
				if string(got) != wantBody {
					t.Fatalf("remaining payload %s after restart = %q, want %q", name, string(got), wantBody)
				}
			}
		})
	})

	t.Run("stale lock cleanup makes progress despite over 128 remaining generations", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name             string
			controllerSubdir bool
		}{
			{name: "installation_root", controllerSubdir: false},
			{name: "controller_subdir", controllerSubdir: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				base, _, _ := workerArtifactFixture(t)
				t.Cleanup(func() { _ = base.Close() })
				installRoot := base.root
				gen := base
				stageRoot := installRoot
				if tc.controllerSubdir {
					svc := *base.service
					var err error
					gen, err = NewControllerWorkerArtifacts(&svc, installRoot, filepath.Join(installRoot, "controller-2001"))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = gen.Close() })
					stageRoot = filepath.Join(installRoot, "controller-1001")
					if err := os.MkdirAll(stageRoot, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				staleLockBody := []byte("pid=999999\nhostname=test\nstarted_at=2026-01-01T00:00:00Z\n")

				const remainingWithLock = maxTrackedPassRemainingGens + 12
				var preservedLocks []string
				for i := range remainingWithLock {
					genID := fmt.Sprintf("000000000000%04x", i+1)
					stageDir := filepath.Join(stageRoot, stagingInstallNamePrefix(gen.installationID, genID)+"keep")
					if err := os.MkdirAll(stageDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := writeInstallStageBinding(stageDir, gen.installationID, genID); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(stageDir, "unexpected.txt"), []byte("keep"), 0o600); err != nil {
						t.Fatal(err)
					}
					lockPath := stagingLockPath(stageRoot, gen.installationID, genID)
					if err := os.WriteFile(lockPath, staleLockBody, 0o600); err != nil {
						t.Fatal(err)
					}
					preservedLocks = append(preservedLocks, lockPath)
				}
				for i := range maxTrackedPassRemainingGens + 5 {
					genID := fmt.Sprintf("100000000000%04x", i+1)
					stageDir := filepath.Join(stageRoot, stagingInstallNamePrefix(gen.installationID, genID)+"nolock")
					if err := os.MkdirAll(stageDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(stageDir, projectName), []byte("no-lock"), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				reclaimableGenID := "ffffffffffffffff"
				reclaimableDir := filepath.Join(stageRoot, stagingInstallNamePrefix(gen.installationID, reclaimableGenID)+"abandoned")
				if err := os.MkdirAll(reclaimableDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := writeInstallStageBinding(reclaimableDir, gen.installationID, reclaimableGenID); err != nil {
					t.Fatal(err)
				}
				reclaimablePayload := []byte("abandoned-worker-binary-payload")
				if err := os.WriteFile(filepath.Join(reclaimableDir, projectName), reclaimablePayload, 0o700); err != nil {
					t.Fatal(err)
				}
				reclaimableLock := stagingLockPath(stageRoot, gen.installationID, reclaimableGenID)
				if err := os.WriteFile(reclaimableLock, staleLockBody, 0o600); err != nil {
					t.Fatal(err)
				}

				gen.stageScanBudget = 64
				gen.stageReclaimBudget = 16
				var reclaimedItems int
				var reclaimedBytes int64
				var completedScans int
				for range 200 {
					report, err := gen.ReclaimStaging(t.Context())
					if err != nil {
						t.Fatalf("ReclaimStaging() error = %v", err)
					}
					reclaimedItems += report.ReclaimedItems
					reclaimedBytes += report.ReclaimedBytes
					if report.Complete {
						completedScans++
						if _, err := os.Stat(reclaimableLock); errors.Is(err, os.ErrNotExist) {
							break
						}
					}
				}
				if reclaimedItems != 1 || reclaimedBytes != int64(len(reclaimablePayload)) {
					t.Fatalf("reclaimed = (%d items, %d bytes), want (1, %d)", reclaimedItems, reclaimedBytes, len(reclaimablePayload))
				}
				if _, err := os.Stat(reclaimableDir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("reclaimable stage still exists: %v", err)
				}
				if _, err := os.Stat(reclaimableLock); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("reclaimable stale lock still exists after %d full scans: %v", completedScans, err)
				}
				for _, lockPath := range preservedLocks {
					if _, err := os.Stat(lockPath); err != nil {
						t.Fatalf("lock for preserved remaining stage %s was removed: %v", lockPath, err)
					}
				}
			})
		}
	})
}
