package nativechange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type restoreArtifactStorage struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (s *restoreArtifactStorage) Put(_ context.Context, key string, data []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.objects[key]; exists {
		return "", artifact.ErrConflict
	}
	s.objects[key] = bytes.Clone(data)
	return "v1", nil
}

func (s *restoreArtifactStorage) Get(_ context.Context, key, _ string, limit int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, artifact.ErrMissing
	}
	if int64(len(data)) > limit {
		return nil, artifact.ErrQuota
	}
	return bytes.Clone(data), nil
}

func (s *restoreArtifactStorage) Delete(_ context.Context, key, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

type recordedPartUpload struct {
	ArtifactID string
	Sequence   int
}

type trackedArtifactService struct {
	service   *artifact.Service
	remote    *artifact.RemoteHub
	serviceID string
	mu        sync.Mutex
	partCalls []recordedPartUpload
	finalizes []string
}

func (s *trackedArtifactService) resetCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.partCalls = nil
	s.finalizes = nil
}

func (s *trackedArtifactService) snapshot() ([]recordedPartUpload, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := append([]recordedPartUpload(nil), s.partCalls...)
	finalizes := append([]string(nil), s.finalizes...)
	return parts, finalizes
}

func newTrackedArtifactService(t *testing.T, h *nativeChangeHub) *trackedArtifactService {
	t.Helper()
	publisherID, publisherToken := testsupport.NativeChangePublisher(t, h.config, h.project)
	serviceID := artifact.NewID("service")
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	remote := &artifact.RemoteHub{
		Client:         &http.Client{Transport: transport},
		Origin:         fixtureClient(h.admin.Transport()).baseURL.String(),
		ServiceID:      serviceID,
		OrganizationID: string(h.organization),
		ProjectID:      string(h.project),
		PublisherToken: func() string { return publisherToken },
	}
	tracked := &trackedArtifactService{remote: remote, serviceID: serviceID}
	var active atomic.Pointer[artifact.HTTPServer]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler := active.Load()
		if handler == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method == http.MethodPut && len(parts) == 4 && parts[1] == "uploads" && parts[3] == "parts" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var part artifact.Part
			if json.Unmarshal(body, &part) == nil {
				tracked.mu.Lock()
				tracked.partCalls = append(tracked.partCalls, recordedPartUpload{ArtifactID: parts[2], Sequence: part.Sequence})
				tracked.mu.Unlock()
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		} else if r.Method == http.MethodPost && len(parts) == 4 && parts[1] == "uploads" && parts[3] == "finalize" {
			tracked.mu.Lock()
			tracked.finalizes = append(tracked.finalizes, parts[2])
			tracked.mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	binding := artifact.Binding{ServiceID: serviceID, Origin: server.URL, Mode: "customer", PublisherTokenID: publisherID}
	if err := h.admin.Transport().Request(t.Context(), http.MethodPut, h.admin.Scope()+"/onboarding/artifact-services/"+binding.ServiceID, binding, nil); err != nil {
		t.Fatal(err)
	}
	policy := artifact.Policy{
		ID:                     "test",
		Limits:                 artifact.Limits{RetainedBytes: 64 << 20, ReservedBytes: 32 << 20, ArtifactBytes: 8 << 20, UploadBytes: artifact.MaxChunkBytes, RetentionSeconds: 3600},
		AbandonedUploadSeconds: 600,
		DeletionRecordSeconds:  7200,
		BackupSeconds:          3600,
	}
	if err := h.admin.Transport().Request(t.Context(), http.MethodPut, h.admin.Scope()+"/artifact-services/"+binding.ServiceID+"/catalog-policy", policy, nil); err != nil {
		t.Fatal(err)
	}
	store, err := artifact.NewService(t.Context(), artifact.Config{
		ServiceID:      serviceID,
		OrganizationID: string(h.organization),
		ProjectID:      string(h.project),
		Mode:           "customer",
		Policy:         policy,
		Catalog:        &artifact.RemoteCatalog{Hub: remote},
	}, &restoreArtifactStorage{objects: map[string][]byte{}}, nil, artifact.ServiceOptions{Now: h.clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	handler, err := artifact.NewHTTPServer(store, remote)
	if err != nil {
		t.Fatal(err)
	}
	active.Store(handler)
	tracked.service = store
	fixtureArtifactConfiguration(t, h.scheduler, binding.ServiceID, 4<<20)
	return tracked
}

func cloneGitRepo(t *testing.T, source string) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "replaced-workspace")
	cmd := exec.CommandContext(t.Context(), "git", "clone", source, dest)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, output)
	}
	return dest
}

