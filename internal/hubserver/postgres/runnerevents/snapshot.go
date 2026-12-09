package runnerevents

import (
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnersession"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const leasePolicyColumns = `organization_id,project_id,lease_id,policy_id,bound_at,selector_runner_id,selector_machine_id,selector_tags`

const snapshotLatestAttemptFromSQL = `FROM native_attempts a WHERE a.organization_id=$1 AND a.issue_id=(SELECT i.id FROM issues i WHERE i.organization_id=$1 AND i.project_id=$2 AND i.native_id=(SELECT COALESCE(NULLIF($3,''),(SELECT issue_id FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND id=$4),(SELECT i2.native_id FROM issues i2 JOIN leases l ON l.organization_id=i2.organization_id AND l.issue_id=i2.id WHERE l.organization_id=$1 AND l.lease_id=$5 AND i2.project_id=$2)))) ORDER BY a.fencing_token DESC LIMIT 1`

type leasePolicyRow struct {
	OrganizationID    tracker.OrganizationID `db:"organization_id"`
	ProjectID         tracker.ProjectID      `db:"project_id"`
	LeaseID           tracker.LeaseID        `db:"lease_id"`
	PolicyID          string                 `db:"policy_id"`
	BoundAt           time.Time              `db:"bound_at"`
	SelectorRunnerID  *string                `db:"selector_runner_id"`
	SelectorMachineID *string                `db:"selector_machine_id"`
	SelectorTags      []string               `db:"selector_tags"`
}

func (r leasePolicyRow) record() policystore.LeasePolicy {
	row := policystore.LeasePolicy{OrganizationID: r.OrganizationID, ProjectID: r.ProjectID, LeaseID: r.LeaseID, PolicyID: r.PolicyID, BoundAt: r.BoundAt}
	if r.SelectorRunnerID != nil && r.SelectorMachineID != nil {
		row.Selector = &policy.Requirements{RunnerID: *r.SelectorRunnerID, MachineID: *r.SelectorMachineID, RequiredTags: slices.Clone(r.SelectorTags)}
	}
	return row
}

type runFact[T any] struct {
	value T
	err   error
}

func queueRunFact[T any](b *pgx.Batch, fact *runFact[T], query string, args ...any) {
	b.Queue(query, args...).Query(func(rows pgx.Rows) error {
		fact.value, fact.err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[T])
		if errors.Is(fact.err, pgx.ErrNoRows) {
			fact.err = corestore.ErrNotFound
			return nil
		}
		return fact.err
	})
}

type Session struct {
	tenantstore.Writer
	sessions          runnersession.Writer
	host              Host
	command           eventstore.RunCommand
	project           runFact[pgquery.Project]
	item              runFact[pgquery.Issue]
	lease             runFact[pgquery.Lease]
	attempt           runFact[pgquery.NativeAttempt]
	latest            runFact[pgquery.NativeAttempt]
	machine           runFact[pgquery.Machine]
	policy            runFact[pgquery.PolicyGetProjectCurrentRow]
	pinned            runFact[leasePolicyRow]
	receipt           runFact[eventstore.Receipt]
	latestEvent       runFact[pgquery.CollaborationEvent]
	events            map[string]eventstore.Event
	pending           *pgx.Batch
	attemptReceipts   map[int64]string
	runnerAllowed     bool
	owner             string
	now               time.Time
	sessionRecord     runFact[runnersession.Record]
	completionVersion runFact[pgquery.CollaborationVersion]
	hasEvidence       bool

	archiveAccountingQueued bool
	ownsBoardDeltas         bool
	boardDelivery           bool
}

func (f *Session) SetOwnsBoardDeltas(owns bool) {
	f.ownsBoardDeltas = owns
}

func (f *Session) BoardDelivery() bool {
	return f.boardDelivery
}

func (f *Session) BindWorkItemAndAttempt() {
	f.command.WorkItem = f.item.value.NativeID
	if f.command.AttemptID == "" {
		f.command.AttemptID = f.attempt.value.ID
	}
}

