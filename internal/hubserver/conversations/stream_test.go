package conversations

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventbroker"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubReplayRepository struct {
	tenantstore.Repository
	reader tenantstore.Reader
}

func (r stubReplayRepository) ReadTenantSnapshot(ctx context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(r.reader)
}

type stubReplayReader struct {
	tenantstore.Reader
	record   conversationstore.Conversation
	events   []conversationstore.Event
	onEvents func()
}

func (r stubReplayReader) Conversation(context.Context, tracker.ProjectID, string) (conversationstore.Conversation, error) {
	return r.record, nil
}

func (r stubReplayReader) ConversationEvents(_ context.Context, _ string, after int64, limit int) (conversationstore.EventPage, error) {
	if r.onEvents != nil {
		r.onEvents()
	}
	items := make([]conversationstore.Event, 0, limit)
	for _, stored := range r.events {
		if stored.Seq <= after {
			continue
		}
		items = append(items, stored)
		if len(items) == limit {
			break
		}
	}
	return conversationstore.EventPage{Items: items}, nil
}

type countingStreamWriter struct {
	*httptest.ResponseRecorder
	onFrame func(seq int64)
	frames  []int64
}

func (w *countingStreamWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(data)
	text := string(data)
	if strings.Contains(text, "\n\n") {
		var seq int64
		if afterID, ok := strings.CutPrefix(text, "id: "); ok {
			if raw, _, ok := strings.Cut(afterID, "\n"); ok {
				if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
					seq = parsed
				}
			}
		}
		w.frames = append(w.frames, seq)
		if w.onFrame != nil {
			w.onFrame(int64(len(w.frames)))
		}
	}
	return n, err
}

