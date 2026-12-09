package postgres_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentObjectLookupPlanGuard(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := pgstoretest.HistoryAt()

	type seededTenant struct {
		org             tracker.OrganizationID
		registrationKey string
		reapKey         string
	}
	var tenants []seededTenant
	for i := range 2 {
		org := tracker.OrganizationID(fmt.Sprintf("org_lookup_plan_%d", i))
		pgstoretest.SeedLeaseFamily(t, repository, org)
		lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
		objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
		payload, err := objects.PreparePayload(ctx, org, fmt.Appendf(nil, `{"attempt_id":"attempt_lookup_%d"}`, i))
		if err != nil {
			t.Fatal(err)
		}
		event := pgstoretest.AttemptEvent(lease)
		event.PayloadObjectKey = payload.Key
		event.PayloadReference = payload
		runnerID := fmt.Sprintf("runner_lookup_%d", i)
		enrollmentID := "enrollment_" + runnerID
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			_, _, err := w.RecordAttemptEvent(ctx, event)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		pgstoretest.SeedRunnerIdentity(t, repository, org, runnerID, lease.MachineID, now, false)

		if _, err := admin.ExecContext(ctx, `WITH inserted AS (
			INSERT INTO runner_sessions(
				organization_id,project_id,issue_id,attempt_id,start_key,started_at,completed_at,
				backend_id,backend_kind,role,model,policy_id,final_state,worker_pid,worker_reaped_at,
				payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,$2,'wi_1',$3,'sess_'||n,$4,$4,'host','host','agent','','p1','completed',101,$4,
				'orgs/'||$1||'/blobs/sha256/aa/'||lpad(n::text,64,'a'),repeat('a',64),10,10
			FROM generate_series(1,1000) n
			RETURNING id, start_key
		),
		hist AS (
			INSERT INTO runner_session_history(
				organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
			SELECT $1,id,1,'mut_'||start_key,'orgs/'||$1||'/blobs/sha256/bb/'||lpad(id::text,64,'b'),repeat('b',64),10,10
			FROM inserted
			RETURNING session_id
		)
		INSERT INTO runner_process_receipts(
			organization_id,project_id,session_id,role,runner_id,enrollment_id,machine_id,lease_id,fencing_token,
			authority_hash,pid,group_id,started_at,started_at_ns,cleanup_root,cleanup_path,history_revision,
			registration_object_key,registration_sha256,registration_bytes,registration_content_bytes,
			reap_class,reaped_at,reap_object_key,reap_sha256,reap_bytes,reap_content_bytes,updated_at)
		SELECT $1,$2,i.id,'agent',$5,$6,$7,$8,$9,repeat('c',64),101,101,$4,1000,'/tmp','/tmp/work',1,
			'orgs/'||$1||'/blobs/sha256/dd/reg_'||i.start_key,repeat('d',64),10,10,
			CASE WHEN right(i.start_key,1) IN ('0','2','4','6','8') THEN 'committed' ELSE 'registered' END,
			CASE WHEN right(i.start_key,1) IN ('0','2','4','6','8') THEN $4 ELSE NULL END,
			CASE WHEN right(i.start_key,1) IN ('0','2','4','6','8') THEN 'orgs/'||$1||'/blobs/sha256/ee/reap_'||i.start_key ELSE NULL END,
			CASE WHEN right(i.start_key,1) IN ('0','2','4','6','8') THEN repeat('e',64) ELSE '' END,
			CASE WHEN right(i.start_key,1) IN ('0','2','4','6','8') THEN 10 ELSE 0 END,
			CASE WHEN right(i.start_key,1) IN ('0','2','4','6','8') THEN 10 ELSE 0 END,
			$4
		FROM inserted i
		JOIN hist h ON h.session_id = i.id`,
			org, lease.ProjectID, event.ID, now, runnerID, enrollmentID, lease.MachineID, lease.LeaseID, lease.FencingToken,
		); err != nil {
			t.Fatal(err)
		}
		tenants = append(tenants, seededTenant{
			org:             org,
			registrationKey: fmt.Sprintf("orgs/%s/blobs/sha256/dd/reg_sess_100", org),
			reapKey:         fmt.Sprintf("orgs/%s/blobs/sha256/ee/reap_sess_100", org),
		})
	}
	if _, err := admin.ExecContext(ctx, `VACUUM ANALYZE runner_process_receipts`); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		org   tracker.OrganizationID
		key   string
		found bool
	}{
		{name: "tenant_0_registration_key", org: tenants[0].org, key: tenants[0].registrationKey, found: true},
		{name: "tenant_0_reap_key", org: tenants[0].org, key: tenants[0].reapKey, found: true},
		{name: "tenant_0_missing_key", org: tenants[0].org, key: "orgs/org_lookup_plan_0/blobs/sha256/ff/missing", found: false},
		{name: "tenant_0_other_tenant_key", org: tenants[0].org, key: tenants[1].registrationKey, found: false},
		{name: "tenant_1_registration_key", org: tenants[1].org, key: tenants[1].registrationKey, found: true},
		{name: "tenant_1_reap_key", org: tenants[1].org, key: tenants[1].reapKey, found: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got bool
			if err := repository.ReadTenant(ctx, tc.org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				got, err = r.AttachmentObjectExists(ctx, "", tc.key)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if got != tc.found {
				t.Fatalf("AttachmentObjectExists(%s, %s) = %v, want %v", tc.org, tc.key, got, tc.found)
			}
		})
	}

	t.Run("runner_process_receipts_indexed_plan", func(t *testing.T) {
		tx, err := admin.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE detent_runtime_v2`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('detent.organization_id', $1, true)`, string(tenants[0].org)); err != nil {
			t.Fatal(err)
		}
		var raw string
		const lookupSQL = `SELECT
			EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND registration_object_key=c.key) OR
			EXISTS (SELECT 1 FROM runner_process_receipts WHERE organization_id=$1 AND reap_object_key=c.key)
			FROM (VALUES ($2::text)) AS c(key)`
		if err := tx.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+lookupSQL, string(tenants[0].org), "orgs/org_lookup_plan_0/blobs/sha256/ff/missing").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var plans []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil {
			t.Fatal(err)
		}
		usedIndexes := map[string]bool{}
		var walk func(map[string]any)
		walk = func(node map[string]any) {
			if node["Relation Name"] == "runner_process_receipts" {
				nodeType, _ := node["Node Type"].(string)
				indexName, _ := node["Index Name"].(string)
				if nodeType == "Seq Scan" {
					t.Fatalf("unexpected Seq Scan on runner_process_receipts:\n%s", raw)
				}
				if indexName != "runner_process_receipts_registration_object_key_idx" && indexName != "runner_process_receipts_reap_object_key_idx" {
					t.Fatalf("unexpected index %q (%s) on runner_process_receipts:\n%s", indexName, nodeType, raw)
				}
				usedIndexes[indexName] = true
			}
			if children, ok := node["Plans"].([]any); ok {
				for _, child := range children {
					if m, ok := child.(map[string]any); ok {
						walk(m)
					}
				}
			}
		}
		for _, p := range plans {
			walk(p.Plan)
		}
		for _, want := range []string{
			"runner_process_receipts_registration_object_key_idx",
			"runner_process_receipts_reap_object_key_idx",
		} {
			if !usedIndexes[want] {
				t.Fatalf("expected index %q in plan:\n%s", want, raw)
			}
		}
	})
}
