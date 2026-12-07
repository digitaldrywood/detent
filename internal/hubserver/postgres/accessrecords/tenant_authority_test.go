package accessrecords_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func tenantAuthorityFixture(t *testing.T, configure ...func(*pgxpool.Config)) (*sql.DB, *pgtransport.Pools) {
	t.Helper()
	db := pgstoretest.Template.Database(t)
	role := "example_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := db.ExecContext(t.Context(), `CREATE ROLE `+role+` LOGIN PASSWORD 'fixture-only'; GRANT detent_runtime_v2 TO `+role); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.WithoutCancel(t.Context()), `DROP ROLE `+role); err != nil {
			t.Error(err)
		}
	})
	config := pgstoretest.Template.NativeConfig(t, db, role, "fixture-only")
	for _, apply := range configure {
		apply(config)
	}
	pools, err := pgtransport.Open(t.Context(), config, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pools.Close)
	for _, org := range []string{"first", "second"} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO organizations VALUES ($1,$1,$1,false,'2026-01-01')`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO hosted_tenant VALUES ($1,$1,'','','',1)`, org); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO api_tokens (organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at) VALUES ($1,'same','same','same-proof','fixture','operator',true,'2026-01-01','2026-01-01')`, org); err != nil {
			t.Fatal(err)
		}
	}
	return db, pools
}

func TestAuthorityIsolatesTenantsAndRejectsRevokedCredentials(t *testing.T) {
	t.Parallel()
	db, pools := tenantAuthorityFixture(t)
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	authority := tenantauth.New(pools, func() time.Time { return now })
	for _, org := range []string{"first", "second", "first"} {
		input := tenantauth.RequestIdentity{CredentialHash: "same-proof"}
		input.Organization = tracker.OrganizationID(org)
		scope, err := authority.Resolve(t.Context(), input)
		if err != nil || string(scope.Organization()) != org || scope.Principal().CredentialID != "same" {
			t.Fatalf("organization %s: scope=%v err=%v", org, scope, err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE api_tokens SET revoked_at=$1 WHERE organization_id='first'`, now); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		input  tenantauth.RequestIdentity
		denied bool
	}{
		{"revoked", tenantauth.RequestIdentity{Organization: "first", CredentialHash: "same-proof"}, true},
		{"other tenant remains usable", tenantauth.RequestIdentity{Organization: "second", CredentialHash: "same-proof"}, false},
		{"wrong proof", tenantauth.RequestIdentity{Organization: "second", CredentialHash: "wrong"}, true},
		{"missing tenant", tenantauth.RequestIdentity{CredentialHash: "same-proof"}, true},
		{"unknown tenant", tenantauth.RequestIdentity{Organization: "unknown", CredentialHash: "same-proof"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := authority.Resolve(t.Context(), test.input)
			if errors.Is(err, tenantauth.ErrDenied) != test.denied {
				t.Fatalf("Resolve()=%v, denied=%v", err, test.denied)
			}
		})
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM hosted_tenant WHERE organization_id='second'`); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		input  tenantauth.RequestIdentity
		denied bool
	}{
		{"local credential without hosted tenant", tenantauth.RequestIdentity{Local: true, Organization: "second", CredentialHash: "same-proof"}, false},
		{"hosted credential requires tenant", tenantauth.RequestIdentity{Organization: "second", CredentialHash: "same-proof"}, true},
		{"local revoked credential", tenantauth.RequestIdentity{Local: true, Organization: "first", CredentialHash: "same-proof"}, true},
		{"local wrong credential", tenantauth.RequestIdentity{Local: true, Organization: "second", CredentialHash: "wrong"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			scope, err := authority.Resolve(t.Context(), test.input)
			if test.denied {
				if !errors.Is(err, tenantauth.ErrDenied) {
					t.Fatalf("Resolve()=%v, want denied", err)
				}
			} else if err != nil || scope.Organization() != test.input.Organization || scope.Principal().CredentialID != "same" {
				t.Fatalf("local authority=%v error=%v", scope, err)
			}
		})
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE api_tokens SET hosted_user_id='user',hosted_membership_id='membership' WHERE organization_id='second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := authority.Resolve(t.Context(), tenantauth.RequestIdentity{Local: true, Organization: "second", CredentialHash: "same-proof"}); !errors.Is(err, tenantauth.ErrDenied) {
		t.Fatalf("local hosted member error=%v", err)
	}
	pools.Close()
	if _, err := authority.Resolve(t.Context(), tenantauth.RequestIdentity{Organization: "second", CredentialHash: "same-proof"}); !errors.Is(err, tenantauth.ErrUnavailable) || errors.Is(err, tenantauth.ErrDenied) {
		t.Fatalf("outage classification: %v", err)
	}
}