func TestReplayPGConversationEventsBoundsAuthorityRefresh(t *testing.T) {
	const conversationID = "conv_replay_bound"
	const ownerID = "principal_owner"
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name                string
		total               int64
		prepareStall        bool
		stallAfter          int64
		failRefreshAt       int
		denyAccessAtRefresh int
		refreshErr          error
		wantErr             error
		wantCursor          int64
		wantRefreshes       int
	}{
		{
			name:          "valid_multi_page",
			total:         550,
			wantCursor:    550,
			wantRefreshes: 3,
		},
		{
			name:          "revoked_between_pages",
			total:         conversationEventPage + 1,
			failRefreshAt: 2,
			refreshErr:    operatortool.ErrAccessDenied,
			wantErr:       operatortool.ErrAccessDenied,
			wantCursor:    conversationEventPage,
			wantRefreshes: 2,
		},
		{
			name:          "unavailable_between_pages",
			total:         conversationEventPage + 1,
			failRefreshAt: 2,
			refreshErr:    operatortool.ErrServiceUnavailable,
			wantErr:       operatortool.ErrServiceUnavailable,
			wantCursor:    conversationEventPage,
			wantRefreshes: 2,
		},
		{
			name:                "narrowed_between_pages",
			total:               conversationEventPage + 1,
			denyAccessAtRefresh: 2,
			wantErr:             accessstore.ErrDenied,
			wantCursor:          conversationEventPage,
			wantRefreshes:       2,
		},
		{
			name:          "stalled_mid_page_resumes",
			total:         conversationEventPage + 5,
			stallAfter:    conversationEventPage / 2,
			wantCursor:    conversationEventPage + 5,
			wantRefreshes: 2,
		},
		{
			name:          "stalled_mid_page_revoked",
			total:         conversationEventPage + 1,
			stallAfter:    conversationEventPage / 2,
			failRefreshAt: 2,
			refreshErr:    operatortool.ErrAccessDenied,
			wantErr:       operatortool.ErrAccessDenied,
			wantCursor:    conversationEventPage / 2,
			wantRefreshes: 2,
		},
		{
			name:          "slow_prepare_valid",
			total:         550,
			prepareStall:  true,
			wantCursor:    550,
			wantRefreshes: 3,
		},
		{
			name:          "slow_prepare_revoked",
			total:         3,
			prepareStall:  true,
			failRefreshAt: 1,
			refreshErr:    operatortool.ErrAccessDenied,
			wantErr:       operatortool.ErrAccessDenied,
			wantCursor:    0,
			wantRefreshes: 1,
		},
		{
			name:          "slow_prepare_multi_page_revoked",
			total:         conversationEventPage + 5,
			prepareStall:  true,
			failRefreshAt: 2,
			refreshErr:    operatortool.ErrAccessDenied,
			wantErr:       operatortool.ErrAccessDenied,
			wantCursor:    conversationEventPage,
			wantRefreshes: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := base
			events := make([]conversationstore.Event, tc.total)
			for i := range events {
				seq := int64(i + 1)
				events[i] = conversationstore.Event{
					Event: conversation.Event{
						Seq:  seq,
						Type: conversation.EventConversationUpdated,
						Data: json.RawMessage(`{"title":"update"}`),
					},
				}
			}
			reader := stubReplayReader{
				record: conversationstore.Conversation{
					ID:               conversationID,
					OrganizationID:   "org_example",
					ProjectID:        "project_example",
					Visibility:       conversation.VisibilityPrivate,
					OwnerPrincipalID: ownerID,
				},
				events: events,
				onEvents: func() {
					if tc.prepareStall {
						now = now.Add(ConversationAuthorizeInterval)
					}
				},
			}
			refreshes := 0
			server := NewServer(Deps{
				Config: func() Config {
					return Config{
						TenantRepository: stubReplayRepository{reader: reader},
						Now:              func() time.Time { return now },
					}
				},
				Authorization: hubscope.Authorization{
					Access: func(_ context.Context, _ accessstore.Reader, active hubscope.NativeScope, _ bool) error {
						if tc.denyAccessAtRefresh > 0 && active.Credential.ID == "denied_scope" {
							return accessstore.ErrDenied
						}
						return nil
					},
				},
			})

			writer := &countingStreamWriter{
				ResponseRecorder: httptest.NewRecorder(),
				onFrame: func(seq int64) {
					if tc.stallAfter > 0 && seq == tc.stallAfter {
						now = now.Add(ConversationAuthorizeInterval)
					}
				},
			}
			stream := NewConversationStream(echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), writer))
			scope := hubauth.Input{
				Organization: "org_example",
				Project:      "project_example",
				Credential:   hubauth.Credential{ID: ownerID},
			}
			authority := &replayEntryKeyAuthority{
				refresh: func(context.Context) (hubauth.Input, error) {
					refreshes++
					if tc.failRefreshAt > 0 && refreshes == tc.failRefreshAt {
						return hubauth.Input{}, tc.refreshErr
					}
					if tc.denyAccessAtRefresh > 0 && refreshes == tc.denyAccessAtRefresh {
						narrowed := scope
						narrowed.Credential.ID = "denied_scope"
						return narrowed, nil
					}
					return scope, nil
				},
			}

			cursor, err := server.replayPGConversationEvents(t.Context(), scope, stream, conversationID, 0, tc.total, authority)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("replay error = %v, want %v", err, tc.wantErr)
			}
			if cursor != tc.wantCursor {
				t.Fatalf("replay cursor = %d, want %d", cursor, tc.wantCursor)
			}
			if refreshes != tc.wantRefreshes {
				t.Fatalf("authority refreshes = %d, want %d", refreshes, tc.wantRefreshes)
			}
			if int64(len(writer.frames)) != tc.wantCursor {
				t.Fatalf("delivered frames = %d, want %d", len(writer.frames), tc.wantCursor)
			}
			for i, seq := range writer.frames {
				if want := int64(i + 1); seq != want {
					t.Fatalf("frame %d seq = %d, want %d", i, seq, want)
				}
			}
		})
	}
}

type stubStreamRepository struct {
	tenantstore.Repository
	mu            sync.Mutex
	conversations map[string]conversationstore.Conversation
	events        map[string][]conversationstore.Event
}

func (r *stubStreamRepository) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(stubStreamReader{repo: r})
}

func (r *stubStreamRepository) ReadTenantSnapshot(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(stubStreamReader{repo: r})
}

func (r *stubStreamRepository) appendEvent(conversationID string, data string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.conversations[conversationID]
	record.EventSequence++
	r.conversations[conversationID] = record
	r.events[conversationID] = append(r.events[conversationID], conversationstore.Event{
		OrganizationID: record.OrganizationID,
		ConversationID: conversationID,
		Event: conversation.Event{
			Seq:  record.EventSequence,
			Type: conversation.EventConversationUpdated,
			Data: json.RawMessage(data),
		},
	})
	return record.EventSequence
}

type stubStreamReader struct {
	tenantstore.Reader
	repo *stubStreamRepository
}

func (r stubStreamReader) Conversation(_ context.Context, _ tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	r.repo.mu.Lock()
	defer r.repo.mu.Unlock()
	record, ok := r.repo.conversations[id]
	if !ok {
		return conversationstore.Conversation{}, corestore.ErrNotFound
	}
	return record, nil
}

