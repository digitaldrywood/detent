package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestSchedulerEnrolledReleaseAdvance(t *testing.T) {
	t.Parallel()
	for _, versions := range [][2]string{{"1.0.1", "1.0.2"}, {"2.0.1", "2.0.2"}} {
		for _, owner := range []string{"enrolled", "pending owner"} {
			t.Run(versions[0]+"/"+owner, func(t *testing.T) {
				t.Parallel()
				config, _, publish := enrolledSignedReleaseFixture(t)
				service := config.Updater.(*Service)
				binary := service.cfg.ExecutablePath
				running := config.RunningBuild
				now := running.ObservedAt
				publish(versions[0])
				scheduler, err := NewScheduler(config)
				if err != nil {
					t.Fatal(err)
				}
				observed := scheduler.EnrolledUpdate(t.Context(), running, nil)
				request := runnerauth.UpdateRequest{ID: "follow-" + versions[0], Service: "detent", Release: true, FollowHub: true, Version: versions[0], ExpectedBuildRevision: observed.Revision, RequestedAt: now}
				if owner == "pending owner" {
					scheduler.setEnrolledReceipt(&runnerauth.UpdateReceipt{Request: request, Status: "applying", ObservedAt: now})
					if err := scheduler.persistCurrentState(); err != nil {
						t.Fatal(err)
					}
					publish(versions[1])
					applied, err := scheduler.ApplyRelease(t.Context(), true)
					if err != nil || applied.Action != ActionUpdated || applied.LatestVersion != versions[0] {
						t.Fatalf("apply: %+v %v", applied, err)
					}
				} else {
					scheduler.cfg.ReserveIdle = func(context.Context) (func(), bool) {
						publish(versions[1])
						return func() {}, true
					}
					observed = scheduler.EnrolledUpdate(t.Context(), running, &request)
					if observed == nil || observed.Validate() != nil || observed.Receipt == nil || observed.Receipt.Status != "restart_requested" {
						t.Fatalf("enrolled apply: %+v", observed)
					}
				}
				state, found, err := loadSchedulerState(config.StatePath)
				if err != nil || !found {
					t.Fatalf("successful producer wrote unreadable receipt: %v", err)
				}
				if state.EnrolledReceipt.Request != request || state.EnrolledReceipt.Applied.Version != versions[0] {
					t.Fatalf("apply lost authorized target: %+v", state.EnrolledReceipt)
				}
				installed, err := os.ReadFile(binary)
				if err != nil || string(installed) != "version: v"+versions[0]+"\ncommit: "+testUpdatedCommit+"\n" {
					t.Fatalf("installed wrong release: %q %v", installed, err)
				}
				sum := sha256.Sum256(installed)
				running.Version, running.Commit, running.SHA256 = versions[0], testUpdatedCommit, hex.EncodeToString(sum[:])
				running.VerifiedRelease = state.EnrolledReceipt.Applied.VerifiedRelease
				config.RunningBuild = running
				resumed, err := NewScheduler(config)
				if err != nil {
					t.Fatal(err)
				}
				after := resumed.EnrolledUpdate(t.Context(), running, nil)
				if !after.Supported || after.Validate() != nil || after.Receipt == nil || after.Receipt.Status != "running" || after.Receipt.Request != request {
					t.Fatalf("restart lost receipt: %+v", after)
				}
			})
		}
	}
}

func enrolledSignedReleaseFixture(t *testing.T) (SchedulerConfig, *workerReleaseFixture, func(string) Release) {
	t.Helper()
	artifacts, fixture, publish := workerArtifactFixture(t)
	service := artifacts.service
	root := t.TempDir()
	binary := filepath.Join(root, "detent")
	lock := filepath.Join(root, "install.lock")
	if err := os.WriteFile(binary, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("binary="+binary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service.cfg.ExecutablePath = binary
	service.cfg.Env = map[string]string{"DETENT_INSTALL_LOCK": lock}
	now := time.Now().UTC()
	running := runnerauth.BuildEvidence{Version: "1.0.0", Commit: testPreviousCommit, Source: "release", SHA256: strings.Repeat("a", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
	config := SchedulerConfig{CheckInterval: time.Hour, StatePath: filepath.Join(root, "scheduler.json"), Updater: service, RunningBuild: running,
		ReserveIdle: func(context.Context) (func(), bool) { return func() {}, true },
		ReserveDrain: func(context.Context) (func(), error) {
			t.Fatal("routine update drained active work")
			return nil, ErrRefused
		},
		RequestRestart: func(string) bool { return true },
	}
	return config, fixture, publish
}

func TestSchedulerEnrolledLegacyReleaseAdvance(t *testing.T) {
	t.Parallel()
	for _, owner := range []string{"enrolled", "automatic", "worker scheduler", "lifecycle worker scheduler"} {
		automatic := owner == "automatic"
		workerDiscovery := owner == "worker scheduler"
		lifecycleWorker := owner == "lifecycle worker scheduler"
		for _, failure := range []string{"", "signature", "source outage", "checksum", "provenance", "platform", "digest", "commit", "binary identity", "private source", "unverified", "pinned request", "older applied release", "conflicting target", "invalid receipt", "missing verifier", "running drift"} {
			if (automatic || workerDiscovery || lifecycleWorker) && failure != "" && failure != "signature" && failure != "source outage" {
				continue
			}
			name := owner + "/" + failure
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				config, fixture, publish := enrolledSignedReleaseFixture(t)
				service := config.Updater.(*Service)
				publish("1.0.1")
				release := publish("1.0.2")
				applied, err := service.Apply(t.Context(), ApplyOptions{AssumeYes: true, FollowHub: true, ExpectedVersion: "1.0.2"})
				if err != nil || applied.Action != ActionUpdated || !applied.VerifiedRelease {
					t.Fatalf("legacy signed install: %+v %v", applied, err)
				}
				now := config.RunningBuild.ObservedAt
				config.Now = func() time.Time { return now }
				config.Enabled = automatic
				restarts := 0
				if workerDiscovery || lifecycleWorker {
					config.WorkerArtifacts, err = NewWorkerArtifacts(service, t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
				}
				if lifecycleWorker {
					config.ReserveDrain = schedulerDrainReservation
					config.RequestRestart = func(string) bool {
						restarts++
						return true
					}
				}
				request := runnerauth.UpdateRequest{ID: "legacy-follow", Service: "detent", Release: true, FollowHub: true, Version: "1.0.1", ExpectedBuildRevision: strings.Repeat("b", 64), RequestedAt: now}
				evidence := runnerauth.BuildEvidence{Version: "1.0.2", Commit: applied.LatestCommit, Source: "release", SHA256: applied.BinarySHA256, OS: "linux", Architecture: "amd64", VerifiedRelease: true, ObservedAt: now}
				receipt := runnerauth.UpdateReceipt{Request: request, Status: "applied", Applied: &evidence, ObservedAt: now}
				config.RunningBuild = evidence
				config.RunningBuild.Source, config.RunningBuild.VerifiedRelease = "unknown", false
				signature := fixture.downloads[release.Assets[2].BrowserDownloadURL]
				switch failure {
				case "source outage":
					fixture.listErr = errors.New("release source unavailable")
				case "signature":
					fixture.downloads[release.Assets[2].BrowserDownloadURL] = []byte("invalid signature")
				case "checksum":
					fixture.downloads[release.Assets[0].BrowserDownloadURL] = []byte("corrupt archive")
				case "provenance":
					fixture.downloads[release.Assets[3].BrowserDownloadURL] = testReleaseProvenance(t, "v2.0.0", testUpdatedCommit)
				case "platform":
					evidence.Architecture = "arm64"
					config.RunningBuild.Architecture = evidence.Architecture
				case "digest":
					evidence.SHA256 = strings.Repeat("c", 64)
					config.RunningBuild.SHA256 = evidence.SHA256
				case "commit":
					evidence.Commit = strings.Repeat("c", 40)
					config.RunningBuild.Commit = evidence.Commit
				case "binary identity":
					service.cfg.BinaryVerifier = func(context.Context, string) (string, error) {
						return "version: v1.0.1\ncommit: " + testUpdatedCommit + "\n", nil
					}
				case "private source":
					config.RunningBuild.Source = "private_patched_source"
				case "unverified":
					evidence.VerifiedRelease = false
				case "pinned request":
					receipt.Request.FollowHub = false
				case "older applied release":
					receipt.Request.Version = "1.0.3"
				case "conflicting target":
					target := evidence
					target.Version = "1.0.1"
					receipt.VerifiedTarget = &target
				case "invalid receipt":
					receipt.Request.ExpectedBuildRevision = "invalid"
				case "missing verifier":
					config.Updater = &schedulerUpdaterStub{}
				case "running drift":
					config.RunningBuild.SHA256 = strings.Repeat("c", 64)
				}
				raw, err := json.Marshal(schedulerState{Schema: schedulerStateSchema, LastCheckAt: now, EnrolledReceipt: &receipt})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(config.StatePath, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				downloadsBeforeStartup := make(map[string]int)
				for url, count := range fixture.downloadsByURL {
					downloadsBeforeStartup[url] = count
				}
				fixture.list = func() { t.Error("scheduler construction accessed release source") }
				scheduler, err := NewScheduler(config)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(fixture.downloadsByURL, downloadsBeforeStartup) {
					t.Fatal("scheduler construction downloaded legacy release evidence")
				}
				fixture.list = nil
				var lifecycleStates []runnerauth.LifecycleState
				if lifecycleWorker {
					scheduler.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, _, _, _ string) error {
						lifecycleStates = append(lifecycleStates, state)
						return nil
					})
					prepErr := scheduler.PrepareWorkers(t.Context())
					if (prepErr != nil) != (failure != "") {
						t.Fatalf("PrepareWorkers() error = %v, wantErr=%t", prepErr, failure != "")
					}
					scheduler.Run(t.Context())
				}
				observed := scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, nil)
				if automatic || workerDiscovery {
					if observed.Supported || observed.Receipt != nil {
						t.Fatalf("legacy evidence trusted before a release check: %+v", observed)
					}
					_, checkErr := scheduler.CheckNow(t.Context())
					if (checkErr != nil) != (failure != "") {
						t.Fatalf("legacy release check: %v", checkErr)
					}
					observed = scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, nil)
				}
				if failure != "" {
					if observed == nil || observed.Supported || observed.Receipt != nil || observed.Running.VerifiedRelease {
						t.Fatalf("untrusted legacy receipt accepted: %+v", observed)
					}
					scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, &request)
					unchanged, err := os.ReadFile(config.StatePath)
					if err != nil || !bytes.Equal(unchanged, raw) {
						t.Fatalf("untrusted history changed: %s %v", unchanged, err)
					}
					if failure != "signature" && failure != "source outage" {
						return
					}
					downloadsAfterFailure := fixture.downloadsByURL[release.Assets[1].BrowserDownloadURL]
					fixture.downloads[release.Assets[2].BrowserDownloadURL] = signature
					fixture.listErr = nil
					for range 2 {
						if report := scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, nil); report.Supported {
							t.Fatal("receipt retried outside the release check cadence")
						}
						scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, &request)
					}
					if fixture.downloadsByURL[release.Assets[1].BrowserDownloadURL] != downloadsAfterFailure {
						t.Fatal("enrolled observation repeated legacy downloads before the next check")
					}
					now = now.Add(config.CheckInterval)
					if automatic || workerDiscovery {
						if _, err := scheduler.CheckNow(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
					observed = scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, nil)
				}
				if observed == nil || !observed.Supported || observed.Validate() != nil || !observed.Running.VerifiedRelease || observed.Receipt == nil || observed.Receipt.Status != "running" || observed.Receipt.Request != request || !reflect.DeepEqual(observed.Receipt.Applied, &evidence) {
					t.Fatalf("legacy recovery lost original request or actual artifact: %+v", observed)
				}
				persisted, found, err := loadSchedulerState(config.StatePath)
				if err != nil || !found || persisted.EnrolledReceipt.Request != request || !reflect.DeepEqual(persisted.EnrolledReceipt.Applied, &evidence) {
					t.Fatalf("legacy recovery did not persist truthful history: %+v %v", persisted, err)
				}
				installed, err := os.ReadFile(service.cfg.ExecutablePath)
				if err != nil || string(installed) != "version: v1.0.2\ncommit: "+testUpdatedCommit+"\n" {
					t.Fatalf("recovery changed installed artifact: %q %v", installed, err)
				}
				fixture.list = func() { t.Error("verified legacy receipt scheduled another recovery check") }
				now = now.Add(config.CheckInterval)
				if report := scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, nil); !report.Supported || report.Receipt.Status != "running" {
					t.Fatalf("verified legacy receipt was not retained: %+v", report)
				}
				if lifecycleWorker {
					fixture.list = nil
					publish("1.0.3")
					nextOffer := runnerauth.UpdateRequest{ID: "hub-offer-1.0.3", Service: "detent", Release: true, Version: "1.0.3", ExpectedBuildRevision: observed.Revision, RequestedAt: now}
					result := scheduler.EnrolledUpdate(t.Context(), config.RunningBuild, &nextOffer)
					if result == nil || result.Receipt == nil || result.Receipt.Status != "restart_requested" || result.Receipt.Applied == nil || result.Receipt.Applied.Version != "1.0.3" || restarts != 1 {
						t.Fatalf("later Hub offer ignored after legacy receipt recovery: restarts=%d result=%+v", restarts, result)
					}
					if !slices.Equal(lifecycleStates, []runnerauth.LifecycleState{runnerauth.LifecycleDraining, runnerauth.LifecycleUpdating, runnerauth.LifecycleUpdating, runnerauth.LifecycleShuttingDown}) {
						t.Fatalf("later Hub offer lifecycle transitions = %v", lifecycleStates)
					}
					upgraded, err := os.ReadFile(service.cfg.ExecutablePath)
					if err != nil || string(upgraded) != "version: v1.0.3\ncommit: "+testUpdatedCommit+"\n" {
						t.Fatalf("later Hub offer did not install 1.0.3: %q %v", upgraded, err)
					}
				}
			})
		}
	}
}

