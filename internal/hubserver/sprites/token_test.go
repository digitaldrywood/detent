package sprites

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

const spritesSecretSentinel = "detent-test/org-id/token-id/SPRITES-VALUE-SENTINEL"

type spritesTestTransport func(*http.Request) (*http.Response, error)

func (f spritesTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func spritesTestResponse(body string, status int) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
func TestSpritesTokenValidation(t *testing.T) {
	for _, test := range []struct {
		name, token, body string
		status            int
		transportError    bool
		valid             bool
	}{
		{name: "current response", body: `{"sprites":[{"organization":"detent-test"}]}`, status: 200, valid: true},
		{name: "legacy response", body: `{"sprites":[{"org_slug":"detent-test"}]}`, status: 200, valid: true},
		{name: "empty organization", body: `{"sprites":[]}`, status: 200, valid: true},
		{name: "invalid token", body: spritesSecretSentinel, status: 401},
		{name: "organization billing required", body: spritesSecretSentinel, status: 402},
		{name: "provider unavailable", body: spritesSecretSentinel, status: 503},
		{name: "provider error contains value", transportError: true},
		{name: "bad response contains value", body: spritesSecretSentinel, status: 200},
		{name: "missing sprites", body: `{}`, status: 200},
		{name: "missing organization", body: `{"sprites":[{}]}`, status: 200},
		{name: "different organization", body: `{"sprites":[{"organization":"other"}]}`, status: 200},
		{name: "conflicting fields", body: `{"sprites":[{"org_slug":"other","organization":"detent-test"}]}`, status: 200},
		{name: "trailing json", body: `{"sprites":[]} {}`, status: 200},
		{name: "header injection", token: "detent-test/org/id/value\nInjected: value", status: 200},
		{name: "invalid format", token: "SPRITES-VALUE-SENTINEL", status: 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			token := test.token
			if token == "" {
				token = spritesSecretSentinel
			}
			client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodGet || request.URL.String() != "https://api.sprites.dev/v1/sprites" || request.Header.Get("Authorization") != "Bearer "+token {
					t.Fatal("incorrect validation request")
				}
				if test.transportError {
					return nil, errors.New(spritesSecretSentinel)
				}
				return spritesTestResponse(test.body, test.status), nil
			})}
			slug, err := ValidateToken(t.Context(), client, []byte(token))
			if (err == nil) != test.valid {
				t.Fatalf("valid=%t error=%v", test.valid, err)
			}
			if test.valid && slug != "detent-test" {
				t.Fatal("incorrect organization binding")
			}
			if err != nil && (strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "SPRITES-VALUE-SENTINEL")) {
				t.Fatal("error exposes token")
			}
		})
	}
	t.Run("redirect refused", func(t *testing.T) {
		calls := 0
		client := &http.Client{Transport: spritesTestTransport(func(*http.Request) (*http.Response, error) {
			calls++
			r := spritesTestResponse("", 302)
			r.Header.Set("Location", "https://api.sprites.dev/leak")
			return r, nil
		})}
		if _, err := ValidateToken(t.Context(), client, []byte(spritesSecretSentinel)); err == nil || calls != 1 {
			t.Fatal("validation followed a redirect")
		}
	})
}

func TestResolveFlyOrganizationToken(t *testing.T) {
	t.Parallel()
	const mintedSentinel = "example-org/org-id/tok-id/MINTED-SECRET"
	const rawMacaroon = "fm2_EXAMPLE-MACAROON-SENTINEL"

	for _, tt := range []struct {
		name        string
		input       string
		orgsBody    string
		mintCode    int
		mintBody    string
		listCode    int
		wantValid   bool
		wantRevoked bool
	}{
		{
			name:      "FlyV1 prefixed organization token",
			input:     "FlyV1 " + rawMacaroon,
			orgsBody:  `{"organizations":[{"slug":"example-org"}]}`,
			mintCode:  http.StatusCreated,
			mintBody:  `{"token":"` + mintedSentinel + `"}`,
			listCode:  http.StatusOK,
			wantValid: true,
		},
		{
			name:      "bare fm2 organization token",
			input:     rawMacaroon,
			orgsBody:  `{"organizations":[{"slug":"example-org"}]}`,
			mintCode:  http.StatusOK,
			mintBody:  `{"token":"` + mintedSentinel + `"}`,
			listCode:  http.StatusOK,
			wantValid: true,
		},
		{
			name:      "multi-org personal token rejected",
			input:     "FlyV1 " + rawMacaroon,
			orgsBody:  `{"organizations":[{"slug":"example-org"},{"slug":"other-org"}]}`,
			wantValid: false,
		},
		{
			name:      "mint rejected with 402 billing",
			input:     "FlyV1 " + rawMacaroon,
			orgsBody:  `{"organizations":[{"slug":"example-org"}]}`,
			mintCode:  http.StatusPaymentRequired,
			mintBody:  `{"error":"billing required"}`,
			wantValid: false,
		},
		{
			name:        "verify failure revokes newly minted token",
			input:       "FlyV1 " + rawMacaroon,
			orgsBody:    `{"organizations":[{"slug":"example-org"}]}`,
			mintCode:    http.StatusCreated,
			mintBody:    `{"token":"` + mintedSentinel + `"}`,
			listCode:    http.StatusUnauthorized,
			wantValid:   false,
			wantRevoked: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			revoked := false
			client := &http.Client{Transport: spritesTestTransport(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodGet && req.URL.String() == "https://api.fly.io/api/v1/organizations?admin=false":
					if req.Header.Get("Authorization") != "FlyV1 "+rawMacaroon {
						t.Fatalf("unexpected org auth header")
					}
					return spritesTestResponse(tt.orgsBody, http.StatusOK), nil
				case req.Method == http.MethodPost && req.URL.String() == "https://api.sprites.dev/v1/organizations/example-org/tokens":
					if req.Header.Get("Authorization") != "FlyV1 "+rawMacaroon {
						t.Fatalf("unexpected mint auth header")
					}
					return spritesTestResponse(tt.mintBody, tt.mintCode), nil
				case req.Method == http.MethodDelete && req.URL.String() == "https://api.sprites.dev/v1/organizations/example-org/tokens":
					if req.Header.Get("Authorization") != "FlyV1 "+rawMacaroon {
						t.Fatalf("unexpected revoke auth header")
					}
					revoked = true
					return spritesTestResponse("", http.StatusNoContent), nil
				case req.Method == http.MethodGet && req.URL.String() == "https://api.sprites.dev/v1/sprites":
					if req.Header.Get("Authorization") != "Bearer "+mintedSentinel {
						t.Fatalf("unexpected verify auth header")
					}
					return spritesTestResponse(`{"sprites":[]}`, tt.listCode), nil
				default:
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
					return nil, nil
				}
			})}
			slug, resolved, rollback, err := ResolveToken(t.Context(), client, []byte(tt.input))
			if (err == nil) != tt.wantValid {
				t.Fatalf("ResolveToken() valid=%v err=%v", tt.wantValid, err)
			}
			if revoked != tt.wantRevoked {
				t.Fatalf("revoked=%v, want %v", revoked, tt.wantRevoked)
			}
			if tt.wantValid {
				if slug != "example-org" || string(resolved) != mintedSentinel || rollback == nil {
					t.Fatalf("ResolveToken() = (%q, %q, rollback=%v), want (example-org, minted, non-nil)", slug, string(resolved), rollback != nil)
				}
			}
			if err != nil && (strings.Contains(err.Error(), rawMacaroon) || strings.Contains(err.Error(), mintedSentinel)) {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}
}
