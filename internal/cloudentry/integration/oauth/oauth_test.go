package oauth_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudentry"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/entryfixture"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/entrytest"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/harness"
	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
	"github.com/digitaldrywood/detent/internal/cloudentry/origin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestOAuthEndpointAuthorityFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin := harness.PostgresDatabase(t)
	swap := &harness.SwappableProvider{}
	f := entryfixture.New(t, entryfixture.PostgresConfig(t, admin), func(cfg *cloudentry.Config) {
		swap.FakeProvider = cfg.Provider.(*harness.FakeProvider)
		cfg.Provider = swap
	})
	s := f.Service
	<-s.OAuthBackfillDone()
	peerIndex := 10
	for _, orgID := range []string{"org_alpha", "org_beta"} {
		for _, endpoint := range []string{"authorization_code", "refresh_token", "bearer", "authorize", "consent", "approve", "grants", "revoke"} {
			peer := fmt.Sprintf("192.0.2.%d:1234", peerIndex)
			peerIndex++
			t.Run(orgID+"/"+endpoint, func(t *testing.T) {
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					r.RemoteAddr = peer
					s.Handler().ServeHTTP(w, r)
				})
				owner := harness.NewBrowser(t, handler)
				owner.Login("/organizations", "user_alice:")
				client := harness.RegisterOAuth(t, owner, "Example assistant", "client_secret_post")
				faults := []string{"client registration", "registration scan", "unknown client", "bad secret", "provider", "registry", "exchange registry", "exchange provider", "authority query", "refusal audit", "membership denied", "policy denied", "organization missing", "revoked", "missing"}
				browserEndpoint := endpoint != "authorization_code" && endpoint != "refresh_token" && endpoint != "bearer"
				if browserEndpoint {
					switch endpoint {
					case "authorize":
						faults = []string{"client registration", "registration scan", "unknown client"}
					case "consent":
						faults = []string{"client registration", "registration scan", "consent query", "session", "session provider", "missing session"}
					case "approve":
						faults = []string{"client registration", "registration scan", "consent query", "session", "session provider", "provider", "registry", "owner context", "authority query", "membership denied", "policy denied", "organization missing", "missing session"}
					default:
						faults = []string{"session", "session provider", "missing session"}
					}
				}
				for _, fault := range faults {
					if endpoint == "bearer" && (fault == "unknown client" || fault == "bad secret" || fault == "registration scan") {
						continue
					}
					if endpoint == "bearer" && (strings.HasPrefix(fault, "exchange ") || fault == "authority query" || fault == "refusal audit" || fault == "policy denied") {
						continue
					}
					t.Run(fault, func(t *testing.T) {
						form := harness.ApproveOAuth(t, owner, client, orgID)
						var grant string
						if err := admin.QueryRowContext(t.Context(), "SELECT grant_id FROM platform.oauth_requests WHERE code_hash=$1", apikey.HashToken(form.Get("code"))).Scan(&grant); err != nil {
							t.Fatal(err)
						}
						var token oauth.TokenResponse
						if endpoint == "refresh_token" || endpoint == "bearer" {
							token = harness.ExchangeOAuth(t, owner, form)
							form = url.Values{"client_id": {client.ID}, "client_secret": {client.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}}
						}
						path := "/oauth/authorize?" + harness.OAuthQuery(client).Encode()
						browserForm := url.Values{}
						method := http.MethodGet
						switch endpoint {
						case "consent", "approve":
							started := owner.Do(http.MethodGet, path, nil, nil)
							path = started.Header.Get("Location")
							consent := owner.Do(http.MethodGet, path, nil, nil)
							browserForm = url.Values{"csrf": {harness.CSRF(t, consent.Body)}, "organization": {orgID}, "decision": {"allow"}}
							if endpoint == "approve" {
								method = http.MethodPost
							}
						case "grants", "revoke":
							path = "/api/cloud/account/oauth-grants"
							if endpoint == "revoke" {
								path += "/" + grant
								method = http.MethodDelete
							}
						}
						exec := func(query string, args ...any) {
							t.Helper()
							if _, err := admin.ExecContext(ctx, query, args...); err != nil {
								t.Fatal(err)
							}
						}
						provider, transport := swap.FakeProvider, f.Seams.TransportFunc()
						t.Cleanup(func() {
							swap.SetMemberships(nil)
							swap.SetCurrentSession(nil)
							f.Seams.SetTransport(transport)
						})
						outage := fault == "provider" || fault == "registry" || strings.HasPrefix(fault, "exchange ") || fault == "authority query" || fault == "refusal audit" || fault == "client registration" || fault == "registration scan" || fault == "consent query" || fault == "session" || fault == "session provider" || fault == "owner context"
						membershipCalls := 0
						swap.SetMemberships(func(ctx context.Context, user, organization string) ([]auth.Membership, error) {
							membershipCalls++
							if fault == "provider" || fault == "exchange provider" && membershipCalls == 2 {
								return nil, cloudentry.ErrNoSession
							}
							if fault == "membership denied" {
								return nil, nil
							}
							if fault == "exchange registry" && membershipCalls == 1 {
								exec("ALTER TABLE platform.organizations RENAME TO organizations_unavailable")
								t.Cleanup(func() { exec("ALTER TABLE platform.organizations_unavailable RENAME TO organizations") })
							}
							return provider.Memberships(ctx, user, organization)
						})
						switch fault {
						case "client registration":
							exec("ALTER TABLE platform.oauth_clients RENAME TO oauth_clients_unavailable")
							t.Cleanup(func() { exec("ALTER TABLE platform.oauth_clients_unavailable RENAME TO oauth_clients") })
						case "registration scan":
							exec("ALTER TABLE platform.oauth_clients ALTER COLUMN name DROP NOT NULL")
							exec("UPDATE platform.oauth_clients SET name=NULL WHERE id=$1", client.ID)
							t.Cleanup(func() {
								exec("UPDATE platform.oauth_clients SET name=$1 WHERE id=$2", client.Name, client.ID)
								exec("ALTER TABLE platform.oauth_clients ALTER COLUMN name SET NOT NULL")
							})
						case "consent query":
							exec("ALTER TABLE platform.oauth_requests RENAME TO oauth_requests_unavailable")
							t.Cleanup(func() { exec("ALTER TABLE platform.oauth_requests_unavailable RENAME TO oauth_requests") })
						case "session", "missing session":
							if fault == "session" {
								exec("ALTER TABLE platform.sessions RENAME TO sessions_unavailable")
								t.Cleanup(func() { exec("ALTER TABLE platform.sessions_unavailable RENAME TO sessions") })
							} else {
								exec("UPDATE platform.sessions SET revoked_at=now()")
								t.Cleanup(func() { exec("UPDATE platform.sessions SET revoked_at=NULL") })
							}
						case "session provider":
							s.ForgetSessionVerifications()
							swap.SetCurrentSession(func(context.Context, auth.HostedIdentity) (auth.HostedIdentity, error) {
								return auth.HostedIdentity{}, &auth.HostedIdentityError{Reason: auth.HostedReasonProviderUnavailable}
							})
						case "owner context":
							f.Seams.SetTransport(func(cloudentry.Organization) (http.RoundTripper, error) {
								return entrytest.HandlerTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })}, nil
							})
						case "unknown client":
							form.Set("client_id", "oauth_client_unknown")
							q := harness.OAuthQuery(client)
							q.Set("client_id", "oauth_client_unknown")
							path = "/oauth/authorize?" + q.Encode()
						case "bad secret":
							form.Set("client_secret", "incorrect_secret")
						case "registry":
							exec("ALTER TABLE platform.organizations RENAME TO organizations_unavailable")
							t.Cleanup(func() { exec("ALTER TABLE platform.organizations_unavailable RENAME TO organizations") })
						case "authority query":
							exec("ALTER TABLE platform.organization_key_policy RENAME TO organization_key_policy_unavailable")
							t.Cleanup(func() {
								exec("ALTER TABLE platform.organization_key_policy_unavailable RENAME TO organization_key_policy")
							})
						case "refusal audit", "policy denied":
							exec("INSERT INTO platform.organization_key_policy(organization_id,personal_keys) VALUES($1,'approval') ON CONFLICT(organization_id) DO UPDATE SET personal_keys='approval'", orgID)
							t.Cleanup(func() { exec("DELETE FROM platform.organization_key_policy WHERE organization_id=$1", orgID) })
							if fault == "refusal audit" {
								f.Seams.SetTransport(func(org cloudentry.Organization) (http.RoundTripper, error) {
									return entrytest.HandlerTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
										if r.URL.Path == "/internal/v1/keys/audit" {
											w.WriteHeader(http.StatusServiceUnavailable)
											return
										}
										f.Tenants[org.Endpoint].ServeHTTP(w, r)
									})}, nil
								})
							}
						case "organization missing":
							exec("UPDATE platform.organizations SET state='failed' WHERE id=$1", orgID)
							t.Cleanup(func() { exec("UPDATE platform.organizations SET state='ready' WHERE id=$1", orgID) })
						case "revoked":
							exec("UPDATE platform.oauth_grants SET revoked_at=now() WHERE id=$1", grant)
						case "missing":
							form.Set("code", "missing_code")
							form.Set("refresh_token", "missing_refresh")
							token.AccessToken = oauth.AccessPrefix + "missing_access"
						}
						want := http.StatusBadRequest
						if endpoint == "bearer" {
							want = http.StatusUnauthorized
						}
						if fault == "unknown client" || fault == "bad secret" {
							want = http.StatusUnauthorized
						}
						if browserEndpoint {
							want = http.StatusForbidden
							if endpoint == "authorize" {
								want = http.StatusBadRequest
							}
							if endpoint == "consent" || endpoint == "grants" {
								want = http.StatusUnauthorized
							}
							if endpoint == "consent" && fault == "missing session" {
								want = http.StatusSeeOther
							}
						}
						if outage {
							want = http.StatusServiceUnavailable
						}
						if browserEndpoint {
							response := owner.Do(method, path, browserForm, nil)
							if response.StatusCode != want || outage && response.Header.Get("WWW-Authenticate") != "" || outage && response.Header.Get("Location") != "" {
								t.Fatalf("browser status=%d want=%d challenge=%q redirect=%q body=%s", response.StatusCode, want, response.Header.Get("WWW-Authenticate"), response.Header.Get("Location"), response.Body)
							}
							if (endpoint == "consent" || endpoint == "approve") && want >= http.StatusBadRequest {
								title := "This approval could not be completed"
								if outage {
									title = "Please try again shortly"
								}
								if !strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") || !strings.Contains(response.Body, title) {
									t.Fatalf("consent refusal content type=%q body=%s", response.Header.Get("Content-Type"), response.Body)
								}
							} else if outage && response.Body != "{\"error\":\"server_error\"}\n" {
								t.Fatalf("outage body=%s", response.Body)
							}
						} else if endpoint == "bearer" {
							response := owner.Do(http.MethodPost, "/mcp", nil, map[string]string{"Authorization": "Bearer " + token.AccessToken})
							if response.StatusCode != want || outage && response.Header.Get("WWW-Authenticate") != "" || !outage && response.Header.Get("WWW-Authenticate") == "" {
								t.Fatalf("bearer status=%d want=%d challenge=%q body=%s", response.StatusCode, want, response.Header.Get("WWW-Authenticate"), response.Body)
							}
						} else {
							response := owner.Do(http.MethodPost, "/oauth/token", form, nil)
							code := "invalid_grant"
							if fault == "unknown client" || fault == "bad secret" {
								code = "invalid_client"
							}
							if outage {
								code = "server_error"
							}
							var body struct {
								Error string `json:"error"`
							}
							if err := json.Unmarshal([]byte(response.Body), &body); err != nil || response.StatusCode != want || body.Error != code || outage && response.Header.Get("WWW-Authenticate") != "" || code == "invalid_client" && response.Header.Get("WWW-Authenticate") == "" {
								t.Fatalf("token status=%d want=%d error=%q want=%q body=%s", response.StatusCode, want, body.Error, code, response.Body)
							}
							if outage {
								var consumed bool
								if err := admin.QueryRowContext(t.Context(), "SELECT consumed_at IS NOT NULL FROM platform.oauth_requests WHERE grant_id=$1", grant).Scan(&consumed); err != nil || endpoint == "authorization_code" && consumed {
									t.Fatalf("failed exchange consumed code: consumed=%v err=%v", consumed, err)
								}
								if endpoint == "refresh_token" {
									var retained int
									if err := admin.QueryRowContext(t.Context(), "SELECT count(*) FROM platform.oauth_refresh_tokens WHERE token_hash=$1", apikey.HashToken(token.RefreshToken)).Scan(&retained); err != nil || retained != 1 {
										t.Fatalf("failed exchange consumed refresh token: retained=%d err=%v", retained, err)
									}
								}
							}
						}
					})
				}
			})
		}
	}
}

