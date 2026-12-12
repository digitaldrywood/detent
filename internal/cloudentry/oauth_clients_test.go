package cloudentry

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
)

func TestOAuthClientMigrationAndBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin := entryPostgresDatabase(t)
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	now := time.Date(2026, time.October, 25, 12, 0, 0, 0, time.UTC)
	cfg.Now = func() time.Time { return now }
	entryPostgresConfig(t, admin)(&cfg)
	registry, storage, err := openEntryStores(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(registry.Close(), storage.Close()); err != nil {
			t.Error(err)
		}
	})
	if _, err := registry.Register(ctx, Organization{ID: "org_example", ProviderID: "porg_example", Name: "Example", State: "ready", Endpoint: "unix:" + t.TempDir() + "/hub.sock", Generation: 1}); err != nil {
		t.Fatal(err)
	}
	seal, err := newTokenSeal(cfg.SigningKey)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{auth: &authStore{store: storage, seal: seal}, config: cfg}
	db := storage.db
	registration := oauth.Registration{Name: "Assistant", AuthMethod: "client_secret_post", SecretHash: apikey.HashToken("client-secret"), RedirectURIs: []string{"https://assistant.example.test/callback", "http://localhost:12345/callback"}}
	ids := make([]string, 3)
	for i := range ids {
		sealed, err := s.sealOAuth("oauth-client", registration)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = "oauth_client_" + sealed
	}
	const broken = "oauth_client_!unreadable"
	createdAt := now.Add(-5 * 24 * time.Hour)
	expiresAtTime := now.Add(7 * 24 * time.Hour)
	created := formatTime(createdAt)
	expiresAt := formatTime(expiresAtTime)
	for _, id := range append(slices.Clone(ids), broken) {
		for _, statement := range []struct {
			query string
			args  []any
		}{
			{"INSERT INTO platform.oauth_clients(id,name,auth_method,secret_hash,created_at) VALUES($1,$2,$3,$4,$5)", []any{id, registration.Name, registration.AuthMethod, registration.SecretHash, created}},
			{"INSERT INTO platform.oauth_grants(id,client_id,owner_subject,owner_email,organization_id,permission,resource,created_at,access_hash,access_expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)", []any{"grant_" + id, id, "user_owner", "owner@example.test", "org_example", "write", testPublicURL + "/mcp", created, apikey.HashToken("access_" + id), expiresAt}},
			{"INSERT INTO platform.oauth_refresh_tokens(organization_id,token_hash,grant_id,expires_at) VALUES('org_example',$1,$2,$3)", []any{apikey.HashToken("refresh_" + id), "grant_" + id, expiresAt}},
		} {
			if _, err := db.ExecContext(ctx, statement.query, statement.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows, err := storage.reader.QueryContext(ctx, `SELECT id FROM platform.oauth_clients WHERE id<>$1 ORDER BY id`, broken)
	if err != nil {
		t.Fatal(err)
	}
	orderedIDs := make([]string, 0, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		orderedIDs = append(orderedIDs, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if len(orderedIDs) != len(ids) {
		t.Fatalf("ordered clients=%d want=%d", len(orderedIDs), len(ids))
	}
	assertLiveGrants := func(stage string) {
		t.Helper()
		for _, id := range append(slices.Clone(orderedIDs), broken) {
			var accessHash, refreshHash string
			var accessExpiresAt, refreshExpiresAt time.Time
			if err := storage.reader.QueryRowContext(ctx, `SELECT g.access_hash,t.token_hash,g.access_expires_at,t.expires_at FROM platform.oauth_grants g JOIN platform.oauth_refresh_tokens t ON t.grant_id=g.id WHERE g.client_id=$1 AND g.revoked_at IS NULL`, id).Scan(&accessHash, &refreshHash, &accessExpiresAt, &refreshExpiresAt); err != nil || accessHash != apikey.HashToken("access_"+id) || refreshHash != apikey.HashToken("refresh_"+id) || !accessExpiresAt.Equal(expiresAtTime) || !refreshExpiresAt.Equal(expiresAtTime) {
				t.Fatalf("live grant changed %s: access_expires_at=%v refresh_expires_at=%v err=%v", stage, accessExpiresAt, refreshExpiresAt, err)
			}
		}
	}
	assertLiveGrants("before backfill")
	if _, err := admin.ExecContext(ctx, `CREATE FUNCTION public.fail_second_client() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected insert failure'; END $$; CREATE TRIGGER fail_second_client BEFORE INSERT ON platform.oauth_client_redirect_uris FOR EACH ROW WHEN (NEW.client_id=`+sqlLiteral(orderedIDs[1])+` AND NEW.position=1) EXECUTE FUNCTION public.fail_second_client()`); err != nil {
		t.Fatal(err)
	}
	if err := s.backfillOAuthClients(ctx); err == nil {
		t.Fatal("injected failure was ignored")
	}
	for i, id := range orderedIDs {
		want := 0
		if i == 0 {
			want = 2
		}
		var count int
		if err := storage.reader.QueryRowContext(ctx, "SELECT count(*) FROM platform.oauth_client_redirect_uris WHERE client_id=$1", id).Scan(&count); err != nil || count != want {
			t.Fatalf("client %d committed redirects=%d want=%d err=%v", i, count, want, err)
		}
	}
	if _, err := admin.ExecContext(ctx, "DROP TRIGGER fail_second_client ON platform.oauth_client_redirect_uris"); err != nil {
		t.Fatal(err)
	}
	beforeRerun := len(logs.String())
	if err := s.backfillOAuthClients(ctx); err != nil {
		t.Fatal(err)
	}
	rerunLogs := logs.String()[beforeRerun:]
	if strings.Count(rerunLogs, "backfill OAuth client unavailable") != 1 || !strings.Contains(rerunLogs, created) || !strings.Contains(rerunLogs, `"error":`) {
		t.Fatalf("unreadable client not logged once: %s", rerunLogs)
	}
	for _, value := range append(append(slices.Clone(orderedIDs), broken), registration.RedirectURIs...) {
		if strings.Contains(logs.String(), value) {
			t.Fatal("backfill log exposed client data")
		}
	}
	for _, id := range orderedIDs {
		got, err := s.oauthRegistration(ctx, id)
		if err != nil || !reflect.DeepEqual(got, registration) {
			t.Fatalf("backfilled registration differs: %v", err)
		}
	}
	assertLiveGrants("after backfill")
	if _, err := admin.ExecContext(ctx, `CREATE TRIGGER refuse_backfill_rewrite BEFORE INSERT ON platform.oauth_client_redirect_uris FOR EACH ROW EXECUTE FUNCTION public.fail_second_client()`); err != nil {
		t.Fatal(err)
	}
	if err := s.backfillOAuthClients(ctx); err != nil {
		t.Fatalf("completed backfill wrote again: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.backfillOAuthClients(cancelled); err == nil {
		t.Fatal("cancelled backfill continued")
	}
	var missing int
	if err := storage.reader.QueryRowContext(ctx, `SELECT count(*) FROM platform.oauth_clients c WHERE NOT EXISTS(SELECT 1 FROM platform.oauth_client_redirect_uris u WHERE u.client_id=c.id)`).Scan(&missing); err != nil || missing != 1 {
		t.Fatalf("missing redirects=%d err=%v", missing, err)
	}
	if _, err := s.oauthRegistration(ctx, broken); err == nil {
		t.Fatal("unreadable client accepted")
	}
}

func sqlLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func TestOAuthSigningKeyRotation(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t, entryPostgresRestartConfig(t))
	s := f.service
	<-s.oauthBackfillDone
	b := newBrowser(t, s.Handler())
	b.Login("/organizations", "user_alice:")
	unconsented := registerTestOAuth(t, b, "Pending assistant", "none")
	type issued struct {
		client  oauth.Client
		token   oauth.TokenResponse
		code    url.Values
		rotated oauth.TokenResponse
	}
	var clients []issued
	for _, format := range []string{"legacy", "opaque"} {
		client := registerTestOAuth(t, b, format+" assistant", "client_secret_post")
		token := exchangeTestOAuth(t, b, approveTestOAuth(t, b, client, "org_alpha"))
		var grant, stored string
		if err := s.auth.store.reader.QueryRowContext(t.Context(), "SELECT grant_id,token_hash FROM platform.oauth_refresh_tokens WHERE token_hash=$1", apikey.HashToken(token.RefreshToken)).Scan(&grant, &stored); err != nil {
			t.Fatal(err)
		}
		if stored == token.RefreshToken || !strings.HasPrefix(token.RefreshToken, "oauth_refresh_") || strings.ContainsAny(strings.TrimPrefix(token.RefreshToken, "oauth_refresh_"), ".+/=") {
			t.Fatal("new refresh token is not opaque and hashed")
		}
		if format == "legacy" {
			legacy, err := s.sealOAuth("oauth-refresh", struct {
				Grant     string    `json:"g"`
				ExpiresAt time.Time `json:"e"`
			}{grant, s.config.Now().Add(oauth.RefreshLifetime)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.auth.store.db.ExecContext(t.Context(), "UPDATE platform.oauth_refresh_tokens SET token_hash=$1 WHERE grant_id=$2", apikey.HashToken(legacy), grant); err != nil {
				t.Fatal(err)
			}
			token.RefreshToken = legacy
		}
		clients = append(clients, issued{client: client, token: token, code: approveTestOAuth(t, b, client, "org_beta")})
		if format == "legacy" {
			if _, err := s.auth.store.db.ExecContext(t.Context(), "DELETE FROM platform.oauth_client_redirect_uris WHERE client_id=$1", client.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	config := s.config
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	underA, err := Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	<-underA.oauthBackfillDone
	for _, item := range clients {
		var count int
		if err := underA.auth.store.reader.QueryRowContext(t.Context(), "SELECT count(*) FROM platform.oauth_client_redirect_uris WHERE client_id=$1", item.client.ID).Scan(&count); err != nil || count != len(item.client.RedirectURIs) {
			t.Fatalf("redirects=%d err=%v", count, err)
		}
	}
	if err := underA.Close(); err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, ed25519.SeedSize)
	seed[0] = 99
	config.SigningKey = ed25519.NewKeyFromSeed(seed)
	underB, err := Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = underB.Close() })
	b = newBrowser(t, underB.Handler())
	for i, item := range clients {
		t.Run(item.client.Name, func(t *testing.T) {
			if response := b.Do(http.MethodGet, "/oauth/authorize?"+testOAuthQuery(item.client).Encode(), nil, nil); response.StatusCode != http.StatusSeeOther {
				t.Fatalf("authorized client after key rotation=%d", response.StatusCode)
			}
			if _, err := underB.ActiveMCPKey(t.Context(), apikey.HashToken(item.token.AccessToken)); err != nil {
				t.Fatalf("existing access token after key rotation: %v", err)
			}
			refresh := url.Values{"client_id": {item.client.ID}, "client_secret": {item.client.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {item.token.RefreshToken}, "resource": {testPublicURL + "/mcp"}}
			wrongSecret := refresh.Get("client_secret")
			refresh.Set("client_secret", "wrong")
			if response := b.Do(http.MethodPost, "/oauth/token", refresh, nil); response.StatusCode != http.StatusUnauthorized {
				t.Fatal("stored client secret verification bypassed")
			}
			refresh.Set("client_secret", wrongSecret)
			rotated := exchangeTestOAuth(t, b, refresh)
			if rotated.RefreshToken == item.token.RefreshToken || !strings.HasPrefix(rotated.RefreshToken, "oauth_refresh_") {
				t.Fatal("refresh did not rotate to an opaque token")
			}
			refresh.Set("refresh_token", rotated.RefreshToken)
			clients[i].rotated = exchangeTestOAuth(t, b, refresh)
			var spentHash string
			if err := underB.auth.store.reader.QueryRowContext(t.Context(), "SELECT token_hash FROM platform.oauth_spent_refresh_tokens WHERE token_hash=$1", apikey.HashToken(item.token.RefreshToken)).Scan(&spentHash); err != nil || spentHash != apikey.HashToken(item.token.RefreshToken) {
				t.Fatalf("spent refresh hash not retained: %v", err)
			}
			exchangeTestOAuth(t, b, item.code)
		})
	}
	if response := b.Do(http.MethodGet, "/oauth/authorize?"+testOAuthQuery(unconsented).Encode(), nil, nil); response.StatusCode != http.StatusBadRequest || !strings.Contains(response.Body, "unauthorized_client") {
		t.Fatalf("unconsented authorize=%d", response.StatusCode)
	}
	if response := b.Do(http.MethodPost, "/oauth/token", url.Values{"client_id": {unconsented.ID}, "grant_type": {"refresh_token"}, "refresh_token": {"unknown"}, "resource": {testPublicURL + "/mcp"}}, nil); response.StatusCode != http.StatusUnauthorized || !strings.Contains(response.Body, "invalid_client") {
		t.Fatalf("unconsented token=%d", response.StatusCode)
	}
	registered := registerTestOAuth(t, b, "Replacement assistant", "none")
	if response := b.Do(http.MethodGet, "/oauth/authorize?"+testOAuthQuery(registered).Encode(), nil, nil); response.StatusCode != http.StatusSeeOther {
		t.Fatalf("replacement authorize=%d", response.StatusCode)
	}
	if err := underB.Close(); err != nil {
		t.Fatal(err)
	}
	seed[0] = 100
	config.SigningKey = ed25519.NewKeyFromSeed(seed)
	underC, err := Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = underC.Close() })
	b = newBrowser(t, underC.Handler())
	for _, item := range clients {
		t.Run(item.client.Name+" replay after restart", func(t *testing.T) {
			if _, err := underC.ActiveMCPKey(t.Context(), apikey.HashToken(item.rotated.AccessToken)); err != nil {
				t.Fatalf("current access token after restart: %v", err)
			}
			refresh := url.Values{"client_id": {item.client.ID}, "client_secret": {item.client.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {item.token.RefreshToken}, "resource": {testPublicURL + "/mcp"}}
			if response := b.Do(http.MethodPost, "/oauth/token", refresh, nil); response.StatusCode != http.StatusBadRequest || !strings.Contains(response.Body, "invalid_grant") {
				t.Fatalf("spent refresh replay=%d", response.StatusCode)
			}
			if _, err := underC.ActiveMCPKey(t.Context(), apikey.HashToken(item.rotated.AccessToken)); err == nil {
				t.Fatal("spent refresh replay did not revoke current access token")
			}
			refresh.Set("refresh_token", item.rotated.RefreshToken)
			if response := b.Do(http.MethodPost, "/oauth/token", refresh, nil); response.StatusCode != http.StatusBadRequest || !strings.Contains(response.Body, "invalid_grant") {
				t.Fatalf("spent refresh replay did not revoke current refresh token")
			}
		})
	}
}