func (r stubStreamReader) ConversationEvents(_ context.Context, id string, after int64, limit int) (conversationstore.EventPage, error) {
	r.repo.mu.Lock()
	defer r.repo.mu.Unlock()
	var items []conversationstore.Event
	for _, event := range r.repo.events[id] {
		if event.Seq <= after {
			continue
		}
		items = append(items, event)
		if len(items) == limit {
			break
		}
	}
	return conversationstore.EventPage{Items: items}, nil
}

type openStream struct {
	resp   *http.Response
	cancel context.CancelFunc
	frames chan string
	done   chan struct{}
	once   sync.Once
}

func (s *openStream) close() {
	s.once.Do(func() {
		s.cancel()
		_ = s.resp.Body.Close()
		<-s.done
	})
}

func (s *openStream) waitFrame(t *testing.T, substr string) {
	t.Helper()
	for {
		select {
		case frame, ok := <-s.frames:
			if !ok {
				t.Fatalf("stream closed before receiving frame containing %q", substr)
			}
			if strings.Contains(frame, substr) {
				return
			}
		case <-t.Context().Done():
			t.Fatalf("context canceled while waiting for frame containing %q", substr)
		}
	}
}

func TestStreamEventsBoundsConcurrentSubscriptionsPerPrincipalConversationAndOrg(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	repo := &stubStreamRepository{
		conversations: map[string]conversationstore.Conversation{
			"conv_a1": {
				ID:               "conv_a1",
				OrganizationID:   "org_a",
				ProjectID:        "prj_a",
				Visibility:       conversation.VisibilityShared,
				OwnerPrincipalID: "alice",
			},
			"conv_a2": {
				ID:               "conv_a2",
				OrganizationID:   "org_a",
				ProjectID:        "prj_a",
				Visibility:       conversation.VisibilityShared,
				OwnerPrincipalID: "bob",
			},
			"conv_b1": {
				ID:               "conv_b1",
				OrganizationID:   "org_b",
				ProjectID:        "prj_b",
				Visibility:       conversation.VisibilityShared,
				OwnerPrincipalID: "dave",
			},
		},
		events: map[string][]conversationstore.Event{},
	}
	broker := eventbroker.New("stream-limits")
	defer broker.CloseAll()

	server := NewServer(Deps{
		Config: func() Config {
			return Config{
				TenantRepository: repo,
				Now:              func() time.Time { return now },
			}
		},
		Broker: broker,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Authorization: hubscope.Authorization{
			Access: func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error {
				return nil
			},
		},
	})
	service := &ConversationService{
		Server: server,
		Broker: broker,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	var refreshCount atomic.Int64
	httpHandler := NewHTTP(HTTPDeps{
		Service: func() *ConversationService { return service },
		Error: func(c echo.Context, err error) error {
			var native *hubapi.NativeError
			if errors.As(err, &native) {
				return c.JSON(native.Status, native)
			}
			return c.JSON(http.StatusInternalServerError, map[string]string{"code": "internal_error"})
		},
		RefreshStream: func(context.Context, echo.Context, *hubscope.NativeScope) error {
			refreshCount.Add(1)
			return nil
		},
		StreamHeartbeat: func() time.Duration { return time.Hour },
		StreamAuthorize: func() time.Duration { return 20 * time.Millisecond },
		StreamLimits: eventbroker.Limits{
			MaxPerPrincipal:    2,
			MaxPerKey:          3,
			MaxPerOrganization: 4,
		},
		RequestBudget: 5 * time.Second,
	})

	e := echo.New()
	e.GET("/organizations/:organization/projects/:project/conversations/:conversation/events", func(c echo.Context) error {
		c.Set("native_scope", hubscope.NativeScope{
			Organization: tracker.OrganizationID(c.Param("organization")),
			Project:      tracker.ProjectID(c.Param("project")),
			Credential:   hubapi.APICredential{ID: c.Request().Header.Get("X-Test-Principal")},
		})
		return httpHandler.StreamEvents(c)
	})

	ts := httptest.NewServer(e)
	defer ts.Close()
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	open := func(org, project, conv, principal string) (*openStream, *http.Response, []byte) {
		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/organizations/"+org+"/projects/"+project+"/conversations/"+conv+"/events?after=0", nil)
		if err != nil {
			cancel()
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("X-Test-Principal", principal)
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("do stream request: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cancel()
			return nil, resp, body
		}
		frames := make(chan string, 16)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer close(frames)
			scanner := bufio.NewScanner(resp.Body)
			var current strings.Builder
			for scanner.Scan() {
				line := scanner.Text()
				if line == "" {
					if current.Len() > 0 {
						frames <- current.String()
						current.Reset()
					}
					continue
				}
				current.WriteString(line)
				current.WriteByte('\n')
			}
		}()
		return &openStream{resp: resp, cancel: cancel, frames: frames, done: done}, resp, nil
	}

	requireTooMany := func(name string, resp *http.Response, body []byte) {
		t.Helper()
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("%s status = %d, want %d (body=%s)", name, resp.StatusCode, http.StatusTooManyRequests, string(body))
		}
		var payload struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("%s decode 429 body %q: %v", name, string(body), err)
		}
		if payload.Code != "too_many_requests" {
			t.Fatalf("%s error code = %q, want %q", name, payload.Code, "too_many_requests")
		}
	}

	alice1, resp, body := open("org_a", "prj_a", "conv_a1", "alice")
	if alice1 == nil {
		t.Fatalf("alice1 failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	defer alice1.close()
	alice2, resp, body := open("org_a", "prj_a", "conv_a1", "alice")
	if alice2 == nil {
		t.Fatalf("alice2 failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	defer alice2.close()

	testenv.WaitUntil(t, t.Context(), func() error {
		if got := broker.Subscribers("conv_a1"); got != 2 {
			return fmt.Errorf("conv_a1 subscribers = %d, want 2", got)
		}
		return nil
	})

	repo.appendEvent("conv_a1", `{"title":"multi-tab-event"}`)
	broker.Notify("conv_a1")
	alice1.waitFrame(t, "multi-tab-event")
	alice2.waitFrame(t, "multi-tab-event")

	beforeRefresh := refreshCount.Load()
	testenv.WaitUntil(t, t.Context(), func() error {
		if refreshCount.Load() <= beforeRefresh {
			return errors.New("waiting for periodic re-authorization")
		}
		return nil
	})

	if excess, resp, body := open("org_a", "prj_a", "conv_a1", "alice"); excess != nil {
		excess.close()
		t.Fatal("alice third stream on conv_a1 should have been rejected")
	} else {
		requireTooMany("alice per-principal limit", resp, body)
	}

	bob1, resp, body := open("org_a", "prj_a", "conv_a1", "bob")
	if bob1 == nil {
		t.Fatalf("bob1 failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	defer bob1.close()

	if excess, resp, body := open("org_a", "prj_a", "conv_a1", "bob"); excess != nil {
		excess.close()
		t.Fatal("bob second stream exceeding per-conversation limit should have been rejected")
	} else {
		requireTooMany("per-conversation limit", resp, body)
	}

	bob2, resp, body := open("org_a", "prj_a", "conv_a2", "bob")
	if bob2 == nil {
		t.Fatalf("bob2 on conv_a2 failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	defer bob2.close()

	if excess, resp, body := open("org_a", "prj_a", "conv_a2", "carol"); excess != nil {
		excess.close()
		t.Fatal("carol stream exceeding per-organization limit should have been rejected")
	} else {
		requireTooMany("per-organization limit", resp, body)
	}

	dave1, resp, body := open("org_b", "prj_b", "conv_b1", "dave")
	if dave1 == nil {
		t.Fatalf("dave1 in org_b failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	defer dave1.close()

	repo.appendEvent("conv_b1", `{"title":"org-b-event"}`)
	broker.Notify("conv_b1")
	dave1.waitFrame(t, "org-b-event")

	alice1.close()
	testenv.WaitUntil(t, t.Context(), func() error {
		if got := broker.Subscribers("conv_a1"); got != 2 {
			return fmt.Errorf("conv_a1 subscribers = %d, want 2 after release", got)
		}
		return nil
	})

	alice3, resp, body := open("org_a", "prj_a", "conv_a1", "alice")
	if alice3 == nil {
		t.Fatalf("alice3 after disconnect failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	defer alice3.close()

	repo.appendEvent("conv_a1", `{"title":"after-release-event"}`)
	broker.Notify("conv_a1")
	alice3.waitFrame(t, "after-release-event")
}

func TestHTTPDefaultStreamLimitsAreNonZero(t *testing.T) {
	h := NewHTTP(HTTPDeps{})
	limits := h.streamLimits()
	if limits.MaxPerPrincipal != DefaultMaxStreamsPerPrincipal ||
		limits.MaxPerKey != DefaultMaxStreamsPerConversation ||
		limits.MaxPerOrganization != DefaultMaxStreamsPerOrganization {
		t.Fatalf("default stream limits = %+v, want principal=%d key=%d org=%d",
			limits, DefaultMaxStreamsPerPrincipal, DefaultMaxStreamsPerConversation, DefaultMaxStreamsPerOrganization)
	}
}
