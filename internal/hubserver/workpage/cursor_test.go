package workpage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) { hubtest.Main(m) }
func newRepository(t *testing.T) (tenantstore.Repository, *sql.DB) {
	admin := hubtest.Database(t)
	return hubtest.RepositoryOn(t, admin), admin
}
func readPage(s *Service, ctx context.Context, caller Caller, path string, params url.Values) (int, Cursor, []byte, error) {
	return s.ReadLimit(ctx, caller, path, params, 200, 50)
}
func secretKeys(t *testing.T) *hubsecrets.Keyring {
	t.Helper()
	keys, err := hubsecrets.FromEnvironment(func(name string) string {
		switch name {
		case "DETENT_HUB_SECRET_KEYS":
			return `{"1":"` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x6b}, 32)) + `"}`
		case "DETENT_HUB_SECRET_KEY_VERSION":
			return "1"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	return keys
}
func TestPostgresNativeCursorsUseTenantSecret(t *testing.T) {
	repository := hubtest.Repository(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	service := New(Deps{Repository: repository, Keys: secretKeys(t), Now: func() time.Time { return now }})
	var previous string
	for i, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: string(org), CreatedAt: now})
		}); err != nil {
			t.Fatal(err)
		}
		scope := Caller{Organization: org, CredentialID: "key_example"}
		key := bytes.Repeat([]byte{byte(i + 1)}, 32)
		envelope, err := service.deps.Keys.Seal(key, accessstore.SecretAAD(org, "", accessstore.NativeCursorKeyKind))
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			return w.StoreAccessSecret(t.Context(), accessstore.Secret{OrganizationID: org, Kind: accessstore.NativeCursorKeyKind, Envelope: envelope, UpdatedAt: now}, accessstore.SecretAudit{OrganizationID: org, Kind: accessstore.NativeCursorKeyKind, Actor: "migration", Event: "import", KeyVersion: envelope.Version, RecordedAt: now})
		}); err != nil {
			t.Fatal(err)
		}
		_, cursor, actualKey, err := readPage(service, t.Context(), scope, "/items", url.Values{})
		if err != nil || !bytes.Equal(actualKey, key) {
			t.Fatalf("selected cursor key: error=%v", err)
		}
		cursor.After = "item_next"
		token, err := Encode(cursor, actualKey)
		if err != nil {
			t.Fatal(err)
		}
		_, decoded, _, err := readPage(service, t.Context(), scope, "/items", url.Values{"cursor": {token}})
		if err != nil || decoded.After != cursor.After {
			t.Fatalf("cursor continuation=%q error=%v", decoded.After, err)
		}
		for _, tc := range []struct{ name, path, token string }{
			{"different path", "/other", token},
			{"different tenant", "/items", previous},
		} {
			if tc.token == "" {
				continue
			}
			if _, _, _, err := readPage(service, t.Context(), scope, tc.path, url.Values{"cursor": {tc.token}}); err == nil {
				t.Fatalf("accepted %s cursor", tc.name)
			}
		}
		previous = token
	}
}

