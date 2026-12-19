package cloudentry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/diffbody"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttemptDiffObjectStorage(t *testing.T) {
	t.Parallel()
	store := newSpacesFixture(t, false)
	storage, err := attachment.NewStorage(t.Context(), store.Config(), store.Transport)
	if err != nil {
		t.Fatal(err)
	}
	checked := false
	checkStatus := http.StatusNoContent
	s := &Service{attachments: storage, config: Config{
		Now:        time.Now,
		Issuer:     "entry",
		SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)),
		Transport: func(Organization) (http.RoundTripper, error) {
			return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/organizations/org_alpha/projects/prj_test/attempts/attempt_test/diff/check" {
					t.Errorf("unexpected check path %s", r.URL.Path)
				}
				checked = true
				w.WriteHeader(checkStatus)
			})}, nil
		},
	}}
	organization := Organization{ID: "org_alpha", Generation: 1}
	path := "/api/v2/organizations/org_alpha/projects/prj_test/attempts/attempt_test/diff"
	request := tracker.AttemptDiffRequest{Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 2}, Files: []tracker.AttemptDiffFile{
		{Path: "main.go", Status: tracker.DiffStatusModified, Additions: 2, Deletions: 1, Patch: "@@ original\n+λ <html>\n"},
		{Path: ".env", Status: tracker.DiffStatusAdded, Additions: 1, Patch: "+PASSWORD=secret"},
	}}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	c := e.NewContext(httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw)).WithContext(t.Context()), httptest.NewRecorder())
	c.Request().Header.Set("Authorization", "Bearer fixture")
	claims, err := s.claims(organization, cloudassert.KindMachine, http.MethodPost, path, raw)
	if err != nil {
		t.Fatal(err)
	}
	before := len(store.Requests())
	checkStatus = http.StatusForbidden
	if _, status, _, _ := s.uploadAttemptDiff(c, organization, claims, raw); status != http.StatusForbidden || len(store.Requests()) != before {
		t.Fatal("refused producer uploaded a diff body")
	}
	checkStatus = http.StatusNoContent
	beforeUpload := len(store.Requests())
	stored, status, _, err := s.uploadAttemptDiff(c, organization, claims, raw)
	if err != nil || status != 0 || !checked {
		t.Fatalf("upload=%d %v", status, err)
	}
	if reqs := store.Requests()[beforeUpload:]; len(reqs) != 1 || !strings.HasPrefix(reqs[0], http.MethodPut+" ") {
		t.Fatalf("clean diff upload object-store requests = %+v, want 1 PUT with no readback", reqs)
	}
	var uploaded tracker.AttemptDiffRequest
	if err := json.Unmarshal(stored, &uploaded); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "PASSWORD") || strings.Contains(string(stored), "original") || uploaded.PostedBytes != int64(len(request.Files[0].Patch)+len(request.Files[1].Patch)) || uploaded.Files[0].PatchBody == nil || uploaded.Files[1].PatchBody != nil || !uploaded.Files[1].Denied {
		t.Fatalf("metadata retained patch bodies: %s", stored)
	}
	ref := *uploaded.Files[0].PatchBody
	store.FailPutResponse = true
	if err := s.storeDiffBody(t.Context(), "org_alpha", "prj_test", ref, "@@ original\n+λ <html>\n"); err != nil {
		t.Fatalf("immutable upload replay: %v", err)
	}
	store.FailPutResponse = false
	for _, test := range []struct {
		name, path, tool string
		expired          bool
	}{
		{name: "attempt API", path: path},
		{name: "work item API", path: "/organizations/org_alpha/api/v2/projects/prj_test/work-items/wi_test/diff"},
		{name: "attempt MCP", tool: operatortool.GetAttemptDiff},
		{name: "work item MCP", tool: operatortool.GetWorkItemDiff},
		{name: "expired superseded MCP", tool: operatortool.GetAttemptDiff, expired: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			diff := tracker.AttemptDiff{ID: "diff_test", AttemptID: "attempt_test", Files: append([]tracker.AttemptDiffFile{}, uploaded.Files...), FileCount: 2, PatchBytes: ref.Bytes}
			if test.expired {
				diff.Files[0].PatchBody = nil
				diff.Files[0].PatchExpired = true
			}
			var payload any = diff
			requestPath, method := test.path, http.MethodGet
			var call []byte
			if test.tool != "" {
				requestPath, method = "/organizations/org_alpha/mcp", http.MethodPost
				call, err = json.Marshal(map[string]any{"method": "tools/call", "params": map[string]any{"name": test.tool, "arguments": operatortool.ChangeArguments{ProjectID: "prj_test"}}})
				if err != nil {
					t.Fatal(err)
				}
				value, err := json.Marshal(operatortool.ChangeResult{Diff: &diff})
				if err != nil {
					t.Fatal(err)
				}
				value = operatortool.WithStorageWarning(value, json.RawMessage(`{"message":"Storage is 95% full"}`), operatortool.MaxResultBytes)
				payload = map[string]any{"jsonrpc": "2.0", "id": 1, "result": mcp.NewToolCallResult(mcp.ProtocolVersion, value, false)}
			} else if strings.Contains(test.path, "/work-items/") {
				payload = tracker.WorkItemDiff{Diff: &diff}
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}
			c := e.NewContext(httptest.NewRequest(method, requestPath, nil).WithContext(t.Context()), httptest.NewRecorder())
			c.Request().Header.Set("Mcp-Protocol-Version", mcp.ProtocolVersion)
			before := len(store.Requests())
			if err := s.attemptDiffResponse(c, organization, call, response); err != nil {
				t.Fatal(err)
			}
			result, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			var read tracker.AttemptDiff
			if test.tool != "" {
				var frame struct {
					Result struct {
						Structured operatortool.ChangeResult `json:"structuredContent"`
						Content    []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal(result, &frame); err != nil {
					t.Fatal(err)
				}
				read = *frame.Result.Structured.Diff
				var text operatortool.ChangeResult
				if err := json.Unmarshal([]byte(frame.Result.Content[0].Text), &text); err != nil {
					t.Fatal(err)
				}
				if text.Diff.Files[0].Patch != read.Files[0].Patch {
					t.Fatal("MCP text and structured content differ")
				}
				var warned map[string]json.RawMessage
				if err := json.Unmarshal([]byte(frame.Result.Content[0].Text), &warned); err != nil {
					t.Fatal(err)
				}
				if got := string(warned[operatortool.StorageWarningField]); got != `{"message":"Storage is 95% full"}` {
					t.Fatalf("rewritten diff result storage warning=%q", got)
				}
			} else if strings.Contains(test.path, "/work-items/") {
				var value tracker.WorkItemDiff
				if err := json.Unmarshal(result, &value); err != nil {
					t.Fatal(err)
				}
				read = *value.Diff
			} else if err := json.Unmarshal(result, &read); err != nil {
				t.Fatal(err)
			}
			want := "@@ original\n+λ <html>\n"
			if test.expired {
				want = ""
				if len(store.Requests()) != before {
					t.Fatal("expired read accessed object storage")
				}
			}
			if read.Files[0].Patch != want || read.Files[0].Additions != 2 || read.Files[0].Deletions != 1 || read.Files[0].PatchBody != nil || read.Files[0].PatchExpired != test.expired {
				t.Fatalf("read=%+v", read.Files[0])
			}
		})
	}
	for _, test := range []struct {
		name    string
		ref     diffbody.Reference
		content string
	}{
		{name: "missing", ref: diffbody.New("org_alpha", "prj_test", "diff_missing", 0, "missing")},
		{name: "corrupt", ref: ref, content: "corrupted"},
		{name: "foreign organization", ref: diffbody.New("org_beta", "prj_test", "diff_foreign", 0, "foreign")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.content != "" {
				store.Mu.Lock()
				store.Objects[ref.Key] = spacesObject{Content: []byte(test.content)}
				store.Mu.Unlock()
			}
			if _, err := s.readDiffBody(t.Context(), "org_alpha", "prj_test", test.ref); err == nil {
				t.Fatal("unavailable body was returned as a successful diff")
			}
		})
	}
}

