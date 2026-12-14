package conversations

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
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
