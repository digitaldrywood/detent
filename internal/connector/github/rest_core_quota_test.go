package github

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestRESTCoreQuotaPreservesReservationsUntilReset(t *testing.T) {
	t.Parallel()
	const key = "example-credential"
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	registry := newRESTBackoffRegistry()
	if _, probe, err := registry.beginCoreQuota(key, now, 1, true); err != nil || !probe {
		t.Fatalf("startup quota probe = %t, %v", probe, err)
	}
	registry.observeCoreQuota(key, 3, reset)
	for _, test := range []struct {
		name     string
		seen     int64
		resetAt  time.Time
		observed time.Time
		reserve  int64
		status   int
		hasHdr   bool
		wantErr  error
	}{
		{"first verification", 3, reset, now, 1, http.StatusOK, false, nil},
		{"second verification", 3, reset, now, 1, http.StatusOK, false, nil},
		{"same window does not replenish quota", 3, reset, now, 1, http.StatusOK, false, ErrRESTBudgetReserved},
		{"older response does not replenish quota", 3, reset.Add(-time.Minute), now, 1, http.StatusOK, false, ErrRESTBudgetReserved},
		{"reserved unit is available to the outbox", 3, reset, now, 0, http.StatusOK, false, nil},
		{"new window replenishes quota", 3, reset.Add(time.Hour), reset, 1, http.StatusOK, false, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry.observeCoreQuota(key, test.seen, test.resetAt)
			window, probe, err := registry.beginCoreQuota(key, test.observed, test.reserve, true)
			if probe || !errors.Is(err, test.wantErr) {
				t.Fatalf("quota probe = %t, error = %v, want no probe and error %v", probe, err, test.wantErr)
			}
			if err == nil {
				registry.finishCoreQuota(key, window, test.status, test.hasHdr)
			}
		})
	}
}

func TestRESTCoreQuotaUnchanged304AllowsAdmissibleClassification(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	reset := strconv.FormatInt(resetAt.Unix(), 10)
	var remaining atomic.Int64
	remaining.Store(1001)
	var notModifiedCount, classificationCount atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /rate_limit", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", strconv.FormatInt(remaining.Load(), 10))
		w.Header().Set("X-RateLimit-Reset", reset)
		w.Header().Set("X-RateLimit-Resource", "core")
		_, _ = io.WriteString(w, "{}")
	})
	mux.HandleFunc("GET /repos/example-org/example-project/issues/1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Reset", reset)
		w.Header().Set("X-RateLimit-Resource", "core")
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModifiedCount.Add(1)
			w.Header().Set("X-RateLimit-Remaining", strconv.FormatInt(remaining.Load(), 10))
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("X-RateLimit-Remaining", strconv.FormatInt(remaining.Load(), 10))
		_, _ = io.WriteString(w, `{"number":1}`)
	})
	mux.HandleFunc("GET /repos/example-org/example-project/actions/jobs/456", func(w http.ResponseWriter, _ *http.Request) {
		classificationCount.Add(1)
		next := remaining.Add(-1)
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", strconv.FormatInt(next, 10))
		w.Header().Set("X-RateLimit-Reset", reset)
		w.Header().Set("X-RateLimit-Resource", "core")
		_, _ = io.WriteString(w, `{"id":456}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	client, err := NewClient(ClientConfig{
		Endpoint:    server.URL + "/graphql",
		TokenSource: StaticTokenSource("example-304-token"),
		HTTPClient:  server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client.restBackoffs = newRESTBackoffRegistry()

	var issue map[string]any
	if err := client.REST(t.Context(), http.MethodGet, "/repos/example-org/example-project/issues/1", nil, &issue); err != nil {
		t.Fatalf("seed conditional cache error = %v", err)
	}

	reserveCtx := WithRESTCoreReserve(t.Context(), 1000)
	key := client.restSharedBackoffKey("example-304-token")
	if _, probe, err := client.restBackoffs.beginCoreQuota(key, time.Now(), 1000, true); err != nil || !probe {
		t.Fatalf("seed core quota probe = %t, %v", probe, err)
	}
	client.restBackoffs.observeCoreQuota(key, 1001, resetAt)

	if err := client.REST(t.Context(), http.MethodGet, "/repos/example-org/example-project/issues/1", nil, &issue); err != nil {
		t.Fatalf("conditional 304 request error = %v", err)
	}
	if got := notModifiedCount.Load(); got != 1 {
		t.Fatalf("304 responses = %d, want 1", got)
	}

	var job map[string]any
	if err := client.REST(reserveCtx, http.MethodGet, "/repos/example-org/example-project/actions/jobs/456", nil, &job); err != nil {
		t.Fatalf("admissible classification after 304 error = %v", err)
	}
	if got := classificationCount.Load(); got != 1 {
		t.Fatalf("classification requests = %d, want 1", got)
	}

	if err := client.REST(reserveCtx, http.MethodGet, "/repos/example-org/example-project/actions/jobs/456", nil, &job); !errors.Is(err, ErrRESTBudgetReserved) {
		t.Fatalf("classification at reserve error = %v, want ErrRESTBudgetReserved", err)
	}
}