func NewSession(host Host, c eventstore.RunCommand) (*Session, *pgx.Batch) {
	f := &Session{Writer: host.Writer(), host: host, command: c, events: map[string]eventstore.Event{}, sessions: host.Sessions(), pending: new(pgx.Batch), attemptReceipts: map[int64]string{}}
	b := new(pgx.Batch)
	org := host.Organization()
	readOnly := host.ReadOnly()
	lock := ""
	if !readOnly {
		lock = " FOR SHARE"
		if c.Completion || c.Operation != "" {
			lock = " FOR NO KEY UPDATE"
		}
	}
	queueRunFact(b, &f.project, `SELECT * FROM projects WHERE organization_id=$1 AND id=$2`+lock, org, c.Project)
	lock = ""
	if !readOnly {
		lock = " FOR NO KEY UPDATE"
	}
	queueRunFact(b, &f.item, `SELECT * FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=(SELECT COALESCE(NULLIF($3,''),(SELECT issue_id FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND id=$4),(SELECT i.native_id FROM issues i JOIN leases l ON l.organization_id=i.organization_id AND l.issue_id=i.id WHERE l.organization_id=$1 AND l.lease_id=$5 AND i.project_id=$2)))`+lock, org, c.Project, c.WorkItem, c.SessionID, c.LeaseID)
	queueRunFact(b, &f.lease, `SELECT organization_id,lease_id,fencing_token,issue_id,machine_id,session_id,work_item_revision,landing_capacity,acquired_at,renewed_at,expires_at,released_at,release_reason,project_id,runner_id,isolation_tier FROM leases WHERE organization_id=$1 AND lease_id=$2`+lock, org, c.LeaseID)
	var authorityClock *time.Time
	if leaseClock := host.LeaseClock(); leaseClock != nil {
		f.now = leaseClock().UTC()
		authorityClock = &f.now
	} else {
		b.Queue(`SELECT clock_timestamp()`).QueryRow(func(row pgx.Row) error { return row.Scan(&f.now) })
	}
	attemptIdentitySelect, attemptIdentitySelectAliased := host.AttemptIdentityColumns()
	queueRunFact(b, &f.attempt, `SELECT organization_id,id,project_id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,checkpoint_object_key,artifacts_object_key,started_at,updated_at,started_at_submicro_ns,runner_tokens_recorded,cleanup_acknowledged_at,runtime_heartbeat_at,runtime_summary_sequence,claim_disposition,local_attempt_id,local_attempt_id_recorded,checkpoint_preserves_source,worker_cleanup_required,usage_pending_sequence,usage_projected_sequence,failure_sequence,failure_example,failure_class,failure_landing_observed_at,worker_pid,worker_pgid,worker_started_at,worker_start_key,worker_runner_id,worker_retired_at,`+attemptIdentitySelect+`,verdict_evidence_revision,verdict_attempted_step,verdict_success,verdict_outcome,verdict_reason,verdict_next_step,verdict_disposition,verdict_round_id,retry_attempt,retry_eligible_at,retry_signature FROM native_attempts WHERE organization_id=$1 AND id=(SELECT COALESCE(NULLIF($2,''),(SELECT id FROM native_attempts WHERE organization_id=$1 AND lease_id=$3 ORDER BY fencing_token DESC LIMIT 1)))`, org, c.AttemptID, c.LeaseID)
	queueRunFact(b, &f.latest, `SELECT a.organization_id,a.id,a.project_id,a.issue_id,a.lease_id,a.fencing_token,a.run_id,a.sequence,a.status,a.work_item_revision,a.dispatch_generation,a.payload_object_key,a.checkpoint_object_key,a.artifacts_object_key,a.started_at,a.updated_at,a.started_at_submicro_ns,a.runner_tokens_recorded,a.cleanup_acknowledged_at,a.runtime_heartbeat_at,a.runtime_summary_sequence,a.claim_disposition,a.local_attempt_id,a.local_attempt_id_recorded,a.checkpoint_preserves_source,a.worker_cleanup_required,a.usage_pending_sequence,a.usage_projected_sequence,a.failure_sequence,a.failure_example,a.failure_class,a.failure_landing_observed_at,a.worker_pid,a.worker_pgid,a.worker_started_at,a.worker_start_key,a.worker_runner_id,a.worker_retired_at,`+attemptIdentitySelectAliased+`,a.verdict_evidence_revision,a.verdict_attempted_step,a.verdict_success,a.verdict_outcome,a.verdict_reason,a.verdict_next_step,a.verdict_disposition,a.verdict_round_id,a.retry_attempt,a.retry_eligible_at,a.retry_signature `+snapshotLatestAttemptFromSQL, org, c.Project, c.WorkItem, c.SessionID, c.LeaseID)
	queueRunFact(b, &f.machine, `SELECT m.* FROM machines m JOIN leases l ON l.organization_id=m.organization_id AND l.machine_id=m.id WHERE l.organization_id=$1 AND l.lease_id=$2`, org, c.LeaseID)
	queueRunFact(b, &f.pinned, `SELECT `+leasePolicyColumns+` FROM lease_policy_bindings WHERE organization_id=$1 AND lease_id=$2`, org, c.LeaseID)
	queueRunFact(b, &f.policy, `SELECT r.organization_id,r.project_id,r.policy_id,COALESCE(a.approved_by,r.approved_by) AS approved_by,COALESCE(a.approved_at,r.approved_at) AS approved_at,r.payload_object_key,r.payload_sha256,r.payload_bytes,r.payload_content_bytes,r.gate_github_pull_request FROM project_policies p JOIN policy_revisions r ON r.organization_id=p.organization_id AND r.project_id=p.project_id AND r.policy_id=p.policy_id LEFT JOIN policy_revision_approvals a ON a.organization_id=r.organization_id AND a.project_id=r.project_id AND a.policy_id=r.policy_id WHERE p.organization_id=$1 AND p.project_id=$2`, org, c.Project)
	queueRunFact(b, &f.latestEvent, `SELECT * FROM collaboration_events WHERE organization_id=$1 AND project_id=$2 AND attempt_id=(SELECT COALESCE(NULLIF($3,''),(SELECT id FROM native_attempts WHERE organization_id=$1 AND lease_id=$4 ORDER BY fencing_token DESC LIMIT 1))) AND attempt_id<>'' AND run_id<>'' ORDER BY sequence DESC LIMIT 1`, org, c.Project, c.AttemptID, c.LeaseID)
	b.Queue(`SELECT requested.organization_id,requested.actor_id,requested.operation,requested.command_key,COALESCE(c.request_hash,state.request_hash),COALESCE(c.created_at,state.created_at),COALESCE(c.payload_object_key,''),COALESCE(c.payload_sha256,''),COALESCE(c.payload_bytes,0),COALESCE(c.payload_content_bytes,0),COALESCE(state.response_claimed,false),COALESCE(state.response_pending,false),COALESCE(state.response_request_id,''),COALESCE(state.response_expired,false),COALESCE(state.response_replay_until_ns,0),COALESCE(state.response_reconciliation_hash,'')
FROM (SELECT $1::text organization_id,$2::text actor_id,$3::text operation,$4::text command_key) requested
LEFT JOIN native_commands c USING(organization_id,actor_id,operation,command_key)
LEFT JOIN native_command_states state USING(organization_id,actor_id,operation,command_key)
WHERE c.command_key IS NOT NULL OR state.command_key IS NOT NULL`, org, c.ActorID, c.Operation, c.Key).QueryRow(func(row pgx.Row) error {
		f.receipt.err = row.Scan(&f.receipt.value.OrganizationID, &f.receipt.value.ActorID, &f.receipt.value.Operation, &f.receipt.value.CommandKey, &f.receipt.value.RequestHash, &f.receipt.value.CreatedAt, &f.receipt.value.PayloadObjectKey, &f.receipt.value.PayloadSHA256, &f.receipt.value.PayloadBytes, &f.receipt.value.PayloadContentBytes, &f.receipt.value.ResponseClaimed, &f.receipt.value.ResponsePending, &f.receipt.value.ResponseRequestID, &f.receipt.value.ResponseExpired, &f.receipt.value.ResponseReplayUntilNs, &f.receipt.value.ResponseReconciliationHash)
		if errors.Is(f.receipt.err, pgx.ErrNoRows) {
			f.receipt.err = corestore.ErrNotFound
			return nil
		}
		return f.receipt.err
	})
	b.Queue(`SELECT sequence,request_hash FROM native_attempt_events WHERE organization_id=$1 AND attempt_id=$2 AND sequence=ANY($3::bigint[])`, org, c.AttemptID, c.Sequences).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var sequence int64
			var hash string
			if err := rows.Scan(&sequence, &hash); err != nil {
				return err
			}
			f.attemptReceipts[sequence] = hash
		}
		return rows.Err()
	})
	b.Queue(`SELECT EXISTS (
SELECT 1 FROM runner_identities r
JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id
JOIN projects p ON p.organization_id=r.organization_id AND p.id=$3 AND p.deleted_at IS NULL
WHERE r.organization_id=$1 AND r.runner_id=(SELECT runner_id FROM runner_lease_assignments WHERE organization_id=$1 AND lease_id=$2) AND r.removed_at IS NULL
AND r.expires_at>COALESCE($4::timestamptz,clock_timestamp()) AND t.scope='worker' AND t.key_kind='service' AND t.revoked_at IS NULL
AND t.created_at<=COALESCE($4::timestamptz,clock_timestamp()) AND (t.expires_at IS NULL OR t.expires_at>COALESCE($4::timestamptz,clock_timestamp()))
AND (r.scope='organization' OR EXISTS (SELECT 1 FROM token_grants g WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=p.id)))`, org, c.LeaseID, c.Project, authorityClock).QueryRow(func(row pgx.Row) error { return row.Scan(&f.runnerAllowed) })
	b.Queue(`SELECT g.organization_id,g.token_id,g.project_id FROM token_grants g JOIN runner_lease_assignments a ON a.organization_id=g.organization_id JOIN runner_identities r ON r.organization_id=a.organization_id AND r.runner_id=a.runner_id AND r.token_id=g.token_id WHERE a.organization_id=$1 AND a.lease_id=$2 AND g.project_id=$3`+host.AccessLock(), org, c.LeaseID, c.Project).QueryRow(func(row pgx.Row) error {
		var grant accessstore.TokenGrant
		err := row.Scan(&grant.OrganizationID, &grant.TokenID, &grant.ProjectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err == nil {
			host.RememberTokenGrant(grant)
		}
		return err
	})
	b.Queue(`SELECT runner_id FROM runner_lease_assignments WHERE organization_id=$1 AND lease_id=$2`, org, c.LeaseID).QueryRow(func(row pgx.Row) error {
		err := row.Scan(&f.owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	const snapshotEventsByIDsSQL = `SELECT e.* FROM (SELECT DISTINCT req.id FROM unnest($4::text[]) AS req(id)) req CROSS JOIN LATERAL (SELECT * FROM collaboration_events e WHERE e.organization_id=$1 AND e.id=req.id LIMIT 1) e WHERE e.project_id=$2 AND e.work_item_id=$3`

	if len(c.EventIDs) > 0 {
		b.Queue(snapshotEventsByIDsSQL, org, c.Project, c.WorkItem, c.EventIDs).Query(func(rows pgx.Rows) error {
			values, err := pgx.CollectRows(rows, pgx.RowToStructByName[pgquery.CollaborationEvent])
			for _, v := range values {
				f.events[v.ID] = host.EventRecord(v)
			}
			return err
		})
	}
	if c.Completion {
		queueRunFact(b, &f.completionVersion, `SELECT v.* FROM collaboration_versions v JOIN issues i ON i.organization_id=v.organization_id AND i.project_id=v.project_id AND i.native_id=v.work_item_id AND v.record_id=i.native_id AND v.revision=i.revision WHERE i.organization_id=$1 AND i.project_id=$2 AND i.native_id=$3`, org, c.Project, c.WorkItem)
		b.Queue(`SELECT EXISTS(SELECT 1 FROM attachments WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND evidence_attempt_id=$4)`, org, c.Project, c.WorkItem, c.AttemptID).QueryRow(func(row pgx.Row) error { return row.Scan(&f.hasEvidence) })
	}
	if c.SessionID > 0 {
		b.Queue(`SELECT `+host.RunnerSessionColumns()+` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND id=$3`, org, c.Project, c.SessionID).QueryRow(func(row pgx.Row) error {
			f.sessionRecord.value, f.sessionRecord.err = host.ScanRunnerSession(row)
			if errors.Is(f.sessionRecord.err, pgx.ErrNoRows) {
				f.sessionRecord.err = corestore.ErrNotFound
				return nil
			}
			return f.sessionRecord.err
		})
	}
	return f, b
}
