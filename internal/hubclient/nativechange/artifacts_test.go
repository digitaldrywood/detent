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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestArtifactJournalReplay(t *testing.T) {

	t.Parallel()
	for _, scenario := range []string{"lost reply", "restart after short chunk", "unicode boundary", "disconnected"} {
		t.Run(scenario, func(t *testing.T) {
			directory := t.TempDir()
			input := strings.Repeat("x", 64<<10) + "tail"
			if scenario == "unicode boundary" {
				input = strings.Repeat("x", (64<<10)-1) + "🌲tail"
			}
			if scenario == "restart after short chunk" {
				input = "short"
			}
			var parts []artifact.Part
			lose, down := scenario == "lost reply", scenario == "disconnected"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if down {
					w.WriteHeader(503)
					_, _ = w.Write([]byte(`{"code":"storage_unreachable"}`))
					return
				}
				if r.URL.Path == "/v1/uploads" {
					_ = json.NewEncoder(w).Encode(artifact.Upload{ArtifactID: "artifact_" + strings.Repeat("a", 32), State: "uploading"})
					return
				}
				var p artifact.Part
				if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
					t.Error(err)
					w.WriteHeader(422)
					return
				}
				if p.Sequence < len(parts) {
					if !bytes.Equal(parts[p.Sequence].Data, p.Data) {
						t.Error("retry changed chunk")
						w.WriteHeader(409)
						return
					}
				} else if p.Sequence == len(parts) {
					parts = append(parts, p)
				} else {
					t.Error("chunk gap")
				}
				if lose {
					lose = false
					w.WriteHeader(503)
					_, _ = w.Write([]byte(`{"code":"storage_unreachable"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(artifact.Object{})
			}))
			defer server.Close()
			newExecution := func() *nativeExecution {
				return &nativeExecution{artifacts: nativeArtifacts{directory: directory, client: &artifact.Client{Origin: server.URL, Token: func(_ context.Context) (string, error) { return "worker", nil }}, reservation: artifact.Reservation{Bytes: 4 << 20}}}
			}
			e := newExecution()
			err := e.ArtifactLog(t.Context(), input)
			if scenario == "lost reply" || scenario == "disconnected" {
				if !errors.Is(err, artifact.ErrStorage) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if scenario == "restart after short chunk" {
				if err := e.artifacts.flush(t.Context(), nil, true); err != nil {
					t.Fatal(err)
				}
			}
			down = false
			e = newExecution()
			if scenario == "restart after short chunk" {
				if err := e.ArtifactLog(t.Context(), " after restart"); err != nil {
					t.Fatal(err)
				}
				input += " after restart"
			}
			if err := e.artifacts.flush(t.Context(), nil, true); err != nil {
				t.Fatal(err)
			}
			var got []byte
			for index, p := range parts {
				if p.Sequence != index || p.SHA256 != artifact.Digest(p.Data) || !utf8.Valid(p.Data) {
					t.Fatal("invalid part", index)
				}
				frozen, err := os.ReadFile(filepath.Join(directory, "part-"+strconv.Itoa(index)))
				if err != nil || !bytes.Equal(frozen, p.Data) {
					t.Fatal("chunk journal", err)
				}
				got = append(got, p.Data...)
			}
			if string(got) != input {
				t.Fatal("journal replay lost or duplicated bytes")
			}
		})
	}
}

func TestArtifactJournalRejectsInvalidAndOversizeLogs(t *testing.T) {
	t.Parallel()
	for _, delta := range []string{string([]byte{255}), strings.Repeat("x", 1025)} {
		t.Run(strconv.Itoa(len(delta)), func(t *testing.T) {
			e := &nativeExecution{artifacts: nativeArtifacts{directory: t.TempDir(), reservation: artifact.Reservation{Bytes: artifact.MaxManifestBytes + 1024}}}
			if err := e.ArtifactLog(t.Context(), delta); err == nil || !e.artifacts.incomplete {
				t.Fatal("invalid log accepted", err)
			}
		})
	}
}

func TestFinalizeArtifactsReconcilesUncertainTimeoutAndSucceedsOnRetry(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("1", 40)
	headSHA := strings.Repeat("2", 40)
	part0 := artifact.Part{Sequence: 0, MediaType: "text/plain; charset=utf-8", Path: "a.go", Side: "diff", Data: []byte("part-zero"), SHA256: artifact.Digest([]byte("part-zero"))}
	part1 := artifact.Part{Sequence: 1, MediaType: "text/plain; charset=utf-8", Path: "b.go", Side: "diff", Data: []byte("part-one"), SHA256: artifact.Digest([]byte("part-one"))}
	bundle := artifact.GitCapture{
		Capture: artifact.Capture{Base: baseSHA, Head: headSHA, ContextLines: 3},
		Parts:   []artifact.Part{part0, part1},
	}

	for _, tc := range []struct {
		name            string
		stallAt         string
		wantAppendSeqs  []int
		wantObjectsCall int
	}{
		{name: "append stalls after committing part 0", stallAt: "append_0", wantAppendSeqs: []int{0, 1}, wantObjectsCall: 1},
		{name: "finalize stalls after committing complete", stallAt: "finalize", wantAppendSeqs: []int{0, 1}, wantObjectsCall: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			artifactID := "artifact_" + strings.Repeat("d", 32)
			attemptID := "attempt_" + strings.Repeat("e", 32)
			var (
				mu           sync.Mutex
				state        = "uploading"
				objects      []artifact.Object
				appendSeqs   []int
				objectsCalls int
				stalledOnce  atomic.Bool
			)
			stalled := make(chan struct{})
			release := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads":
					var req artifact.Reservation
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						w.WriteHeader(http.StatusUnprocessableEntity)
						return
					}
					mu.Lock()
					currentState := state
					var retained int64
					for _, obj := range objects {
						retained += obj.Size
					}
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(artifact.Upload{
						Reservation:   req,
						ArtifactID:    artifactID,
						State:         currentState,
						RetainedBytes: retained,
					})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/uploads/"+artifactID+"/objects":
					mu.Lock()
					objectsCalls++
					out := append([]artifact.Object(nil), objects...)
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(out)
				case r.Method == http.MethodPut && r.URL.Path == "/v1/uploads/"+artifactID+"/parts":
					var p artifact.Part
					if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
						w.WriteHeader(http.StatusUnprocessableEntity)
						return
					}
					mu.Lock()
					appendSeqs = append(appendSeqs, p.Sequence)
					var offset int64
					for _, obj := range objects {
						offset += obj.Size
					}
					obj := artifact.Object{
						ID:        "object_" + strings.Repeat(strconv.Itoa(p.Sequence), 32),
						MediaType: p.MediaType,
						Path:      p.Path,
						Side:      p.Side,
						Size:      int64(len(p.Data)),
						SHA256:    p.SHA256,
						Sequence:  p.Sequence,
						Offset:    offset,
					}
					if p.Sequence == len(objects) {
						objects = append(objects, obj)
					}
					mu.Unlock()
					if tc.stallAt == "append_0" && p.Sequence == 0 && stalledOnce.CompareAndSwap(false, true) {
						close(stalled)
						<-release
						return
					}
					_ = json.NewEncoder(w).Encode(obj)
				case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads/"+artifactID+"/finalize":
					var req struct {
						State  string                   `json:"state"`
						Prefix *artifact.FinalizePrefix `json:"prefix,omitempty"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						w.WriteHeader(http.StatusUnprocessableEntity)
						return
					}
					mu.Lock()
					state = req.State
					var totalBytes int64
					for _, obj := range objects {
						totalBytes += obj.Size
					}
					objCount := len(objects)
					mu.Unlock()
					if tc.stallAt == "finalize" && stalledOnce.CompareAndSwap(false, true) {
						close(stalled)
						<-release
						return
					}
					_ = json.NewEncoder(w).Encode(artifact.Reference{
						ArtifactID:   artifactID,
						State:        req.State,
						Availability: "available",
						Objects:      objCount,
						Bytes:        totalBytes,
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			transport := server.Client().Transport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()

			root := t.TempDir()
			e := &nativeExecution{
				data: tracker.NativeRunData{AttemptID: attemptID},
				artifacts: nativeArtifacts{
					client:      &artifact.Client{Origin: server.URL, Token: func(context.Context) (string, error) { return "worker", nil }, Transport: transport},
					transport:   transport,
					base:        baseSHA,
					head:        headSHA,
					journalRoot: root,
					reservation: artifact.Reservation{
						ServiceID: "service_example",
						Mode:      "customer",
						Scope:     artifact.Scope{OrganizationID: "org_example", ProjectID: "prj_example", WorkItemID: "wi_example", RunID: "run_example", AttemptID: attemptID},
						Key:       attemptID + ":log",
						Kind:      "log",
						Bytes:     4 << 20,
					},
					capture: func(context.Context, string, string) (artifact.GitCapture, error) { return bundle, nil },
				},
			}

			firstCtx, cancelFirst := context.WithCancel(t.Context())
			go func() {
				<-stalled
				cancelFirst()
			}()
			err := e.FinalizeArtifacts(firstCtx, root)
			close(release)
			if !errors.Is(err, artifact.ErrStorage) || !errors.Is(err, context.Canceled) {
				t.Fatalf("first FinalizeArtifacts() error = %v, want ErrStorage + Canceled", err)
			}
			if e.artifacts.finished {
				t.Fatal("failed FinalizeArtifacts marked artifacts finished")
			}

			if err := e.FinalizeArtifacts(t.Context(), root); err != nil {
				t.Fatalf("retry FinalizeArtifacts() error = %v, want nil", err)
			}
			if !e.artifacts.finished || e.artifacts.diff.State != "complete" {
				t.Fatalf("after retry: finished=%v diff.State=%q", e.artifacts.finished, e.artifacts.diff.State)
			}
			mu.Lock()
			gotSeqs := append([]int(nil), appendSeqs...)
			gotObjectsCalls := objectsCalls
			mu.Unlock()
			if len(gotSeqs) != len(tc.wantAppendSeqs) || gotSeqs[0] != tc.wantAppendSeqs[0] || gotSeqs[1] != tc.wantAppendSeqs[1] {
				t.Fatalf("appended sequences = %v, want %v", gotSeqs, tc.wantAppendSeqs)
			}
			if gotObjectsCalls != tc.wantObjectsCall {
				t.Fatalf("Objects() calls = %d, want %d", gotObjectsCalls, tc.wantObjectsCall)
			}
		})
	}
}

type stepReadRoundTripper func(*http.Request) (*http.Response, error)

func (f stepReadRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRestoreStepReceiptSlowAndTransientReadRetry(t *testing.T) {
	t.Parallel()
	orgID := tracker.OrganizationID(artifact.NewID("org"))
	projID := tracker.ProjectID(artifact.NewID("prj"))
	itemID := tracker.NativeWorkItemID(artifact.NewID("wi"))
	artifactID := artifact.NewID("artifact")
	objID := artifact.NewID("object")
	now := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)

	fullReceipt := tracker.NativeStepReceipt{
		Step:             "commit",
		Source:           tracker.NativeCheckpoint{HeadSHA: strings.Repeat("a", 40), WorkspaceDigest: strings.Repeat("c", 64)},
		FinalizedBaseSHA: strings.Repeat("b", 40),
		CompletedAt:      now,
	}
	payloadBytes, err := json.Marshal(fullReceipt)
	if err != nil {
		t.Fatal(err)
	}
	scope := artifact.Scope{OrganizationID: string(orgID), ProjectID: string(projID), WorkItemID: string(itemID), RunID: artifact.NewID("run"), AttemptID: artifact.NewID("attempt")}
	manifest := artifact.Manifest{
		SchemaVersion:     1,
		Scope:             scope,
		ArtifactID:        artifactID,
		ManifestID:        "manifest_" + strings.Repeat("2", 32),
		Revision:          1,
		Kind:              "log",
		State:             "complete",
		CreatedAt:         now,
		ExpiresAt:         now.Add(time.Hour),
		RetentionPolicyID: "default",
		TotalBytes:        int64(len(payloadBytes)),
		Objects: []artifact.Object{{
			ID:        objID,
			MediaType: "text/plain; charset=utf-8",
			Size:      int64(len(payloadBytes)),
			SHA256:    artifact.Digest(payloadBytes),
			Sequence:  0,
			Offset:    0,
		}},
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	ref := artifact.Reference{
		Scope:        scope,
		ServiceID:    "service_example",
		ArtifactID:   artifactID,
		Revision:     1,
		SHA256:       artifact.Digest(manifestBytes),
		Kind:         "log",
		State:        "complete",
		Availability: "available",
		Bytes:        int64(len(payloadBytes)),
		Objects:      1,
	}
	boundedReceipt := fullReceipt
	boundedReceipt.PayloadArtifact = &ref

	newExec := func(t *testing.T, artifactRT http.RoundTripper) *nativeExecution {
		t.Helper()
		hubRT := stepReadRoundTripper(func(r *http.Request) (*http.Response, error) {
			grant := artifact.Grant{Origin: "https://artifacts.example", Token: "read-token", SHA256: ref.SHA256}
			raw, _ := json.Marshal(grant)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		})
		apiClient, err := api.New(api.Config{
			URL:         "https://hub.example",
			TokenSource: func() string { return "worker-token" },
			HTTPClient:  &http.Client{Transport: hubRT},
		})
		if err != nil {
			t.Fatal(err)
		}
		nativeClient, err := apiClient.Native(orgID, projID)
		if err != nil {
			t.Fatal(err)
		}
		source, err := api.NewNativeConnector(nativeClient)
		if err != nil {
			t.Fatal(err)
		}
		e := &nativeExecution{
			claim: nativeClaim{
				source: source,
				lease:  tracker.NativeLease{WorkItemID: itemID},
			},
			artifacts: nativeArtifacts{transport: artifactRT},
		}
		return e
	}

	t.Run("slow manifest and object read exceeding 30s virtual time succeeds", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			rt := stepReadRoundTripper(func(r *http.Request) (*http.Response, error) {
				select {
				case <-time.After(45 * time.Second):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				if strings.HasSuffix(r.URL.Path, "/objects/"+objID) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payloadBytes))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(manifestBytes))}, nil
			})
			e := newExec(t, rt)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			restored, err := e.restoreStep(ctx, boundedReceipt)
			if err != nil {
				t.Fatalf("restoreStep() after 45s slow read = %v, want nil", err)
			}
			if restored.FinalizedBaseSHA != fullReceipt.FinalizedBaseSHA {
				t.Fatalf("restored receipt = %+v", restored)
			}
		})
	})

	t.Run("transient hub grant 503 returns ErrStorage and succeeds on retry", func(t *testing.T) {
		t.Parallel()
		var grantFailed atomic.Bool
		hubRT := stepReadRoundTripper(func(r *http.Request) (*http.Response, error) {
			if grantFailed.CompareAndSwap(false, true) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable"}`)),
				}, nil
			}
			grant := artifact.Grant{Origin: "https://artifacts.example", Token: "read-token", SHA256: ref.SHA256}
			raw, _ := json.Marshal(grant)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		})
		apiClient, err := api.New(api.Config{
			URL:         "https://hub.example",
			TokenSource: func() string { return "worker-token" },
			HTTPClient:  &http.Client{Transport: hubRT},
		})
		if err != nil {
			t.Fatal(err)
		}
		nativeClient, err := apiClient.Native(orgID, projID)
		if err != nil {
			t.Fatal(err)
		}
		source, err := api.NewNativeConnector(nativeClient)
		if err != nil {
			t.Fatal(err)
		}
		artifactRT := stepReadRoundTripper(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/objects/"+objID) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payloadBytes))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(manifestBytes))}, nil
		})
		e := &nativeExecution{
			claim: nativeClaim{
				source: source,
				lease:  tracker.NativeLease{WorkItemID: itemID},
			},
			artifacts: nativeArtifacts{transport: artifactRT},
		}
		if _, err := e.restoreStep(t.Context(), boundedReceipt); !errors.Is(err, artifact.ErrStorage) {
			t.Fatalf("first restoreStep() on grant 503 error = %v, want ErrStorage", err)
		}
		restored, err := e.restoreStep(t.Context(), boundedReceipt)
		if err != nil || restored.FinalizedBaseSHA != fullReceipt.FinalizedBaseSHA {
			t.Fatalf("retry restoreStep() = (%+v, %v)", restored, err)
		}
	})

	for _, failAt := range []string{"manifest_body_error", "object_body_error"} {
		t.Run(failAt+" returns ErrStorage and succeeds on retry", func(t *testing.T) {
			t.Parallel()
			var failed atomic.Bool
			rt := stepReadRoundTripper(func(r *http.Request) (*http.Response, error) {
				isObj := strings.HasSuffix(r.URL.Path, "/objects/"+objID)
				if !isObj && failAt == "manifest_body_error" && failed.CompareAndSwap(false, true) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(errReader{err: io.ErrUnexpectedEOF})}, nil
				}
				if isObj && failAt == "object_body_error" && failed.CompareAndSwap(false, true) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(errReader{err: io.ErrUnexpectedEOF})}, nil
				}
				if isObj {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payloadBytes))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(manifestBytes))}, nil
			})
			e := newExec(t, rt)
			if _, err := e.restoreStep(t.Context(), boundedReceipt); !errors.Is(err, artifact.ErrStorage) || errors.Is(err, artifact.ErrIntegrity) {
				t.Fatalf("first restoreStep() error = %v, want ErrStorage (not ErrIntegrity)", err)
			}
			restored, err := e.restoreStep(t.Context(), boundedReceipt)
			if err != nil {
				t.Fatalf("retry restoreStep() error = %v, want nil", err)
			}
			if restored.FinalizedBaseSHA != fullReceipt.FinalizedBaseSHA {
				t.Fatalf("restored receipt = %+v", restored)
			}
		})
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }
