package nativechange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type restoreArtifactStorage struct {
	mu              sync.Mutex
	objects         map[string][]byte
	failManifestPut bool
}

func (s *restoreArtifactStorage) setFailManifestPut(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failManifestPut = enabled
}

func (s *restoreArtifactStorage) Put(_ context.Context, key string, data []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failManifestPut && strings.Contains(key, "/manifests/") {
		return "", errors.Join(artifact.ErrStorage, artifact.ErrWriteRejected)
	}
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
	service          *artifact.Service
	storage          *restoreArtifactStorage
	remote           *artifact.RemoteHub
	serviceID        string
	mu               sync.Mutex
	reserves         []string
	partCalls        []recordedPartUpload
	finalizes        []string
	freshReserveKind map[string]bool
	beforeFinalize   func(context.Context, string)
}

func (s *trackedArtifactService) setBeforeFinalize(fn func(context.Context, string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeFinalize = fn
}

func (s *trackedArtifactService) setFailManifestPut(enabled bool) {
	s.storage.setFailManifestPut(enabled)
}

func (s *trackedArtifactService) setFreshReserveKind(kind string, enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.freshReserveKind == nil {
		s.freshReserveKind = make(map[string]bool)
	}
	s.freshReserveKind[kind] = enabled
}

func (s *trackedArtifactService) shouldForceFreshReserve(kind string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.freshReserveKind[kind]
}

func (s *trackedArtifactService) resetCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserves = nil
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

func (s *trackedArtifactService) reserveSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reserves...)
}

func newTrackedArtifactService(t *testing.T, h *nativeChangeHub) *trackedArtifactService {
	return newTrackedArtifactServiceWithReservedLimit(t, h, 32<<20)
}