func TestRestoreAcknowledgedNativeArtifactUploadsOnCleanRunner(t *testing.T) {
	t.Parallel()

	type scenario struct {
		name               string
		publishAfterPart0  bool
		appendSecondPart   bool
		finalizeOnOriginal bool
		keepWorkspace      bool
		appendAfterResume  string
		prepareAfterResume bool
		emptyWorkspace     bool
		expectRestoreErr   error
		expectFinalizeErr  error
		wantLogState       string
		wantLogObjects     int
		wantResumeParts    int
	}

	scenarios := []scenario{
		{
			name:               "multipart log interrupted after acknowledgment resumes on replaced workspace",
			publishAfterPart0:  true,
			appendAfterResume:  "resumed on clean runner\n",
			prepareAfterResume: true,
			wantLogState:       "interrupted",
			wantLogObjects:     2,
			wantResumeParts:    1,
		},
		{
			name:              "empty disk after acknowledgment finalizes interrupted without repeating committed part",
			publishAfterPart0: true,
			wantLogState:      "interrupted",
			wantLogObjects:    1,
			wantResumeParts:   0,
		},
		{
			name:               "intact workspace skips committed part and uploads remaining tail",
			publishAfterPart0:  true,
			keepWorkspace:      true,
			prepareAfterResume: true,
			wantLogState:       "interrupted",
			wantLogObjects:     2,
			wantResumeParts:    1,
		},
		{
			name:               "already finalized log and diff complete idempotently without workspace",
			publishAfterPart0:  true,
			finalizeOnOriginal: true,
			emptyWorkspace:     true,
			wantLogState:       "complete",
			wantLogObjects:     2,
			wantResumeParts:    0,
		},
		{
			name:              "unacknowledged committed part without Hub receipt is rejected explicitly",
			publishAfterPart0: false,
			expectFinalizeErr: artifact.ErrConflict,
		},
		{
			name:              "stale Hub receipt behind artifact service revision is rejected explicitly",
			publishAfterPart0: true,
			appendSecondPart:  true,
			expectRestoreErr:  artifact.ErrConflict,
		},
		{
			name:              "missing workspace when diff is not yet finalized is rejected explicitly",
			publishAfterPart0: true,
			emptyWorkspace:    true,
			expectFinalizeErr: artifact.ErrMissing,
		},
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t)
			tracked := newTrackedArtifactService(t, h)
			issue := h.createInProgress(t, "Restore acknowledged artifact upload: "+tc.name)
			claimed := h.claim(t, issue.ID)
			e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			ctx, stop, err := e1.Guard(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer stop()

			dir1 := nativeChangeSourceRepo(t)
			revParse := func(dir string) string {
				out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output()
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(out))
			}
			base := revParse(dir1)
			if err := e1.PrepareArtifacts(ctx, dir1); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir1, "README.md"), []byte("committed source change\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			nativeChangeGit(t, dir1, "add", "README.md")
			nativeChangeGit(t, dir1, "commit", "-m", "committed change")
			head := revParse(dir1)

			e1.SetRepository(nativeChangeRepository)
			e1.SetDiffSource(func(ctx context.Context) (tracker.AttemptDiffRequest, bool) {
				diff, err := workspace.GitCommitFileDiffs(ctx, dir1, base, head, tracker.MaxDiffBytes)
				if err != nil {
					return tracker.AttemptDiffRequest{}, false
				}
				req := tracker.AttemptDiffRequest{BaseSHA: diff.BaseSHA, HeadSHA: diff.HeadSHA, CommitBound: true}
				for _, f := range diff.Files {
					req.Files = append(req.Files, tracker.AttemptDiffFile{Path: f.Path, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions, Patch: f.Patch})
				}
				return req, true
			})
			if err := e1.Start(ctx, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			if err := e1.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "fresh_checkout", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
				t.Fatal(err)
			}

			part0 := strings.Repeat("a", 64<<10)
			unuploaded := "never-uploaded-tail\n"
			if err := e1.ArtifactLog(ctx, part0+unuploaded); err != nil {
				t.Fatal(err)
			}
			origLogID := e1.artifacts.log.ArtifactID
			if !artifact.ValidID(origLogID, "artifact") {
				t.Fatalf("missing original upload identity: %q", origLogID)
			}
			if tc.publishAfterPart0 {
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}
			if tc.appendSecondPart {
				part1 := strings.Repeat("b", 64<<10)
				if err := e1.ArtifactLog(ctx, part1); err != nil {
					t.Fatal(err)
				}
			}
			var origDiffID string
			if tc.finalizeOnOriginal {
				if err := e1.FinalizeArtifacts(ctx, dir1); err != nil {
					t.Fatal(err)
				}
				origDiffID = e1.artifacts.diff.ArtifactID
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}

			dir2 := ""
			if tc.keepWorkspace {
				dir2 = dir1
			} else {
				if !tc.emptyWorkspace {
					dir2 = cloneGitRepo(t, dir1)
				}
				if err := os.RemoveAll(dir1); err != nil {
					t.Fatal(err)
				}
			}

			tracked.resetCounters()
			replacement, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.leaseHold})
			if err != nil {
				t.Fatal(err)
			}
			fixtureArtifactConfiguration(t, replacement, tracked.serviceID, 4<<20)
			_, restoreErr := replacement.RestoreCompletion(ctx, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor, Repository: nativeChangeRepository}, claimed, nil)
			if tc.expectRestoreErr != nil {
				if !errors.Is(restoreErr, tc.expectRestoreErr) {
					t.Fatalf("RestoreCompletion error = %v, want %v", restoreErr, tc.expectRestoreErr)
				}
				return
			}
			if restoreErr != nil {
				t.Fatalf("RestoreCompletion failed: %v", restoreErr)
			}

			e2 := replacement.RunExecution(issue.ID).(*nativeExecution)
			if tc.publishAfterPart0 {
				if e2.artifacts.log.ArtifactID != origLogID {
					t.Fatalf("restored log upload identity = %q, want %q", e2.artifacts.log.ArtifactID, origLogID)
				}
				if e2.artifacts.base != base {
					t.Fatalf("restored diff base = %q, want %q", e2.artifacts.base, base)
				}
			}
			if tc.prepareAfterResume {
				if err := e2.PrepareArtifacts(ctx, dir2); err != nil {
					t.Fatalf("PrepareArtifacts on clean runner failed: %v", err)
				}
			}
			if tc.appendAfterResume != "" {
				if err := e2.ArtifactLog(ctx, tc.appendAfterResume); err != nil {
					t.Fatalf("ArtifactLog after resume failed: %v", err)
				}
			}

			finalizeErr := e2.FinalizeArtifacts(ctx, dir2)
			if tc.expectFinalizeErr != nil {
				if !errors.Is(finalizeErr, tc.expectFinalizeErr) {
					t.Fatalf("FinalizeArtifacts error = %v, want %v", finalizeErr, tc.expectFinalizeErr)
				}
				if e2.artifacts.finished {
					t.Fatal("failed FinalizeArtifacts marked artifacts finished")
				}
				return
			}
			if finalizeErr != nil {
				t.Fatalf("FinalizeArtifacts failed: %v", finalizeErr)
			}

			resumeParts, resumeFinalizes := tracked.snapshot()
			var logParts []recordedPartUpload
			for _, call := range resumeParts {
				if call.ArtifactID == origLogID {
					if call.Sequence == 0 {
						t.Fatalf("repeated committed part 0 for %s: %+v", origLogID, resumeParts)
					}
					logParts = append(logParts, call)
				}
			}
			if len(logParts) != tc.wantResumeParts {
				t.Fatalf("resumed log part uploads = %+v, want %d", logParts, tc.wantResumeParts)
			}
			if tc.finalizeOnOriginal {
				if len(resumeParts) != 0 || len(resumeFinalizes) != 0 {
					t.Fatalf("already finalized artifacts triggered extra writes: parts=%+v finalizes=%+v", resumeParts, resumeFinalizes)
				}
				if e2.artifacts.diff.ArtifactID != origDiffID {
					t.Fatalf("restored diff upload identity = %q, want %q", e2.artifacts.diff.ArtifactID, origDiffID)
				}
			}

			tracked.resetCounters()
			if err := e2.FinalizeArtifacts(ctx, dir2); err != nil {
				t.Fatalf("idempotent FinalizeArtifacts replay failed: %v", err)
			}
			replayParts, replayFinalizes := tracked.snapshot()
			if len(replayParts) != 0 || len(replayFinalizes) != 0 {
				t.Fatalf("idempotent replay wrote again: parts=%+v finalizes=%+v", replayParts, replayFinalizes)
			}

			if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
				t.Fatal(err)
			}
			refs, err := h.native.Artifacts(ctx, tracker.NativeWorkItemID(issue.ID))
			if err != nil {
				t.Fatal(err)
			}
			var logRef, diffRef *artifact.Reference
			for i := range refs {
				ref := &refs[i]
				if ref.AttemptID != e2.data.AttemptID {
					continue
				}
				switch ref.Kind {
				case "log":
					logRef = ref
				case "diff":
					diffRef = ref
				}
			}
			if logRef == nil {
				t.Fatalf("missing log receipt after resume: %+v", refs)
			}
			if logRef.ArtifactID != origLogID {
				t.Fatalf("final log receipt identity = %q, want %q", logRef.ArtifactID, origLogID)
			}
			if logRef.State != tc.wantLogState {
				t.Fatalf("final log receipt state = %q, want %q", logRef.State, tc.wantLogState)
			}
			if logRef.Objects != tc.wantLogObjects {
				t.Fatalf("final log receipt objects = %d, want %d", logRef.Objects, tc.wantLogObjects)
			}
			wantBytes := int64(len(part0) + len(tc.appendAfterResume))
			if tc.finalizeOnOriginal || tc.keepWorkspace {
				wantBytes = int64(len(part0) + len(unuploaded))
			}
			if logRef.Bytes != wantBytes {
				t.Fatalf("final log receipt bytes = %d, want %d", logRef.Bytes, wantBytes)
			}
			if diffRef == nil || diffRef.State != "complete" {
				t.Fatalf("missing complete diff receipt: %+v", diffRef)
			}
			body, _, err := tracked.service.Manifest(ctx, diffRef.ArtifactID, diffRef.Revision)
			if err != nil {
				t.Fatal(err)
			}
			var diffManifest artifact.Manifest
			if err := json.Unmarshal(body, &diffManifest); err != nil {
				t.Fatal(err)
			}
			if diffManifest.Capture == nil || diffManifest.Capture.Base != base || diffManifest.Capture.Head != head {
				t.Fatalf("diff manifest capture = %+v, want base=%s head=%s", diffManifest.Capture, base, head)
			}
		})
	}
}