func TestOAuthAnonymousRequestsDoNotPersist(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t)
	b := harness.NewBrowser(t, f.Service.Handler())
	for _, name := range []string{"First assistant", "Second assistant"} {
		client := harness.RegisterOAuth(t, b, name, "none")
		for range 3 {
			response := b.Do(http.MethodGet, "/oauth/authorize?"+harness.OAuthQuery(client).Encode(), nil, nil)
			if response.StatusCode != http.StatusSeeOther {
				t.Fatalf("authorize=%+v", response)
			}
		}
	}
	for _, test := range []struct{ name, body string }{
		{"sealed client ID", `{"redirect_uris":["https://assistant.example.test/` + strings.Repeat("x", 1900) + `"]}`},
		{"client name", `{"client_name":"` + strings.Repeat("x", 129) + `","redirect_uris":["https://assistant.example.test/callback"]}`},
		{"redirect count", `{"redirect_uris":[` + strings.Repeat(`"https://assistant.example.test/callback",`, 20) + `"https://assistant.example.test/callback"]}`},
		{"request body", `{"redirect_uris":["https://assistant.example.test/callback"],"extra":"` + strings.Repeat("x", 64<<10) + `"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			refused := harness.Request(t, b, http.MethodPost, "/oauth/register", strings.NewReader(test.body), map[string]string{"Content-Type": "application/json"})
			if refused.Code != http.StatusBadRequest {
				t.Fatalf("oversized registration=%d", refused.Code)
			}
		})
	}
	for _, table := range []string{"oauth_clients", "oauth_requests", "oauth_grants", "oauth_refresh_tokens"} {
		var count int
		if err := f.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM platform."+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Errorf("anonymous requests persisted %d rows in %s", count, table)
		}
	}
}

func TestOAuthAnonymousRequestThrottling(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, method, peer, forwarded string
		status                        int
	}{
		{"registration direct", http.MethodPost, "192.0.2.10:1234", "", http.StatusCreated},
		{"authorization direct", http.MethodGet, "192.0.2.10:1234", "", http.StatusSeeOther},
		{"registration proxy", http.MethodPost, "127.0.0.1:1234", "198.51.100.1, 192.0.2.10", http.StatusCreated},
		{"authorization proxy", http.MethodGet, "[::1]:1234", "198.51.100.1, 192.0.2.10", http.StatusSeeOther},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := entryfixture.New(t)
			now := f.Seams.Now()
			f.Seams.SetNow(func() time.Time { return now })
			client := harness.RegisterOAuth(t, harness.NewBrowser(t, f.Service.Handler()), "Example assistant", "none")
			request := func(method, peer, forwarded string) *httptest.ResponseRecorder {
				t.Helper()
				target := "/oauth/register"
				if method == http.MethodGet {
					target = "/oauth/authorize?" + harness.OAuthQuery(client).Encode()
				}
				r := httptest.NewRequest(method, harness.PublicURL+target, strings.NewReader(`{"redirect_uris":["https://assistant.example.test/callback"]}`))
				r.RemoteAddr = peer
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Forwarded-For", forwarded)
				r.Header.Set("X-Real-IP", "203.0.113.1")
				response := httptest.NewRecorder()
				f.Service.Handler().ServeHTTP(response, r)
				return response
			}
			for range 30 {
				if response := request(test.method, test.peer, test.forwarded); response.Code != test.status {
					t.Fatalf("burst request=%d %s", response.Code, response.Body.String())
				}
			}
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				for _, spoof := range []string{"203.0.113.2", "203.0.113.3"} {
					forwarded := spoof
					if test.forwarded != "" {
						forwarded += ", 192.0.2.10"
					}
					response := request(method, test.peer, forwarded)
					var problem struct {
						Error string `json:"error"`
					}
					if response.Code != http.StatusTooManyRequests || json.Unmarshal(response.Body.Bytes(), &problem) != nil || problem.Error != "rate_limited" || response.Header().Get("Retry-After") != "60" || response.Header().Get("X-RateLimit-Limit") != "120" || response.Header().Get("X-RateLimit-Remaining") != "0" {
						t.Fatalf("throttled request=%d %s headers=%v", response.Code, response.Body.String(), response.Header())
					}
				}
			}
			peer, forwarded := "192.0.2.2:4321", ""
			if test.forwarded != "" {
				peer, forwarded = test.peer, "192.0.2.2"
			}
			if response := request(test.method, peer, forwarded); response.Code != test.status {
				t.Fatalf("other caller=%d %s", response.Code, response.Body.String())
			}
			for path, status := range map[string]int{"/.well-known/oauth-authorization-server": http.StatusOK, "/mcp": http.StatusUnauthorized} {
				r := httptest.NewRequest(http.MethodGet, harness.PublicURL+path, nil)
				r.RemoteAddr = test.peer
				r.Header.Set("X-Forwarded-For", test.forwarded)
				response := httptest.NewRecorder()
				f.Service.Handler().ServeHTTP(response, r)
				if response.Code != status {
					t.Fatalf("unthrottled endpoint %s=%d", path, response.Code)
				}
			}
			now = now.Add(time.Minute)
			if response := request(test.method, test.peer, test.forwarded); response.Code != test.status {
				t.Fatalf("refilled quota=%d %s", response.Code, response.Body.String())
			}
			for _, table := range []string{"oauth_clients", "oauth_requests", "oauth_grants", "oauth_refresh_tokens"} {
				var count int
				if err := f.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM platform."+table).Scan(&count); err != nil || count != 0 {
					t.Fatalf("anonymous requests in %s=%d err=%v", table, count, err)
				}
			}
		})
	}
}

func TestOAuthDiscoveryAndRegistration(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t)
	b := harness.NewBrowser(t, f.Service.Handler())
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		p := b.Do(http.MethodGet, path, nil, nil)
		var metadata struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
		}
		if p.StatusCode != 200 || json.Unmarshal([]byte(p.Body), &metadata) != nil || metadata.Resource != harness.PublicURL+"/mcp" || !reflect.DeepEqual(metadata.Servers, []string{harness.PublicURL}) {
			t.Fatalf("resource metadata=%+v", p)
		}
	}
	server := b.Do(http.MethodGet, "/.well-known/oauth-authorization-server", nil, nil)
	var metadata map[string]json.RawMessage
	if server.StatusCode != 200 || json.Unmarshal([]byte(server.Body), &metadata) != nil {
		t.Fatalf("metadata=%+v", server)
	}
	for key, value := range map[string]string{"issuer": harness.PublicURL, "authorization_endpoint": harness.PublicURL + "/oauth/authorize", "token_endpoint": harness.PublicURL + "/oauth/token", "registration_endpoint": harness.PublicURL + "/oauth/register"} {
		var actual string
		if json.Unmarshal(metadata[key], &actual) != nil || actual != value {
			t.Fatalf("metadata %s=%s", key, metadata[key])
		}
	}
	if string(metadata["code_challenge_methods_supported"]) != `["S256"]` {
		t.Fatal("PKCE discovery missing")
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		p := b.Do(method, "/mcp", nil, nil)
		if p.StatusCode != 401 || p.Header.Get("WWW-Authenticate") != `Bearer resource_metadata="`+harness.PublicURL+`/.well-known/oauth-protected-resource", scope="detent:mcp"` {
			t.Fatalf("challenge=%+v", p)
		}
	}
	for _, method := range []string{"none", "client_secret_post", "client_secret_basic"} {
		client := harness.RegisterOAuth(t, b, "Assistant "+method, method)
		if (client.Secret == "") != (method == "none") {
			t.Fatal("unexpected client secret")
		}
		if (client.SecretExpiresAt == nil) != (method == "none") || client.SecretExpiresAt != nil && *client.SecretExpiresAt != 0 {
			t.Fatalf("unexpected client secret expiry: %+v", client.SecretExpiresAt)
		}
	}
	for _, uri := range []string{"http://assistant.example.test/callback", "https://assistant.example.test/callback#fragment", "https://user:pass@assistant.example.test/callback", "javascript:alert(1)"} {
		raw, _ := json.Marshal(oauth.Client{RedirectURIs: []string{uri}})
		response := harness.Request(t, b, http.MethodPost, "/oauth/register", bytes.NewReader(raw), map[string]string{"Content-Type": "application/json"})
		if response.Code != 400 {
			t.Fatalf("redirect accepted: %s", uri)
		}
	}
}

func TestOAuthCodeExchangeAndRotation(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"postgres"} {
		t.Run(backend, func(t *testing.T) { testOAuthCodeExchangeAndRotation(t, entryfixture.PostgresConfig(t)) })
	}
}

func testOAuthCodeExchangeAndRotation(t *testing.T, configureStorage func(*cloudentry.Config)) {
	f := entryfixture.New(t, configureStorage)
	owner := harness.NewBrowser(t, f.Service.Handler())
	owner.Login("/organizations", "user_alice:")
	client := harness.RegisterOAuth(t, owner, "ChatGPT", "none")
	other := harness.RegisterOAuth(t, owner, "Claude", "client_secret_post")
	for _, test := range []struct{ name, key, value string }{
		{"bad verifier", "code_verifier", strings.Repeat("x", 43)}, {"missing verifier", "code_verifier", ""}, {"wrong redirect", "redirect_uri", "https://other.example.test/callback"}, {"wrong resource", "resource", "https://other.example.test/mcp"}, {"wrong client", "client_id", other.ID},
	} {
		t.Run(test.name, func(t *testing.T) {
			form := harness.ApproveOAuth(t, owner, client, "org_alpha")
			valid := form.Encode()
			form.Set(test.key, test.value)
			refused := owner.Do(http.MethodPost, "/oauth/token", form, nil)
			if refused.StatusCode < 400 {
				t.Fatal("invalid exchange succeeded")
			}
			form, err := url.ParseQuery(valid)
			if err != nil {
				t.Fatal(err)
			}
			harness.ExchangeOAuth(t, owner, form)
		})
	}
	for _, c := range []oauth.Client{client, other} {
		form := harness.ApproveOAuth(t, owner, c, "org_beta")
		var stored string
		if err := f.DB.QueryRowContext(t.Context(), "SELECT secret_hash FROM platform.oauth_clients WHERE id=$1", c.ID).Scan(&stored); err != nil || stored == c.Secret {
			t.Fatal("consented client secret not hashed")
		}
		token := harness.ExchangeOAuth(t, owner, form)
		if response := owner.Do(http.MethodPost, "/oauth/token", form, nil); response.StatusCode != 400 {
			t.Fatal("code replay succeeded")
		}
		key, err := f.Service.ActiveMCPKey(t.Context(), apikey.HashToken(token.AccessToken))
		if err != nil || key.Owner != "user_alice" || key.Organizations[0].OrganizationID != "org_beta" {
			t.Fatalf("actor=%+v err=%v", key, err)
		}
		if _, err := f.DB.ExecContext(t.Context(), "UPDATE platform.oauth_grants SET access_expires_at='2000-01-01T00:00:00Z' WHERE id=$1", key.ID); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/mcp", "/organizations/org_beta/mcp"} {
			p := owner.Do(http.MethodPost, path, nil, map[string]string{"Authorization": "Bearer " + token.AccessToken})
			if p.StatusCode != 401 || p.Header.Get("WWW-Authenticate") == "" {
				t.Fatalf("expired %s=%d", path, p.StatusCode)
			}
		}
		refresh := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}}
		restoreToken := f.Seams.GenerateTokenFunc()
		if _, err := f.DB.ExecContext(t.Context(), `INSERT INTO platform.oauth_grants(id,client_id,owner_subject,owner_email,organization_id,permission,resource,created_at,access_hash) VALUES('example_collision',$1,'user_alice','alice@example.test','org_beta','read',$2,$3,$4)`, c.ID, harness.PublicURL+"/mcp", f.Seams.Now(), apikey.HashToken(oauth.AccessPrefix+"example_collision")); err != nil {
			t.Fatal(err)
		}
		f.Seams.SetGenerateToken(func() (string, error) { return "example_collision", nil })
		if response := owner.Do(http.MethodPost, "/oauth/token", refresh, nil); response.StatusCode < 400 {
			t.Fatal("rotation succeeded without retaining spent token")
		}
		if err := f.DB.QueryRowContext(t.Context(), "SELECT token_hash FROM platform.oauth_refresh_tokens WHERE grant_id=$1", key.ID).Scan(&stored); err != nil || stored != apikey.HashToken(token.RefreshToken) {
			t.Fatalf("failed rotation changed current token: %v", err)
		}
		f.Seams.SetGenerateToken(restoreToken)
		if _, err := f.DB.ExecContext(t.Context(), "DELETE FROM platform.oauth_grants WHERE id='example_collision' AND organization_id='org_beta'"); err != nil {
			t.Fatal(err)
		}
		rotated := harness.ExchangeOAuth(t, owner, refresh)
		if token.RefreshToken == rotated.RefreshToken || token.AccessToken == rotated.AccessToken {
			t.Fatal("tokens did not rotate")
		}
		if _, err := f.Service.ActiveMCPKey(t.Context(), apikey.HashToken(rotated.AccessToken)); err != nil {
			t.Fatal(err)
		}
		rotating := url.Values{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {"refresh_token"}, "resource": {harness.PublicURL + "/mcp"}}
		for range 32 {
			rotating.Set("refresh_token", rotated.RefreshToken)
			rotated = harness.ExchangeOAuth(t, owner, rotating)
		}
		var retained int
		if err := f.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM platform.oauth_refresh_tokens WHERE grant_id=$1", key.ID).Scan(&retained); err != nil || retained != 1 {
			t.Fatalf("refresh history retained=%d want=1 err=%v", retained, err)
		}
		foreign := client
		if c.ID == client.ID {
			foreign = other
		}
		for _, invalid := range []url.Values{
			{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {"A" + rotated.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}},
			{"client_id": {foreign.ID}, "client_secret": {foreign.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {rotated.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}},
			{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {rotated.RefreshToken}, "resource": {"https://other.example.test/mcp"}},
			{"client_id": {foreign.ID}, "client_secret": {foreign.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}},
			{"client_id": {c.ID}, "client_secret": {c.Secret}, "grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken}, "resource": {"https://other.example.test/mcp"}},
		} {
			if response := owner.Do(http.MethodPost, "/oauth/token", invalid, nil); response.StatusCode != http.StatusBadRequest {
				t.Fatalf("invalid refresh=%+v", response)
			}
			if _, err := f.Service.ActiveMCPKey(t.Context(), apikey.HashToken(rotated.AccessToken)); err != nil {
				t.Fatalf("invalid refresh revoked grant: %v", err)
			}
		}
		if replay := owner.Do(http.MethodPost, "/oauth/token", refresh, nil); replay.StatusCode != 400 {
			t.Fatal("refresh replay succeeded")
		}
		if _, err := f.Service.ActiveMCPKey(t.Context(), apikey.HashToken(rotated.AccessToken)); err == nil {
			t.Fatal("refresh replay did not revoke current access token")
		}
		rotating.Set("refresh_token", rotated.RefreshToken)
		if response := owner.Do(http.MethodPost, "/oauth/token", rotating, nil); response.StatusCode != http.StatusBadRequest {
			t.Fatal("refresh replay did not revoke current refresh token")
		}
	}
	basic := harness.RegisterOAuth(t, owner, "Basic assistant", "client_secret_basic")
	form := harness.ApproveOAuth(t, owner, basic, "org_alpha")
	form.Del("client_secret")
	for _, test := range []struct {
		secret string
		status int
	}{{"wrong", 401}, {basic.Secret, 200}} {
		header := map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(basic.ID+":"+test.secret))}
		p := owner.Do(http.MethodPost, "/oauth/token", form, header)
		if p.StatusCode != test.status {
			t.Fatalf("basic authentication=%d expected=%d", p.StatusCode, test.status)
		}
	}

}

func TestOAuthConsentBinding(t *testing.T) {
	t.Parallel()
	const retryInstructions = "It expired, was already used, or a newer sign-in replaced it. Start the connection again from where you began."
	f := entryfixture.New(t)
	b := harness.NewBrowser(t, f.Service.Handler())
	const redirect = "https://assistant.example.test/callback?runner_name=Example+assistant&runner_name=secondary"
	registration := harness.Request(t, b, http.MethodPost, "/oauth/register",
		strings.NewReader(`{"client_name":"Assistant","redirect_uris":["`+redirect+`"]}`), map[string]string{"Content-Type": "application/json"})
	var client oauth.Client
	if registration.Code != http.StatusCreated || json.Unmarshal(registration.Body.Bytes(), &client) != nil {
		t.Fatalf("register = %d %s", registration.Code, registration.Body.String())
	}
	assertRedirectQuery := func(location string) {
		t.Helper()
		callback, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		if names := callback.Query()["runner_name"]; !slices.Equal(names, []string{"Example assistant", "secondary"}) {
			t.Errorf("callback runner_name = %q, want both registered values", names)
		}
	}
	q := harness.OAuthQuery(client)
	for _, test := range []struct{ key, value string }{{"client_id", client.ID + "x"}, {"redirect_uri", "https://attacker.example.test/callback"}, {"code_challenge_method", "plain"}, {"code_challenge", "invalid"}, {"resource", "https://other.example.test/mcp"}, {"response_type", "token"}, {"scope", "admin"}} {
		t.Run(test.key, func(t *testing.T) {
			values, _ := url.ParseQuery(q.Encode())
			values.Set(test.key, test.value)
			if p := b.Do(http.MethodGet, "/oauth/authorize?"+values.Encode(), nil, nil); p.StatusCode != 400 || p.Header.Get("Location") != "" {
				t.Fatalf("invalid authorize=%+v", p)
			}
		})
	}
	for _, scenario := range []string{"tampered cookie", "expired request", "oversized cookie", "wrong request", "replaced request"} {
		t.Run(scenario, func(t *testing.T) {
			browser := harness.NewBrowser(t, f.Service.Handler())
			start := browser.Do(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil, nil)
			path := start.Header.Get("Location")
			base, err := url.Parse(browser.Origin)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "tampered cookie", "oversized cookie":
				for _, cookie := range browser.Jar.Cookies(base) {
					if cookie.Name != origin.New(origin.Deps{PublicURL: harness.PublicURL}).CookieName("oauth") {
						continue
					}
					cookie.Value += "x"
					if scenario == "oversized cookie" {
						cookie.Value = strings.Repeat("x", 3801)
					}
					browser.Jar.SetCookies(base, []*http.Cookie{cookie})
				}
			case "expired request":
				now := f.Seams.NowFunc()
				f.Seams.SetNow(func() time.Time { return now().Add(11 * time.Minute) })
				defer func() { f.Seams.SetNow(now) }()
			case "wrong request":
				path += "x"
			case "replaced request":
				browser.Do(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil, nil)
			}
			response := browser.Do(http.MethodGet, path, nil, nil)
			if response.StatusCode != http.StatusBadRequest || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") || !strings.Contains(response.Body, "This approval link is no longer valid") || !strings.Contains(response.Body, retryInstructions) || strings.Contains(response.Body, "Sign in</a>") {
				t.Errorf("invalid pending request=%+v", response)
			}
		})
	}
	start := b.Do(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil, nil)
	path := start.Header.Get("Location")
	foreign := harness.NewBrowser(t, f.Service.Handler())
	foreign.Login("/organizations", "user_bob:")
	if p := foreign.Do(http.MethodGet, path, nil, nil); p.StatusCode != 400 {
		t.Fatal("consent accepted foreign browser")
	}
	login := b.Do(http.MethodGet, path, nil, nil)
	if login.StatusCode != 303 || !strings.HasPrefix(login.Header.Get("Location"), "/auth/oidc/start?") {
		t.Fatal("missing WorkOS redirect")
	}
	destination := b.Login(login.Header.Get("Location"), "user_alice:")
	if destination != path {
		t.Fatalf("login lost request: %s", destination)
	}
	consent := b.Do(http.MethodGet, path, nil, nil)
	if !strings.Contains(consent.Body, "Alpha") || !strings.Contains(consent.Body, "Beta") {
		t.Fatal("consent omitted an available workspace")
	}
	form := url.Values{"csrf": {harness.CSRF(t, consent.Body)}, "organization": {"org_alpha"}, "decision": {"allow"}}
	if p := b.Do(http.MethodPost, path, form, map[string]string{"Origin": "https://attacker.example.test"}); p.StatusCode != 403 {
		t.Fatal("cross-origin consent accepted")
	}
	bad := url.Values{"csrf": {"bad"}, "organization": {"org_alpha"}, "decision": {"allow"}}
	t.Run("CSRF refusal", func(t *testing.T) {
		response := b.Do(http.MethodPost, path, bad, nil)
		if response.StatusCode != http.StatusForbidden || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") || !strings.Contains(response.Body, "This approval could not be completed") {
			t.Errorf("CSRF refusal=%+v", response)
		}
	})
	form.Set("organization", "org_missing")
	if p := b.Do(http.MethodPost, path, form, nil); p.StatusCode != 403 {
		t.Fatal("foreign workspace accepted")
	}
	form.Set("decision", "deny")
	denied := b.Do(http.MethodPost, path, form, nil)
	target, err := url.Parse(denied.Header.Get("Location"))
	if err != nil || denied.StatusCode != 303 || target.Query().Get("error") != "access_denied" || target.Query().Get("state") != "original-state" || target.Query().Get("iss") != harness.PublicURL {
		t.Fatalf("deny=%+v", denied)
	}
	assertRedirectQuery(denied.Header.Get("Location"))
	start = b.Do(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil, nil)
	path = start.Header.Get("Location")
	consent = b.Do(http.MethodGet, path, nil, nil)
	form = url.Values{"csrf": {harness.CSRF(t, consent.Body)}, "organization": {"org_alpha"}, "decision": {"allow"}}
	t.Run("service unavailable", func(t *testing.T) {
		generate := f.Seams.GenerateTokenFunc()
		f.Seams.SetGenerateToken(func() (string, error) { return "", errors.New("example failure") })
		t.Cleanup(func() { f.Seams.SetGenerateToken(generate) })
		response := b.Do(http.MethodPost, path, form, nil)
		if response.StatusCode != http.StatusServiceUnavailable || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") || !strings.Contains(response.Body, "Please try again shortly") {
			t.Errorf("unavailable consent=%+v", response)
		}
	})
	if response := b.Do(http.MethodPost, path, form, nil); response.StatusCode != http.StatusSeeOther {
		t.Fatalf("consent=%+v", response)
	} else {
		assertRedirectQuery(response.Header.Get("Location"))
	}
	base, err := url.Parse(b.Origin)
	if err != nil {
		t.Fatal(err)
	}
	for _, replay := range []string{"after cookie cleared", "with original cookie"} {
		t.Run(replay, func(t *testing.T) {
			if replay == "with original cookie" {
				b.Jar.SetCookies(base, (&http.Response{Header: start.Header}).Cookies())
			}
			response := b.Do(http.MethodPost, path, form, nil)
			if response.StatusCode != http.StatusBadRequest || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") || !strings.Contains(response.Body, retryInstructions) {
				t.Errorf("consent replay=%+v", response)
			}
		})
	}
	var grants int
	if err := f.DB.QueryRowContext(t.Context(), "SELECT count(*) FROM platform.oauth_grants").Scan(&grants); err != nil || grants != 1 {
		t.Fatalf("consent replay left grants=%d err=%v", grants, err)
	}
}

func connectTestOAuth(t *testing.T, b *harness.Browser, endpoint, name, redirect string) (oauth.Client, oauth.TokenResponse) {
	t.Helper()
	origin, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	path := func(endpoint string) string {
		t.Helper()
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != origin.Scheme || u.Host != origin.Host {
			t.Fatalf("invalid discovered endpoint: %q", endpoint)
		}
		return u.RequestURI()
	}
	challenge := b.Do(http.MethodPost, path(endpoint), nil, nil)
	_, metadata, found := strings.Cut(challenge.Header.Get("WWW-Authenticate"), `resource_metadata="`)
	metadata, _, closed := strings.Cut(metadata, `"`)
	if challenge.StatusCode != http.StatusUnauthorized || !found || !closed {
		t.Fatalf("challenge=%+v", challenge)
	}
	var resource struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	response := b.Do(http.MethodGet, path(metadata), nil, nil)
	if response.StatusCode != http.StatusOK || json.Unmarshal([]byte(response.Body), &resource) != nil || resource.Resource != endpoint || len(resource.Servers) != 1 {
		t.Fatalf("resource metadata=%+v", response)
	}
	issuer, err := url.Parse(resource.Servers[0])
	if err != nil {
		t.Fatal(err)
	}
	issuer.Path = "/.well-known/oauth-authorization-server" + issuer.Path
	var server struct {
		Issuer        string `json:"issuer"`
		Authorization string `json:"authorization_endpoint"`
		Token         string `json:"token_endpoint"`
		Registration  string `json:"registration_endpoint"`
	}
	response = b.Do(http.MethodGet, path(issuer.String()), nil, nil)
	if response.StatusCode != http.StatusOK || json.Unmarshal([]byte(response.Body), &server) != nil || server.Issuer != resource.Servers[0] {
		t.Fatalf("server metadata=%+v", response)
	}
	raw, err := json.Marshal(oauth.Client{Name: name, RedirectURIs: []string{redirect}, AuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}})
	if err != nil {
		t.Fatal(err)
	}
	registered := harness.Request(t, b, http.MethodPost, path(server.Registration), bytes.NewReader(raw), map[string]string{"Content-Type": "application/json"})
	var client oauth.Client
	if registered.Code != http.StatusCreated || json.Unmarshal(registered.Body.Bytes(), &client) != nil || client.ID == "" {
		t.Fatalf("registration=%d %s", registered.Code, registered.Body.String())
	}
	query := harness.OAuthQuery(client)
	query.Set("resource", resource.Resource)
	started := b.Do(http.MethodGet, path(server.Authorization)+"?"+query.Encode(), nil, nil)
	if started.StatusCode != http.StatusSeeOther {
		t.Fatalf("authorization=%+v", started)
	}
	consentPath := started.Header.Get("Location")
	consent := b.Do(http.MethodGet, consentPath, nil, nil)
	if consent.StatusCode == http.StatusSeeOther {
		b.Login(consentPath, "user_alice:porg_alpha")
		consent = b.Do(http.MethodGet, consentPath, nil, nil)
	}
	if consent.StatusCode != http.StatusOK || !strings.Contains(consent.Body, name) {
		t.Fatalf("consent=%+v", consent)
	}
	approved := b.Do(http.MethodPost, consentPath, url.Values{"csrf": {harness.CSRF(t, consent.Body)}, "organization": {"org_alpha"}, "decision": {"allow"}}, nil)
	callback, err := url.Parse(approved.Header.Get("Location"))
	if approved.StatusCode != http.StatusSeeOther || err != nil || callback.Query().Get("state") != query.Get("state") || callback.Query().Get("iss") != server.Issuer || callback.Query().Get("code") == "" {
		t.Fatalf("callback=%+v", approved)
	}
	code := callback.Query().Get("code")
	callback.RawQuery = ""
	if callback.String() != redirect {
		t.Fatalf("callback destination=%s", callback)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ID}, "redirect_uri": {redirect}, "code": {code}, "code_verifier": {harness.OAuthVerifier}, "resource": {resource.Resource}}
	response = b.Do(http.MethodPost, path(server.Token), form, nil)
	var token oauth.TokenResponse
	if response.StatusCode != http.StatusOK || json.Unmarshal([]byte(response.Body), &token) != nil || token.AccessToken == "" || token.RefreshToken == "" {
		t.Fatalf("token=%+v", response)
	}
	return client, token
}

