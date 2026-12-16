package cloudentry

import (
	"net/http"
	"net/url"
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