func TestSchedulerEnrolledUpdate(t *testing.T) {
	for _, test := range []struct {
		name           string
		pending        bool
		stale          bool
		unavailable    bool
		restart        bool
		applyError     error
		want           string
		calls          int
		follow         bool
		urgent         bool
		version        string
		runningVersion string
		lastApplied    string
		nextVersion    string
		nextWant       string
		logged         bool
		release        bool
		prior          bool
	}{
		{name: "restart declined", want: "uncertain", calls: 1, logged: true},
		{name: "detached replacement remains pending", pending: true, restart: true, want: "uncertain", calls: 1},
		{name: "restart requested", restart: true, want: "restart_requested", calls: 1},
		{name: "urgent release bypasses discovery and automatic opt outs", urgent: true, restart: true, want: "restart_requested", calls: 1},
		{name: "urgent equal version does not drain", urgent: true, version: "1.2.3", want: "refused"},
		{name: "urgent older version does not drain", urgent: true, version: "1.2.2", want: "refused"},
		{name: "urgent release preserves a newer applied artifact awaiting restart", urgent: true, lastApplied: "1.2.5", want: "refused"},
		{name: "Hub follows without automatic opt ins or latest discovery", follow: true, restart: true, want: "restart_requested", calls: 1},
		{name: "equivalent urgent request retains Hub apply", follow: true, restart: true, want: "restart_requested", calls: 1, nextVersion: "1.2.4", nextWant: "restart_requested"},
		{name: "equivalent urgent request retains detached target", follow: true, pending: true, restart: true, want: "uncertain", calls: 1, nextVersion: "1.2.4", nextWant: "uncertain"},
		{name: "older urgent request retains newer applied artifact", follow: true, restart: true, want: "restart_requested", calls: 1, nextVersion: "1.2.2", nextWant: "refused"},
		{name: "urgent request equal to running retains newer applied artifact", follow: true, restart: true, want: "restart_requested", calls: 1, nextVersion: "1.2.3", nextWant: "refused"},
		{name: "Hub equal patched version does not drain", follow: true, version: "1.2.3", want: "refused"},
		{name: "operator repairs equal unverified release", release: true, version: "1.2.3", restart: true, want: "restart_requested", calls: 1},
		{name: "Hub repairs equal unverified release", follow: true, release: true, prior: true, version: "1.2.3", restart: true, want: "restart_requested", calls: 1},
		{name: "operator repairs prefixed unverified release", release: true, version: "1.2.3", runningVersion: "v1.2.3", restart: true, want: "restart_requested", calls: 1},
		{name: "Hub repairs prefixed unverified release", follow: true, release: true, prior: true, version: "1.2.3", runningVersion: "v1.2.3", restart: true, want: "restart_requested", calls: 1},
		{name: "prefixed repair refuses stale revision", follow: true, release: true, version: "1.2.3", runningVersion: "v1.2.3", stale: true, want: "refused"},
		{name: "same version repair retains newer installed artifact", follow: true, release: true, version: "1.2.3", lastApplied: "1.2.5", want: "refused"},
		{name: "same version repair refuses stale revision", follow: true, release: true, version: "1.2.3", stale: true, want: "refused"},
		{name: "Hub older version does not drain", follow: true, version: "1.2.2", want: "refused"},
		{name: "Hub follow refuses stale build", follow: true, stale: true, want: "refused"},
		{name: "stale observed build", stale: true, want: "refused"},
		{name: "missing restart owner", unavailable: true, want: "refused"},
		{name: "private refusal redacted", applyError: errors.New("/private/credentials/token=secret"), want: "refused", calls: 1, logged: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC()
			running := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), Source: "private_patched_source", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
			if test.runningVersion != "" {
				running.Version = test.runningVersion
			}
			updater := &schedulerUpdaterStub{checkStatus: Status{UpdateAvailable: true, LatestVersion: "1.2.4"}, applyStatus: Status{Action: ActionUpdated, LatestVersion: "1.2.4", LatestCommit: strings.Repeat("c", 40), BinarySHA256: strings.Repeat("d", 64), VerifiedRelease: true}, applyErr: test.applyError}
			if test.release {
				running.Source = "release"
				updater.applyStatus.LatestVersion = test.version
			}
			updater.applyStatus.ReplacementPending = test.pending
			if test.urgent || test.follow {
				updater.checkStatus = Status{}
			}
			if test.applyError != nil {
				updater.applyStatus.Action = ActionRefused
			}
			reservations, restarts := 0, 0
			var logs bytes.Buffer
			config := SchedulerConfig{Logger: slog.New(slog.NewTextHandler(&logs, nil)), CheckInterval: time.Hour, StatePath: filepath.Join(t.TempDir(), "scheduler.json"), Updater: updater, RunningBuild: running,
				LastAppliedVersion: test.lastApplied,
				ReserveIdle:        func(context.Context) (func(), bool) { reservations++; return func() {}, true },
				ReserveDrain: func(context.Context) (func(), error) {
					t.Fatal("routine request drained runner")
					return nil, ErrRefused
				}, RequestRestart: func(string) bool { restarts++; return test.restart }, Now: func() time.Time { return now }}
			if test.unavailable {
				config.RequestRestart = nil
			}
			if test.prior {
				previous := &runnerauth.UpdateReceipt{Request: runnerauth.UpdateRequest{ID: "previous-refused", Service: "detent", Version: test.version, Release: true, FollowHub: true, ExpectedBuildRevision: strings.Repeat("e", 64), RequestedAt: now.Add(-time.Hour)}, Status: "refused", FailureReason: enrolledTargetRefusal, ObservedAt: now.Add(-time.Minute)}
				if err := saveSchedulerState(config.StatePath, schedulerState{LastCheckAt: now, EnrolledReceipt: previous}); err != nil {
					t.Fatal(err)
				}
			}
			scheduler, err := NewScheduler(config)
			if err != nil {
				t.Fatal(err)
			}
			observed := scheduler.EnrolledUpdate(t.Context(), running, nil)
			if observed.Validate() != nil || observed.Running.Source != running.Source || observed.Running.VerifiedRelease {
				t.Fatalf("initial evidence=%+v", observed)
			}
			request := runnerauth.UpdateRequest{RequestedAt: now, ID: "update-test", Service: "detent", ExpectedBuildRevision: observed.Revision, Version: "1.2.4", Release: true, FollowHub: test.follow}
			if test.version != "" {
				request.Version = test.version
			}
			if test.urgent {
				request.Urgent = true
				request.ExpectedBuildRevision = ""
			}
			if test.stale {
				request.ExpectedBuildRevision = strings.Repeat("e", 64)
			}
			observed = scheduler.EnrolledUpdate(t.Context(), running, &request)
			if observed == nil || observed.Validate() != nil || observed.Receipt == nil || observed.Receipt.Status != test.want {
				t.Fatalf("receipt=%+v", observed)
			}
			if test.prior && (observed.Receipt.PreviousFailure == nil || observed.Receipt.PreviousFailure.Request.ID != "previous-refused" || observed.Receipt.PreviousFailure.FailureReason != enrolledTargetRefusal) {
				t.Fatalf("repair lost refusal history: %+v", observed.Receipt)
			}
			repeated := scheduler.EnrolledUpdate(t.Context(), running, &request)
			if repeated.Receipt.Status != test.want || updater.applyCalls != test.calls || reservations != test.calls {
				t.Fatalf("repeat receipt=%+v calls/reservations=%d/%d", repeated, updater.applyCalls, reservations)
			}
			if got := strings.Count(logs.String(), "enrolled runner update not applied"); got != map[bool]int{true: 1}[test.logged] {
				t.Fatalf("refusal logged %d times: %s", got, logs.String())
			}
			if test.logged && (!strings.Contains(logs.String(), "failure_reason=") || (test.applyError != nil) != strings.Contains(logs.String(), "error=")) {
				t.Fatalf("refusal log lacks failure reason or error: %s", logs.String())
			}
			if test.calls == 0 {
				now = now.Add(config.CheckInterval)
				delayed := scheduler.EnrolledUpdate(t.Context(), running, &request)
				if delayed.Receipt.Status != "refused" || delayed.Receipt.FailureReason == "" || updater.applyCalls != 0 || reservations != 0 {
					t.Fatalf("invalid target became retryable: %+v calls/reservations=%d/%d", delayed.Receipt, updater.applyCalls, reservations)
				}
			}
			if test.calls == 1 && test.applyError == nil && restarts != 1 {
				t.Fatalf("restart owner calls=%d", restarts)
			}
			if test.calls == 1 && (updater.applyOptions[0].FollowHub != test.follow || updater.applyOptions[0].Urgent != test.urgent || updater.applyOptions[0].ExpectedVersion != request.Version) {
				t.Fatalf("lost selected release: %+v", updater.applyOptions[0])
			}
			raw, err := json.Marshal(observed)
			if err != nil || strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "/private") {
				t.Fatalf("unsafe evidence=%s error=%v", raw, err)
			}
			var nextRequest *runnerauth.UpdateRequest
			if test.nextVersion != "" {
				before, found, err := loadSchedulerState(config.StatePath)
				if err != nil || !found {
					t.Fatalf("load installer receipt: found=%t error=%v", found, err)
				}
				now = now.Add(time.Minute)
				nextRequest = &runnerauth.UpdateRequest{RequestedAt: now, ID: "update-urgent", Service: "detent", Version: test.nextVersion, Release: true, Urgent: true}
				for range 2 {
					next := scheduler.EnrolledUpdate(t.Context(), running, nextRequest)
					if next == nil || next.Validate() != nil || next.Receipt.Status != test.nextWant || updater.applyCalls != 1 || reservations != 1 || restarts != 1 {
						t.Fatalf("interleaved receipt=%+v calls/reservations/restarts=%d/%d/%d", next, updater.applyCalls, reservations, restarts)
					}
					if test.nextWant == "refused" {
						if next.Receipt.Request != *nextRequest || next.Receipt.FailureReason == "" || next.Receipt.Applied != nil || next.Receipt.VerifiedTarget != nil {
							t.Fatalf("invalid target lacks truthful refusal: %+v", next.Receipt)
						}
					} else if !reflect.DeepEqual(next.Receipt, observed.Receipt) {
						t.Fatalf("equivalent request replaced installer receipt: got %+v want %+v", next.Receipt, observed.Receipt)
					}
				}
				persisted, found, err := loadSchedulerState(config.StatePath)
				if err != nil || !found || !reflect.DeepEqual(persisted.EnrolledReceipt, before.EnrolledReceipt) {
					t.Fatalf("interleaved request lost persisted proof: %+v error=%v", persisted.EnrolledReceipt, err)
				}
			}
			resumedRunning := running
			if observed.Receipt.VerifiedTarget != nil {
				resumedRunning = *observed.Receipt.VerifiedTarget
			}
			if observed.Receipt.Applied != nil {
				resumedRunning = *observed.Receipt.Applied
			}
			resumedRunning.VerifiedRelease = observed.Receipt.Applied != nil || observed.Receipt.VerifiedTarget != nil
			if resumedRunning.VerifiedRelease {
				resumedRunning.Source = "release"
			}
			config.RunningBuild = resumedRunning
			resumed, err := NewScheduler(config)
			if err != nil {
				t.Fatal(err)
			}
			after := resumed.EnrolledUpdate(t.Context(), resumedRunning, &request)
			expected := test.want
			if observed.Receipt.Applied != nil || observed.Receipt.VerifiedTarget != nil {
				expected = "running"
			}
			if after.Receipt.Status != expected || after.Validate() != nil || updater.applyCalls != test.calls {
				t.Fatalf("restart receipt=%+v calls=%d", after, updater.applyCalls)
			}
			if test.prior && !reflect.DeepEqual(after.Receipt.PreviousFailure, observed.Receipt.PreviousFailure) {
				t.Fatalf("restart lost refusal history: %+v", after.Receipt)
			}
			if observed.Receipt.Applied != nil || observed.Receipt.VerifiedTarget != nil {
				witnessed := resumed.EnrolledUpdate(t.Context(), resumedRunning, nil)
				if !witnessed.Supported || !witnessed.Running.VerifiedRelease || witnessed.Running.Source != "release" || witnessed.Receipt.Running == nil || witnessed.Receipt.Request != request || witnessed.Receipt.Applied.Commit != strings.Repeat("c", 40) || witnessed.Receipt.Applied.SHA256 != strings.Repeat("d", 64) {
					t.Fatalf("post-start verified running proof was not retained: %+v", witnessed)
				}
				driftRequest := request
				if nextRequest != nil && nextRequest.Version == request.Version {
					matching := resumed.EnrolledUpdate(t.Context(), resumedRunning, nextRequest)
					if matching.Receipt.Status != "running" || !matching.Running.VerifiedRelease || matching.Receipt.Request != *nextRequest || matching.Receipt.Applied == nil || !matching.Receipt.Applied.Matches(resumedRunning) || updater.applyCalls != 1 {
						t.Fatalf("equivalent post-start request lost verified proof: %+v", matching)
					}
					driftRequest = *nextRequest
				}
				newer := resumedRunning
				newer.Version = "1.2.5"
				newer.SHA256 = strings.Repeat("f", 64)
				drift := resumed.EnrolledUpdate(t.Context(), newer, nil)
				fleet := runnerauth.Runner{Binding: runnerauth.Binding{RunnerID: "runner"}, Health: "online", ConnectionHealth: "online", LastHeartbeatAt: now, Update: drift, Routing: runnerauth.Routing{UpdateRequest: &driftRequest}}
				fleet.Update.ReceivedAt = now
				if fleet.UpdateView(now).Status != "drifted" {
					t.Fatalf("later local update retained a pending remote request: %+v", fleet.UpdateView(now))
				}
				patched := resumedRunning
				patched.Source = "private_patched_source"
				patched.VerifiedRelease = false
				if resumed.EnrolledUpdate(t.Context(), patched, nil).Receipt.Status == "running" {
					t.Fatal("patched source claimed verified running release")
				}
				mismatched := resumedRunning
				mismatched.SHA256 = strings.Repeat("f", 64)
				mismatched.VerifiedRelease = false
				if report := resumed.EnrolledUpdate(t.Context(), mismatched, nil); report.Receipt.Status == "running" || report.Running.VerifiedRelease {
					t.Fatalf("mismatched artifact claimed verified running release: %+v", report)
				}
			}
		})
	}
}