func TestOAuthReporterAuthorityAndRevocation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, redirect string }{
		{"ChatGPT", "https://chatgpt.com/connector_platform_oauth_redirect"},
		{"ChatGPT callback ID", "https://chatgpt.com/connector/oauth/example-callback"},
		{"Claude", "https://claude.ai/api/mcp/auth_callback"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := entryfixture.New(t)
			f.Provider.Member("user_alice", "porg_alpha", "reporter")
			transport, _ := harness.TenantTransport(t, f.Service.Handler())
			origin, err := url.Parse(harness.PublicURL)
			if err != nil {
				t.Fatal(err)
			}
			proxy := httputil.NewSingleHostReverseProxy(origin)
			proxy.Transport = transport
			owner := harness.NewBrowser(t, proxy)
			owner.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha")
			for _, statement := range []string{`INSERT INTO public.hosted_project_grants(organization_id,user_id,project_id,can_write,manage_runner,explicit) SELECT organization_id,'user_alice',id,true,false,true FROM public.projects WHERE organization_id='org_alpha' AND deleted_at IS NULL`, `INSERT INTO public.token_grants(organization_id,token_id,project_id) SELECT p.organization_id,m.principal_id,p.id FROM public.projects p JOIN public.hosted_members m ON m.organization_id=p.organization_id AND m.user_id='user_alice' WHERE p.organization_id='org_alpha' AND p.deleted_at IS NULL ON CONFLICT DO NOTHING`} {
				if _, err := f.Fixtures["org_alpha"].Database.ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			var personal struct {
				Token string `json:"token"`
			}
			harness.CreateAccessKey(t, owner, "selected", []harness.KeyOrganization{{OrganizationID: "org_alpha", ProjectContext: apikey.ProjectContext{Access: "all"}}}, "", &personal)
			connector := harness.NewBrowser(t, proxy)
			client, token := connectTestOAuth(t, connector, harness.PublicURL+"/mcp", test.name, test.redirect)
			anonymous := harness.NewBrowser(t, proxy)
			oauthCall := harness.MCPClient(t, anonymous, token.AccessToken, "2025-11-25", "/mcp")
			personalCall := harness.MCPClient(t, anonymous, personal.Token, "2025-11-25", "/mcp")
			oauthTools, failed := oauthCall("tools/list", nil)
			if failed {
				t.Fatalf("OAuth tools=%s", oauthTools)
			}
			personalTools, failed := personalCall("tools/list", nil)
			if failed || !bytes.Equal(oauthTools, personalTools) {
				t.Fatalf("reporter catalogs differ: OAuth=%s key=%s", oauthTools, personalTools)
			}
			var catalog struct {
				Tools []struct{ Name string } `json:"tools"`
			}
			if err := json.Unmarshal(oauthTools, &catalog); err != nil {
				t.Fatal(err)
			}
			var fileIssue string
			for _, tool := range catalog.Tools {
				if tool.Name == operatortool.FileIssue {
					fileIssue = tool.Name
				}
			}
			if fileIssue == "" {
				t.Fatal("reporter cannot discover issue filing")
			}
			project := harness.Project(t, owner, "org_alpha")
			args := map[string]any{"organization_id": "org_alpha", "project_id": project, "request_id": "oauth-report", "type": "bug", "title": "Example report", "description": "## Steps to reproduce\nOpen the example page.\n## Expected\nThe page loads.\n## Actual\nAn error appears.\n## Where\nExample page.\n## Environment\nExample browser.", "state": "Todo"}
			raw, failed := oauthCall(fileIssue, args)
			var envelope struct {
				Data struct {
					Actor struct {
						Kind        string `json:"kind"`
						PrincipalID string `json:"principal_id"`
						ViaKey      string `json:"via_key"`
					} `json:"actor"`
					State string `json:"state"`
				} `json:"data"`
			}
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			db := f.Fixtures["org_alpha"].Database
			var principal string
			if err := db.QueryRowContext(t.Context(), "SELECT principal_id FROM public.hosted_members WHERE organization_id='org_alpha' AND user_id=$1", "user_alice").Scan(&principal); err != nil {
				t.Fatal(err)
			}
			if failed || envelope.Data.Actor.Kind != "human" || envelope.Data.Actor.PrincipalID != principal || !strings.HasPrefix(envelope.Data.Actor.ViaKey, "oauth_grant_") || envelope.Data.State != "Triage" {
				t.Fatalf("file issue=%s failed=%v", raw, failed)
			}
			for _, call := range []func(string, any) (json.RawMessage, bool){oauthCall, personalCall} {
				if raw, failed := call("list_projects", map[string]any{"organization_id": "org_beta"}); !failed {
					t.Fatalf("foreign workspace=%s", raw)
				}
				if raw, failed := call(operatortool.MembershipList, map[string]any{"organization_id": "org_alpha"}); !failed || !strings.Contains(string(raw), "role_denied") {
					t.Fatalf("reporter administration=%s", raw)
				}
			}
			listed := owner.Do(http.MethodGet, "/api/cloud/account/oauth-grants", nil, nil)
			var grants struct {
				Grants []oauth.Grant `json:"grants"`
			}
			if listed.StatusCode != 200 || json.Unmarshal([]byte(listed.Body), &grants) != nil || len(grants.Grants) != 1 || grants.Grants[0].LastUsedAt == nil || grants.Grants[0].RevokedAt != nil || strings.Contains(listed.Body, token.AccessToken) || strings.Contains(listed.Body, token.RefreshToken) {
				t.Fatalf("grants=%+v", listed)
			}
			if _, err := time.Parse(time.RFC3339Nano, *grants.Grants[0].LastUsedAt); err != nil {
				t.Fatalf("decode grant last-use timestamp: %v", err)
			}
			foreign := harness.NewBrowser(t, proxy)
			foreign.Login("/organizations/org_beta/organization", "user_bob:porg_beta")
			beta := f.Fixtures["org_beta"].Database
			otherPrincipal := "hosted_" + apikey.HashToken("user_bob")[:32]
			if _, err := beta.ExecContext(t.Context(), `INSERT INTO public.api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at) SELECT organization_id,$1,$2,$3,'','operator',true,created_at,updated_at FROM public.hosted_members WHERE organization_id='org_beta' AND user_id=$4`, otherPrincipal, otherPrincipal, apikey.HashToken("user_bob_principal"), "user_alice"); err != nil {
				t.Fatal(err)
			}
			if _, err := beta.ExecContext(t.Context(), `INSERT INTO public.hosted_members(organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at) SELECT organization_id,$1,$2,$3,$4,true,$5,true,created_at,updated_at FROM public.hosted_members WHERE organization_id='org_beta' AND user_id=$6`, "user_bob", "bob@example.test", "om_user_bob_porg_beta", "member", otherPrincipal, "user_alice"); err != nil {
				t.Fatal(err)
			}
			foreignToken := harness.ExchangeOAuth(t, foreign, harness.ApproveOAuth(t, foreign, client, "org_beta"))
			foreignCall := harness.MCPClient(t, anonymous, foreignToken.AccessToken, "2025-11-25", "/mcp")
			if raw, failed := foreignCall(operatortool.OAuthGrantList, map[string]any{}); failed || !strings.Contains(string(raw), "org_beta") || strings.Contains(string(raw), grants.Grants[0].ID) {
				t.Fatalf("foreign MCP grants=%s", raw)
			}
			if p := foreign.Do(http.MethodDelete, "/api/cloud/account/oauth-grants/"+grants.Grants[0].ID, nil, nil); p.StatusCode < 400 {
				t.Fatal("foreign owner revoked grant")
			}
			if raw, failed := oauthCall(operatortool.OAuthGrantList, map[string]any{}); failed || !strings.Contains(string(raw), client.ID) {
				t.Fatalf("MCP grants=%s", raw)
			}
			if raw, failed := personalCall(operatortool.OAuthGrantRevoke, map[string]any{"grant_id": grants.Grants[0].ID}); failed {
				t.Fatalf("MCP revoke=%s", raw)
			}
			if raw, failed := oauthCall("tools/list", nil); !failed || !strings.Contains(string(raw), "invalid_token") {
				t.Fatalf("revoked session=%s", raw)
			}
			if response := anonymous.Do(http.MethodPost, "/mcp", nil, map[string]string{"Authorization": "Bearer " + token.AccessToken}); response.StatusCode != http.StatusUnauthorized {
				t.Fatalf("revoked HTTP request=%+v", response)
			}
			if raw, failed := foreignCall("tools/list", nil); failed {
				t.Fatalf("other owner's session revoked=%s", raw)
			}
			refresh := url.Values{"client_id": {client.ID}, "grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}}
			if p := owner.Do(http.MethodPost, "/oauth/token", refresh, nil); p.StatusCode != 400 {
				t.Fatal("revoked refresh accepted")
			}
		})
	}
}