func newTrackedArtifactServiceWithReservedLimit(t *testing.T, h *nativeChangeHub, reservedLimit int64) *trackedArtifactService {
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
		if r.Method == http.MethodPost && r.URL.Path == "/v1/uploads" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var reservation artifact.Reservation
			if json.Unmarshal(body, &reservation) == nil {
				tracked.mu.Lock()
				tracked.reserves = append(tracked.reserves, reservation.Kind)
				tracked.mu.Unlock()
				if tracked.shouldForceFreshReserve(reservation.Kind) {
					now := h.clock().UTC().Truncate(time.Second)
					fresh := artifact.Upload{
						ArtifactID:    artifact.NewID("artifact"),
						Reservation:   reservation,
						PartLimit:     artifact.MaxChunkBytes,
						State:         "uploading",
						ReservedBytes: reservation.Bytes,
						CreatedAt:     now,
						Deadline:      now.Add(600 * time.Second),
						ExpiresAt:     now.Add(3600 * time.Second),
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(fresh)
					return
				}
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		} else if r.Method == http.MethodPut && len(parts) == 4 && parts[1] == "uploads" && parts[3] == "parts" {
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
			hook := tracked.beforeFinalize
			tracked.mu.Unlock()
			if hook != nil {
				hook(r.Context(), parts[2])
			}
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
		Limits:                 artifact.Limits{RetainedBytes: 64 << 20, ReservedBytes: reservedLimit, ArtifactBytes: 8 << 20, UploadBytes: artifact.MaxChunkBytes, RetentionSeconds: 3600},
		AbandonedUploadSeconds: 600,
		DeletionRecordSeconds:  7200,
		BackupSeconds:          3600,
	}
	if err := h.admin.Transport().Request(t.Context(), http.MethodPut, h.admin.Scope()+"/artifact-services/"+binding.ServiceID+"/catalog-policy", policy, nil); err != nil {
		t.Fatal(err)
	}
	storage := &restoreArtifactStorage{objects: map[string][]byte{}}
	tracked.storage = storage
	store, err := artifact.NewService(t.Context(), artifact.Config{
		ServiceID:      serviceID,
		OrganizationID: string(h.organization),
		ProjectID:      string(h.project),
		Mode:           "customer",
		Policy:         policy,
		Catalog:        &artifact.RemoteCatalog{Hub: remote},
	}, storage, nil, artifact.ServiceOptions{Now: h.clock})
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
		name                      string
		publishAfterPart0         bool
		interruptFirstPartSeal    bool
		appendSecondPart          bool
		interruptSecondPartSeal   bool
		finalizeOnOriginal        bool
		keepWorkspace             bool
		deleteLogFile             bool
		truncateLogAfterPart0     bool
		deleteLogPart0            bool
		corruptLocalLog           bool
		corruptLocalBase          bool
		omitDiffBase              bool
		advanceCloneHead          bool
		missingRecordedHead       bool
		partialDiffPart0          bool
		mismatchPartialDiff       bool
		sealDiffWithoutPublish    bool
		clearReplacementService   bool
		freshReserveLog           bool
		freshReserveDiff          bool
		publishMismatchedDiffHead bool
		savedDiffMismatchHead     bool
		reservedBytesLimit        int64
		secondRestartTail         string
		secondRestartPublishPart1 bool
		appendAfterResume         string
		spoolAfterResume          string
		prepareAfterResume        bool
		emptyWorkspace            bool
		expectRestoreErr          error
		expectPrepareErr          error
		expectFinalizeErr         error
		wantLogState              string
		wantLogObjects            int
		wantResumeParts           int
		verifyFinalLogContents    bool
		bestEffortLogSkipped      bool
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
			name:                   "intact workspace skips committed part and uploads remaining tail",
			publishAfterPart0:      true,
			keepWorkspace:          true,
			prepareAfterResume:     true,
			wantLogState:           "interrupted",
			wantLogObjects:         2,
			wantResumeParts:        1,
			verifyFinalLogContents: true,
		},
		{
			name:                   "partial log spool loss deleting only part-0 resumes from verified offset without duplicating bytes",
			publishAfterPart0:      true,
			keepWorkspace:          true,
			deleteLogPart0:         true,
			prepareAfterResume:     true,
			wantLogState:           "interrupted",
			wantLogObjects:         2,
			wantResumeParts:        1,
			verifyFinalLogContents: true,
		},
		{
			name:                 "partial log spool loss with corrupted local log prefix does not block diff delivery",
			publishAfterPart0:    true,
			keepWorkspace:        true,
			deleteLogPart0:       true,
			corruptLocalLog:      true,
			prepareAfterResume:   true,
			bestEffortLogSkipped: true,
		},
		{
			name:               "replacement clone advanced past recorded head publishes recorded commit pair",
			publishAfterPart0:  true,
			advanceCloneHead:   true,
			appendAfterResume:  "resumed with advanced clone\n",
			prepareAfterResume: true,
			wantLogState:       "interrupted",
			wantLogObjects:     2,
			wantResumeParts:    1,
		},
		{
			name:                "replacement clone missing recorded head returns missing-evidence error",
			publishAfterPart0:   true,
			missingRecordedHead: true,
			expectFinalizeErr:   artifact.ErrMissing,
		},
		{
			name:               "multipart diff interrupted after first acknowledged part sends only remaining sequences",
			publishAfterPart0:  true,
			partialDiffPart0:   true,
			prepareAfterResume: true,
			wantLogState:       "interrupted",
			wantLogObjects:     1,
			wantResumeParts:    0,
		},
		{
			name:                "multipart diff interrupted with mismatched equal-length regenerated prefix is rejected before sending parts",
			publishAfterPart0:   true,
			partialDiffPart0:    true,
			mismatchPartialDiff: true,
			prepareAfterResume:  true,
			expectFinalizeErr:   artifact.ErrIntegrity,
		},
		{
			name:               "restored attempt with recorded head and missing base rejects finalization after PrepareArtifacts",
			publishAfterPart0:  true,
			omitDiffBase:       true,
			prepareAfterResume: true,
			expectFinalizeErr:  artifact.ErrMissing,
		},
		{
			name:               "restored attempt with conflicting local saved base is rejected by PrepareArtifacts",
			publishAfterPart0:  true,
			keepWorkspace:      true,
			corruptLocalBase:   true,
			prepareAfterResume: true,
			expectPrepareErr:   artifact.ErrIntegrity,
		},
		{
			name:                   "two restarts after clean recovery preserve staged short tail and finalize exact bytes",
			publishAfterPart0:      true,
			secondRestartTail:      "staged-after-first-restart\n",
			prepareAfterResume:     true,
			wantLogState:           "interrupted",
			wantLogObjects:         2,
			wantResumeParts:        1,
			verifyFinalLogContents: true,
		},
		{
			name:                      "two restarts after publishing second part and losing local log refresh offset and finalize interrupted",
			publishAfterPart0:         true,
			secondRestartPublishPart1: true,
			prepareAfterResume:        true,
			wantLogState:              "interrupted",
			wantLogObjects:            2,
			wantResumeParts:           0,
			verifyFinalLogContents:    true,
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
			name:                      "published complete diff for different head is rejected before completion without writes",
			publishAfterPart0:         true,
			publishMismatchedDiffHead: true,
			emptyWorkspace:            true,
			expectRestoreErr:          artifact.ErrIntegrity,
		},
		{
			name:                   "unacknowledged committed part without Hub receipt is rejected until receipt arrives then finalizes interrupted",
			publishAfterPart0:      false,
			prepareAfterResume:     true,
			spoolAfterResume:       "staged-before-receipt\n",
			wantLogState:           "interrupted",
			wantLogObjects:         2,
			wantResumeParts:        1,
			verifyFinalLogContents: true,
		},
		{
			name:                   "unacknowledged committed part with surviving part-0 and deleted log is rejected until receipt arrives then finalizes interrupted",
			publishAfterPart0:      false,
			keepWorkspace:          true,
			deleteLogFile:          true,
			wantLogState:           "interrupted",
			wantLogObjects:         1,
			wantResumeParts:        0,
			verifyFinalLogContents: true,
		},
		{
			name:                   "two unacknowledged committed parts with log truncated after part-0 is rejected until receipt arrives then finalizes interrupted",
			publishAfterPart0:      false,
			appendSecondPart:       true,
			keepWorkspace:          true,
			truncateLogAfterPart0:  true,
			wantLogState:           "interrupted",
			wantLogObjects:         2,
			wantResumeParts:        0,
			verifyFinalLogContents: true,
		},
		{
			name:                 "configured service returning fresh log reservation ID does not block diff delivery",
			publishAfterPart0:    true,
			freshReserveLog:      true,
			bestEffortLogSkipped: true,
		},
		{
			name:               "configured service returning fresh diff reservation ID rejects mismatch before appending or finalizing",
			publishAfterPart0:  true,
			finalizeOnOriginal: true,
			freshReserveDiff:   true,
			emptyWorkspace:     true,
			expectRestoreErr:   artifact.ErrConflict,
		},
		{
			name:                 "stale Hub receipt behind artifact service revision does not block diff delivery",
			publishAfterPart0:    true,
			appendSecondPart:     true,
			bestEffortLogSkipped: true,
		},
		{
			name:                    "verified log part 1 before seal on clean runner does not block diff delivery",
			publishAfterPart0:       true,
			appendSecondPart:        true,
			interruptSecondPartSeal: true,
			prepareAfterResume:      true,
			bestEffortLogSkipped:    true,
		},
		{
			name:                    "verified log part 1 before seal with intact local staging replays part 1 to heal seal and completes",
			publishAfterPart0:       true,
			appendSecondPart:        true,
			interruptSecondPartSeal: true,
			keepWorkspace:           true,
			prepareAfterResume:      true,
			wantLogState:            "interrupted",
			wantLogObjects:          3,
			wantResumeParts:         2,
			verifyFinalLogContents:  true,
		},
		{
			name:                   "verified log part 0 before first seal keeps manifest revision 0 without Hub receipt and is rejected on clean runner",
			publishAfterPart0:      false,
			interruptFirstPartSeal: true,
			prepareAfterResume:     true,
			expectFinalizeErr:      artifact.ErrConflict,
		},
		{
			name:                   "verified log part 0 before first seal with intact local staging replays to heal seal and completes",
			publishAfterPart0:      false,
			interruptFirstPartSeal: true,
			keepWorkspace:          true,
			prepareAfterResume:     true,
			wantLogState:           "interrupted",
			wantLogObjects:         2,
			wantResumeParts:        2,
			verifyFinalLogContents: true,
		},
		{
			name:              "missing workspace when diff is not yet finalized is rejected explicitly",
			publishAfterPart0: true,
			emptyWorkspace:    true,
			expectFinalizeErr: artifact.ErrMissing,
		},
		{
			name:                   "unacknowledged sealed diff rejects both initial and retried finalization until Hub receipt arrives",
			publishAfterPart0:      true,
			sealDiffWithoutPublish: true,
			wantLogState:           "interrupted",
			wantLogObjects:         1,
			wantResumeParts:        0,
		},
		{
			name:                    "replacement runner with empty artifact service skips log restore without failing",
			publishAfterPart0:       true,
			clearReplacementService: true,
			bestEffortLogSkipped:    true,
		},
		{
			name:               "one-upload reservation limit completes both artifacts without resending acknowledged log part",
			publishAfterPart0:  true,
			reservedBytesLimit: 4 << 20,
			prepareAfterResume: true,
			wantLogState:       "interrupted",
			wantLogObjects:     1,
			wantResumeParts:    0,
		},
		{
			name:                  "saved completion with cached diff on commit A and checkpoint on commit B rejects mismatch before upload",
			publishAfterPart0:     true,
			savedDiffMismatchHead: true,
			prepareAfterResume:    true,
			expectFinalizeErr:     artifact.ErrIntegrity,
		},
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t)
			reservedLimit := tc.reservedBytesLimit
			if reservedLimit == 0 {
				reservedLimit = 32 << 20
			}
			tracked := newTrackedArtifactServiceWithReservedLimit(t, h, reservedLimit)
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
				baseSHA := diff.BaseSHA
				if tc.omitDiffBase {
					baseSHA = ""
				}
				req := tracker.AttemptDiffRequest{BaseSHA: baseSHA, HeadSHA: diff.HeadSHA, CommitBound: true}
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
			if tc.interruptFirstPartSeal {
				tracked.setFailManifestPut(true)
			}
			firstLogErr := e1.ArtifactLog(ctx, part0+unuploaded)
			if tc.interruptFirstPartSeal {
				tracked.setFailManifestPut(false)
				if !errors.Is(firstLogErr, artifact.ErrStorage) {
					t.Fatalf("interrupted first seal ArtifactLog error = %v, want %v", firstLogErr, artifact.ErrStorage)
				}
			} else if firstLogErr != nil {
				t.Fatal(firstLogErr)
			}
			origLogID := e1.artifacts.log.ArtifactID
			if !artifact.ValidID(origLogID, "artifact") {
				t.Fatalf("missing original upload identity: %q", origLogID)
			}
			if tc.interruptFirstPartSeal {
				u, err := tracked.service.Upload(ctx, origLogID)
				if err != nil {
					t.Fatal(err)
				}
				objs, err := tracked.service.Objects(ctx, origLogID)
				if err != nil {
					t.Fatal(err)
				}
				if u.ManifestRevision != 0 || len(objs) != 1 {
					t.Fatalf("interrupted first seal left revision=%d objects=%d, want revision=0 objects=1", u.ManifestRevision, len(objs))
				}
			}
			if tc.publishAfterPart0 {
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}
			var committedPart1 string
			var appendedPart1 string
			if tc.appendSecondPart {
				part1 := strings.Repeat("b", 64<<10)
				appendedPart1 = part1
				if tc.interruptSecondPartSeal {
					tracked.setFailManifestPut(true)
				}
				secondLogErr := e1.ArtifactLog(ctx, part1)
				if tc.interruptSecondPartSeal {
					tracked.setFailManifestPut(false)
					if !errors.Is(secondLogErr, artifact.ErrStorage) {
						t.Fatalf("interrupted second seal ArtifactLog error = %v, want %v", secondLogErr, artifact.ErrStorage)
					}
					u, err := tracked.service.Upload(ctx, origLogID)
					if err != nil {
						t.Fatal(err)
					}
					objs, err := tracked.service.Objects(ctx, origLogID)
					if err != nil {
						t.Fatal(err)
					}
					if u.ManifestRevision != 1 || len(objs) != 2 {
						t.Fatalf("interrupted second seal left revision=%d objects=%d, want revision=1 objects=2", u.ManifestRevision, len(objs))
					}
				} else if secondLogErr != nil {
					t.Fatal(secondLogErr)
				}
				committedPart1 = (unuploaded + part1)[:64<<10]
			}
			var origDiffID string
			var origDiffParts int
			if tc.partialDiffPart0 {
				bundle, err := artifact.CaptureGit(ctx, dir1, base, head, 3)
				if err != nil {
					t.Fatal(err)
				}
				if len(bundle.Parts) < 2 {
					t.Fatalf("expected multipart diff capture, got %d parts", len(bundle.Parts))
				}
				origDiffParts = len(bundle.Parts)
				r := e1.artifacts.reservation
				r.Kind, r.Key = "diff", e1.data.AttemptID+":diff"
				u, err := e1.artifacts.client.Reserve(ctx, r)
				if err != nil {
					t.Fatal(err)
				}
				origDiffID = u.ArtifactID
				part0Diff := bundle.Parts[0]
				if tc.mismatchPartialDiff {
					mutated := bytes.Clone(part0Diff.Data)
					if len(mutated) == 0 {
						t.Fatal("expected non-empty diff part 0")
					}
					if mutated[0] == 'X' {
						mutated[0] = 'Y'
					} else {
						mutated[0] = 'X'
					}
					part0Diff.Data = mutated
					part0Diff.SHA256 = artifact.Digest(mutated)
				}
				if _, err := e1.artifacts.client.Append(ctx, origDiffID, part0Diff); err != nil {
					t.Fatal(err)
				}
			}
			if tc.sealDiffWithoutPublish {
				bundle, err := artifact.CaptureGit(ctx, dir1, base, head, 3)
				if err != nil {
					t.Fatal(err)
				}
				r := e1.artifacts.reservation
				r.Kind, r.Key = "diff", e1.data.AttemptID+":diff"
				u, err := e1.artifacts.client.Reserve(ctx, r)
				if err != nil {
					t.Fatal(err)
				}
				origDiffID = u.ArtifactID
				for _, part := range bundle.Parts {
					if _, err := e1.artifacts.client.Append(ctx, origDiffID, part); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := e1.artifacts.client.Finalize(ctx, origDiffID, "complete", &bundle.Capture); err != nil {
					t.Fatal(err)
				}
			}
			if tc.publishMismatchedDiffHead {
				if err := os.WriteFile(filepath.Join(dir1, "MISMATCH.txt"), []byte("different commit head\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				nativeChangeGit(t, dir1, "add", "MISMATCH.txt")
				nativeChangeGit(t, dir1, "commit", "-m", "mismatched diff head")
				wrongHead := revParse(dir1)
				if wrongHead == head {
					t.Fatal("mismatched diff head did not advance")
				}
				wrongBundle, err := artifact.CaptureGit(ctx, dir1, base, wrongHead, 3)
				if err != nil {
					t.Fatal(err)
				}
				r := e1.artifacts.reservation
				r.Kind, r.Key = "diff", e1.data.AttemptID+":diff"
				u, err := e1.artifacts.client.Reserve(ctx, r)
				if err != nil {
					t.Fatal(err)
				}
				origDiffID = u.ArtifactID
				for _, part := range wrongBundle.Parts {
					if _, err := e1.artifacts.client.Append(ctx, origDiffID, part); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := e1.artifacts.client.Finalize(ctx, origDiffID, "complete", &wrongBundle.Capture); err != nil {
					t.Fatal(err)
				}
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}
			if tc.finalizeOnOriginal {
				if err := e1.FinalizeArtifacts(ctx, dir1); err != nil {
					t.Fatal(err)
				}
				origDiffID = e1.artifacts.diff.ArtifactID
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}

			var savedCompletion json.RawMessage
			wantRestoredHead := head
			if tc.savedDiffMismatchHead {
				if err := os.WriteFile(filepath.Join(dir1, "COMMIT_B.txt"), []byte("second commit B\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				nativeChangeGit(t, dir1, "add", "COMMIT_B.txt")
				nativeChangeGit(t, dir1, "commit", "-m", "commit B")
				headB := revParse(dir1)
				if headB == head {
					t.Fatal("commit B did not advance head")
				}
				state := e1.CompletionSnapshot()
				state.WorktreeHead = headB
				if state.Data.Handoff == nil {
					t.Fatal("missing original handoff for saved completion")
				}
				handoff := *state.Data.Handoff
				handoff.HeadSHA = headB
				state.Data.Handoff = &handoff
				raw, err := json.Marshal(state)
				if err != nil {
					t.Fatal(err)
				}
				savedCompletion = raw
				wantRestoredHead = headB
			}

			dir2 := ""
			if tc.keepWorkspace {
				dir2 = dir1
				if tc.deleteLogFile {
					logPath := filepath.Join(dir1, ".detent", "artifacts", e1.data.AttemptID, "log")
					if err := os.Remove(logPath); err != nil {
						t.Fatal(err)
					}
				}
				if tc.truncateLogAfterPart0 {
					logPath := filepath.Join(dir1, ".detent", "artifacts", e1.data.AttemptID, "log")
					if err := os.Truncate(logPath, int64(len(part0))); err != nil {
						t.Fatal(err)
					}
				}
				if tc.deleteLogPart0 {
					part0Path := filepath.Join(dir1, ".detent", "artifacts", e1.data.AttemptID, "part-0")
					if err := os.Remove(part0Path); err != nil {
						t.Fatal(err)
					}
				}
				if tc.corruptLocalLog {
					logPath := filepath.Join(dir1, ".detent", "artifacts", e1.data.AttemptID, "log")
					if err := os.WriteFile(logPath, []byte(strings.Repeat("x", len(part0))+unuploaded), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.corruptLocalBase {
					basePath := filepath.Join(dir1, ".detent", "artifacts", e1.data.AttemptID, "base")
					if err := os.WriteFile(basePath, []byte(head), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if tc.missingRecordedHead {
					dir2 = nativeChangeSourceRepo(t)
				} else if !tc.emptyWorkspace {
					dir2 = cloneGitRepo(t, dir1)
					if tc.advanceCloneHead {
						if err := os.WriteFile(filepath.Join(dir2, "ADVANCED.txt"), []byte("later commit after attempt head\n"), 0o600); err != nil {
							t.Fatal(err)
						}
						nativeChangeGit(t, dir2, "add", "ADVANCED.txt")
						nativeChangeGit(t, dir2, "commit", "-m", "advance replacement checkout")
						if revParse(dir2) == head {
							t.Fatal("replacement clone head did not advance")
						}
					}
				}
				if err := os.RemoveAll(dir1); err != nil {
					t.Fatal(err)
				}
			}

			tracked.resetCounters()
			if tc.freshReserveLog {
				tracked.setFreshReserveKind("log", true)
			}
			if tc.freshReserveDiff {
				tracked.setFreshReserveKind("diff", true)
			}
			replacement, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.leaseHold})
			if err != nil {
				t.Fatal(err)
			}
			if tc.clearReplacementService {
				fixtureArtifactConfiguration(t, replacement, "", 0)
			} else {
				fixtureArtifactConfiguration(t, replacement, tracked.serviceID, 4<<20)
			}
			_, restoreErr := replacement.RestoreCompletion(ctx, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor, Repository: nativeChangeRepository}, claimed, savedCompletion)
			if tc.expectRestoreErr != nil {
				if !errors.Is(restoreErr, tc.expectRestoreErr) {
					t.Fatalf("RestoreCompletion error = %v, want %v", restoreErr, tc.expectRestoreErr)
				}
				if tc.publishMismatchedDiffHead || tc.freshReserveLog || tc.freshReserveDiff || tc.interruptSecondPartSeal {
					parts, finalizes := tracked.snapshot()
					if len(parts) != 0 || len(finalizes) != 0 {
						t.Fatalf("rejected restore triggered writes: parts=%+v finalizes=%+v", parts, finalizes)
					}
				}
				return
			}
			if restoreErr != nil {
				t.Fatalf("RestoreCompletion failed: %v", restoreErr)
			}

			e2 := replacement.RunExecution(issue.ID).(*nativeExecution)
			if tc.publishAfterPart0 {
				if !tc.bestEffortLogSkipped && e2.artifacts.log.ArtifactID != origLogID {
					t.Fatalf("restored log upload identity = %q, want %q", e2.artifacts.log.ArtifactID, origLogID)
				}
				if !tc.clearReplacementService {
					if tc.omitDiffBase || tc.savedDiffMismatchHead {
						if e2.artifacts.base != "" {
							t.Fatalf("restored diff base = %q, want empty", e2.artifacts.base)
						}
					} else if e2.artifacts.base != base {
						t.Fatalf("restored diff base = %q, want %q", e2.artifacts.base, base)
					}
					if e2.artifacts.head != wantRestoredHead {
						t.Fatalf("restored diff head = %q, want %q", e2.artifacts.head, wantRestoredHead)
					}
					if tc.savedDiffMismatchHead {
						if e2.lastDiff == nil || e2.lastDiff.CommitBound || e2.lastDiff.HeadSHA != head {
							t.Fatalf("expected RestoredDiff to clear CommitBound while retaining commit A, got %+v", e2.lastDiff)
						}
					}
				}
			}
			var publishedSecondPart string
			if tc.secondRestartTail != "" || tc.secondRestartPublishPart1 {
				if err := e2.PrepareArtifacts(ctx, dir2); err != nil {
					t.Fatalf("first recovery PrepareArtifacts failed: %v", err)
				}
				if tc.secondRestartPublishPart1 {
					publishedSecondPart = strings.Repeat("b", 64<<10)
					if err := e2.ArtifactLog(ctx, publishedSecondPart); err != nil {
						t.Fatalf("first recovery ArtifactLog part 1 failed: %v", err)
					}
					if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
						t.Fatal(err)
					}
					parts, _ := tracked.snapshot()
					if len(parts) != 1 || parts[0].ArtifactID != origLogID || parts[0].Sequence != 1 {
						t.Fatalf("first recovery part 1 upload = %+v, want 1 upload at sequence 1 for %s", parts, origLogID)
					}
					logPath := filepath.Join(dir2, ".detent", "artifacts", e2.data.AttemptID, "log")
					if err := os.Remove(logPath); err != nil {
						t.Fatal(err)
					}
					tracked.resetCounters()
				} else {
					if err := e2.ArtifactLog(ctx, tc.secondRestartTail); err != nil {
						t.Fatalf("first recovery ArtifactLog failed: %v", err)
					}
					parts, _ := tracked.snapshot()
					if len(parts) != 0 {
						t.Fatalf("short staged tail unexpectedly flushed before second restart: %+v", parts)
					}
				}
				replacement2, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.leaseHold})
				if err != nil {
					t.Fatal(err)
				}
				fixtureArtifactConfiguration(t, replacement2, tracked.serviceID, 4<<20)
				if _, err := replacement2.RestoreCompletion(ctx, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor, Repository: nativeChangeRepository}, claimed, nil); err != nil {
					t.Fatalf("second RestoreCompletion failed: %v", err)
				}
				e2 = replacement2.RunExecution(issue.ID).(*nativeExecution)
			}
			if tc.prepareAfterResume {
				prepareErr := e2.PrepareArtifacts(ctx, dir2)
				if tc.expectPrepareErr != nil {
					if !errors.Is(prepareErr, tc.expectPrepareErr) {
						t.Fatalf("PrepareArtifacts error = %v, want %v", prepareErr, tc.expectPrepareErr)
					}
					if tc.corruptLocalBase && e2.artifacts.base != base {
						t.Fatalf("conflicting local base overwrote attempt base = %q, want %q", e2.artifacts.base, base)
					}
					parts, finalizes := tracked.snapshot()
					if len(parts) != 0 || len(finalizes) != 0 {
						t.Fatalf("failed PrepareArtifacts triggered writes: parts=%+v finalizes=%+v", parts, finalizes)
					}
					if tc.interruptSecondPartSeal {
						if err := e2.FinalizeArtifacts(ctx, dir2); err != nil {
							t.Fatalf("FinalizeArtifacts after unsealed log part = %v, want nil", err)
						}
						if !e2.artifacts.finished || e2.artifacts.diff.State != "complete" {
							t.Fatalf("FinalizeArtifacts did not complete delivery-critical diff: finished=%v diff=%+v", e2.artifacts.finished, e2.artifacts.diff)
						}
					}
					return
				}
				if prepareErr != nil {
					t.Fatalf("PrepareArtifacts on clean runner failed: %v", prepareErr)
				}
				if tc.omitDiffBase && e2.artifacts.base != "" {
					t.Fatalf("PrepareArtifacts fabricated base = %q on restored attempt without recorded base", e2.artifacts.base)
				}
				if tc.secondRestartPublishPart1 {
					gotOffset, ok, err := readLogSegmentOffset(filepath.Join(dir2, ".detent", "artifacts", e2.data.AttemptID))
					if err != nil {
						t.Fatal(err)
					}
					wantOffset := logSegmentOffset{Sequence: 2, Bytes: int64(len(part0) + len(publishedSecondPart))}
					if !ok || gotOffset != wantOffset {
						t.Fatalf("refreshed log-offset = (%+v, %v), want %+v", gotOffset, ok, wantOffset)
					}
				}
			}
			if tc.spoolAfterResume != "" {
				if err := e2.SpoolArtifactLog(ctx, tc.spoolAfterResume); err != nil {
					t.Fatalf("SpoolArtifactLog after resume failed: %v", err)
				}
			}
			if tc.appendAfterResume != "" {
				if err := e2.ArtifactLog(ctx, tc.appendAfterResume); err != nil {
					t.Fatalf("ArtifactLog after resume failed: %v", err)
				}
			}

			if !tc.publishAfterPart0 && !tc.interruptFirstPartSeal {
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}
			if tc.sealDiffWithoutPublish {
				if err := e2.FinalizeArtifacts(ctx, dir2); !errors.Is(err, artifact.ErrConflict) {
					t.Fatalf("first FinalizeArtifacts with unacknowledged sealed diff = %v, want %v", err, artifact.ErrConflict)
				}
				if e2.artifacts.finished {
					t.Fatal("first FinalizeArtifacts with unacknowledged sealed diff marked artifacts finished")
				}
				if err := e2.FinalizeArtifacts(ctx, dir2); !errors.Is(err, artifact.ErrConflict) {
					t.Fatalf("second FinalizeArtifacts with unacknowledged sealed diff = %v, want %v", err, artifact.ErrConflict)
				}
				if e2.artifacts.finished {
					t.Fatal("second FinalizeArtifacts with unacknowledged sealed diff marked artifacts finished")
				}
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}
			finalizeErr := e2.FinalizeArtifacts(ctx, dir2)
			if tc.expectFinalizeErr != nil {
				if tc.interruptFirstPartSeal {
					if finalizeErr != nil {
						t.Fatalf("FinalizeArtifacts with unsealed log part = %v, want nil", finalizeErr)
					}
					if !e2.artifacts.finished || e2.artifacts.diff.State != "complete" {
						t.Fatalf("FinalizeArtifacts did not complete delivery-critical diff: finished=%v diff=%+v", e2.artifacts.finished, e2.artifacts.diff)
					}
					return
				}
				if !errors.Is(finalizeErr, tc.expectFinalizeErr) {
					t.Fatalf("FinalizeArtifacts error = %v, want %v", finalizeErr, tc.expectFinalizeErr)
				}
				if e2.artifacts.finished {
					t.Fatal("failed FinalizeArtifacts marked artifacts finished")
				}
				if tc.mismatchPartialDiff {
					parts, _ := tracked.snapshot()
					if len(parts) != 0 {
						t.Fatalf("mismatched diff prefix uploaded parts: %+v", parts)
					}
				}
				if tc.savedDiffMismatchHead {
					parts, finalizes := tracked.snapshot()
					if len(parts) != 0 || len(finalizes) != 0 {
						t.Fatalf("mismatched saved completion triggered writes: parts=%+v finalizes=%+v", parts, finalizes)
					}
				}
				return
			}
			if finalizeErr != nil {
				t.Fatalf("FinalizeArtifacts failed: %v", finalizeErr)
			}
			if tc.bestEffortLogSkipped {
				if !tc.clearReplacementService && (!e2.artifacts.finished || e2.artifacts.diff.State != "complete") {
					t.Fatalf("FinalizeArtifacts did not complete delivery-critical diff: finished=%v diff=%+v", e2.artifacts.finished, e2.artifacts.diff)
				}
				return
			}

			resumeParts, resumeFinalizes := tracked.snapshot()
			var logParts []recordedPartUpload
			var diffParts []recordedPartUpload
			for _, call := range resumeParts {
				if call.ArtifactID == origLogID {
					if (call.Sequence == 0 && (!tc.interruptFirstPartSeal || !tc.keepWorkspace)) || (tc.appendSecondPart && (!tc.interruptSecondPartSeal || !tc.keepWorkspace) && call.Sequence == 1) {
						t.Fatalf("repeated committed part %d for %s: %+v", call.Sequence, origLogID, resumeParts)
					}
					logParts = append(logParts, call)
				}
				if origDiffID != "" && call.ArtifactID == origDiffID {
					diffParts = append(diffParts, call)
				}
			}
			if len(logParts) != tc.wantResumeParts {
				t.Fatalf("resumed log part uploads = %+v, want %d", logParts, tc.wantResumeParts)
			}
			if tc.interruptSecondPartSeal && tc.keepWorkspace && (len(logParts) != 2 || logParts[0].Sequence != 1 || logParts[1].Sequence != 2) {
				t.Fatalf("resumed log part uploads for healed second part = %+v, want sequences 1 and 2", logParts)
			}
			if tc.spoolAfterResume != "" && (len(logParts) != 1 || logParts[0].Sequence != 1) {
				t.Fatalf("resumed log part uploads for staged tail = %+v, want 1 PUT at sequence 1", logParts)
			}
			if tc.partialDiffPart0 {
				if e2.artifacts.diff.ArtifactID != origDiffID {
					t.Fatalf("resumed diff upload identity = %q, want %q", e2.artifacts.diff.ArtifactID, origDiffID)
				}
				if len(diffParts) != origDiffParts-1 {
					t.Fatalf("resumed diff part uploads = %+v, want %d remaining parts", diffParts, origDiffParts-1)
				}
				for i, call := range diffParts {
					if call.Sequence != i+1 {
						t.Fatalf("resumed diff part[%d] sequence = %d, want %d (all=%+v)", i, call.Sequence, i+1, diffParts)
					}
				}
			}
			if tc.sealDiffWithoutPublish {
				if e2.artifacts.diff.ArtifactID != origDiffID {
					t.Fatalf("reconciled sealed diff upload identity = %q, want %q", e2.artifacts.diff.ArtifactID, origDiffID)
				}
				if len(diffParts) != 0 {
					t.Fatalf("reconciled sealed diff uploaded duplicate parts: %+v", diffParts)
				}
				for _, finalizedID := range resumeFinalizes {
					if finalizedID == origDiffID {
						t.Fatalf("reconciled sealed diff finalized again: %+v", resumeFinalizes)
					}
				}
			}
			if tc.publishMismatchedDiffHead {
				if err := os.WriteFile(filepath.Join(dir1, "MISMATCH.txt"), []byte("different commit head\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				nativeChangeGit(t, dir1, "add", "MISMATCH.txt")
				nativeChangeGit(t, dir1, "commit", "-m", "mismatched diff head")
				wrongHead := revParse(dir1)
				if wrongHead == head {
					t.Fatal("mismatched diff head did not advance")
				}
				wrongBundle, err := artifact.CaptureGit(ctx, dir1, base, wrongHead, 3)
				if err != nil {
					t.Fatal(err)
				}
				r := e1.artifacts.reservation
				r.Kind, r.Key = "diff", e1.data.AttemptID+":diff"
				u, err := e1.artifacts.client.Reserve(ctx, r)
				if err != nil {
					t.Fatal(err)
				}
				origDiffID = u.ArtifactID
				for _, part := range wrongBundle.Parts {
					if _, err := e1.artifacts.client.Append(ctx, origDiffID, part); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := e1.artifacts.client.Finalize(ctx, origDiffID, "complete", &wrongBundle.Capture); err != nil {
					t.Fatal(err)
				}
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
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

			if tc.partialDiffPart0 {
				body, ref, err := tracked.service.Manifest(ctx, origDiffID, 0)
				if err != nil {
					t.Fatal(err)
				}
				if ref.State != "complete" || ref.Objects != origDiffParts {
					t.Fatalf("finalized diff manifest ref = %+v, want complete with %d objects", ref, origDiffParts)
				}
				var diffManifest artifact.Manifest
				if err := json.Unmarshal(body, &diffManifest); err != nil {
					t.Fatal(err)
				}
				if diffManifest.Capture == nil || diffManifest.Capture.Base != base || diffManifest.Capture.Head != head {
					t.Fatalf("diff manifest capture = %+v, want base=%s head=%s", diffManifest.Capture, base, head)
				}
				return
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
			wantTail := tc.spoolAfterResume + tc.appendAfterResume
			if tc.truncateLogAfterPart0 {
				wantTail = committedPart1 + wantTail
			} else if tc.interruptSecondPartSeal && tc.keepWorkspace {
				wantTail = unuploaded + appendedPart1 + wantTail
			} else if tc.secondRestartPublishPart1 {
				wantTail = publishedSecondPart + wantTail
			} else if tc.secondRestartTail != "" {
				wantTail = tc.secondRestartTail + wantTail
			} else if tc.finalizeOnOriginal || (tc.keepWorkspace && !tc.deleteLogFile) {
				wantTail = unuploaded
			}
			wantBytes := int64(len(part0) + len(wantTail))
			if logRef.Bytes != wantBytes {
				t.Fatalf("final log receipt bytes = %d, want %d", logRef.Bytes, wantBytes)
			}
			if tc.verifyFinalLogContents {
				logBody, _, err := tracked.service.Manifest(ctx, logRef.ArtifactID, logRef.Revision)
				if err != nil {
					t.Fatal(err)
				}
				var logManifest artifact.Manifest
				if err := json.Unmarshal(logBody, &logManifest); err != nil {
					t.Fatal(err)
				}
				var combined bytes.Buffer
				for _, obj := range logManifest.Objects {
					_, data, err := tracked.service.ReadObject(ctx, logRef.ArtifactID, logRef.Revision, obj.ID)
					if err != nil {
						t.Fatal(err)
					}
					combined.Write(data)
				}
				if combined.String() != part0+wantTail {
					t.Fatalf("final log contents length = %d, want %d (duplicate or missing bytes)", combined.Len(), len(part0+wantTail))
				}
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

func TestRestoreCompletionPrepareFinishEnforcesArtifactEvidence(t *testing.T) {
	t.Parallel()

	type scenario struct {
		name                                string
		uploadLogAfterRestore               bool
		publishLogPart0                     bool
		publishLogPart0AfterRestore         bool
		interruptSecondPartSeal             bool
		appendSecondPartAfterRestore        bool
		interruptSecondPartSealAfterRestore bool
		pauseFinalizeAndAppendSecondPart    bool
		prepareCleanWorkspace               bool
		finalizeDiffOnly                    bool
		finalizeAll                         bool
		clearReplacementService             bool
		configureOtherReplacementService    bool
		seedPriorArtifacts                  int
		seedSameAttemptVersionArtifacts     int
		seedOtherServiceScreenshot          bool
		seedOtherServiceVersionDiffAuth     bool
		wantRestoreErr                      error
		wantErr                             error
		wantSettled                         bool
		wantLogState                        string
		wantFinalizes                       int
		bestEffortLogSkipped                bool
	}

	scenarios := []scenario{
		{
			name:                    "unsealed verified log part still enforces missing diff on PrepareFinish without FinalizeArtifacts",
			publishLogPart0:         true,
			interruptSecondPartSeal: true,
			wantErr:                 artifact.ErrMissing,
			wantSettled:             false,
		},
		{
			name:                         "sealed unacknowledged log part arriving after restore does not block PrepareFinish when diff is finalized",
			publishLogPart0:              true,
			finalizeDiffOnly:             true,
			appendSecondPartAfterRestore: true,
			wantSettled:                  true,
			bestEffortLogSkipped:         true,
		},
		{
			name:                                "unsealed verified log part arriving after restore does not block PrepareFinish when diff is finalized",
			publishLogPart0:                     true,
			finalizeDiffOnly:                    true,
			interruptSecondPartSealAfterRestore: true,
			wantSettled:                         true,
			bestEffortLogSkipped:                true,
		},
		{
			name:                         "sealed unacknowledged log part arriving after PrepareArtifacts on clean workspace does not block PrepareFinish",
			publishLogPart0:              true,
			finalizeDiffOnly:             true,
			prepareCleanWorkspace:        true,
			appendSecondPartAfterRestore: true,
			wantSettled:                  true,
			bestEffortLogSkipped:         true,
		},
		{
			name:                                "unsealed verified log part arriving after PrepareArtifacts on clean workspace does not block PrepareFinish",
			publishLogPart0:                     true,
			finalizeDiffOnly:                    true,
			prepareCleanWorkspace:               true,
			interruptSecondPartSealAfterRestore: true,
			wantSettled:                         true,
			bestEffortLogSkipped:                true,
		},
		{
			name:                        "unsealed verified log part with receipt published after restore does not block PrepareFinish",
			publishLogPart0:             false,
			publishLogPart0AfterRestore: true,
			interruptSecondPartSeal:     true,
			finalizeDiffOnly:            true,
			wantSettled:                 true,
			bestEffortLogSkipped:        true,
		},
		{
			name:                    "unpublished log part before restore with unset artifact service does not block RestoreCompletion or PrepareFinish",
			publishLogPart0:         false,
			clearReplacementService: true,
			wantSettled:             true,
			bestEffortLogSkipped:    true,
		},
		{
			name:                             "unpublished log part on service A with replacement configured for bound service B still enforces missing diff on PrepareFinish",
			publishLogPart0:                  false,
			configureOtherReplacementService: true,
			wantErr:                          artifact.ErrMissing,
			wantSettled:                      false,
		},
		{
			name:                             "unpublished log part arriving on service A after restore still enforces missing diff on PrepareFinish",
			uploadLogAfterRestore:            true,
			publishLogPart0:                  false,
			configureOtherReplacementService: true,
			wantErr:                          artifact.ErrMissing,
			wantSettled:                      false,
		},
		{
			name:                        "unpublished log part arriving after restore with unset artifact service does not block PrepareFinish",
			uploadLogAfterRestore:       true,
			publishLogPart0:             false,
			publishLogPart0AfterRestore: false,
			clearReplacementService:     true,
			wantSettled:                 true,
			bestEffortLogSkipped:        true,
		},
		{
			name:                        "late receipt published after restore with unset artifact service does not block PrepareFinish",
			uploadLogAfterRestore:       true,
			publishLogPart0:             false,
			publishLogPart0AfterRestore: true,
			interruptSecondPartSeal:     true,
			clearReplacementService:     true,
			wantSettled:                 true,
			bestEffortLogSkipped:        true,
		},
		{
			name:                    "acknowledged log displaced past work-item artifact limit with unset artifact service does not block RestoreCompletion or PrepareFinish",
			publishLogPart0:         true,
			seedPriorArtifacts:      64,
			clearReplacementService: true,
			wantSettled:             true,
			bestEffortLogSkipped:    true,
		},
		{
			name:                        "late receipt displaced past work-item artifact limit after restore with unset artifact service does not block PrepareFinish",
			uploadLogAfterRestore:       true,
			publishLogPart0:             false,
			publishLogPart0AfterRestore: true,
			interruptSecondPartSeal:     true,
			seedPriorArtifacts:          64,
			clearReplacementService:     true,
			wantSettled:                 true,
			bestEffortLogSkipped:        true,
		},
		{
			name:            "unfinalized diff without workspace prevents settlement on PrepareFinish",
			publishLogPart0: true,
			wantErr:         artifact.ErrMissing,
			wantSettled:     false,
		},
		{
			name:                 "unacknowledged log upload with finalized diff does not block PrepareFinish",
			publishLogPart0:      false,
			finalizeDiffOnly:     true,
			wantSettled:          true,
			bestEffortLogSkipped: true,
		},
		{
			name:            "already finalized log and diff allow settlement on PrepareFinish without workspace",
			publishLogPart0: true,
			finalizeAll:     true,
			wantSettled:     true,
			wantLogState:    "complete",
			wantFinalizes:   0,
		},
		{
			name:                             "unacknowledged log part arriving while finalize is in flight does not block PrepareFinish settlement",
			publishLogPart0:                  true,
			finalizeDiffOnly:                 true,
			pauseFinalizeAndAppendSecondPart: true,
			wantSettled:                      true,
			bestEffortLogSkipped:             true,
		},
		{
			name:                            "acknowledged log with 64 same-attempt version-scoped artifacts and unset artifact service does not block RestoreCompletion or PrepareFinish",
			publishLogPart0:                 true,
			seedSameAttemptVersionArtifacts: 64,
			clearReplacementService:         true,
			wantSettled:                     true,
			bestEffortLogSkipped:            true,
		},
		{
			name:                            "acknowledged uploading log and finalized diff with 64 same-attempt version-scoped artifacts finalize interrupted and settle on PrepareFinish",
			publishLogPart0:                 true,
			finalizeDiffOnly:                true,
			seedSameAttemptVersionArtifacts: 64,
			wantSettled:                     true,
			wantLogState:                    "interrupted",
			wantFinalizes:                   1,
		},
		{
			name:                       "completed same-attempt screenshot on another bound service does not block recovery on configured service",
			publishLogPart0:            true,
			finalizeDiffOnly:           true,
			seedOtherServiceScreenshot: true,
			wantSettled:                true,
			wantLogState:               "interrupted",
			wantFinalizes:              1,
		},
		{
			name:                            "live version-scoped diff authorization on another bound service does not block recovery on configured service",
			publishLogPart0:                 true,
			finalizeDiffOnly:                true,
			seedOtherServiceVersionDiffAuth: true,
			wantSettled:                     true,
			wantLogState:                    "interrupted",
			wantFinalizes:                   1,
		},
		{
			name:             "acknowledged uploading log with finalized diff finalizes interrupted and settles on PrepareFinish",
			publishLogPart0:  true,
			finalizeDiffOnly: true,
			wantSettled:      true,
			wantLogState:     "interrupted",
			wantFinalizes:    1,
		},
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t)
			tracked := newTrackedArtifactService(t, h)
			issue := h.createInProgress(t, "Deferred completion artifact gate: "+tc.name)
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
			if err := os.WriteFile(filepath.Join(dir1, "README.md"), []byte("deferred completion source change\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			nativeChangeGit(t, dir1, "add", "README.md")
			nativeChangeGit(t, dir1, "commit", "-m", "deferred completion change")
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
			if !tc.uploadLogAfterRestore {
				if err := e1.ArtifactLog(ctx, part0); err != nil {
					t.Fatal(err)
				}
				if tc.publishLogPart0 {
					if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
						t.Fatal(err)
					}
				}
				if tc.interruptSecondPartSeal {
					tracked.setFailManifestPut(true)
					if err := e1.ArtifactLog(ctx, strings.Repeat("b", 64<<10)); !errors.Is(err, artifact.ErrStorage) {
						t.Fatalf("interrupted second seal error = %v, want %v", err, artifact.ErrStorage)
					}
					tracked.setFailManifestPut(false)
				}
			}
			if tc.finalizeDiffOnly {
				bundle, err := artifact.CaptureGit(ctx, dir1, base, head, 3)
				if err != nil {
					t.Fatal(err)
				}
				r := e1.artifacts.reservation
				r.Kind, r.Key = "diff", e1.data.AttemptID+":diff"
				u, err := e1.artifacts.client.Reserve(ctx, r)
				if err != nil {
					t.Fatal(err)
				}
				for _, part := range bundle.Parts {
					if _, err := e1.artifacts.client.Append(ctx, u.ArtifactID, part); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := e1.artifacts.client.Finalize(ctx, u.ArtifactID, "complete", &bundle.Capture); err != nil {
					t.Fatal(err)
				}
				if tc.publishLogPart0 {
					if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
						t.Fatal(err)
					}
				} else {
					_, diffRef, err := tracked.service.Manifest(ctx, u.ArtifactID, 0)
					if err != nil {
						t.Fatal(err)
					}
					if err := tracked.remote.Publish(ctx, diffRef); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.finalizeAll {
				if err := e1.FinalizeArtifacts(ctx, dir1); err != nil {
					t.Fatal(err)
				}
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}

			savedCompletion := e1.CompletionState()
			targetLogID := e1.artifacts.log.ArtifactID
			targetAttemptID := e1.data.AttemptID
			targetRunID := e1.data.RunID
			if tc.seedPriorArtifacts > 0 || tc.seedSameAttemptVersionArtifacts > 0 || tc.seedOtherServiceScreenshot || tc.seedOtherServiceVersionDiffAuth {
				now := h.clock().UTC()
				var otherServiceID string
				if tc.seedOtherServiceScreenshot || tc.seedOtherServiceVersionDiffAuth {
					otherPublisherID, _ := testsupport.NativeChangePublisher(t, h.config, h.project)
					otherServiceID = artifact.NewID("service")
					otherBinding := artifact.Binding{ServiceID: otherServiceID, Origin: "https://other.artifacts.example", Mode: "customer", PublisherTokenID: otherPublisherID}
					if err := h.admin.Transport().Request(ctx, http.MethodPut, h.admin.Scope()+"/onboarding/artifact-services/"+otherBinding.ServiceID, otherBinding, nil); err != nil {
						t.Fatal(err)
					}
				}
				if tc.seedOtherServiceVersionDiffAuth {
					versionID := artifact.NewID("version")
					versionDiffReservation := e1.artifacts.reservation
					versionDiffReservation.ServiceID = otherServiceID
					versionDiffReservation.Mode = "customer"
					versionDiffReservation.HostedOptIn = false
					versionDiffReservation.VersionID = versionID
					versionDiffReservation.Kind = "diff"
					versionDiffReservation.Key = versionID + ":diff"
					versionDiffReservation.Bytes = 1024
					if err := h.native.Transport().Request(ctx, http.MethodPost, h.native.Scope()+"/work-items/"+issue.ID+"/artifact-authority", versionDiffReservation, nil); err != nil {
						t.Fatal(err)
					}
				}
				h.reopen(func(w tenantstore.Writer) error {
					if tc.seedOtherServiceScreenshot {
						screenshotRef := artifact.Reference{
							SchemaVersion: 1,
							Scope: artifact.Scope{
								OrganizationID: string(h.organization),
								ProjectID:      string(h.project),
								WorkItemID:     issue.ID,
								RunID:          targetRunID,
								AttemptID:      targetAttemptID,
							},
							ServiceID:    otherServiceID,
							ArtifactID:   artifact.NewID("artifact"),
							ManifestID:   artifact.NewID("manifest"),
							Revision:     1,
							SHA256:       artifact.Digest([]byte("other-service-screenshot")),
							Kind:         "screenshot",
							State:        "complete",
							Availability: "available",
							Bytes:        16,
							Objects:      1,
							ExpiresAt:    now.Add(24 * time.Hour),
							ObservedAt:   now,
						}
						if _, err := w.AppendArtifactReference(ctx, screenshotRef); err != nil {
							return err
						}
					}
					for i := range tc.seedPriorArtifacts {
						priorRef := artifact.Reference{
							SchemaVersion: 1,
							Scope: artifact.Scope{
								OrganizationID: string(h.organization),
								ProjectID:      string(h.project),
								WorkItemID:     issue.ID,
								RunID:          artifact.NewID("run"),
								AttemptID:      artifact.NewID("attempt"),
							},
							ServiceID:    tracked.serviceID,
							ArtifactID:   fmt.Sprintf("artifact_0000000000000000000000000000%04x", i+1),
							ManifestID:   artifact.NewID("manifest"),
							Revision:     1,
							SHA256:       artifact.Digest([]byte(fmt.Sprintf("prior-artifact-%d", i+1))),
							Kind:         "log",
							State:        "complete",
							Availability: "available",
							Bytes:        16,
							Objects:      1,
							ExpiresAt:    now.Add(24 * time.Hour),
							ObservedAt:   now,
						}
						if _, err := w.AppendArtifactReference(ctx, priorRef); err != nil {
							return err
						}
					}
					for i := range tc.seedSameAttemptVersionArtifacts {
						versionRef := artifact.Reference{
							SchemaVersion: 1,
							Scope: artifact.Scope{
								OrganizationID: string(h.organization),
								ProjectID:      string(h.project),
								WorkItemID:     issue.ID,
								RunID:          targetRunID,
								AttemptID:      targetAttemptID,
								VersionID:      artifact.NewID("version"),
							},
							ServiceID:    tracked.serviceID,
							ArtifactID:   fmt.Sprintf("artifact_0000000000000000000000000000%04x", tc.seedPriorArtifacts+i+1),
							ManifestID:   artifact.NewID("manifest"),
							Revision:     1,
							SHA256:       artifact.Digest([]byte(fmt.Sprintf("same-attempt-version-artifact-%d", i+1))),
							Kind:         "screenshot",
							State:        "complete",
							Availability: "available",
							Bytes:        16,
							Objects:      1,
							ExpiresAt:    now.Add(24 * time.Hour),
							ObservedAt:   now,
						}
						if _, err := w.AppendArtifactReference(ctx, versionRef); err != nil {
							return err
						}
					}
					return nil
				})
			}
			assertDisplacedFromUnfiltered := func() {
				t.Helper()
				unfiltered, err := h.native.Artifacts(ctx, tracker.NativeWorkItemID(issue.ID))
				if err != nil {
					t.Fatal(err)
				}
				if len(unfiltered) != 64 {
					t.Fatalf("unfiltered work-item artifacts len = %d, want 64", len(unfiltered))
				}
				for _, ref := range unfiltered {
					if ref.ArtifactID == targetLogID {
						t.Fatalf("target log %s was not displaced from unfiltered work-item artifacts", targetLogID)
					}
				}
			}
			if err := os.RemoveAll(dir1); err != nil {
				t.Fatal(err)
			}

			tracked.resetCounters()
			var replacementTracked *trackedArtifactService
			replacement, err := newTestScheduler(h.native.Transport(), SchedulerConfig{OrganizationID: h.organization, NativeProjects: map[string]tracker.ProjectID{"local": h.project}, Machine: fixtureSchedulerMachine(h.scheduler), HeartbeatInterval: time.Second, LeaseTTL: 90 * time.Second, LeaseHold: h.leaseHold})
			if err != nil {
				t.Fatal(err)
			}
			if tc.clearReplacementService {
				fixtureArtifactConfiguration(t, replacement, "", 0)
			} else if tc.configureOtherReplacementService {
				replacementTracked = newTrackedArtifactService(t, h)
				fixtureArtifactConfiguration(t, h.scheduler, tracked.serviceID, 4<<20)
				fixtureArtifactConfiguration(t, replacement, replacementTracked.serviceID, 4<<20)
				replacementTracked.resetCounters()
			} else {
				fixtureArtifactConfiguration(t, replacement, tracked.serviceID, 4<<20)
			}
			if (tc.seedPriorArtifacts > 0 || tc.seedSameAttemptVersionArtifacts > 0) && tc.publishLogPart0 {
				assertDisplacedFromUnfiltered()
			}
			_, restoreErr := replacement.RestoreCompletion(ctx, orchestrator.SchedulingRequest{ProjectID: "local", Policy: h.descriptor, Repository: nativeChangeRepository}, claimed, savedCompletion)
			if tc.wantRestoreErr != nil {
				if !errors.Is(restoreErr, tc.wantRestoreErr) {
					t.Fatalf("RestoreCompletion error = %v, want %v", restoreErr, tc.wantRestoreErr)
				}
				if e2, ok := replacement.RunExecution(issue.ID).(*nativeExecution); ok && (e2.data.AttemptID == targetAttemptID || e2.settled) {
					t.Fatalf("failed RestoreCompletion registered or settled execution: attempt=%q settled=%v", e2.data.AttemptID, e2.settled)
				}
				h.reopen(func(w tenantstore.Writer) error {
					attempt, err := w.Attempt(ctx, targetAttemptID)
					if err != nil {
						return err
					}
					if attempt.Status != "running" {
						t.Fatalf("attempt status after rejected RestoreCompletion = %q, want running", attempt.Status)
					}
					return nil
				})
				parts, finalizes := tracked.snapshot()
				if len(parts) != 0 || len(finalizes) != 0 {
					t.Fatalf("rejected RestoreCompletion triggered artifact writes: parts=%+v finalizes=%+v", parts, finalizes)
				}
				if replacementTracked != nil {
					reserves := replacementTracked.reserveSnapshot()
					bParts, bFinalizes := replacementTracked.snapshot()
					if len(reserves) != 0 || len(bParts) != 0 || len(bFinalizes) != 0 {
						t.Fatalf("rejected RestoreCompletion triggered writes on replacement service B: reserves=%+v parts=%+v finalizes=%+v", reserves, bParts, bFinalizes)
					}
				}
				changes, err := h.admin.Changes(ctx, tracker.NativeWorkItemID(issue.ID))
				if err != nil {
					t.Fatal(err)
				}
				if len(changes) != 0 {
					t.Fatalf("rejected RestoreCompletion opened change on Hub: %+v", changes)
				}
				byAttempt, err := h.native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(issue.ID), targetAttemptID)
				if err != nil {
					t.Fatal(err)
				}
				if tc.publishLogPart0 {
					if len(byAttempt) != 1 || byAttempt[0].ArtifactID != targetLogID {
						t.Fatalf("attempt-scoped artifacts = %+v, want [%s]", byAttempt, targetLogID)
					}
				} else {
					if len(byAttempt) != 0 {
						t.Fatalf("unpublished attempt-scoped artifacts = %+v, want empty", byAttempt)
					}
					pending, err := h.native.AttemptPendingArtifacts(ctx, tracker.NativeWorkItemID(issue.ID), targetAttemptID)
					if err != nil {
						t.Fatal(err)
					}
					if len(pending) == 0 {
						t.Fatal("expected pending upload record for unpublished attempt log")
					}
				}
				return
			}
			if restoreErr != nil {
				t.Fatalf("RestoreCompletion failed: %v", restoreErr)
			}
			e2 := replacement.RunExecution(issue.ID).(*nativeExecution)
			if tc.uploadLogAfterRestore {
				u, err := e1.artifacts.client.Reserve(ctx, e1.artifacts.reservation)
				if err != nil {
					t.Fatal(err)
				}
				targetLogID = u.ArtifactID
				part0Bytes := []byte(part0)
				if _, err := e1.artifacts.client.Append(ctx, targetLogID, artifact.Part{
					Sequence:  0,
					MediaType: "text/plain; charset=utf-8",
					SHA256:    artifact.Digest(part0Bytes),
					Data:      part0Bytes,
				}); err != nil {
					t.Fatal(err)
				}
				if tc.interruptSecondPartSeal {
					part1Bytes := []byte(strings.Repeat("b", 64<<10))
					tracked.setFailManifestPut(true)
					if _, err := e1.artifacts.client.Append(ctx, targetLogID, artifact.Part{
						Sequence:  1,
						MediaType: "text/plain; charset=utf-8",
						SHA256:    artifact.Digest(part1Bytes),
						Data:      part1Bytes,
					}); !errors.Is(err, artifact.ErrStorage) {
						t.Fatalf("interrupted late second seal error = %v, want %v", err, artifact.ErrStorage)
					}
					tracked.setFailManifestPut(false)
				}
				tracked.resetCounters()
			}
			if tc.prepareCleanWorkspace {
				dir2 := nativeChangeSourceRepo(t)
				if err := e2.PrepareArtifacts(ctx, dir2); err != nil {
					t.Fatalf("PrepareArtifacts on clean replacement workspace failed: %v", err)
				}
			}
			if tc.appendSecondPartAfterRestore || tc.interruptSecondPartSealAfterRestore {
				part1 := []byte(strings.Repeat("b", 64<<10))
				if tc.interruptSecondPartSealAfterRestore {
					tracked.setFailManifestPut(true)
				}
				_, appendErr := e1.artifacts.client.Append(ctx, targetLogID, artifact.Part{
					Sequence:  1,
					MediaType: "text/plain; charset=utf-8",
					SHA256:    artifact.Digest(part1),
					Data:      part1,
				})
				if tc.interruptSecondPartSealAfterRestore {
					tracked.setFailManifestPut(false)
					if !errors.Is(appendErr, artifact.ErrStorage) {
						t.Fatalf("interrupted late second seal error = %v, want %v", appendErr, artifact.ErrStorage)
					}
				} else if appendErr != nil {
					t.Fatalf("late second part append failed: %v", appendErr)
				}
				tracked.resetCounters()
			}
			if tc.publishLogPart0AfterRestore {
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
				if tc.seedPriorArtifacts > 0 || tc.seedSameAttemptVersionArtifacts > 0 {
					assertDisplacedFromUnfiltered()
				}
			}

			if tc.pauseFinalizeAndAppendSecondPart {
				paused := make(chan struct{})
				release := make(chan struct{})
				var pauseOnce, releaseOnce sync.Once
				t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
				tracked.setBeforeFinalize(func(reqCtx context.Context, artifactID string) {
					if artifactID != targetLogID {
						return
					}
					pauseOnce.Do(func() { close(paused) })
					select {
					case <-release:
					case <-reqCtx.Done():
					}
				})
				prepareErrCh := make(chan error, 1)
				go func() {
					prepareErrCh <- e2.PrepareFinish(ctx, "succeeded", "completed change", nil)
				}()
				select {
				case <-paused:
				case err := <-prepareErrCh:
					t.Fatalf("PrepareFinish returned before finalize paused: %v", err)
				}
				part1 := []byte(strings.Repeat("b", 64<<10))
				if _, err := e1.artifacts.client.Append(ctx, targetLogID, artifact.Part{
					Sequence:  1,
					MediaType: "text/plain; charset=utf-8",
					SHA256:    artifact.Digest(part1),
					Data:      part1,
				}); err != nil {
					t.Fatalf("in-flight second part append failed: %v", err)
				}
				releaseOnce.Do(func() { close(release) })
				prepareErr := <-prepareErrCh
				if prepareErr != nil {
					t.Fatalf("PrepareFinish error after in-flight log append = %v, want nil", prepareErr)
				}
				if !e2.settled {
					t.Fatal("PrepareFinish did not settle execution when best-effort log finalize conflicted")
				}
				if !e2.artifacts.finished {
					t.Fatal("PrepareFinish did not mark artifacts finished")
				}
				return
			}

			prepareErr := e2.PrepareFinish(ctx, "succeeded", "completed change", nil)
			if tc.wantErr != nil {
				if !errors.Is(prepareErr, tc.wantErr) {
					t.Fatalf("PrepareFinish error = %v, want %v", prepareErr, tc.wantErr)
				}
				if e2.settled {
					t.Fatal("PrepareFinish settled execution despite missing or unacknowledged artifact evidence")
				}
				if e2.artifacts.finished {
					t.Fatal("failed PrepareFinish marked artifacts finished")
				}
				parts, finalizes := tracked.snapshot()
				if len(parts) != 0 || len(finalizes) != 0 {
					t.Fatalf("rejected PrepareFinish triggered artifact writes: parts=%+v finalizes=%+v", parts, finalizes)
				}
				if replacementTracked != nil {
					reserves := replacementTracked.reserveSnapshot()
					bParts, bFinalizes := replacementTracked.snapshot()
					if len(reserves) != 0 || len(bParts) != 0 || len(bFinalizes) != 0 {
						t.Fatalf("rejected PrepareFinish triggered writes on replacement service B: reserves=%+v parts=%+v finalizes=%+v", reserves, bParts, bFinalizes)
					}
				}
				changes, err := h.admin.Changes(ctx, tracker.NativeWorkItemID(issue.ID))
				if err != nil {
					t.Fatal(err)
				}
				if len(changes) != 0 {
					t.Fatalf("rejected PrepareFinish opened change on Hub: %+v", changes)
				}
				if tc.appendSecondPartAfterRestore || tc.interruptSecondPartSealAfterRestore {
					u, err := tracked.service.Upload(ctx, targetLogID)
					if err != nil {
						t.Fatal(err)
					}
					if u.State != "uploading" {
						t.Fatalf("upload state after rejected PrepareFinish = %q, want uploading", u.State)
					}
				}
				return
			}
			if prepareErr != nil {
				t.Fatalf("PrepareFinish failed: %v", prepareErr)
			}
			if e2.settled != tc.wantSettled {
				t.Fatalf("settled = %v, want %v", e2.settled, tc.wantSettled)
			}
			if !tc.clearReplacementService && !e2.artifacts.finished {
				t.Fatal("successful PrepareFinish did not mark artifacts finished")
			}
			if !tc.bestEffortLogSkipped {
				parts, finalizes := tracked.snapshot()
				if len(parts) != 0 || len(finalizes) != tc.wantFinalizes {
					t.Fatalf("PrepareFinish artifact writes: parts=%+v finalizes=%+v, want 0 parts and %d finalizes", parts, finalizes, tc.wantFinalizes)
				}
				if targetLogID != "" && e2.artifacts.log.ArtifactID != targetLogID {
					t.Fatalf("restored log artifact ID = %q, want %q", e2.artifacts.log.ArtifactID, targetLogID)
				}
				if tc.wantLogState != "" && e2.artifacts.log.State != tc.wantLogState {
					t.Fatalf("log artifact state = %q, want %q", e2.artifacts.log.State, tc.wantLogState)
				}
			}
		})
	}
}

func TestReconnectActiveAttemptUsesRecordedDiffHead(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                 string
		includeRecordedA     bool
		omitRecordedCommits  bool
		spoolShortLogOnly    bool
		sealLogBeforeReplace bool
		replacementLogDelta  string
		spoolReplacementLog  bool
		wantLogState         string
		wantErr              error
	}{
		{
			name:             "replacement checkout at B containing recorded commit A seals manifest for A",
			includeRecordedA: true,
			wantLogState:     "interrupted",
		},
		{
			name:                "replacement checkout with locally spooled delta and no published log part seals log as interrupted",
			includeRecordedA:    true,
			spoolShortLogOnly:   true,
			replacementLogDelta: "replacement log delta\n",
			wantLogState:        "interrupted",
		},
		{
			name:                 "replacement checkout after sealed log with spooled delta delivers diff with incomplete log",
			includeRecordedA:     true,
			sealLogBeforeReplace: true,
			replacementLogDelta:  "replacement spooled delta after sealed log\n",
			spoolReplacementLog:  true,
			wantLogState:         "complete",
		},
		{
			name:                 "replacement checkout after sealed log with no new bytes finalizes diff idempotently",
			includeRecordedA:     true,
			sealLogBeforeReplace: true,
			wantLogState:         "complete",
		},
		{
			name:             "replacement checkout at B missing recorded commit A reports missing evidence",
			includeRecordedA: false,
			wantErr:          artifact.ErrMissing,
		},
		{
			name:                "replacement checkout at B without saved base or recorded pair rejects finalization without publishing complete diff",
			includeRecordedA:    false,
			omitRecordedCommits: true,
			spoolShortLogOnly:   true,
			replacementLogDelta: "replacement log delta\n",
			wantErr:             artifact.ErrMissing,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t)
			tracked := newTrackedArtifactService(t, h)
			issue := h.createInProgress(t, "Active attempt reconnect diff head: "+tc.name)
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
			if err := os.WriteFile(filepath.Join(dir1, "README.md"), []byte("recorded commit A\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			nativeChangeGit(t, dir1, "add", "README.md")
			nativeChangeGit(t, dir1, "commit", "-m", "commit A")
			commitA := revParse(dir1)

			e1.SetRepository(nativeChangeRepository)
			if !tc.omitRecordedCommits {
				e1.SetDiffSource(func(ctx context.Context) (tracker.AttemptDiffRequest, bool) {
					diff, err := workspace.GitCommitFileDiffs(ctx, dir1, base, commitA, tracker.MaxDiffBytes)
					if err != nil {
						return tracker.AttemptDiffRequest{}, false
					}
					req := tracker.AttemptDiffRequest{BaseSHA: diff.BaseSHA, HeadSHA: diff.HeadSHA, CommitBound: true}
					for _, f := range diff.Files {
						req.Files = append(req.Files, tracker.AttemptDiffFile{Path: f.Path, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions, Patch: f.Patch})
					}
					return req, true
				})
			}
			identity := tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}
			if err := e1.Start(ctx, identity); err != nil {
				t.Fatal(err)
			}
			if !tc.omitRecordedCommits {
				if err := e1.Checkpoint(ctx, tracker.NativeCheckpoint{Resume: "fresh_checkout", Storage: "local_only", Availability: "available", WorktreeState: "unpushed", HeadSHA: commitA, ExternalEffect: "none", EffectState: "none"}); err != nil {
					t.Fatal(err)
				}
			}
			var originalLogID string
			if tc.spoolShortLogOnly {
				if err := e1.ArtifactLog(ctx, "short local log delta\n"); err != nil {
					t.Fatal(err)
				}
				refs, err := h.native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(claimed.ID), e1.data.AttemptID)
				if err != nil {
					t.Fatal(err)
				}
				if len(refs) != 0 {
					t.Fatalf("locally spooled delta published unexpected refs: %+v", refs)
				}
			} else {
				if err := e1.ArtifactLog(ctx, strings.Repeat("a", 64<<10)); err != nil {
					t.Fatal(err)
				}
				originalLogID = e1.artifacts.log.ArtifactID
				if tc.sealLogBeforeReplace {
					prefix := artifact.FinalizePrefix{Objects: e1.artifacts.sequence, Bytes: e1.artifacts.logBaseBytes + e1.artifacts.uploaded}
					if _, err := e1.artifacts.client.FinalizeWithPrefix(ctx, originalLogID, "complete", nil, prefix); err != nil {
						t.Fatal(err)
					}
				}
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
			}

			var dir2 string
			if tc.includeRecordedA {
				dir2 = cloneGitRepo(t, dir1)
				if err := os.WriteFile(filepath.Join(dir2, "README.md"), []byte("replacement checkout commit B\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				nativeChangeGit(t, dir2, "add", "README.md")
				nativeChangeGit(t, dir2, "commit", "-m", "commit B")
			} else {
				dir2 = nativeChangeSourceRepo(t)
				if err := os.WriteFile(filepath.Join(dir2, "README.md"), []byte("unrelated checkout commit B\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				nativeChangeGit(t, dir2, "add", "README.md")
				nativeChangeGit(t, dir2, "commit", "-m", "unrelated commit B")
			}
			commitB := revParse(dir2)
			if commitB == commitA {
				t.Fatalf("replacement checkout HEAD %s must differ from recorded commit A %s", commitB, commitA)
			}
			if err := os.RemoveAll(dir1); err != nil {
				t.Fatal(err)
			}

			freshRecovery, err := h.native.Recovery(ctx, tracker.NativeWorkItemID(issue.ID))
			if err != nil {
				t.Fatal(err)
			}
			e2 := NewExecution(e1.scheduler.host, executioncontract.ExecutionClaim{
				Source:   e1.claim.source,
				Lease:    e1.claim.lease,
				Recovery: freshRecovery,
				Deadline: e1.claim.deadline,
			}).(*nativeExecution)
			if !e2.reconnecting || e2.artifacts.restored {
				t.Fatalf("expected active-attempt reconnect (reconnecting=true, restored=false), got reconnecting=%v restored=%v", e2.reconnecting, e2.artifacts.restored)
			}
			if tc.omitRecordedCommits {
				if e2.worktreeHead != "" {
					t.Fatalf("reconnecting worktreeHead = %q, want empty", e2.worktreeHead)
				}
			} else if e2.worktreeHead != commitA {
				t.Fatalf("reconnecting worktreeHead = %q, want %q", e2.worktreeHead, commitA)
			}
			if err := e2.Start(ctx, identity); err != nil {
				t.Fatalf("Start on active-attempt reconnect failed: %v", err)
			}
			if e2.reconnecting {
				t.Fatal("expected Start to clear reconnecting on active-attempt reconnect")
			}
			if err := e2.PrepareArtifacts(ctx, dir2); err != nil {
				t.Fatalf("PrepareArtifacts on active-attempt reconnect failed: %v", err)
			}
			if tc.omitRecordedCommits && e2.artifacts.base != "" {
				t.Fatalf("PrepareArtifacts fabricated base = %q on reconnected attempt without saved base or recorded pair", e2.artifacts.base)
			}
			expectedSpoolChunks := 0
			if tc.replacementLogDelta != "" {
				if tc.spoolReplacementLog {
					if err := e2.SpoolArtifactLog(ctx, tc.replacementLogDelta); err != nil {
						t.Fatalf("SpoolArtifactLog on active-attempt reconnect failed: %v", err)
					}
					expectedSpoolChunks = 1
				} else if err := e2.ArtifactLog(ctx, tc.replacementLogDelta); err != nil {
					t.Fatalf("ArtifactLog on active-attempt reconnect failed: %v", err)
				}
			}
			var finalizeErr error
			if tc.spoolReplacementLog || tc.sealLogBeforeReplace {
				finalizeErr = e2.FinalizeArtifactsWithSpoolCount(ctx, dir2, expectedSpoolChunks)
			} else {
				finalizeErr = e2.FinalizeArtifacts(ctx, dir2)
			}
			if tc.wantErr != nil {
				if !errors.Is(finalizeErr, tc.wantErr) {
					t.Fatalf("FinalizeArtifacts error = %v, want %v", finalizeErr, tc.wantErr)
				}
				if e2.artifacts.finished {
					t.Fatal("failed FinalizeArtifacts marked artifacts finished")
				}
				if e2.artifacts.diff.State == "complete" {
					t.Fatalf("FinalizeArtifacts sealed diff despite missing evidence: %+v", e2.artifacts.diff)
				}
				if tc.spoolReplacementLog || tc.sealLogBeforeReplace {
					if err := e2.FinalizeArtifactsWithSpoolCount(ctx, dir2, expectedSpoolChunks); !errors.Is(err, tc.wantErr) {
						t.Fatalf("retried FinalizeArtifactsWithSpoolCount error = %v, want %v", err, tc.wantErr)
					}
					if e2.artifacts.finished {
						t.Fatal("retried failed FinalizeArtifactsWithSpoolCount marked artifacts finished")
					}
				}
				if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
					t.Fatal(err)
				}
				refs, err := h.native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(claimed.ID), e1.data.AttemptID)
				if err != nil {
					t.Fatal(err)
				}
				for _, ref := range refs {
					if ref.Kind == "diff" && ref.State == "complete" {
						t.Fatalf("unexpected complete diff receipt published: %+v", ref)
					}
				}
				return
			}
			if finalizeErr != nil {
				t.Fatalf("FinalizeArtifacts failed: %v", finalizeErr)
			}
			if tc.sealLogBeforeReplace {
				if !e2.artifacts.finished {
					t.Fatal("expected idempotent FinalizeArtifactsWithSpoolCount after sealed log to mark artifacts finished")
				}
				tracked.resetCounters()
				if err := e2.FinalizeArtifactsWithSpoolCount(ctx, dir2, expectedSpoolChunks); err != nil {
					t.Fatalf("idempotent retry FinalizeArtifactsWithSpoolCount failed: %v", err)
				}
				parts, finalized := tracked.snapshot()
				if len(parts) != 0 || len(finalized) != 0 || len(tracked.reserveSnapshot()) != 0 {
					t.Fatalf("idempotent retry issued unexpected artifact writes: reserves=%v parts=%v finalized=%v", tracked.reserveSnapshot(), parts, finalized)
				}
			}
			if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
				t.Fatal(err)
			}
			refs, err := h.native.AttemptArtifacts(ctx, tracker.NativeWorkItemID(claimed.ID), e1.data.AttemptID)
			if err != nil {
				t.Fatal(err)
			}
			var diffRef *artifact.Reference
			var logRef *artifact.Reference
			for i := range refs {
				if refs[i].Kind == "diff" {
					diffRef = &refs[i]
				}
				if refs[i].Kind == "log" && (logRef == nil || refs[i].Revision > logRef.Revision) {
					logRef = &refs[i]
				}
			}
			if diffRef == nil {
				t.Fatalf("expected sealed diff receipt, got %+v", refs)
			}
			if tc.wantLogState != "" {
				if logRef == nil {
					t.Fatalf("expected sealed log receipt, got %+v", refs)
				}
				if originalLogID != "" && logRef.ArtifactID != originalLogID {
					t.Fatalf("sealed log receipt ArtifactID = %q, want %q", logRef.ArtifactID, originalLogID)
				}
				if logRef.State != tc.wantLogState {
					t.Fatalf("sealed log receipt state = %q, want %q", logRef.State, tc.wantLogState)
				}
				logManifest, err := readArtifactManifest(ctx, h.native, *logRef)
				if err != nil {
					t.Fatal(err)
				}
				if logManifest.State != tc.wantLogState {
					t.Fatalf("sealed log manifest state = %q, want %q", logManifest.State, tc.wantLogState)
				}
				if tc.sealLogBeforeReplace && (logRef.Objects != 1 || logRef.Bytes != 64<<10) {
					t.Fatalf("sealed log receipt = (%d objects, %d bytes), want (1, %d)", logRef.Objects, logRef.Bytes, 64<<10)
				}
			}
			manifest, err := readArtifactManifest(ctx, h.native, *diffRef)
			if err != nil {
				t.Fatal(err)
			}
			if manifest.Capture == nil || manifest.Capture.Base != base || manifest.Capture.Head != commitA {
				t.Fatalf("sealed diff capture = %+v, want base=%s head=%s (not B=%s)", manifest.Capture, base, commitA, commitB)
			}
		})
	}
}

func TestFinalizeArtifactsPrioritizesDiffOverStalledOrMismatchedLogs(t *testing.T) {
	t.Run("spool count mismatch does not block diff finalization", func(t *testing.T) {
		h := newNativeChangeHub(t)
		tracked := newTrackedArtifactService(t, h)
		issue := h.createInProgress(t, "Spool mismatch best-effort log")
		h.claim(t, issue.ID)
		e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		ctx, stop, err := e.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		dir := nativeChangeSourceRepo(t)
		revParse := func(ref string) string {
			out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", ref).Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		base := revParse("HEAD")
		if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "feature.txt"}, {"commit", "-m", "feature"}} {
			if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		head := revParse("HEAD")
		if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := e.PrepareArtifacts(ctx, dir); err != nil {
			t.Fatal(err)
		}
		if err := e.SpoolArtifactLog(ctx, "chunk-0\n"); err != nil {
			t.Fatal(err)
		}
		e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
			return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head, Files: []tracker.AttemptDiffFile{{Path: "feature.txt", Status: "added", Additions: 1}}, CommitBound: true}, true
		})
		if err := e.FinalizeArtifactsWithSpoolCount(ctx, dir, 5); err != nil {
			t.Fatalf("FinalizeArtifactsWithSpoolCount with spool mismatch = %v, want nil", err)
		}
		if !e.artifacts.finished || e.artifacts.diff.State != "complete" {
			t.Fatalf("diff did not finalize: finished=%v diff=%+v", e.artifacts.finished, e.artifacts.diff)
		}
		if err := tracked.service.PublishPending(ctx, tracked.remote); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("stalled log finalize does not block diff finalization", func(t *testing.T) {
		origTimeout := bestEffortLogFinalizeTimeout
		bestEffortLogFinalizeTimeout = 100 * time.Millisecond
		t.Cleanup(func() { bestEffortLogFinalizeTimeout = origTimeout })

		h := newNativeChangeHub(t)
		tracked := newTrackedArtifactService(t, h)
		issue := h.createInProgress(t, "Stalled log best-effort")
		h.claim(t, issue.ID)
		e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		ctx, stop, err := e.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		dir := nativeChangeSourceRepo(t)
		revParse := func(ref string) string {
			out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", ref).Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		base := revParse("HEAD")
		if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "feature.txt"}, {"commit", "-m", "feature"}} {
			if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		head := revParse("HEAD")
		if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := e.PrepareArtifacts(ctx, dir); err != nil {
			t.Fatal(err)
		}
		if err := e.ArtifactLog(ctx, strings.Repeat("a", 64<<10)); err != nil {
			t.Fatal(err)
		}
		logID := e.artifacts.log.ArtifactID
		unblock := make(chan struct{})
		var closeUnblock sync.Once
		releaseUnblock := func() { closeUnblock.Do(func() { close(unblock) }) }
		t.Cleanup(releaseUnblock)
		var diffCompletedBeforeLog atomic.Bool
		tracked.setBeforeFinalize(func(reqCtx context.Context, id string) {
			if id == logID {
				_, finalizes := tracked.snapshot()
				for _, f := range finalizes {
					if f != logID {
						diffCompletedBeforeLog.Store(true)
						break
					}
				}
				if diffCompletedBeforeLog.Load() {
					releaseUnblock()
				}
				select {
				case <-unblock:
				case <-reqCtx.Done():
				}
			}
		})
		e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
			return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head, Files: []tracker.AttemptDiffFile{{Path: "feature.txt", Status: "added", Additions: 1}}, CommitBound: true}, true
		})
		if err := e.FinalizeArtifactsWithSpoolCount(ctx, dir, 0); err != nil {
			t.Fatalf("FinalizeArtifactsWithSpoolCount with stalled log = %v, want nil", err)
		}
		if !diffCompletedBeforeLog.Load() {
			t.Fatal("diff was not already finalized when log finalize barrier was entered")
		}
		if !e.artifacts.finished || e.artifacts.diff.State != "complete" {
			t.Fatalf("diff did not finalize before stalled log: finished=%v diff=%+v", e.artifacts.finished, e.artifacts.diff)
		}
	})

	t.Run("one upload slot with missing log spool seals active log to deliver diff", func(t *testing.T) {
		h := newNativeChangeHub(t)
		newTrackedArtifactServiceWithReservedLimit(t, h, 4<<20)
		issue := h.createInProgress(t, "One slot missing log spool")
		h.claim(t, issue.ID)
		e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		ctx, stop, err := e.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		dir := nativeChangeSourceRepo(t)
		revParse := func(ref string) string {
			out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", ref).Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		base := revParse("HEAD")
		if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "feature.txt"}, {"commit", "-m", "feature"}} {
			if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		head := revParse("HEAD")
		if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := e.PrepareArtifacts(ctx, dir); err != nil {
			t.Fatal(err)
		}
		if err := e.ArtifactLog(ctx, strings.Repeat("x", 64<<10)); err != nil {
			t.Fatal(err)
		}
		e.artifacts.mu.Lock()
		e.artifacts.logPendingSpool = true
		e.artifacts.mu.Unlock()
		e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
			return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head, Files: []tracker.AttemptDiffFile{{Path: "feature.txt", Status: "added", Additions: 1}}, CommitBound: true}, true
		})
		if err := e.FinalizeArtifactsWithSpoolCount(ctx, dir, 0); err != nil {
			t.Fatalf("FinalizeArtifactsWithSpoolCount with 1 slot + missing spool = %v, want nil", err)
		}
		if !e.artifacts.finished || e.artifacts.diff.State != "complete" {
			t.Fatalf("diff did not reach complete: finished=%v diff=%+v", e.artifacts.finished, e.artifacts.diff)
		}
	})

	t.Run("one upload slot after reconnect without published log receipt interrupts reserved log to deliver diff", func(t *testing.T) {
		h := newNativeChangeHub(t)
		newTrackedArtifactServiceWithReservedLimit(t, h, 4<<20)
		issue := h.createInProgress(t, "One slot reconnect reserved log")
		h.claim(t, issue.ID)
		e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		ctx, stop, err := e.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		dir := nativeChangeSourceRepo(t)
		revParse := func(ref string) string {
			out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", ref).Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		base := revParse("HEAD")
		if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "feature.txt"}, {"commit", "-m", "feature"}} {
			if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		head := revParse("HEAD")
		if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := e.PrepareArtifacts(ctx, dir); err != nil {
			t.Fatal(err)
		}
		e.artifacts.mu.Lock()
		reserved, err := e.artifacts.client.Reserve(ctx, e.artifacts.reservation)
		if err != nil {
			e.artifacts.mu.Unlock()
			t.Fatal(err)
		}
		if reserved.ArtifactID == "" {
			e.artifacts.mu.Unlock()
			t.Fatal("expected reserved log artifact ID")
		}
		e.artifacts.log = artifact.Upload{}
		e.artifacts.reconnected = true
		e.artifacts.mu.Unlock()
		e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
			return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head, Files: []tracker.AttemptDiffFile{{Path: "feature.txt", Status: "added", Additions: 1}}, CommitBound: true}, true
		})
		if err := e.FinalizeArtifactsWithSpoolCount(ctx, dir, 0); err != nil {
			t.Fatalf("FinalizeArtifactsWithSpoolCount with 1 slot + reconnected reserved log = %v, want nil", err)
		}
		if !e.artifacts.finished || e.artifacts.diff.State != "complete" {
			t.Fatalf("diff did not reach complete: finished=%v diff=%+v", e.artifacts.finished, e.artifacts.diff)
		}
	})

	t.Run("malformed local log offset on reconnect does not block diff delivery", func(t *testing.T) {
		h := newNativeChangeHub(t)
		newTrackedArtifactService(t, h)
		issue := h.createInProgress(t, "Malformed log offset")
		h.claim(t, issue.ID)
		e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		ctx, stop, err := e.Guard(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stop()

		dir := nativeChangeSourceRepo(t)
		revParse := func(ref string) string {
			out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", ref).Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		base := revParse("HEAD")
		if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "feature.txt"}, {"commit", "-m", "feature"}} {
			if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
		}
		head := revParse("HEAD")
		if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"}); err != nil {
			t.Fatal(err)
		}
		spoolDir := filepath.Join(dir, ".detent", "artifacts", e.data.AttemptID)
		if err := os.MkdirAll(spoolDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spoolDir, "base"), []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(spoolDir, "log-offset"), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		e.artifacts.mu.Lock()
		e.artifacts.reconnected = true
		e.artifacts.mu.Unlock()
		if err := e.PrepareArtifacts(ctx, dir); err != nil {
			t.Fatalf("PrepareArtifacts with malformed log-offset = %v, want nil", err)
		}
		if !e.artifacts.logReplayDisabled || !e.artifacts.incomplete {
			t.Fatalf("expected malformed log-offset to disable log replay and mark incomplete: replayDisabled=%v incomplete=%v", e.artifacts.logReplayDisabled, e.artifacts.incomplete)
		}
		e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
			return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head, Files: []tracker.AttemptDiffFile{{Path: "feature.txt", Status: "added", Additions: 1}}, CommitBound: true}, true
		})
		if err := e.FinalizeArtifactsWithSpoolCount(ctx, dir, 0); err != nil {
			t.Fatalf("FinalizeArtifactsWithSpoolCount with malformed log-offset = %v, want nil", err)
		}
		if !e.artifacts.finished || e.artifacts.diff.State != "complete" {
			t.Fatalf("diff did not reach complete: finished=%v diff=%+v", e.artifacts.finished, e.artifacts.diff)
		}
	})
}