func TestSchedulerEnrolledInterruptedReceipt(t *testing.T) {
	now := time.Now().UTC()
	running := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), SHA256: strings.Repeat("b", 64), Source: "release", OS: "linux", Architecture: "amd64", ObservedAt: now}
	request := runnerauth.UpdateRequest{RequestedAt: now, ID: "interrupted", Service: "detent", ExpectedBuildRevision: strings.Repeat("a", 64), Version: "1.2.4", Release: true}
	sameVersionRequest := request
	sameVersionRequest.Version = running.Version
	forged := running
	forged.VerifiedRelease = true
	path := filepath.Join(t.TempDir(), "scheduler.json")
	updater := &schedulerUpdaterStub{}
	config := SchedulerConfig{CheckInterval: time.Hour, StatePath: path, Updater: updater, RunningBuild: running, Now: func() time.Time { return now }}
	for _, test := range []struct {
		name    string
		receipt runnerauth.UpdateReceipt
		reason  string
		invalid bool
	}{
		{name: "unsigned running receipt cannot verify running build", receipt: runnerauth.UpdateReceipt{Request: sameVersionRequest, Status: "running", Applied: &forged, Running: &forged, ObservedAt: now}, reason: "Update did not restart into the verified build"},
		{name: "unsigned target receipt cannot verify running build", receipt: runnerauth.UpdateReceipt{Request: sameVersionRequest, Status: "uncertain", VerifiedTarget: &forged, ObservedAt: now}, reason: "Update did not restart into the verified build"},
		{name: "unsigned applied receipt cannot verify running build", receipt: runnerauth.UpdateReceipt{Request: sameVersionRequest, Status: "applied", Applied: &forged, ObservedAt: now}, reason: "Update did not restart into the verified build"},
		{name: "interrupted drain", receipt: runnerauth.UpdateReceipt{Request: request, Status: "draining", ObservedAt: now}, reason: "Update was interrupted before completion"},
		{name: "restart returned old build", receipt: runnerauth.UpdateReceipt{Request: request, Status: "applied", Applied: &runnerauth.BuildEvidence{Version: "1.2.4", Commit: strings.Repeat("c", 40), Source: "release", SHA256: strings.Repeat("d", 64), OS: "linux", Architecture: "amd64", VerifiedRelease: true, ObservedAt: now}, ObservedAt: now}, reason: "Update did not restart into the verified build"},
		{name: "detached replacement returned old build", receipt: runnerauth.UpdateReceipt{Request: request, Status: "uncertain", VerifiedTarget: &runnerauth.BuildEvidence{Version: "1.2.4", Commit: strings.Repeat("c", 40), Source: "release", SHA256: strings.Repeat("d", 64), OS: "linux", Architecture: "amd64", VerifiedRelease: true, ObservedAt: now}, ObservedAt: now}, reason: "Update did not restart into the verified build"},
		{name: "success without evidence cannot replace state", receipt: runnerauth.UpdateReceipt{Request: request, Status: "applied", ObservedAt: now}, invalid: true},
		{name: "conflicting target cannot replace state", receipt: runnerauth.UpdateReceipt{Request: request, Status: "applied", Applied: &runnerauth.BuildEvidence{Version: "1.2.5", Commit: strings.Repeat("c", 40), Source: "release", SHA256: strings.Repeat("d", 64), OS: "linux", Architecture: "amd64", VerifiedRelease: true, ObservedAt: now}, ObservedAt: now}, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.invalid {
				if err := saveSchedulerState(path, schedulerState{LastCheckAt: now}); err != nil {
					t.Fatal(err)
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := saveSchedulerState(path, schedulerState{LastCheckAt: now, EnrolledReceipt: &test.receipt}); err == nil {
					t.Fatal("invalid receipt was saved")
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("refused save replaced valid state: %s %v", after, err)
				}
				return
			}
			if err := saveSchedulerState(path, schedulerState{LastCheckAt: now, EnrolledReceipt: &test.receipt}); err != nil {
				t.Fatal(err)
			}
			scheduler, err := NewScheduler(config)
			if err != nil {
				t.Fatal(err)
			}
			report := scheduler.EnrolledUpdate(t.Context(), running, &test.receipt.Request)
			if report == nil || report.Running.VerifiedRelease || report.Receipt.Status != "uncertain" || report.Receipt.FailureReason != test.reason || updater.applyCalls != 0 {
				t.Fatalf("interrupted receipt=%+v", report)
			}
			persisted, found, err := loadSchedulerState(path)
			if err != nil || !found || persisted.EnrolledReceipt.FailureReason != test.reason {
				t.Fatalf("interrupted receipt was not persisted: %+v %v", persisted, err)
			}
		})
	}
	if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	scheduler, err := NewScheduler(config)
	if err != nil {
		t.Fatal(err)
	}
	report := scheduler.EnrolledUpdate(t.Context(), running, nil)
	if report == nil || report.Supported {
		t.Fatal("invalid receipt state advertised effect support")
	}
}