func TestOAuthCurrentAuthority(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"membership removed", "project grant removed", "role downgraded", "policy blocked", "policy approval", "refresh expired", "expired consumed refresh", "browser revoke"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			organization, user := "org_alpha", "user_alice"
			if scenario == "project grant removed" {
				organization, user = "org_beta", "user_bob"
			}
			f := entryfixture.New(t)
			b := harness.NewBrowser(t, f.Service.Handler())
			b.Login("/organizations/"+organization+"/organization", user+":p"+organization)
			if user != "user_alice" {
				db := f.Fixtures[organization].Database
				principal := "hosted_" + apikey.HashToken(user)[:32]
				if _, err := db.ExecContext(t.Context(), `INSERT INTO public.api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at) SELECT organization_id,$1,$2,$3,'','operator',true,created_at,updated_at FROM public.hosted_members WHERE organization_id=$4 AND user_id='user_alice'`, principal, principal, apikey.HashToken(user+"_principal"), organization); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(t.Context(), `INSERT INTO public.hosted_members(organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at) SELECT organization_id,$1,$2,$3,'member',true,$4,true,created_at,updated_at FROM public.hosted_members WHERE organization_id=$5 AND user_id='user_alice'`, user, strings.TrimPrefix(user, "user_")+"@example.test", "om_"+user+"_p"+organization, principal, organization); err != nil {
					t.Fatal(err)
				}
				owner := harness.NewBrowser(t, f.Service.Handler())
				owner.Login("/organizations/"+organization+"/organization", "user_alice:p"+organization)
				_, bootstrap := owner.Get("/organizations/" + organization + "/app/bootstrap")
				granted := owner.Do(http.MethodPost, "/organizations/"+organization+"/organization/grants", url.Values{"user": {user}, "project": {harness.Project(t, owner, organization)}, "write": {"true"}, "csrf": {harness.CSRF(t, bootstrap)}}, nil)
				if granted.StatusCode != http.StatusSeeOther {
					t.Fatalf("member grant=%d %s", granted.StatusCode, granted.Body)
				}
			}
			client := harness.RegisterOAuth(t, b, "Assistant", "none")
			token := harness.ExchangeOAuth(t, b, harness.ApproveOAuth(t, b, client, organization))
			key, err := f.Service.ActiveMCPKey(t.Context(), apikey.HashToken(token.AccessToken))
			if err != nil {
				t.Fatal(err)
			}
			call := harness.MCPClient(t, harness.NewBrowser(t, f.Service.Handler()), token.AccessToken, "2025-11-25", "/mcp")
			project := harness.Project(t, b, organization)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := f.DB.ExecContext(t.Context(), query, args...); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "membership removed":
				f.Provider.Mu.Lock()
				delete(f.Provider.MembershipRecords, "om_user_alice_porg_alpha")
				f.Provider.Mu.Unlock()
			case "project grant removed":
				if raw, failed := call(operatortool.WorkList, map[string]any{"organization_id": organization, "project_id": project}); failed {
					t.Fatalf("granted member read=%s", raw)
				}
				db := f.Fixtures[organization].Database
				if _, err := db.ExecContext(t.Context(), "DELETE FROM public.hosted_project_grants WHERE organization_id=$1 AND user_id=$2 AND project_id=$3", organization, user, project); err != nil {
					t.Fatal(err)
				}
			case "role downgraded":
				f.Provider.Member("user_alice", "porg_alpha", "viewer")
			case "policy blocked":
				exec("INSERT INTO platform.organization_key_policy(organization_id,personal_keys) VALUES($1,$2)", "org_alpha", "blocked")
			case "policy approval":
				exec("INSERT INTO platform.organization_key_policy(organization_id,personal_keys) VALUES($1,$2)", "org_alpha", "approval")
			case "refresh expired":
				exec("UPDATE platform.oauth_refresh_tokens SET expires_at='2000-01-01T00:00:00Z' WHERE grant_id=$1", key.ID)
			case "expired consumed refresh":
				now := f.Seams.Now()
				f.Seams.SetNow(func() time.Time { return now.Add(29 * 24 * time.Hour) })
				refresh := url.Values{"client_id": {client.ID}, "grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}}
				rotated := harness.ExchangeOAuth(t, b, refresh)
				f.Seams.SetNow(func() time.Time { return now.Add(30 * 24 * time.Hour) })
				if response := b.Do(http.MethodPost, "/oauth/token", refresh, nil); response.StatusCode != http.StatusBadRequest {
					t.Fatalf("expired consumed refresh=%+v", response)
				}
				refresh.Set("refresh_token", rotated.RefreshToken)
				harness.ExchangeOAuth(t, b, refresh)
				return
			case "browser revoke":
				denied := b.Do(http.MethodDelete, "/api/cloud/account/oauth-grants/"+key.ID, nil, map[string]string{"Origin": "https://other.example.test"})
				if denied.StatusCode != 403 {
					t.Fatal("cross-origin revoke accepted")
				}
				revoked := b.Do(http.MethodDelete, "/api/cloud/account/oauth-grants/"+key.ID, nil, nil)
				if revoked.StatusCode != 204 {
					t.Fatalf("revoke=%+v", revoked)
				}
			}
			if scenario == "refresh expired" {
				refresh := url.Values{"client_id": {client.ID}, "grant_type": {"refresh_token"}, "refresh_token": {token.RefreshToken}, "resource": {harness.PublicURL + "/mcp"}}
				if p := b.Do(http.MethodPost, "/oauth/token", refresh, nil); p.StatusCode != 400 {
					t.Fatal("expired refresh accepted")
				}
				return
			}
			if scenario == "role downgraded" {
				args := map[string]any{"organization_id": "org_alpha", "project_id": project, "request_id": "downgraded", "title": "No write permission"}
				if raw, failed := call(operatortool.FileIssue, args); !failed {
					t.Fatalf("downgraded write=%s", raw)
				}
				return
			}
			if raw, failed := call(operatortool.WorkList, map[string]any{"organization_id": organization, "project_id": project}); !failed {
				t.Fatalf("authority removal=%s", raw)
			}
			if scenario == "membership removed" || scenario == "browser revoke" {
				p := b.Do(http.MethodPost, "/mcp", nil, map[string]string{"Authorization": "Bearer " + token.AccessToken})
				if p.StatusCode != 401 {
					t.Fatalf("inactive HTTP=%d", p.StatusCode)
				}
			}
		})
	}
}

