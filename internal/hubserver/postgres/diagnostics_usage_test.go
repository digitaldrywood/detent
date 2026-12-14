package postgres_test

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/diagnosticstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestDiagnosticsUsagePrefersCurrentAndFallsBackToAttemptUsage(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	org := tracker.OrganizationID("org_diag_usage")
	project := tracker.ProjectID("prj_diag_usage")
	otherProject := tracker.ProjectID("prj_diag_other")
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Diag Usage',false,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO projects(organization_id,id,name,profile) VALUES($1,$2,'Example Primary','native'),($1,$3,'Example Other','native')`, org, project, otherProject); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,id,native_id,project_id,number,title,archived) VALUES($1,1,'wi_1',$2,1,'Example',false),($1,2,'wi_2',$3,1,'Other',false)`, org, project, otherProject); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO machines(organization_id,id,hostname,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES($1,'machine_1','example',1,'example',$2,$2,$2)`, org, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO leases(organization_id,lease_id,issue_id,project_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at)
		VALUES($1,'lease_1',1,$2,'machine_1','session_1',1,$3,$3,$3::timestamptz+interval '1 hour',$3),
		      ($1,'lease_2',1,$2,'machine_1','session_2',1,$3,$3,$3::timestamptz+interval '1 hour',$3),
		      ($1,'lease_3',1,$2,'machine_1','session_3',1,$3,$3,$3::timestamptz+interval '1 hour',$3),
		      ($1,'lease_4',1,$2,'machine_1','session_4',1,$3,$3,$3::timestamptz+interval '1 hour',$3),
		      ($1,'lease_5',1,$2,'machine_1','session_5',1,$3,$3,$3::timestamptz+interval '1 hour',$3)`, org, project, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO native_attempt_runs(organization_id,run_id,issue_id)
		VALUES($1,'att_current',1),($1,'att_fallback',1),($1,'att_foreign',1),($1,'att_eur',1),($1,'att_foreign_current',1)`, org); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO native_attempts(organization_id,id,project_id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,started_at,updated_at)
		SELECT $1,v.att_id,$2,1,l.lease_id,l.fencing_token,v.att_id,1,'succeeded',1,0,$1||'/'||v.att_id,$3,$3
		FROM (VALUES('att_current','lease_1'),('att_fallback','lease_2'),('att_foreign','lease_3'),('att_eur','lease_4'),('att_foreign_current','lease_5')) AS v(att_id,lease_id)
		JOIN leases l ON l.organization_id=$1 AND l.lease_id=v.lease_id`, org, project, now); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO cost_sources(organization_id,source_key,project_id,provider,provider_account,resource_id,bucket,metric,period_start,period_end,revision,attribution_hash,payload_hash,amount_micros,currency,voided)
		VALUES($1,'src_1',$2,'openai','acct','att_current','runner_api','cost',$3,$4,1,'attr1','pay1',1250000,'USD',false),
		      ($1,'src_1b',$2,'anthropic','acct','att_current','runner_api','cost',$3,$4,1,'attr1b','pay1b',250000,'USD',false),
		      ($1,'src_2',$5,'openai','acct','att_foreign_current','runner_api','cost',$3,$4,1,'attr2','pay2',500000,'USD',false)`,
		org, project, now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339), otherProject); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO report_usage_current(organization_id,source_key,project_id,attempt_id,period,provider,model,revision,input,cached_input,output,cost_estimate,complete)
		VALUES($1,'src_1',$2,'att_current',$3,'openai','gpt-5',1,100,0,50,1.25,false),
		      ($1,'src_1b',$2,'att_current',$3,'anthropic','claude',1,20,0,30,0.25,true),
		      ($1,'src_2',$4,'att_foreign_current',$3,'openai','gpt-5',1,10,0,10,0.50,true)`, org, project, now, otherProject); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO attempt_usage(organization_id,project_id,attempt_id,period,provider,model,input,cached_input,output,cost_estimate,currency,updated_at)
		VALUES($1,$2,'att_current',$3,'openai','gpt-5',999,0,999,99.0,'USD',$3),
		      ($1,$2,'att_fallback',$3,'anthropic','claude',40,0,60,0.75,'usd',$3),
		      ($1,$2,'att_fallback',$3,'openai','gpt-5',15,0,25,0.25,'USD',$3),
		      ($1,$4,'att_foreign',$3,'anthropic','claude',10,0,10,0.50,'USD',$3),
		      ($1,$2,'att_eur',$3,'anthropic','claude',10,0,10,0.50,'EUR',$3),
		      ($1,$2,'att_foreign_current',$3,'openai','gpt-5',99,0,99,9.0,'USD',$3)`, org, project, now, otherProject); err != nil {
		t.Fatal(err)
	}

	var snapshot diagnosticstore.Snapshot
	if err := repository.ReadTenantSnapshot(ctx, org, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		snapshot, err = reader.(diagnosticstore.Reader).DiagnosticsSnapshot(ctx, []tracker.ProjectID{project}, now.Add(-time.Hour), now.Add(time.Hour), now.Add(time.Hour), "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Usage) != 2 {
		t.Fatalf("usage rows = %+v, want 2 aggregated rows (att_current then att_fallback)", snapshot.Usage)
	}
	if snapshot.Usage[0].AttemptID != "att_current" || snapshot.Usage[0].Cost != 1.50 || snapshot.Usage[0].Tokens != 200 || snapshot.Usage[0].Complete {
		t.Errorf("usage[0] = %+v, want att_current cost=1.50 tokens=200 complete=false", snapshot.Usage[0])
	}
	if snapshot.Usage[1].AttemptID != "att_fallback" || snapshot.Usage[1].Cost != 1.00 || snapshot.Usage[1].Tokens != 140 || !snapshot.Usage[1].Complete {
		t.Errorf("usage[1] = %+v, want att_fallback cost=1.00 tokens=140 complete=true", snapshot.Usage[1])
	}
	if !snapshot.UsagePartial {
		t.Errorf("UsagePartial = false, want true when any owned report_usage_current row in period has complete=false")
	}

	for _, test := range []struct {
		name                    string
		includeUsageAndLandings bool
		wantUsage               int
		wantUsagePartial        bool
	}{
		{"project health includes usage", true, 2, true},
		{"runner health skips usage", false, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var healthSnap diagnosticstore.Snapshot
			if err := repository.ReadTenantSnapshot(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
				var err error
				healthSnap, err = reader.(diagnosticstore.HealthReader).HealthDiagnosticsSnapshot(ctx, project, now.Add(-time.Hour), now.Add(time.Hour), test.includeUsageAndLandings)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(healthSnap.AttemptRecords) != len(snapshot.AttemptRecords) {
				t.Errorf("attempts = %d, want %d", len(healthSnap.AttemptRecords), len(snapshot.AttemptRecords))
			}
			if len(healthSnap.Usage) != test.wantUsage || healthSnap.UsagePartial != test.wantUsagePartial {
				t.Errorf("usage=%+v partial=%t, want len=%d partial=%t", healthSnap.Usage, healthSnap.UsagePartial, test.wantUsage, test.wantUsagePartial)
			}
			if len(healthSnap.Issues) != 0 || len(healthSnap.Events) != 0 || len(healthSnap.Leases) != 0 {
				t.Errorf("health snapshot loaded unused diagnostics tables: issues=%d events=%d leases=%d", len(healthSnap.Issues), len(healthSnap.Events), len(healthSnap.Leases))
			}
		})
	}

	otherOrg := tracker.OrganizationID("org_diag_other")
	if _, err := admin.ExecContext(ctx, `INSERT INTO organizations(organization_id,name,local,created_at) VALUES($1,'Example Other Org',false,$2)`, otherOrg, now); err != nil {
		t.Fatal(err)
	}
	var isolated diagnosticstore.Snapshot
	if err := repository.ReadTenantSnapshot(ctx, otherOrg, corestore.Background, func(reader tenantstore.Reader) error {
		var err error
		isolated, err = reader.(diagnosticstore.HealthReader).HealthDiagnosticsSnapshot(ctx, project, now.Add(-time.Hour), now.Add(time.Hour), true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(isolated.AttemptRecords) != 0 || len(isolated.Usage) != 0 {
		t.Fatalf("cross-tenant health snapshot leaked data: attempts=%d usage=%d", len(isolated.AttemptRecords), len(isolated.Usage))
	}

	var emptySnapshot diagnosticstore.Snapshot
	if err := repository.ReadTenantSnapshot(ctx, org, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		emptySnapshot, err = reader.(diagnosticstore.Reader).DiagnosticsSnapshot(ctx, []tracker.ProjectID{otherProject}, now.Add(-time.Hour), now.Add(time.Hour), now.Add(time.Hour), "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(emptySnapshot.Usage) != 0 {
		t.Fatalf("empty project usage = %+v, want 0", emptySnapshot.Usage)
	}
}