func TestRunDiffBodyBatchConcurrencyAndCancellation(t *testing.T) {
	t.Run("bounded parallel execution", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const wantMax = 16
			const total = wantMax * 2
			var active, peak, done atomic.Int32
			release := make(chan struct{})
			errCh := make(chan error, 1)
			go func() {
				errCh <- runDiffBodyBatch(t.Context(), total, func(ctx context.Context, _ int) error {
					cur := active.Add(1)
					for {
						prev := peak.Load()
						if cur <= prev || peak.CompareAndSwap(prev, cur) {
							break
						}
					}
					select {
					case <-release:
					case <-ctx.Done():
						active.Add(-1)
						return ctx.Err()
					}
					active.Add(-1)
					done.Add(1)
					return nil
				})
			}()
			synctest.Wait()
			if got := active.Load(); got != wantMax {
				close(release)
				t.Fatalf("active while blocked = %d, want %d", got, wantMax)
			}
			close(release)
			if err := <-errCh; err != nil {
				t.Fatalf("runDiffBodyBatch = %v", err)
			}
			if done.Load() != total {
				t.Fatalf("done = %d, want %d", done.Load(), total)
			}
			if got := peak.Load(); got != wantMax {
				t.Fatalf("peak concurrency = %d, want %d", got, wantMax)
			}
		})
	})
	t.Run("joins canceled workers before returning", func(t *testing.T) {
		var running atomic.Int32
		started := make(chan struct{})
		wantErr := errors.New("boom")
		err := runDiffBodyBatch(t.Context(), diffBodyConcurrency*2, func(ctx context.Context, idx int) error {
			running.Add(1)
			defer running.Add(-1)
			if idx == 0 {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			if idx == 1 {
				<-started
				return wantErr
			}
			<-ctx.Done()
			return ctx.Err()
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if got := running.Load(); got != 0 {
			t.Fatalf("returned with %d workers still running", got)
		}
	})
}
