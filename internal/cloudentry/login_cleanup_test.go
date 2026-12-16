package cloudentry

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
)

func TestLoginTransactionCleanup(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	f := newEntryFixture(t, func(cfg *Config) { cfg.Now = func() time.Time { return now } })
	ctx := t.Context()

	startBrowserLogin := func() (*browser, string, string) {
		t.Helper()
		client := newBrowser(t, f.service.Handler())
		response := client.Do(http.MethodGet, "/auth/oidc/start", nil, nil)
		if response.StatusCode != http.StatusSeeOther {
			t.Fatalf("start login status=%d want=%d", response.StatusCode, http.StatusSeeOther)
		}
		target, err := url.Parse(response.Header.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		origin, err := url.Parse(client.Origin)
		if err != nil {
			t.Fatal(err)
		}
		var token string
		for _, cookie := range client.Jar.Cookies(origin) {
			if cookie.Name == f.service.cookieName("login") {
				token = cookie.Value
				break
			}
		}
		if token == "" {
			t.Fatal("missing login transaction cookie")
		}
		return client, apikey.HashToken(token), target.Query().Get("state")
	}

	cutoff := now.Add(-loginTransactionLifetime)
	_, expiredHash, _ := startBrowserLogin()
	if _, err := f.database.ExecContext(ctx, `UPDATE platform.transactions SET expires_at=$1 WHERE token_hash=$2`, cutoff.Add(-time.Second), expiredHash); err != nil {
		t.Fatal(err)
	}

	liveClient, liveHash, liveState := startBrowserLogin()

	supportHash := apikey.HashToken("support-token-live")
	if err := f.service.auth.createTransaction(ctx, supportHash, loginTransaction{
		ID:             "support-live-tx",
		Organization:   "org_alpha",
		SupportActor:   "support@example.test",
		SupportSession: "staff-session-hash",
		SupportReason:  "customer-request",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.database.ExecContext(ctx, `INSERT INTO platform.transactions
		(token_hash,transaction_id,state,verifier,expires_at)
		SELECT 'expired-login-' || n, 'tx-expired-login-' || n, 'state-' || n, 'verifier-' || n, $1
		FROM generate_series(1, $2) AS n`, cutoff, loginTransactionCleanupLimit); err != nil {
		t.Fatal(err)
	}

	assertRows := func(wantExpired, wantFirst int) {
		t.Helper()
		var expiredCount, firstCount, liveCount, supportCount int
		if err := f.database.QueryRowContext(ctx, `SELECT
			count(*) FILTER (WHERE expires_at<=$1),
			count(*) FILTER (WHERE token_hash=$2),
			count(*) FILTER (WHERE token_hash=$3 AND expires_at>$1),
			count(*) FILTER (WHERE token_hash=$4 AND expires_at>$1)
			FROM platform.transactions`, cutoff, expiredHash, liveHash, supportHash).Scan(&expiredCount, &firstCount, &liveCount, &supportCount); err != nil {
			t.Fatal(err)
		}
		if expiredCount != wantExpired || firstCount != wantFirst || liveCount != 1 || supportCount != 1 {
			t.Fatalf("expired=%d first=%d live=%d support=%d; want %d %d 1 1", expiredCount, firstCount, liveCount, supportCount, wantExpired, wantFirst)
		}
	}

	assertRows(loginTransactionCleanupLimit+1, 1)
	f.service.cleanupExpiredLoginTransactions(entryBackground(ctx))
	assertRows(1, 0)

	f.service.cleanupExpiredLoginTransactions(entryBackground(ctx))
	assertRows(0, 0)

	callback := liveClient.Do(http.MethodGet, "/auth/oidc/callback?state="+url.QueryEscape(liveState)+"&code=user_alice", nil, nil)
	if callback.StatusCode != http.StatusSeeOther {
		t.Fatalf("preserved login callback status=%d want=%d", callback.StatusCode, http.StatusSeeOther)
	}

	supportTx, err := f.service.auth.consumeSupportTransaction(ctx, supportHash)
	if err != nil {
		t.Fatalf("preserved support transaction lookup failed: %v", err)
	}
	if supportTx.ID != "support-live-tx" || supportTx.SupportActor != "support@example.test" {
		t.Fatalf("unexpected support transaction: %+v", supportTx)
	}
}

func TestLoginStartRateLimit(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	f := newEntryFixture(t, func(cfg *Config) { cfg.Now = func() time.Time { return now } })
	ctx := t.Context()

	send := func(path, peer, forwarded string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, f.service.config.PublicURL+path, nil)
		r.RemoteAddr = peer
		if forwarded != "" {
			r.Header.Set("X-Forwarded-For", forwarded)
		}
		w := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(w, r)
		return w
	}

	countTransactions := func() int {
		t.Helper()
		var count int
		if err := f.database.QueryRowContext(ctx, `SELECT count(*) FROM platform.transactions`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	for i := range loginStartRateBurst {
		w := send("/auth/oidc/start", "192.0.2.1:1234", "")
		if w.Code != http.StatusSeeOther {
			t.Fatalf("burst request %d status=%d want=%d", i, w.Code, http.StatusSeeOther)
		}
	}
	if got := countTransactions(); got != loginStartRateBurst {
		t.Fatalf("transactions after burst=%d want=%d", got, loginStartRateBurst)
	}

	for _, tc := range []struct {
		name      string
		path      string
		forwarded string
	}{
		{name: "same peer", path: "/auth/oidc/start"},
		{name: "spoofed xff from untrusted peer", path: "/auth/oidc/start", forwarded: "203.0.113.9"},
		{name: "invite route shares limiter", path: "/invite?token=abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := send(tc.path, "192.0.2.1:1234", tc.forwarded)
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("status=%d want=%d", w.Code, http.StatusTooManyRequests)
			}
			if w.Header().Get("Retry-After") != "60" || w.Header().Get("X-RateLimit-Limit") != strconv.Itoa(loginStartRatePerMinute) || w.Header().Get("X-RateLimit-Remaining") != "0" {
				t.Fatalf("unexpected rate limit headers: %v", w.Header())
			}
		})
	}
	if got := countTransactions(); got != loginStartRateBurst {
		t.Fatalf("transactions after throttled requests=%d want=%d", got, loginStartRateBurst)
	}

	if cleanupPerMinute := loginTransactionCleanupLimit * int(time.Minute/allocatorTickInterval); loginStartAggregateRatePerMinute >= cleanupPerMinute {
		t.Fatalf("aggregate admission rate %d/min must stay below cleanup capacity %d/min", loginStartAggregateRatePerMinute, cleanupPerMinute)
	}

	if w := send("/auth/oidc/start", "192.0.2.2:1234", ""); w.Code != http.StatusSeeOther {
		t.Fatalf("other peer status=%d want=%d", w.Code, http.StatusSeeOther)
	}

	admitted := loginStartRateBurst + 1
	for peerIndex := 3; admitted < loginStartAggregateRateBurst; peerIndex++ {
		peer := "192.0.2." + strconv.Itoa(peerIndex) + ":1234"
		for i := 0; i < loginStartRateBurst && admitted < loginStartAggregateRateBurst; i++ {
			w := send("/auth/oidc/start", peer, "")
			if w.Code != http.StatusSeeOther {
				t.Fatalf("aggregate fill peer=%s request=%d status=%d want=%d", peer, i, w.Code, http.StatusSeeOther)
			}
			admitted++
		}
	}
	if got := countTransactions(); got != loginStartAggregateRateBurst {
		t.Fatalf("transactions at aggregate burst=%d want=%d", got, loginStartAggregateRateBurst)
	}

	for _, tc := range []struct {
		name string
		path string
		peer string
	}{
		{name: "new peer login start blocked by aggregate cap", path: "/auth/oidc/start", peer: "192.0.2.200:1234"},
		{name: "new peer invite blocked by aggregate cap", path: "/invite?token=abc", peer: "192.0.2.201:1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := send(tc.path, tc.peer, "")
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("status=%d want=%d", w.Code, http.StatusTooManyRequests)
			}
			if w.Header().Get("Retry-After") != "60" || w.Header().Get("X-RateLimit-Limit") != strconv.Itoa(loginStartAggregateRatePerMinute) || w.Header().Get("X-RateLimit-Remaining") != "0" {
				t.Fatalf("unexpected aggregate rate limit headers: %v", w.Header())
			}
		})
	}
	if got := countTransactions(); got != loginStartAggregateRateBurst {
		t.Fatalf("transactions after aggregate throttle=%d want=%d", got, loginStartAggregateRateBurst)
	}

	now = now.Add(time.Minute)
	if w := send("/auth/oidc/start", "192.0.2.1:1234", ""); w.Code != http.StatusSeeOther {
		t.Fatalf("recovered peer status=%d want=%d", w.Code, http.StatusSeeOther)
	}
	if w := send("/auth/oidc/start", "192.0.2.200:1234", ""); w.Code != http.StatusSeeOther {
		t.Fatalf("recovered aggregate peer status=%d want=%d", w.Code, http.StatusSeeOther)
	}

	now = now.Add(2*loginTransactionLifetime + time.Second)
	f.service.cleanupExpiredLoginTransactions(entryBackground(ctx))
	if got := countTransactions(); got != 0 {
		t.Fatalf("transactions after bounded cleanup tick=%d want=0", got)
	}
}