func TestOAuthCLISecurityBoundary(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t, entryfixture.PostgresConfig(t, harness.PostgresDatabase(t)))
	<-f.Service.OAuthBackfillDone()
	b := harness.NewBrowser(t, f.Service.Handler())
	b.Login("/organizations", "user_alice:")

	registerClient := func(name, redirect, authMethod string) oauth.Client {
		t.Helper()
		raw, err := json.Marshal(oauth.Client{Name: name, RedirectURIs: []string{redirect}, AuthMethod: authMethod})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.Service.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("register status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out oauth.Client
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	remoteClient := registerClient("Remote phishing client", "https://evil.example.test/callback", "none")
	remoteAuth := url.Values{
		"client_id":             {remoteClient.ID},
		"redirect_uri":          {remoteClient.RedirectURIs[0]},
		"response_type":         {"code"},
		"state":                 {"state-remote"},
		"code_challenge":        {harness.OAuthChallenge},
		"code_challenge_method": {"S256"},
		"resource":              {harness.PublicURL + "/cli"},
		"scope":                 {oauth.ScopeCLI},
	}
	if resp := b.Do(http.MethodGet, "/oauth/authorize?"+remoteAuth.Encode(), nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-loopback /cli authorize status=%d body=%s, want 400", resp.StatusCode, resp.Body)
	}

	confidentialClient := registerClient("Confidential local client", "http://127.0.0.1:41234/callback", "client_secret_post")
	confAuth := url.Values{
		"client_id":             {confidentialClient.ID},
		"redirect_uri":          {confidentialClient.RedirectURIs[0]},
		"response_type":         {"code"},
		"state":                 {"state-conf"},
		"code_challenge":        {harness.OAuthChallenge},
		"code_challenge_method": {"S256"},
		"resource":              {harness.PublicURL + "/cli"},
		"scope":                 {oauth.ScopeCLI},
	}
	if resp := b.Do(http.MethodGet, "/oauth/authorize?"+confAuth.Encode(), nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("confidential /cli authorize status=%d body=%s, want 400", resp.StatusCode, resp.Body)
	}

	cliClient := registerClient("Detent CLI (build-box)", "http://127.0.0.1:41235/callback", "none")
	cliAuth := url.Values{
		"client_id":             {cliClient.ID},
		"redirect_uri":          {cliClient.RedirectURIs[0]},
		"response_type":         {"code"},
		"state":                 {"state-cli"},
		"code_challenge":        {harness.OAuthChallenge},
		"code_challenge_method": {"S256"},
		"resource":              {harness.PublicURL + "/cli"},
		"scope":                 {oauth.ScopeCLI},
	}
	authResp := b.Do(http.MethodGet, "/oauth/authorize?"+cliAuth.Encode(), nil, nil)
	if authResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("cli authorize status=%d body=%s", authResp.StatusCode, authResp.Body)
	}
	consentPath := authResp.Header.Get("Location")
	consent := b.Do(http.MethodGet, consentPath, nil, nil)
	if consent.StatusCode != http.StatusOK || !strings.Contains(consent.Body, "Connect local CLI") || strings.Contains(consent.Body, `name="runner_scope"`) {
		t.Fatalf("cli consent status=%d body=%s", consent.StatusCode, consent.Body)
	}
	if csp := consent.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action ") || !strings.Contains(csp, "http://127.0.0.1:41235") {
		t.Fatalf("cli consent CSP missing redirect origin: %q", csp)
	}
	approval := b.Do(http.MethodPost, consentPath, url.Values{
		"csrf":         {harness.CSRF(t, consent.Body)},
		"organization": {"org_alpha"},
		"decision":     {"allow"},
	}, nil)
	if approval.StatusCode != http.StatusSeeOther {
		t.Fatalf("cli approval status=%d body=%s", approval.StatusCode, approval.Body)
	}
	callback, err := url.Parse(approval.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	tokenResp := b.Do(http.MethodPost, "/oauth/token", url.Values{
		"client_id":     {cliClient.ID},
		"grant_type":    {"authorization_code"},
		"code":          {callback.Query().Get("code")},
		"redirect_uri":  {cliClient.RedirectURIs[0]},
		"code_verifier": {harness.OAuthVerifier},
		"resource":      {harness.PublicURL + "/cli"},
		"scope":         {oauth.ScopeCLI},
	}, nil)
	if tokenResp.StatusCode != http.StatusOK {
		t.Fatalf("cli token status=%d body=%s", tokenResp.StatusCode, tokenResp.Body)
	}
	var cliToken oauth.TokenResponse
	if err := json.Unmarshal([]byte(tokenResp.Body), &cliToken); err != nil {
		t.Fatal(err)
	}
	if cliToken.OrganizationID != "org_alpha" || cliToken.OrganizationURL != harness.PublicURL+"/organizations/org_alpha" || cliToken.Scope != oauth.ScopeCLI || cliToken.RunnerScope != "" {
		t.Fatalf("unexpected cli token metadata: %+v", cliToken)
	}

	anonymous := harness.NewBrowser(t, f.Service.Handler())
	if resp := anonymous.Do(http.MethodPost, "/mcp", nil, map[string]string{"Authorization": "Bearer " + cliToken.AccessToken}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/cli token accepted on /mcp: status=%d", resp.StatusCode)
	}
	if resp := anonymous.Do(http.MethodGet, "/organizations/org_alpha/api/v2/organizations/org_alpha/projects", nil, map[string]string{"Authorization": "Bearer " + cliToken.AccessToken}); resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		t.Fatalf("/cli token refused on organization API: status=%d body=%s", resp.StatusCode, resp.Body)
	}

	_, mcpToken := connectTestOAuth(t, b, harness.PublicURL+"/mcp", "MCP client", "http://127.0.0.1:41236/callback")
	if resp := anonymous.Do(http.MethodGet, "/organizations/org_alpha/api/v2/organizations/org_alpha/projects", nil, map[string]string{"Authorization": "Bearer " + mcpToken.AccessToken}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/mcp token accepted on organization API: status=%d body=%s", resp.StatusCode, resp.Body)
	}

	crossRefresh := url.Values{
		"client_id":     {cliClient.ID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {cliToken.RefreshToken},
		"resource":      {harness.PublicURL + "/mcp"},
	}
	if resp := b.Do(http.MethodPost, "/oauth/token", crossRefresh, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("refresh switched /cli to /mcp: status=%d body=%s", resp.StatusCode, resp.Body)
	}
}