func TestSchedulerDevelopmentBuildSkipsDiscovery(t *testing.T) {
	for _, version := range []string{"operator-landed-ec4a9d45ff54", "develop", "dev"} {
		t.Run(version, func(t *testing.T) {
			now := time.Now().UTC()
			running := runnerauth.BuildEvidence{Version: version, Commit: strings.Repeat("a", 40), Source: "unknown", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
			updater := &schedulerUpdaterStub{checkErr: ErrRefused, applyStatus: Status{Action: ActionUpdated, LatestVersion: "1.2.4", LatestCommit: strings.Repeat("c", 40), BinarySHA256: strings.Repeat("d", 64), VerifiedRelease: true}}
			statePath := filepath.Join(t.TempDir(), "scheduler.json")
			reservations, restarts, waits := 0, 0, 0
			scheduler, err := NewScheduler(SchedulerConfig{Enabled: true, AutoApplyEnabled: true, CheckInterval: 15 * time.Second, RunningBuild: running, StatePath: statePath, Updater: updater,
				ReserveIdle: func(context.Context) (func(), bool) { reservations++; return func() {}, true },
				ReserveDrain: func(context.Context) (func(), error) {
					t.Fatal("routine development update drained runner")
					return nil, ErrRefused
				},
				RequestRestart: func(string) bool { restarts++; return true },
				Wait:           func(context.Context, time.Duration) bool { waits++; return false },
			})
			if err != nil {
				t.Fatal(err)
			}
			if status := scheduler.Status(); status.Enabled || status.State != "disabled" {
				t.Fatalf("unsupported build scheduled discovery: %+v", status)
			}
			scheduler.Run(t.Context())
			if _, err := scheduler.CheckNow(t.Context()); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				observed := scheduler.EnrolledUpdate(t.Context(), running, nil)
				if observed == nil || !observed.Supported || observed.Discovery != "unknown" || observed.Validate() != nil {
					t.Fatalf("explicit enrolled owner lost: %+v", observed)
				}
			}
			if status := scheduler.Status(); updater.checkCalls != 0 || waits != 0 || status.LastError != "" || status.LastCheckAt != nil {
				t.Fatalf("unsupported discovery calls=%d waits=%d status=%+v", updater.checkCalls, waits, status)
			}
			if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unsupported discovery persisted state: %v", err)
			}
			if _, err := scheduler.ApplyRelease(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			if updater.applyCalls != 1 || reservations != 1 || restarts != 1 || !updater.applyOptions[0].FromRelease {
				t.Fatalf("explicit release owner changed: applies=%d reservations=%d restarts=%d options=%+v", updater.applyCalls, reservations, restarts, updater.applyOptions)
			}
		})
	}
}