func TestPostgresNativeCursorKeyLazyCreation(t *testing.T) {
	repository, admin := newRepository(t)
	service := New(Deps{Repository: repository, Keys: secretKeys(t), Now: time.Now})
	var previous []byte
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		t.Run(string(org), func(t *testing.T) {
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				return w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: string(org), CreatedAt: time.Now().UTC()})
			}); err != nil {
				t.Fatal(err)
			}
			service.deps.Keys = nil
			if _, err := service.ReadKey(t.Context(), org); err == nil {
				t.Fatal("created cursor key without its keyring")
			}
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				_, err := r.AccessSecret(t.Context(), "", accessstore.NativeCursorKeyKind)
				return err
			}); !errors.Is(err, corestore.ErrNotFound) {
				t.Fatalf("failed creation persisted a cursor key: %v", err)
			}
			service.deps.Keys = secretKeys(t)
			type result struct {
				key []byte
				err error
			}
			results := make(chan result, 8)
			start := make(chan struct{})
			var workers sync.WaitGroup
			for range cap(results) {
				workers.Go(func() {
					<-start
					key, err := service.ReadKey(t.Context(), org)
					results <- result{key, err}
				})
			}
			close(start)
			workers.Wait()
			close(results)
			var first []byte
			for got := range results {
				if got.err != nil {
					t.Fatal(got.err)
				}
				if len(got.key) != 32 {
					t.Fatalf("cursor key length=%d", len(got.key))
				}
				if first == nil {
					first = got.key
				} else if !bytes.Equal(first, got.key) {
					t.Fatal("concurrent readers received different cursor keys")
				}
			}
			if bytes.Equal(previous, first) {
				t.Fatal("organizations received the same cursor key")
			}
			previous = first
			var count int
			if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM organization_secret_audit WHERE organization_id=$1 AND kind=$2 AND event='create'`, org, accessstore.NativeCursorKeyKind).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("cursor key creation audit count=%d, want 1", count)
			}
			service.deps.Keys = nil
			if _, err := service.ReadKey(t.Context(), org); err == nil {
				t.Fatal("cursor key opened without its keyring")
			}
			service.deps.Keys = secretKeys(t)
			again, err := service.ReadKey(t.Context(), org)
			if err != nil || !bytes.Equal(first, again) {
				t.Fatalf("existing key changed after failed open: %v", err)
			}
		})
	}
	if _, err := service.ReadKey(t.Context(), "org_missing"); !errors.Is(err, corestore.ErrNotFound) {
		t.Fatalf("missing organization cursor key: %v", err)
	}
}

func TestReporterIssueCursorSealing(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x42}, 32)
	otherKey := bytes.Repeat([]byte{0x24}, 32)
	seq := int64(7)
	position := &IssuePosition{
		Sequence:               &seq,
		SearchWindow:           2501,
		SearchFingerprintAfter: "wi_unowned_2500",
	}

	t.Run("reporter cursor seals issue position and round-trips", func(t *testing.T) {
		cursor := Cursor{
			Version:    2,
			Scope:      "key_reporter /items?q=needle reporter reporter_a",
			Expires:    time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC).Unix(),
			Issues:     position,
			SealIssues: true,
		}
		token, err := Encode(cursor, key)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[0])
		if err != nil {
			t.Fatal(err)
		}
		var outer Cursor
		if err := json.Unmarshal(payload, &outer); err != nil {
			t.Fatal(err)
		}
		if outer.Issues != nil || outer.SealedIssues == "" {
			t.Fatalf("outer cursor=%+v, want nil Issues and non-empty SealedIssues", outer)
		}
		if outer.WorkItemID != "" || outer.After != "" || outer.Scan != nil {
			t.Fatalf("outer cursor exposed unexpected plaintext fields: %+v", outer)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil {
			t.Fatal(err)
		}
		if _, hasIssues := fields["issues"]; hasIssues {
			t.Fatalf("sealed reporter cursor outer JSON contains plaintext issues key: %s", string(payload))
		}
		if _, hasSealed := fields["sealed_issues"]; !hasSealed {
			t.Fatalf("sealed reporter cursor outer JSON missing sealed_issues key: %s", string(payload))
		}
		delete(fields, "sealed_issues")
		unsealed, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"2501", "wi_unowned_2500", "search_window", "search_fingerprint_after"} {
			if bytes.Contains(unsealed, []byte(secret)) {
				t.Fatalf("sealed reporter cursor unsealed fields disclosed %q in %s", secret, string(unsealed))
			}
		}

		decoded, err := verifySignedCursor(token, key)
		if err != nil {
			t.Fatalf("verifySignedCursor: %v", err)
		}
		if !decoded.SealIssues || decoded.SealedIssues != "" || decoded.Issues == nil {
			t.Fatalf("decoded cursor=%+v", decoded)
		}
		if decoded.Issues.SearchWindow != position.SearchWindow || decoded.Issues.SearchFingerprintAfter != position.SearchFingerprintAfter || decoded.Issues.Sequence == nil || *decoded.Issues.Sequence != seq {
			t.Fatalf("decoded issues=%+v, want %+v", decoded.Issues, position)
		}
		if _, err := verifySignedCursor(token, otherKey); err == nil {
			t.Fatal("accepted sealed cursor signed with different tenant key")
		}
	})

	t.Run("rejects malformed or ambiguous sealed cursors", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			cursor Cursor
		}{
			{
				name: "ambiguous plaintext and sealed",
				cursor: Cursor{
					Version:      2,
					Scope:        "key_reporter /items?q=needle reporter reporter_a",
					Expires:      time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC).Unix(),
					Issues:       position,
					SealedIssues: "ZmFrZQ",
				},
			},
			{
				name: "corrupt sealed ciphertext",
				cursor: Cursor{
					Version:      2,
					Scope:        "key_reporter /items?q=needle reporter reporter_a",
					Expires:      time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC).Unix(),
					SealedIssues: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 40)),
				},
			},
			{
				name: "truncated sealed ciphertext",
				cursor: Cursor{
					Version:      2,
					Scope:        "key_reporter /items?q=needle reporter reporter_a",
					Expires:      time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC).Unix(),
					SealedIssues: base64.RawURLEncoding.EncodeToString([]byte{1, 2, 3}),
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				token, err := Encode(tc.cursor, key)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := verifySignedCursor(token, key); err == nil {
					t.Fatalf("accepted %s cursor", tc.name)
				}
			})
		}
	})
}