func TestRestoreArtifactFencingRejectsStaleLease(t *testing.T) {
	t.Parallel()
	h := newNativeChangeHub(t)
	tracked := newTrackedArtifactService(t, h)
	issue := h.createInProgress(t, "Fenced artifact restore")
	claimed := h.claim(t, issue.ID)
	e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	ctx, stop, err := e1.Guard(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	dir1 := nativeChangeSourceRepo(t)
	if err := e1.PrepareArtifacts(ctx, dir1); err != nil {
		t.Fatal(err)
	}
	if err := e1.Start(ctx, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := e1.ArtifactLog(ctx, strings.Repeat("z", 64<<10)); err != nil {
		t.Fatal(err)
	}
	if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
		t.Fatal(err)
	}

	staleIssue := claimed
	staleMeta := make(map[string]string, len(claimed.Metadata))
	for k, v := range claimed.Metadata {
		staleMeta[k] = v
	}
	fence, err := strconv.ParseInt(staleMeta["hub_fencing_token"], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	staleMeta["hub_fencing_token"] = strconv.FormatInt(fence+1, 10)
	staleIssue.Metadata = staleMeta

	replacement, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.leaseHold})
	if err != nil {
		t.Fatal(err)
	}
	fixtureArtifactConfiguration(t, replacement, tracked.serviceID, 4<<20)
	if _, err := replacement.RestoreCompletion(ctx, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor, Repository: nativeChangeRepository}, staleIssue, nil); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("stale fencing token error = %v, want %v", err, runner.ErrExecutionAuthorityUnavailable)
	}
}