func TestSchedulerHubOwnedTarget(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("authorized=%t", allow), func(t *testing.T) {
			now := time.Now().UTC()
			running := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), Source: "release", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
			updater := &schedulerUpdaterStub{checkStatus: Status{LatestVersion: "1.2.9", UpdateAvailable: true}, applyStatus: Status{Action: ActionUpdated, LatestVersion: "1.2.2", LatestCommit: strings.Repeat("c", 40), BinarySHA256: strings.Repeat("d", 64), VerifiedRelease: true}}
			scheduler, err := NewScheduler(SchedulerConfig{CheckInterval: time.Hour, Updater: updater, RunningBuild: running, StatePath: filepath.Join(t.TempDir(), "state.json"), Now: func() time.Time { return now }, ReserveIdle: func(context.Context) (func(), bool) { return func() {}, true }, ReserveDrain: schedulerDrainReservation, RequestRestart: func(string) bool { return true }})
			if err != nil {
				t.Fatal(err)
			}
			states := []runnerauth.LifecycleState{}
			scheduler.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, reason, target, requestID string) error {
				states = append(states, state)
				if state == runnerauth.LifecycleUpdating && !allow {
					return ErrRefused
				}
				if state == runnerauth.LifecycleUpdating && (target != "1.2.2" || requestID != "hub-selected") {
					t.Errorf("authorized target=%s", target)
				}
				if state == runnerauth.LifecycleShuttingDown && (reason != "update" || target != "1.2.2") {
					t.Errorf("shutdown reason=%s target=%s", reason, target)
				}
				return nil
			})
			observation := scheduler.EnrolledUpdate(t.Context(), running, nil)
			request := runnerauth.UpdateRequest{ID: "hub-selected", Service: "detent", Version: "1.2.2", ExpectedBuildRevision: observation.Revision, Release: true, RequestedAt: now}
			observation = scheduler.EnrolledUpdate(t.Context(), running, &request)
			if !allow {
				if updater.applyCalls != 1 || observation.Receipt == nil || observation.Receipt.Status != "refused" || !slices.Equal(states, []runnerauth.LifecycleState{runnerauth.LifecycleDraining, runnerauth.LifecycleUpdating, runnerauth.LifecycleReady}) {
					t.Fatalf("rejected offer applied: calls=%d states=%v", updater.applyCalls, states)
				}
				redelivered := scheduler.EnrolledUpdate(t.Context(), running, &request)
				if updater.applyCalls != 1 || redelivered.Receipt == nil || redelivered.Receipt.Status != "refused" || !slices.Equal(states, []runnerauth.LifecycleState{runnerauth.LifecycleDraining, runnerauth.LifecycleUpdating, runnerauth.LifecycleReady}) {
					t.Fatalf("refused offer redelivered: calls=%d states=%v receipt=%+v", updater.applyCalls, states, redelivered.Receipt)
				}
				retryRequest := request
				retryRequest.ID = "hub-retry"
				retryRequest.RequestedAt = now.Add(time.Second)
				retried := scheduler.EnrolledUpdate(t.Context(), running, &retryRequest)
				if updater.applyCalls != 2 || retried.Receipt == nil || retried.Receipt.Status != "refused" || retried.Receipt.Request.ID != "hub-retry" || len(states) != 6 {
					t.Fatalf("hub-authorized retry ignored: calls=%d states=%v receipt=%+v", updater.applyCalls, states, retried.Receipt)
				}
				return
			}
			if updater.applyCalls != 1 || updater.applyOptions[0].ExpectedVersion != "1.2.2" || updater.applyOptions[0].FollowHub || !updater.applyOptions[0].ExactRelease || observation.Receipt == nil || observation.Receipt.Status != "restart_requested" {
				t.Fatalf("Hub target ignored: calls=%d observation=%+v", updater.applyCalls, observation)
			}
			if !slices.Equal(states, []runnerauth.LifecycleState{runnerauth.LifecycleDraining, runnerauth.LifecycleUpdating, runnerauth.LifecycleShuttingDown}) {
				t.Fatalf("update transitions=%v", states)
			}
			scheduler.EnrolledUpdate(t.Context(), running, &request)
			if updater.applyCalls != 1 {
				t.Fatal("settled Hub request applied again")
			}
		})
	}
}

func TestSchedulerDeferredRestartReportsInstalledVersion(t *testing.T) {
	for _, offer := range []string{"1.2.4", "1.2.5"} {
		t.Run("offer="+offer, func(t *testing.T) {
			now := time.Now().UTC()
			running := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), Source: "release", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
			updater := &schedulerUpdaterStub{applyStatus: Status{Action: ActionUpdated, LatestVersion: "1.2.4", LatestCommit: strings.Repeat("c", 40), BinarySHA256: strings.Repeat("d", 64), VerifiedRelease: true, Binary: "installed-controller"}}
			var restarts []string
			restartAvailable := false
			scheduler, err := NewScheduler(SchedulerConfig{
				CheckInterval: time.Hour, Updater: updater, RunningBuild: running, StatePath: filepath.Join(t.TempDir(), "state.json"),
				Now:          func() time.Time { return now },
				ReserveIdle:  func(context.Context) (func(), bool) { return func() {}, true },
				ReserveDrain: schedulerDrainReservation,
				RequestRestart: func(binary string) bool {
					restarts = append(restarts, binary)
					return restartAvailable
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			var shutdownTargets []string
			hubState := runnerauth.LifecycleReady
			hubTransitionAt := now
			expireHub := func(at time.Time) {
				if hubState == runnerauth.LifecycleShuttingDown && !at.Before(hubTransitionAt.Add(runnerauth.RunnerReadyTimeout)) {
					hubState = runnerauth.LifecycleStopped
					hubTransitionAt = at
				}
			}
			scheduler.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, _, target, _ string) error {
				expireHub(now)
				if hubState == runnerauth.LifecycleStopped {
					return errors.New("lifecycle transition refused: stopped")
				}
				hubState = state
				hubTransitionAt = now
				if state == runnerauth.LifecycleShuttingDown {
					shutdownTargets = append(shutdownTargets, target)
				}
				return nil
			})
			observation := scheduler.EnrolledUpdate(t.Context(), running, nil)
			request := runnerauth.UpdateRequest{ID: "first", Service: "detent", Version: "1.2.4", ExpectedBuildRevision: observation.Revision, Release: true, RequestedAt: now}
			scheduler.EnrolledUpdate(t.Context(), running, &request)
			if status := scheduler.Status(); status.State != "applied_restart_deferred" {
				t.Fatalf("expected installed release with deferred restart, got %+v", status)
			}
			if hubState != runnerauth.LifecycleReady {
				t.Fatalf("hub state after declined restart = %s, want %s", hubState, runnerauth.LifecycleReady)
			}
			now = now.Add(runnerauth.RunnerReadyTimeout + time.Second)
			expireHub(now)
			if hubState != runnerauth.LifecycleReady {
				t.Fatalf("hub state after ready timeout = %s, want %s", hubState, runnerauth.LifecycleReady)
			}
			updater.applyStatus = Status{}
			updater.applyErr = errors.New("release unavailable")
			request.ID, request.Version = "next", offer
			restartAvailable = true
			scheduler.EnrolledUpdate(t.Context(), running, &request)
			if hubState != runnerauth.LifecycleShuttingDown {
				t.Fatalf("hub state after retry restart = %s, want %s", hubState, runnerauth.LifecycleShuttingDown)
			}
			if !slices.Equal(shutdownTargets, []string{"1.2.4", "1.2.4"}) {
				t.Errorf("shutdown targets = %v, want the installed version on both attempts", shutdownTargets)
			}
			wantRestarts := []string{"installed-controller", "installed-controller"}
			if updater.applyCalls != 1 || !slices.Equal(restarts, wantRestarts) {
				t.Errorf("restart calls = %v, want %v", restarts, wantRestarts)
			}
		})
	}
}

type stubReceiptStore struct {
	receipt      *runnerauth.UpdateReceipt
	rejectSaves  int
	saveAttempts int
}

func (s *stubReceiptStore) Load() (*runnerauth.UpdateReceipt, error) {
	return cloneEnrolledReceipt(s.receipt), nil
}

func (s *stubReceiptStore) Save(receipt *runnerauth.UpdateReceipt) error {
	s.saveAttempts++
	if s.saveAttempts <= s.rejectSaves {
		return errors.New("hub receipt write rejected")
	}
	s.receipt = cloneEnrolledReceipt(receipt)
	return nil
}