func registerRunnerNameClient(t *testing.T, browser *harness.Browser, label, name string) oauth.Client {
	t.Helper()
	raw, err := json.Marshal(oauth.Client{
		Name: label, RunnerName: name,
		RedirectURIs: []string{"http://127.0.0.1:41237/callback"}, AuthMethod: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	response := harness.Request(t, browser, http.MethodPost, "/oauth/register", bytes.NewReader(raw), map[string]string{"Content-Type": "application/json"})
	var client oauth.Client
	if err := json.Unmarshal(response.Body.Bytes(), &client); err != nil || response.Code != http.StatusCreated {
		t.Fatalf("registration status=%d, err=%v, body=%s", response.Code, err, response.Body.String())
	}
	return client
}

func assertRunnerNameConsent(t *testing.T, page harness.Page, name string, editable bool) {
	t.Helper()
	nameHTML := "<dd>" + html.EscapeString(name) + "</dd>"
	if editable {
		nameHTML = `name="runner_name" type="text" value="` + html.EscapeString(name) + `"`
	}
	if page.StatusCode != http.StatusOK || !strings.Contains(page.Body, nameHTML) || !editable && strings.Contains(page.Body, `name="runner_name"`) {
		t.Errorf("consent status=%d, want name %q with editable=%t", page.StatusCode, name, editable)
	}
}

func assertRunnerConsentRetries(t *testing.T, f entryfixture.Fixture, b *harness.Browser, path string, page harness.Page, project string) {
	t.Helper()
	form := url.Values{"csrf": {harness.CSRF(t, page.Body)}, "organization": {"org_alpha"}, "decision": {"allow"}}
	form.Set("runner_scope", "projects")
	form.Set(oauth.RunnerIsolationTierParameter, "sandbox")
	form.Set("project", project)
	for _, invalid := range []string{" ", strings.Repeat("é", 101), "Build\thost"} {
		form.Set("runner_name", invalid)
		response := b.Do(http.MethodPost, path, form, nil)
		if response.StatusCode != http.StatusBadRequest || !strings.Contains(response.Body, "Enter a name") ||
			!strings.Contains(response.Body, `value="projects" checked`) || !strings.Contains(response.Body, `value="`+project+`" checked`) ||
			strings.Contains(response.Body, `value="organization" checked`) {
			t.Errorf("invalid name returned %d, want a name error with the selected scope and project", response.StatusCode)
		}
	}

	transport := f.Seams.TransportFunc()
	t.Run("project removed during name redisplay", func(t *testing.T) {
		reads := 0
		f.Seams.SetTransport(func(org cloudentry.Organization) (http.RoundTripper, error) {
			return entrytest.HandlerTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/internal/v1/keys/context" {
					reads++
					if reads == 2 {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"role":"owner","projects":[]}`))
						return
					}
				}
				f.Tenants[org.Endpoint].ServeHTTP(w, r)
			})}, nil
		})
		t.Cleanup(func() { f.Seams.SetTransport(transport) })
		assertRunnerScopeRechoice(t, b.Do(http.MethodPost, path, form, nil))
	})
	for _, test := range []struct {
		name, method, path string
		form               url.Values
		successfulReads    int
	}{
		{"invalid name redisplay", http.MethodPost, path, form, 1},
		{"invalid project redisplay", http.MethodGet, path + "?organization=org_alpha&error=projects", nil, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			reads := 0
			f.Seams.SetTransport(func(org cloudentry.Organization) (http.RoundTripper, error) {
				return entrytest.HandlerTransport{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/internal/v1/keys/context" {
						reads++
						if reads > test.successfulReads {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
					}
					f.Tenants[org.Endpoint].ServeHTTP(w, r)
				})}, nil
			})
			t.Cleanup(func() { f.Seams.SetTransport(transport) })
			response := b.Do(test.method, test.path, test.form, nil)
			if response.StatusCode != http.StatusServiceUnavailable || strings.Contains(response.Body, `name="runner_scope"`) ||
				!strings.Contains(response.Body, "Please try again shortly") || reads != test.successfulReads+1 {
				t.Errorf("project outage returned %d after %d project reads, want 503 and no approval form", response.StatusCode, reads)
			}
		})
	}
	form.Del("project")
	form.Del("runner_name")
	for _, scope := range []string{"organization", "projects"} {
		form.Set("runner_scope", scope)
		form.Set("project", "prj_removed")
		refused := b.Do(http.MethodPost, path, form, nil)
		assertRunnerScopeRechoice(t, refused)
		if strings.Contains(refused.Body, `value="prj_removed"`) {
			t.Errorf("removed project appeared in the %s retry form", scope)
		}
	}
	form.Del("project")
	form.Del("runner_scope")
	if response := b.Do(http.MethodPost, path+"?runner_scope=organization", form, nil); response.StatusCode != http.StatusBadRequest {
		t.Errorf("scope supplied only in query returned %d, want 400", response.StatusCode)
		return
	}
	for _, scopes := range [][]string{nil, {"everything"}, {"organization", "projects"}} {
		form["runner_scope"] = scopes
		response := b.Do(http.MethodPost, path, form, nil)
		if response.StatusCode != http.StatusBadRequest {
			t.Errorf("scope %v returned %d, want 400", scopes, response.StatusCode)
			return
		}
	}
}

func assertRunnerScopeRechoice(t *testing.T, page harness.Page) {
	t.Helper()
	if page.StatusCode != http.StatusBadRequest || !strings.Contains(page.Body, "Choose project access again") {
		t.Errorf("scope retry returned %d, want 400 with a message asking for a new choice", page.StatusCode)
	}
	for _, scope := range []string{"organization", "projects"} {
		_, attrs, found := strings.Cut(page.Body, `name="runner_scope" value="`+scope+`"`)
		attrs, _, _ = strings.Cut(attrs, ">")
		if !found || strings.Contains(attrs, " checked") || !strings.Contains(attrs, " required") {
			t.Errorf("scope %s: found=%t attributes=%q, want an unchecked required radio", scope, found, attrs)
		}
	}
}

func TestOAuthRunnerNameRegistrationBoundary(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t)
	<-f.Service.OAuthBackfillDone()
	name := strings.Repeat("&", 197) + `<>"`
	for _, flow := range []string{"loopback", "device"} {
		t.Run(flow, func(t *testing.T) {
			b := harness.NewBrowser(t, f.Service.Handler())
			b.Login("/organizations", "user_alice:")
			client := registerRunnerNameClient(t, b, "Detent CLI ("+name[:107]+")", name)
			query := harness.OAuthQuery(client)
			query.Set("resource", harness.PublicURL+"/cli")
			query.Set("scope", oauth.ScopeCLI)
			query.Set("runner_scope", "choose")
			query.Set("runner_name_edit", "true")
			var consent string
			tokenForm := url.Values{"client_id": {client.ID}, "resource": {harness.PublicURL + "/cli"}}
			switch flow {
			case "loopback":
				page := b.Do(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil, nil)
				if page.StatusCode != http.StatusSeeOther {
					t.Fatalf("authorize returned %d: %s", page.StatusCode, page.Body)
				}
				consent = page.Header.Get("Location")
			case "device":
				now := f.Seams.NowFunc()
				f.Seams.SetNow(func() time.Time { return now().Add(-oauth.DevicePollInterval) })
				page := b.Do(http.MethodPost, "/oauth/device_authorization", query, nil)
				f.Seams.SetNow(now)
				var device oauth.DeviceAuthorization
				if err := json.Unmarshal([]byte(page.Body), &device); err != nil || page.StatusCode != http.StatusOK {
					t.Fatalf("device authorization returned %d: %s", page.StatusCode, page.Body)
				}
				path := strings.TrimPrefix(device.VerificationURIComplete, harness.PublicURL)
				entry := b.Do(http.MethodGet, path, nil, nil)
				confirm := b.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {harness.CSRF(t, entry.Body)}, "user_code": {device.UserCode}}, nil)
				_, rest, _ := strings.Cut(confirm.Body, `action="/oauth/device/confirm/`)
				id, _, _ := strings.Cut(rest, `"`)
				if id == "" || !strings.Contains(confirm.Body, html.EscapeString(client.Name)) {
					t.Fatal("device confirmation did not display the registered computer")
				}
				approved := b.Do(http.MethodPost, "/oauth/device/confirm/"+id, url.Values{"csrf": {harness.CSRF(t, confirm.Body)}, "decision": {"confirm"}}, nil)
				if approved.StatusCode != http.StatusSeeOther {
					t.Fatalf("device confirmation returned %d", approved.StatusCode)
				}
				consent = approved.Header.Get("Location")
				tokenForm.Set("grant_type", oauth.DeviceGrantType)
				tokenForm.Set("device_code", device.DeviceCode)
			}
			page := b.Do(http.MethodGet, consent+"?organization=org_alpha", nil, nil)
			assertRunnerNameConsent(t, page, name, true)
			approved := b.Do(http.MethodPost, consent, url.Values{
				"csrf": {harness.CSRF(t, page.Body)}, "organization": {"org_alpha"}, "decision": {"allow"},
				"runner_scope": {"organization"}, "runner_name": {name},
			}, nil)
			if flow == "loopback" {
				callback, err := url.Parse(approved.Header.Get("Location"))
				if err != nil || approved.StatusCode != http.StatusSeeOther || callback.Query().Get("runner_name") != name || callback.Query().Get("code") == "" {
					t.Fatalf("loopback approval returned %d without a code and the full name", approved.StatusCode)
				}
				tokenForm.Set("grant_type", "authorization_code")
				tokenForm.Set("code", callback.Query().Get("code"))
				tokenForm.Set("redirect_uri", client.RedirectURIs[0])
				tokenForm.Set("code_verifier", harness.OAuthVerifier)
			} else if approved.StatusCode != http.StatusOK {
				t.Fatalf("device approval returned %d", approved.StatusCode)
			}
			response := b.Do(http.MethodPost, "/oauth/token", tokenForm, nil)
			var token oauth.TokenResponse
			if err := json.Unmarshal([]byte(response.Body), &token); err != nil || response.StatusCode != http.StatusOK || token.RunnerName != name {
				t.Errorf("token status=%d, issued runner name=%q, err=%v", response.StatusCode, token.RunnerName, err)
			}
		})
	}
}

func TestOAuthCLIRunnerScope(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t, entryfixture.PostgresConfig(t, harness.PostgresDatabase(t)))
	<-f.Service.OAuthBackfillDone()
	b := harness.NewBrowser(t, f.Service.Handler())
	b.Login("/organizations", "user_alice:")

	prefill := strings.Repeat("é", 100)
	client := registerRunnerNameClient(t, b, "Detent CLI (build-box)", prefill)
	begin := func(state string, editable bool, isolationTier, isolationNote string) string {
		t.Helper()
		query := harness.OAuthQuery(client)
		query.Set("state", state)
		query.Set("resource", harness.PublicURL+"/cli")
		query.Set("scope", oauth.ScopeCLI)
		query.Set("runner_scope", "choose")
		if editable {
			query.Set("runner_name_edit", "true")
		}
		if isolationTier != "" {
			query.Set(oauth.RunnerIsolationTierParameter, isolationTier)
		}
		if isolationNote != "" {
			query.Set(oauth.RunnerIsolationNoteParameter, isolationNote)
		}
		resp := b.Do(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil, nil)
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("authorize status=%d body=%s", resp.StatusCode, resp.Body)
		}
		return resp.Header.Get("Location")
	}
	projectIn := func(body string) string {
		t.Helper()
		_, rest, found := strings.Cut(body, `name="project" value="`)
		id, _, closed := strings.Cut(rest, `"`)
		if !found || !closed || id == "" {
			t.Fatalf("consent lists no project: %s", body)
		}
		return id
	}
	exchange := func(form url.Values) oauth.TokenResponse {
		t.Helper()
		form.Set("client_id", client.ID)
		form.Set("resource", harness.PublicURL+"/cli")
		resp := b.Do(http.MethodPost, "/oauth/token", form, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("token status=%d body=%s", resp.StatusCode, resp.Body)
		}
		var token oauth.TokenResponse
		if err := json.Unmarshal([]byte(resp.Body), &token); err != nil {
			t.Fatal(err)
		}
		return token
	}
	approve := func(consentPath string, form url.Values) oauth.TokenResponse {
		t.Helper()
		page := b.Do(http.MethodGet, consentPath+"?organization=org_alpha", nil, nil)
		form.Set("csrf", harness.CSRF(t, page.Body))
		form.Set("organization", "org_alpha")
		form.Set("decision", "allow")
		approval := b.Do(http.MethodPost, consentPath, form, nil)
		callback, err := url.Parse(approval.Header.Get("Location"))
		if err != nil || approval.StatusCode != http.StatusSeeOther || callback.Query().Get("code") == "" || callback.Query().Get("runner_scope") == "" {
			t.Fatalf("approval status=%d location=%q err=%v body=%s", approval.StatusCode, approval.Header.Get("Location"), err, approval.Body)
		}
		wantName := strings.TrimSpace(form.Get("runner_name"))
		if got := callback.Query().Get("runner_name"); got != wantName {
			t.Errorf("callback runner name = %q, want %q", got, wantName)
		}
		wantTier := form.Get(oauth.RunnerIsolationTierParameter)
		if got := callback.Query().Get(oauth.RunnerIsolationTierParameter); got != wantTier {
			t.Errorf("callback runner isolation tier = %q, want %q", got, wantTier)
		}
		token := exchange(url.Values{"grant_type": {"authorization_code"}, "code": {callback.Query().Get("code")}, "redirect_uri": {client.RedirectURIs[0]}, "code_verifier": {harness.OAuthVerifier}, "scope": {oauth.ScopeCLI}})
		if token.RunnerScope != callback.Query().Get("runner_scope") || token.RunnerName != wantName || token.RunnerIsolationTier != wantTier {
			t.Fatalf("callback scope=%q, token scope=%q name=%q tier=%q", callback.Query().Get("runner_scope"), token.RunnerScope, token.RunnerName, token.RunnerIsolationTier)
		}
		var name, tier string
		err = f.DB.QueryRowContext(t.Context(), `SELECT COALESCE(g.runner_name,''),g.runner_isolation_tier FROM platform.oauth_grants g
			JOIN platform.oauth_refresh_tokens a ON a.grant_id=g.id AND a.organization_id=g.organization_id
			WHERE a.token_hash=$1`, apikey.HashToken(token.RefreshToken)).Scan(&name, &tier)
		if err != nil || name != wantName || tier != wantTier {
			t.Errorf("stored runner name=%q tier=%q, want name=%q tier=%q, err=%v", name, tier, wantName, wantTier, err)
		}
		return token
	}

	for name, tc := range map[string]struct {
		query      url.Values
		wantStatus int
	}{
		"invalid isolation tier":    {url.Values{"runner_scope": {"choose"}, oauth.RunnerIsolationTierParameter: {"root"}}, http.StatusBadRequest},
		"duplicate isolation tier":  {url.Values{"runner_scope": {"choose"}, oauth.RunnerIsolationTierParameter: {"sandbox", "native-trusted"}}, http.StatusNotFound},
		"tier without runner scope": {url.Values{oauth.RunnerIsolationTierParameter: {"sandbox"}}, http.StatusBadRequest},
		"invalid isolation note":    {url.Values{"runner_scope": {"choose"}, oauth.RunnerIsolationNoteParameter: {"<script>"}}, http.StatusBadRequest},
		"note without runner scope": {url.Values{oauth.RunnerIsolationNoteParameter: {oauth.RunnerIsolationNoteAntigravity}}, http.StatusBadRequest},
	} {
		query := harness.OAuthQuery(client)
		query.Set("state", "state-bad-"+name)
		query.Set("resource", harness.PublicURL+"/cli")
		query.Set("scope", oauth.ScopeCLI)
		for k, vals := range tc.query {
			query[k] = vals
		}
		if resp := b.Do(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil, nil); resp.StatusCode != tc.wantStatus {
			t.Errorf("%s: status=%d body=%s, want %d", name, resp.StatusCode, resp.Body, tc.wantStatus)
		}
	}

	legacyPath := begin("state-legacy", false, "", "")
	legacy := b.Do(http.MethodGet, legacyPath+"?organization=org_alpha", nil, nil)
	assertRunnerNameConsent(t, legacy, "Detent CLI ("+prefill[:106]+")", false)
	if strings.Contains(legacy.Body, `name="runner_isolation_tier"`) {
		t.Errorf("legacy consent unexpectedly rendered runner_isolation_tier selector")
	}
	approve(legacyPath, url.Values{"runner_scope": {"organization"}})
	consentPath := begin("state-projects", true, "sandbox", oauth.RunnerIsolationNoteAntigravity)
	for _, test := range []struct {
		name string
		path string
		age  time.Duration
		want string
	}{
		{"expired CLI request", consentPath, 11 * time.Minute, "Run detent connect again for a fresh link."},
		{"unmatched CLI cookie", consentPath + "x", 0, "Start the connection again from where you began."},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := f.Seams.NowFunc()
			f.Seams.SetNow(func() time.Time { return now().Add(test.age) })
			t.Cleanup(func() { f.Seams.SetNow(now) })
			page := b.Do(http.MethodGet, test.path, nil, nil)
			if page.StatusCode != http.StatusBadRequest || !strings.Contains(page.Body, test.want) {
				t.Errorf("CLI consent status=%d, want recovery message %q", page.StatusCode, test.want)
			}
		})
	}
	workspaces := b.Do(http.MethodGet, consentPath, nil, nil)
	if workspaces.StatusCode != http.StatusOK || !strings.Contains(workspaces.Body, "?organization=org_alpha") || !strings.Contains(workspaces.Body, "?organization=org_beta") || strings.Contains(workspaces.Body, `name="runner_scope"`) {
		t.Fatalf("workspace step status=%d body=%s", workspaces.StatusCode, workspaces.Body)
	}
	alpha := b.Do(http.MethodGet, consentPath+"?organization=org_alpha", nil, nil)
	if !strings.Contains(alpha.Body, "Alpha secret project") || strings.Contains(alpha.Body, "Beta secret project") {
		t.Fatalf("alpha project step body=%s", alpha.Body)
	}
	alphaProject := projectIn(alpha.Body)
	betaProject := projectIn(b.Do(http.MethodGet, consentPath+"?organization=org_beta", nil, nil).Body)

	for name, choice := range map[string]url.Values{
		"no project":                   {"runner_scope": {"projects"}, "runner_isolation_tier": {"native-trusted"}},
		"another workspace's project":  {"runner_scope": {"projects"}, "project": {betaProject}, "runner_isolation_tier": {"native-trusted"}},
		"repeated project":             {"runner_scope": {"projects"}, "project": {alphaProject, alphaProject}, "runner_isolation_tier": {"native-trusted"}},
		"all projects with one ticked": {"runner_scope": {"organization"}, "project": {alphaProject}, "runner_isolation_tier": {"native-trusted"}},
	} {
		choice.Set("csrf", harness.CSRF(t, alpha.Body))
		choice.Set("organization", "org_alpha")
		choice.Set("decision", "allow")
		refused := b.Do(http.MethodPost, consentPath, choice, nil)
		assertRunnerScopeRechoice(t, refused)
		if !strings.Contains(refused.Body, `name="runner_isolation_tier" value="native-trusted" checked`) {
			t.Errorf("%s: consent error lost the selected isolation tier", name)
		}
		if slices.Contains(choice["project"], alphaProject) && !strings.Contains(refused.Body, `value="`+alphaProject+`" checked`) {
			t.Errorf("%s: consent error lost the selected project", name)
		}
	}
	t.Run("oversized project selection discarded", func(t *testing.T) {
		oversized := make([]string, 101)
		oversized[0] = alphaProject
		for i := 1; i < len(oversized); i++ {
			oversized[i] = fmt.Sprintf("prj_extra_%03d", i)
		}
		for _, scope := range []string{"projects", "organization"} {
			choice := url.Values{
				"csrf":                  {harness.CSRF(t, alpha.Body)},
				"organization":          {"org_alpha"},
				"decision":              {"allow"},
				"runner_scope":          {scope},
				"runner_isolation_tier": {"native-trusted"},
				"project":               oversized,
			}
			refused := b.Do(http.MethodPost, consentPath, choice, nil)
			assertRunnerScopeRechoice(t, refused)
			if !strings.Contains(refused.Body, `name="runner_isolation_tier" value="native-trusted" checked`) {
				t.Errorf("%s: consent error lost the selected isolation tier", scope)
			}
			if strings.Contains(refused.Body, `value="`+alphaProject+`" checked`) {
				t.Errorf("%s: oversized project selection was preserved instead of discarded", scope)
			}
		}
	})
	for name, badTier := range map[string][]string{
		"missing":   nil,
		"invalid":   {"root"},
		"duplicate": {"sandbox", "native-trusted"},
	} {
		badForm := url.Values{"csrf": {harness.CSRF(t, alpha.Body)}, "organization": {"org_alpha"}, "decision": {"allow"}, "runner_scope": {"projects"}, "project": {alphaProject}}
		if badTier != nil {
			badForm[oauth.RunnerIsolationTierParameter] = badTier
		}
		if refused := b.Do(http.MethodPost, consentPath, badForm, nil); refused.StatusCode != http.StatusBadRequest {
			t.Errorf("%s isolation tier: status=%d, want 400", name, refused.StatusCode)
		}
	}
	assertRunnerNameConsent(t, alpha, prefill, true)
	if !strings.Contains(alpha.Body, "Antigravity (agy) was detected on this computer and requires Full access (native-trusted).") ||
		!strings.Contains(alpha.Body, `name="runner_isolation_tier" value="sandbox" checked`) {
		t.Fatalf("alpha consent missing isolation note or default sandbox selection: %s", alpha.Body)
	}
	assertRunnerConsentRetries(t, f, b, consentPath, alpha, alphaProject)
	selected := approve(consentPath, url.Values{"runner_scope": {"projects"}, "project": {alphaProject}, "runner_name": {" Build host "}, "runner_isolation_tier": {"native-trusted"}})
	if selected.RunnerScope != "projects" || !slices.Equal(selected.RunnerProjectIDs, []string{alphaProject}) || selected.RunnerIsolationTier != "native-trusted" {
		t.Fatalf("selected token scope=%q projects=%v tier=%q, want only %s native-trusted", selected.RunnerScope, selected.RunnerProjectIDs, selected.RunnerIsolationTier, alphaProject)
	}
	refreshed := exchange(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {selected.RefreshToken}})
	if refreshed.RunnerScope != "projects" || !slices.Equal(refreshed.RunnerProjectIDs, []string{alphaProject}) || refreshed.RunnerIsolationTier != "native-trusted" {
		t.Fatalf("refreshed token scope=%q projects=%v tier=%q, want only %s native-trusted", refreshed.RunnerScope, refreshed.RunnerProjectIDs, refreshed.RunnerIsolationTier, alphaProject)
	}

	everything := approve(begin("state-organization", true, "sandbox", ""), url.Values{"runner_scope": {"organization"}, "runner_name": {"Test host"}, "runner_isolation_tier": {"sandbox"}})
	if everything.RunnerScope != "organization" || len(everything.RunnerProjectIDs) != 0 || everything.RunnerIsolationTier != "sandbox" {
		t.Fatalf("organization token scope=%q projects=%v tier=%q, want every project sandbox", everything.RunnerScope, everything.RunnerProjectIDs, everything.RunnerIsolationTier)
	}

	for _, test := range []struct {
		name     string
		token    string
		scope    string
		projects []string
		want     int
	}{
		{"organization sign-in enrolls the organization", everything.AccessToken, "organization", []string{}, http.StatusCreated},
		{"selected sign-in enrolls its approved project", refreshed.AccessToken, "projects", []string{alphaProject}, http.StatusCreated},
		{"selected sign-in cannot enroll the organization", refreshed.AccessToken, "organization", []string{}, http.StatusForbidden},
		{"selected sign-in cannot enroll another project", refreshed.AccessToken, "projects", []string{betaProject}, http.StatusForbidden},
	} {
		body, err := json.Marshal(map[string]any{"scope": test.scope, "project_ids": test.projects, "operations": []string{"read", "claim", "heartbeat"}, "ttl_seconds": 900})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, harness.PublicURL+"/organizations/org_alpha/api/v2/organizations/org_alpha/runner-enrollments", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+test.token)
		recorder := httptest.NewRecorder()
		f.Service.Handler().ServeHTTP(recorder, request)
		if recorder.Code != test.want {
			t.Fatalf("%s: status=%d body=%s, want %d", test.name, recorder.Code, recorder.Body.String(), test.want)
		}
	}

	const orgPath = "/organizations/org_alpha/api/v2/organizations/org_alpha"
	apiCall := func(method, path, bearer string, input any, status int, output any) {
		t.Helper()
		var body bytes.Buffer
		if input != nil {
			if err := json.NewEncoder(&body).Encode(input); err != nil {
				t.Fatal(err)
			}
		}
		request := httptest.NewRequest(method, harness.PublicURL+orgPath+path, &body)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+bearer)
		recorder := httptest.NewRecorder()
		f.Service.Handler().ServeHTTP(recorder, request)
		if recorder.Code != status {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, recorder.Code, status, recorder.Body.String())
		}
		if output != nil {
			if err := json.Unmarshal(recorder.Body.Bytes(), output); err != nil {
				t.Fatal(err)
			}
		}
	}
	var enrollment runnerauth.Enrollment
	apiCall(http.MethodPost, "/runner-enrollments", everything.AccessToken,
		runnerauth.EnrollmentRequest{Scope: "organization", Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, TTLSeconds: 900}, http.StatusCreated, &enrollment)
	binding := runnerauth.NewBinding()
	credential, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	apiCall(http.MethodPost, "/runner-enrollments/redeem", enrollment.Token,
		runnerauth.Redemption{Binding: binding, Credential: credential, Hostname: "example-computer", DisplayName: "Build host", Capacity: 2, Version: "example", OS: "linux", Architecture: "amd64", IsolationTier: "sandbox"}, http.StatusCreated, nil)
	path := "/runners/" + binding.RunnerID + "/routing"
	var runner runnerauth.Runner
	apiCall(http.MethodGet, path, everything.AccessToken, nil, http.StatusOK, &runner)
	change := runnerauth.RoutingChange{Routing: runner.Routing, ExpectedRevision: runner.Revision}
	change.DisplayName = everything.RunnerName
	apiCall(http.MethodPut, path, everything.AccessToken, change, http.StatusOK, nil)
	apiCall(http.MethodGet, path, credential, nil, http.StatusOK, &runner)
	if runner.DisplayName != "Test host" || runner.Revision == change.ExpectedRevision || runner.Scope != "organization" || runner.CapacityLimit != 2 {
		t.Errorf("kept runner has name %q, revision %d, scope %q, and capacity %d", runner.DisplayName, runner.Revision, runner.Scope, runner.CapacityLimit)
	}
}