func TestSchedulerEnrolledAlreadyOnTarget(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                   string
		runningVersion         string
		requestVersion         string
		lastApplied            string
		priorAdvancedFrom      string
		priorExecutionArtifact bool
		staleRevision          bool
		unsupported            bool
		priorStatus            string
		pendingTarget          bool
		rejectFirstSave        bool
		secondRequestID        string
		wantStatus             string
		wantReason             string
	}{
		{
			name:            "already on verified target resolves running",
			runningVersion:  "1.2.4",
			requestVersion:  "1.2.4",
			secondRequestID: "update-follow-hub-second",
			wantStatus:      "running",
		},
		{
			name:              "verified advanced follow-Hub release satisfies new target request without raw VerifiedRelease flag",
			runningVersion:    "1.2.4",
			requestVersion:    "1.2.4",
			priorAdvancedFrom: "1.2.3",
			wantStatus:        "running",
		},
		{
			name:                   "verified advanced follow-Hub execution artifact release retains signed proof across restart",
			runningVersion:         "1.2.4",
			requestVersion:         "1.2.4",
			priorAdvancedFrom:      "1.2.3",
			priorExecutionArtifact: true,
			wantStatus:             "running",
		},
		{
			name:           "already on verified target with stale revision after out-of-band rollout resolves running",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			staleRevision:  true,
			wantStatus:     "running",
		},
		{
			name:           "prefixed verified running version satisfies unprefixed request",
			runningVersion: "v1.2.4",
			requestVersion: "1.2.4",
			wantStatus:     "running",
		},
		{
			name:           "stale refused receipt for same request heals when already on verified target",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			staleRevision:  true,
			priorStatus:    "refused",
			wantStatus:     "running",
		},
		{
			name:            "rejected hub receipt save does not publish running until redelivery persists",
			runningVersion:  "1.2.4",
			requestVersion:  "1.2.4",
			staleRevision:   true,
			priorStatus:     "refused",
			rejectFirstSave: true,
			wantStatus:      "running",
		},
		{
			name:           "interrupted applying receipt reconciles to running on immediate redelivery after restart on verified target",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			staleRevision:  true,
			priorStatus:    "applying",
			wantStatus:     "running",
		},
		{
			name:           "pending replacement for same version with different commit survives redelivery until target runs",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			pendingTarget:  true,
			wantStatus:     "uncertain",
		},
		{
			name:           "unsupported runner still refuses even on target version",
			runningVersion: "1.2.4",
			requestVersion: "1.2.4",
			unsupported:    true,
			wantStatus:     "refused",
			wantReason:     enrolledTargetRefusal,
		},
		{
			name:           "incompatible target while behind Hub version still refuses",
			runningVersion: "1.2.3",
			requestVersion: "1.2.4",
			staleRevision:  true,
			wantStatus:     "refused",
			wantReason:     enrolledTargetRefusal,
		},
		{
			name:           "newer applied artifact awaiting restart is preserved",
			runningVersion: "1.2.3",
			requestVersion: "1.2.3",
			lastApplied:    "1.2.5",
			wantStatus:     "refused",
			wantReason:     enrolledTargetRefusal,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			running := runnerauth.BuildEvidence{
				Version:         test.runningVersion,
				Commit:          strings.Repeat("a", 40),
				Source:          "release",
				SHA256:          strings.Repeat("b", 64),
				OS:              "linux",
				Architecture:    "amd64",
				VerifiedRelease: true,
				ObservedAt:      now,
			}
			updater := &schedulerUpdaterStub{checkStatus: Status{Action: ActionUpToDate, LatestVersion: "1.2.4"}}
			reservations, restarts := 0, 0
			statePath := filepath.Join(t.TempDir(), "scheduler.json")
			config := SchedulerConfig{
				CheckInterval:      time.Hour,
				StatePath:          statePath,
				Updater:            updater,
				RunningBuild:       running,
				LastAppliedVersion: test.lastApplied,
				ReserveIdle:        func(context.Context) (func(), bool) { reservations++; return func() {}, true },
				ReserveDrain: func(context.Context) (func(), error) {
					t.Fatal("already-on-target update drained runner")
					return nil, ErrRefused
				},
				RequestRestart: func(string) bool { restarts++; return true },
				Now:            func() time.Time { return now },
			}
			var releaseFixture *workerReleaseFixture
			if test.priorAdvancedFrom != "" {
				signedCfg, fixture, publish := enrolledSignedReleaseFixture(t)
				releaseFixture = fixture
				service := signedCfg.Updater.(*Service)
				publish(test.priorAdvancedFrom)
				publish(test.runningVersion)
				applied, err := service.Apply(t.Context(), ApplyOptions{AssumeYes: true, FollowHub: true, ExpectedVersion: test.runningVersion})
				if err != nil || applied.Action != ActionUpdated || !applied.VerifiedRelease {
					t.Fatalf("legacy signed install: %+v %v", applied, err)
				}
				verifiedEvidence := runnerauth.BuildEvidence{
					Version:         test.runningVersion,
					Commit:          applied.LatestCommit,
					Source:          "release",
					SHA256:          applied.BinarySHA256,
					OS:              "linux",
					Architecture:    "amd64",
					VerifiedRelease: true,
					ObservedAt:      now.Add(-2 * time.Minute),
				}
				priorRequest := runnerauth.UpdateRequest{
					RequestedAt:           now.Add(-2 * time.Minute),
					ID:                    "legacy-follow-" + test.priorAdvancedFrom,
					Service:               "detent",
					ExpectedBuildRevision: strings.Repeat("b", 64),
					Version:               test.priorAdvancedFrom,
					Release:               true,
					FromRelease:           true,
					FollowHub:             true,
				}
				priorReceipt := &runnerauth.UpdateReceipt{
					ExecutionArtifact: test.priorExecutionArtifact,
					Request:           priorRequest,
					Status:            "applied",
					Applied:           &verifiedEvidence,
					ObservedAt:        now.Add(-2 * time.Minute),
				}
				statePath = signedCfg.StatePath
				if err := saveSchedulerState(statePath, schedulerState{LastCheckAt: now, EnrolledReceipt: priorReceipt}); err != nil {
					t.Fatal(err)
				}
				running = verifiedEvidence
				running.Source = "unknown"
				running.VerifiedRelease = false
				running.ObservedAt = now
				config = signedCfg
				config.RunningBuild = running
				config.Now = func() time.Time { return now }
				config.ReserveIdle = func(context.Context) (func(), bool) { reservations++; return func() {}, true }
				config.ReserveDrain = func(context.Context) (func(), error) {
					t.Fatal("already-on-target update drained runner")
					return nil, ErrRefused
				}
				config.RequestRestart = func(string) bool { restarts++; return true }
			}
			if test.unsupported {
				config.RequestRestart = nil
			}
			var receiptStore *stubReceiptStore
			if test.rejectFirstSave {
				receiptStore = &stubReceiptStore{rejectSaves: 1}
				config.ReceiptStore = receiptStore
				config.StatePath = ""
			}
			request := runnerauth.UpdateRequest{
				RequestedAt:           now.Add(-time.Minute),
				ID:                    "update-follow-hub",
				Service:               "detent",
				ExpectedBuildRevision: strings.Repeat("e", 64),
				Version:               test.requestVersion,
				Release:               true,
				FromRelease:           true,
				FollowHub:             true,
			}
			if test.priorStatus != "" {
				prior := &runnerauth.UpdateReceipt{
					Request:    request,
					Status:     test.priorStatus,
					ObservedAt: now.Add(-30 * time.Second),
				}
				if test.priorStatus == "refused" {
					prior.FailureReason = enrolledTargetRefusal
				}
				if receiptStore != nil {
					receiptStore.receipt = prior
				} else if err := saveSchedulerState(statePath, schedulerState{LastCheckAt: now, EnrolledReceipt: prior}); err != nil {
					t.Fatal(err)
				}
			}
			scheduler, err := NewScheduler(config)
			if err != nil {
				t.Fatal(err)
			}
			var pendingBuild runnerauth.BuildEvidence
			if test.pendingTarget {
				priorRequest := request
				priorRequest.ID = "update-pending-target"
				scheduler.setEnrolledReceipt(&runnerauth.UpdateReceipt{
					Request:    priorRequest,
					Status:     "applying",
					ObservedAt: now.Add(-30 * time.Second),
				})
				scheduler.recordEnrolledApplied(Status{
					Action:             ActionUpdated,
					LatestVersion:      test.requestVersion,
					LatestCommit:       strings.Repeat("c", 40),
					BinarySHA256:       strings.Repeat("d", 64),
					VerifiedRelease:    true,
					ReplacementPending: true,
				}, false)
				if err := scheduler.persistCurrentState(); err != nil {
					t.Fatal(err)
				}
				pendingBuild = runnerauth.BuildEvidence{
					Version:         test.requestVersion,
					Commit:          strings.Repeat("c", 40),
					Source:          "release",
					SHA256:          strings.Repeat("d", 64),
					OS:              running.OS,
					Architecture:    running.Architecture,
					VerifiedRelease: true,
					ObservedAt:      now,
				}
			}
			initial := scheduler.EnrolledUpdate(t.Context(), running, nil)
			if test.priorStatus == "applying" {
				if initial == nil || initial.Receipt == nil || initial.Receipt.Status != "uncertain" {
					t.Fatalf("interrupted applying receipt after restart=%+v, want uncertain", initial)
				}
			}
			if releaseFixture != nil {
				if initial == nil || !initial.Supported || !initial.Running.VerifiedRelease || initial.Receipt == nil || initial.Receipt.Status != "running" {
					t.Fatalf("initial advanced verification=%+v", initial)
				}
				releaseFixture.list = func() { t.Error("already-on-target request accessed release source") }
			}
			if !test.staleRevision {
				request.ExpectedBuildRevision = initial.Revision
			}
			if receiptStore != nil {
				rejected := scheduler.EnrolledUpdate(t.Context(), running, &request)
				if rejected != nil {
					t.Fatalf("rejected save returned observation=%+v, want nil", rejected)
				}
				if receiptStore.saveAttempts != 1 || receiptStore.receipt == nil || receiptStore.receipt.Status != test.priorStatus {
					t.Fatalf("after rejected save: attempts=%d stored=%+v, want attempts=1 status=%q", receiptStore.saveAttempts, receiptStore.receipt, test.priorStatus)
				}
				heartbeat := scheduler.EnrolledUpdate(t.Context(), running, nil)
				if heartbeat == nil || heartbeat.Receipt == nil || heartbeat.Receipt.Status != test.priorStatus {
					t.Fatalf("heartbeat after rejected save exposed %+v, want prior status %q", heartbeat, test.priorStatus)
				}
				if updater.applyCalls != 0 || reservations != 0 || restarts != 0 {
					t.Fatalf("rejected save triggered side effects: applies=%d reservations=%d restarts=%d", updater.applyCalls, reservations, restarts)
				}
				now = now.Add(time.Minute)
			}
			observed := scheduler.EnrolledUpdate(t.Context(), running, &request)
			if observed == nil || observed.Validate() != nil || observed.Receipt == nil {
				t.Fatalf("observed=%+v", observed)
			}
			if receiptStore != nil {
				if receiptStore.saveAttempts != 2 || receiptStore.receipt == nil || receiptStore.receipt.Status != test.wantStatus || !receiptStore.receipt.Request.Matches(request) || receiptStore.receipt.Applied == nil || !receiptStore.receipt.Applied.Matches(running) || receiptStore.receipt.Running == nil || !receiptStore.receipt.Running.Matches(running) {
					t.Fatalf("redelivery did not persist matching receipt: attempts=%d stored=%+v", receiptStore.saveAttempts, receiptStore.receipt)
				}
				if updater.applyCalls != 0 || reservations != 0 || restarts != 0 {
					t.Fatalf("redelivery triggered side effects: applies=%d reservations=%d restarts=%d", updater.applyCalls, reservations, restarts)
				}
			}
			if observed.Receipt.Status != test.wantStatus || observed.Receipt.FailureReason != test.wantReason {
				t.Fatalf("receipt status=%q reason=%q, want status=%q reason=%q", observed.Receipt.Status, observed.Receipt.FailureReason, test.wantStatus, test.wantReason)
			}
			if test.wantStatus == "running" {
				if !observed.Running.VerifiedRelease || !observed.Receipt.Request.Matches(request) || observed.Receipt.Applied == nil || !observed.Receipt.Applied.Matches(running) || observed.Receipt.Applied.Commit != running.Commit || observed.Receipt.Applied.SHA256 != running.SHA256 || observed.Receipt.Running == nil || !observed.Receipt.Running.Matches(running) {
					t.Fatalf("running receipt missing build evidence: %+v", observed.Receipt)
				}
			}
			if test.pendingTarget {
				if observed.Receipt.VerifiedTarget == nil || !observed.Receipt.VerifiedTarget.Matches(pendingBuild) || observed.Receipt.Applied != nil {
					t.Fatalf("pending target proof lost on redelivery: %+v", observed.Receipt)
				}
			}
			now = now.Add(time.Minute)
			repeated := scheduler.EnrolledUpdate(t.Context(), running, &request)
			if repeated == nil || repeated.Validate() != nil || repeated.Receipt == nil || repeated.Receipt.Status != test.wantStatus || !repeated.Receipt.ObservedAt.Equal(observed.Receipt.ObservedAt) || updater.applyCalls != 0 || reservations != 0 || restarts != 0 {
				t.Fatalf("repeated=%+v wantObservedAt=%v applies=%d reservations=%d restarts=%d", repeated, observed.Receipt.ObservedAt, updater.applyCalls, reservations, restarts)
			}
			if receiptStore != nil && receiptStore.saveAttempts != 2 {
				t.Fatalf("repeated delivery after persistence saved again: attempts=%d, want 2", receiptStore.saveAttempts)
			}
			if test.wantStatus == "running" {
				if !repeated.Running.VerifiedRelease || !repeated.Receipt.Request.Matches(request) || repeated.Receipt.Applied == nil || !repeated.Receipt.Applied.Matches(running) || repeated.Receipt.Applied.Commit != running.Commit || repeated.Receipt.Applied.SHA256 != running.SHA256 || repeated.Receipt.Running == nil || !repeated.Receipt.Running.Matches(running) {
					t.Fatalf("repeated running receipt missing build evidence: %+v", repeated.Receipt)
				}
			}
			if releaseFixture != nil {
				resumed, err := NewScheduler(config)
				if err != nil {
					t.Fatal(err)
				}
				persisted, found, err := loadSchedulerState(statePath)
				if err != nil || !found || persisted.EnrolledReceipt == nil || persisted.EnrolledReceipt.Status != "running" || persisted.EnrolledReceipt.FailureReason != "" {
					t.Fatalf("reloaded scheduler mutated acknowledged receipt: %+v found=%t err=%v", persisted.EnrolledReceipt, found, err)
				}
				releaseFixture.list = nil
				now = now.Add(time.Minute)
				reloaded := resumed.EnrolledUpdate(t.Context(), running, &request)
				if reloaded == nil || reloaded.Validate() != nil || !reloaded.Supported || !reloaded.Running.VerifiedRelease || reloaded.Receipt == nil {
					t.Fatalf("reloaded=%+v", reloaded)
				}
				if reloaded.Receipt.Status != "running" || reloaded.Receipt.FailureReason != "" || reloaded.Receipt.ExecutionArtifact != test.priorExecutionArtifact || !reloaded.Receipt.Request.Matches(request) || reloaded.Receipt.Applied == nil || !reloaded.Receipt.Applied.Matches(running) || reloaded.Receipt.Applied.Commit != running.Commit || reloaded.Receipt.Applied.SHA256 != running.SHA256 || reloaded.Receipt.Running == nil || !reloaded.Receipt.Running.Matches(running) {
					t.Fatalf("reloaded receipt lost verified running evidence: %+v", reloaded.Receipt)
				}
				if reservations != 0 || restarts != 0 {
					t.Fatalf("reloaded request triggered side effects: reservations=%d restarts=%d", reservations, restarts)
				}
				releaseFixture.list = func() { t.Error("reloaded already-on-target redelivery accessed release source") }
				now = now.Add(time.Minute)
				redelivered := resumed.EnrolledUpdate(t.Context(), running, &request)
				if redelivered == nil || redelivered.Validate() != nil || !redelivered.Supported || !redelivered.Running.VerifiedRelease || redelivered.Receipt == nil || redelivered.Receipt.Status != "running" || redelivered.Receipt.ExecutionArtifact != test.priorExecutionArtifact || !redelivered.Receipt.Request.Matches(request) || redelivered.Receipt.Applied == nil || redelivered.Receipt.Applied.Commit != running.Commit || redelivered.Receipt.Applied.SHA256 != running.SHA256 || reservations != 0 || restarts != 0 {
					t.Fatalf("reloaded redelivery=%+v reservations=%d restarts=%d", redelivered, reservations, restarts)
				}
			}
			if test.pendingTarget {
				persisted, found, err := loadSchedulerState(statePath)
				if err != nil || !found || persisted.EnrolledReceipt == nil || persisted.EnrolledReceipt.VerifiedTarget == nil || !persisted.EnrolledReceipt.VerifiedTarget.Matches(pendingBuild) {
					t.Fatalf("persisted pending target proof lost: %+v found=%t err=%v", persisted.EnrolledReceipt, found, err)
				}
				now = now.Add(time.Minute)
				pendingBuild.ObservedAt = now
				afterTargetRuns := scheduler.EnrolledUpdate(t.Context(), pendingBuild, &request)
				if afterTargetRuns == nil || afterTargetRuns.Validate() != nil || afterTargetRuns.Receipt == nil {
					t.Fatalf("afterTargetRuns=%+v", afterTargetRuns)
				}
				if afterTargetRuns.Receipt.Status != "running" || !afterTargetRuns.Receipt.Request.Matches(request) {
					t.Fatalf("afterTargetRuns receipt=%+v, want running for request %+v", afterTargetRuns.Receipt, request)
				}
				if afterTargetRuns.Receipt.Applied == nil || !afterTargetRuns.Receipt.Applied.Matches(pendingBuild) || afterTargetRuns.Receipt.Running == nil || !afterTargetRuns.Receipt.Running.Matches(pendingBuild) {
					t.Fatalf("afterTargetRuns missing target B evidence: %+v", afterTargetRuns.Receipt)
				}
				if updater.applyCalls != 0 || reservations != 0 || restarts != 0 {
					t.Fatalf("afterTargetRuns triggered side effects: applies=%d reservations=%d restarts=%d", updater.applyCalls, reservations, restarts)
				}
			}
			if test.secondRequestID != "" {
				secondRequest := request
				secondRequest.ID = test.secondRequestID
				secondRequest.RequestedAt = now
				now = now.Add(time.Minute)
				second := scheduler.EnrolledUpdate(t.Context(), running, &secondRequest)
				if second == nil || second.Validate() != nil || second.Receipt == nil {
					t.Fatalf("second=%+v", second)
				}
				if second.Receipt.Status != "running" || !second.Receipt.Request.Matches(secondRequest) {
					t.Fatalf("second receipt=%+v, want running for request %+v", second.Receipt, secondRequest)
				}
				if second.Receipt.Applied == nil || !second.Receipt.Applied.Matches(running) || second.Receipt.Running == nil || !second.Receipt.Running.Matches(running) {
					t.Fatalf("second receipt missing build evidence: %+v", second.Receipt)
				}
				if updater.applyCalls != 0 || reservations != 0 || restarts != 0 {
					t.Fatalf("second request triggered side effects: applies=%d reservations=%d restarts=%d", updater.applyCalls, reservations, restarts)
				}
				second.ReceivedAt = now
				fleet := runnerauth.Runner{
					Binding:          runnerauth.Binding{RunnerID: "runner_1"},
					Health:           "online",
					ConnectionHealth: "online",
					LastHeartbeatAt:  now,
					Update:           second,
					Routing:          runnerauth.Routing{UpdateRequest: &secondRequest},
				}
				if view := fleet.UpdateView(now); view.Status != "running" {
					t.Fatalf("second request UpdateView.Status=%q, want running", view.Status)
				}
			}
		})
	}
}

func TestApplyHubRequestAlreadyRunningSkipsDrain(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC)
	running := runnerauth.BuildEvidence{
		Version:         "0.217.0",
		Commit:          "aeeb54c00e7d301a774f68e95ff8fb033e406204",
		OS:              "linux",
		Architecture:    "amd64",
		SHA256:          "5e0ad4ebbfa8a6cd5c81fb1deee9316f4e8b959928d330dfd0e3deb536969c0a",
		Source:          "release",
		VerifiedRelease: true,
		ObservedAt:      now,
	}
	request := runnerauth.UpdateRequest{
		ID:                    "update_already_running",
		Service:               "detent",
		Version:               "0.217.0",
		Release:               true,
		FromRelease:           true,
		ExpectedBuildRevision: strings.Repeat("b", 64),
		RequestedAt:           now,
	}

	tests := []struct {
		name           string
		initialReceipt *runnerauth.UpdateReceipt
	}{
		{name: "fresh request skips drain"},
		{
			name: "prior refused receipt transitions to running without drain",
			initialReceipt: &runnerauth.UpdateReceipt{
				Request:       request,
				Status:        "refused",
				FailureReason: "Update drain failed",
				ObservedAt:    now.Add(-time.Minute),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var lifecycleCalls int
			var drainCalls int
			updater := &schedulerUpdaterStub{}
			scheduler, err := NewScheduler(SchedulerConfig{
				CheckInterval: time.Hour,
				Updater:       updater,
				RunningBuild:  running,
				StatePath:     filepath.Join(t.TempDir(), "state.json"),
				Now:           func() time.Time { return now },
				ReserveIdle:   func(context.Context) (func(), bool) { return func() {}, true },
				ReserveDrain: func(context.Context) (func(), error) {
					drainCalls++
					return func() {}, nil
				},
				RequestRestart: func(string) bool { return true },
			})
			if err != nil {
				t.Fatalf("NewScheduler() error = %v", err)
			}
			if tt.initialReceipt != nil {
				scheduler.setEnrolledReceipt(tt.initialReceipt)
			}
			scheduler.SetLifecycleReporter(func(_ context.Context, _ runnerauth.LifecycleState, _ string, _ string, _ string) error {
				lifecycleCalls++
				return nil
			})

			obs := scheduler.EnrolledUpdate(t.Context(), running, &request)
			if obs == nil || obs.Receipt == nil {
				t.Fatalf("EnrolledUpdate() = %+v, want receipt", obs)
			}
			if obs.Receipt.Status != "running" {
				t.Fatalf("Receipt.Status = %q, want running", obs.Receipt.Status)
			}
			if lifecycleCalls != 0 {
				t.Fatalf("ReportLifecycle calls = %d, want 0", lifecycleCalls)
			}
			if drainCalls != 0 {
				t.Fatalf("ReserveDrain calls = %d, want 0", drainCalls)
			}
			if updater.applyCalls != 0 {
				t.Fatalf("Updater.Apply calls = %d, want 0", updater.applyCalls)
			}
		})
	}
}

func TestEnrolledLifecycleDrainFailureRetriesSameRequestAcrossRestart(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 12, 16, 30, 0, 0, time.UTC)
	running := runnerauth.BuildEvidence{
		Version:         "1.2.1",
		Commit:          strings.Repeat("a", 40),
		Source:          "release",
		SHA256:          strings.Repeat("b", 64),
		OS:              "linux",
		Architecture:    "amd64",
		VerifiedRelease: true,
		ObservedAt:      now,
	}

	for _, tc := range []struct {
		name           string
		drainErr       error
		applyErr       error
		wantRetryApply int
		wantFirstState string
	}{
		{
			name:           "pre-apply drain timeout does not persist refused and retries same request after restart",
			drainErr:       errors.New("automatic update runtime drain timed out"),
			wantRetryApply: 1,
			wantFirstState: "",
		},
		{
			name:           "post-drain apply error persists refused and does not retry same request",
			applyErr:       errors.New("checksum mismatch"),
			wantRetryApply: 1,
			wantFirstState: "refused",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			statePath := filepath.Join(t.TempDir(), "state.json")
			applyAction := ActionUpdated
			if tc.applyErr != nil {
				applyAction = ""
			}
			updater := &schedulerUpdaterStub{
				applyStatus: Status{
					Action:          applyAction,
					LatestVersion:   "1.2.2",
					LatestCommit:    strings.Repeat("c", 40),
					BinarySHA256:    strings.Repeat("d", 64),
					VerifiedRelease: true,
					Binary:          "installed-runner",
				},
				applyErr: tc.applyErr,
			}
			var drainErr = tc.drainErr
			var states []runnerauth.LifecycleState
			makeScheduler := func() *Scheduler {
				s, err := NewScheduler(SchedulerConfig{
					CheckInterval:  time.Hour,
					Updater:        updater,
					RunningBuild:   running,
					StatePath:      statePath,
					Now:            func() time.Time { return now },
					ReserveIdle:    func(context.Context) (func(), bool) { return func() {}, true },
					ReserveDrain:   func(context.Context) (func(), error) { return func() {}, drainErr },
					RequestRestart: func(string) bool { return true },
				})
				if err != nil {
					t.Fatalf("NewScheduler() error = %v", err)
				}
				s.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, _, _, _ string) error {
					states = append(states, state)
					return nil
				})
				return s
			}

			first := makeScheduler()
			obs := first.EnrolledObservation(running)
			request := runnerauth.UpdateRequest{
				ID:                    "update_same_id",
				Service:               "detent",
				Version:               "1.2.2",
				ExpectedBuildRevision: obs.Revision,
				Release:               true,
				RequestedAt:           now,
			}
			firstResult := first.EnrolledUpdate(t.Context(), running, &request)
			if tc.wantFirstState == "" {
				if firstResult.Receipt != nil {
					t.Fatalf("drain failure persisted receipt = %+v, want nil", firstResult.Receipt)
				}
				if firstResult.Pending {
					t.Fatalf("drain failure set Pending = true, want false")
				}
				if !slices.Equal(states, []runnerauth.LifecycleState{runnerauth.LifecycleDraining, runnerauth.LifecycleReady}) {
					t.Fatalf("lifecycle states = %v, want [draining ready]", states)
				}
			} else {
				if firstResult.Receipt == nil || firstResult.Receipt.Status != tc.wantFirstState {
					t.Fatalf("apply failure receipt = %+v, want status %q", firstResult.Receipt, tc.wantFirstState)
				}
			}

			drainErr = nil
			updater.applyErr = nil
			restarted := makeScheduler()
			secondResult := restarted.EnrolledUpdate(t.Context(), running, &request)
			if updater.applyCalls != tc.wantRetryApply {
				t.Fatalf("applyCalls after restart = %d, want %d", updater.applyCalls, tc.wantRetryApply)
			}
			if tc.wantFirstState == "" && (secondResult.Receipt == nil || secondResult.Receipt.Status != "restart_requested") {
				t.Fatalf("retry after restart receipt = %+v, want restart_requested", secondResult.Receipt)
			}
			if tc.wantFirstState == "refused" && (secondResult.Receipt == nil || secondResult.Receipt.Status != "refused") {
				t.Fatalf("refused request after restart receipt = %+v, want refused", secondResult.Receipt)
			}
		})
	}
}
