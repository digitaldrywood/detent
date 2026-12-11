package conversationrecords

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func Conversation(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return scanPGConversation(ctx, tx.DB.QueryRow(ctx, conversationSelect+` WHERE c.deleted_at IS NULL AND organization_id=$1 AND project_id=$2 AND id=$3`, tx.Organization, project, id))
}

func LockConversation(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id string) (conversationstore.Conversation, error) {
	return scanPGConversation(ctx, tx.DB.QueryRow(ctx, conversationSelect+` WHERE c.deleted_at IS NULL AND organization_id=$1 AND project_id=$2 AND id=$3 FOR UPDATE OF c`, tx.Organization, project, id))
}

func ConversationByID(ctx context.Context, tx pgcore.Transaction, id string) (conversationstore.Conversation, error) {
	return scanPGConversation(ctx, tx.DB.QueryRow(ctx, conversationSelect+` WHERE c.deleted_at IS NULL AND organization_id=$1 AND id=$2`, tx.Organization, id))
}

func ConversationByExecutionLease(ctx context.Context, tx pgcore.Transaction, leaseID string) (conversationstore.Conversation, error) {
	return scanPGConversation(ctx, tx.DB.QueryRow(ctx, conversationSelect+` WHERE c.deleted_at IS NULL AND organization_id=$1 AND execution_lease_id=$2`, tx.Organization, leaseID))
}

func ConversationByWorkItem(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, item string) (conversationstore.Conversation, error) {
	return scanPGConversation(ctx, tx.DB.QueryRow(ctx, conversationSelect+` WHERE c.deleted_at IS NULL AND organization_id=$1 AND project_id=$2 AND work_item_id=$3`, tx.Organization, project, item))
}

func ConversationByCreationKey(ctx context.Context, tx pgcore.Transaction, principal, key string) (conversationstore.Conversation, error) {
	return scanPGConversation(ctx, tx.DB.QueryRow(ctx, conversationSelect+` WHERE c.deleted_at IS NULL AND organization_id=$1 AND owner_principal_id=$2 AND creation_key=$3`, tx.Organization, principal, key))
}

const conversationSelect = `SELECT c.organization_id,c.project_id,c.id,c.creation_key,c.creation_hash,c.owner_principal_id,c.owner_subject,c.origin,c.title,c.visibility,c.status,
c.subject_work_item_id,c.work_item_id,c.linked_at,c.revision,c.provider_thread_id,c.provider_thread_runner_id,c.provider_thread_origin,
c.execution_json,c.event_seq,c.preferences_json,c.read_audience,c.created_at,c.updated_at,c.last_message_at,c.settled_at,c.archived,
c.content_attachment_id,c.message_count,c.execution_continuation,c.compaction_through_sequence,c.compaction_scanned_sequence,c.compaction_content_id,c.compaction_content_scanned_sequence,c.execution_status,c.execution_lease_id,c.execution_settled,c.execution_attempt_id,c.execution_run_id,c.execution_fencing_token,c.execution_runner_id,c.execution_machine_id,c.execution_thread_id,c.execution_turn_id,c.execution_resume,c.execution_can_steer,c.execution_can_interrupt,c.execution_can_answer,c.execution_can_continue,c.execution_error,c.execution_updated_at,c.preference_model,c.preference_effort,c.preference_access
FROM conversations c`

func scanPGConversation(ctx context.Context, row interface{ Scan(...any) error }) (conversationstore.Conversation, error) {
	var record conversationstore.Conversation
	var subject, workItem pgtype.Text
	var linked, lastMessage, settled pgtype.Timestamptz
	var execution, preferences []byte
	var status, lease, attempt, run, runner, machine, thread, turn, resume, failure pgtype.Text
	var executionSettled, steer, interrupt, answer, continuation pgtype.Bool
	var fence pgtype.Int8
	var executionAt pgtype.Timestamptz
	var model, effort, access pgtype.Text
	err := row.Scan(&record.OrganizationID, &record.ProjectID, &record.ID, &record.CreationKey, &record.CreationHash, &record.OwnerPrincipalID, &record.OwnerSubject, &record.Origin,
		&record.Title, &record.Visibility, &record.Status, &subject, &workItem, &linked, &record.Revision,
		&record.ProviderThreadID, &record.ProviderThreadRunnerID, &record.ProviderThreadOrigin, &execution, &record.EventSequence,
		&preferences, &record.ReadAudience, &record.CreatedAt, &record.UpdatedAt, &lastMessage, &settled, &record.Archived,
		&record.ContentReference, &record.MessageCount, &record.ExecutionContinuation, &record.Compaction.ThroughSequence, &record.Compaction.ScannedSequence, &record.Compaction.ContentReference, &record.Compaction.ContentScannedSequence, &status, &lease, &executionSettled, &attempt, &run, &fence, &runner, &machine, &thread, &turn, &resume, &steer, &interrupt, &answer, &continuation, &failure, &executionAt, &model, &effort, &access)
	if err != nil {
		return record, pgcore.MapError(ctx, err)
	}
	record.SubjectWorkItemID = subject.String
	record.WorkItemID = workItem.String
	if parsed, valid, parseErr := pgNullTime(linked); parseErr != nil {
		return record, parseErr
	} else if valid {
		record.LinkedAt = &parsed
	}
	if parsed, valid, parseErr := pgNullTime(lastMessage); parseErr != nil {
		return record, parseErr
	} else if valid {
		record.LastMessageAt = &parsed
	}
	if parsed, valid, parseErr := pgNullTime(settled); parseErr != nil {
		return record, parseErr
	} else if valid {
		record.SettledAt = &parsed
	}
	if err := json.Unmarshal(execution, &record.Execution); err != nil {
		return record, fmt.Errorf("decode conversation execution: %w", err)
	}
	if err := json.Unmarshal(preferences, &record.Preferences); err != nil {
		return record, fmt.Errorf("decode conversation preferences: %w", err)
	}
	if attempt.Valid {
		if !status.Valid || !executionSettled.Valid || !run.Valid || !fence.Valid || !runner.Valid || !machine.Valid || !thread.Valid || !turn.Valid || !resume.Valid || !steer.Valid || !interrupt.Valid || !answer.Valid || !continuation.Valid || !failure.Valid || !executionAt.Valid || executionAt.InfinityModifier != pgtype.Finite {
			return record, errors.New("conversation execution metadata is incomplete")
		}
		record.Execution = conversation.Execution{Status: conversation.ExecutionStatus(status.String), Owner: conversation.Owner{AttemptID: attempt.String, RunID: run.String, LeaseID: lease.String, FencingToken: fence.Int64, RunnerID: runner.String, MachineID: machine.String, ThreadID: thread.String, TurnID: turn.String}, Resume: resume.String, Capabilities: conversation.Capabilities{Steer: steer.Bool, Interrupt: interrupt.Bool, Answer: answer.Bool, Continue: continuation.Bool}, Error: failure.String, Settled: executionSettled.Bool, UpdatedAt: executionAt.Time}
	}
	if model.Valid {
		if !effort.Valid || !access.Valid {
			return record, errors.New("conversation preferences metadata is incomplete")
		}
		record.Preferences = conversation.Preferences{Model: model.String, ReasoningEffort: effort.String, Access: access.String}
	}
	return record, nil
}

func pgNullTime(value pgtype.Timestamptz) (time.Time, bool, error) {
	if !value.Valid {
		return time.Time{}, false, nil
	}
	if value.InfinityModifier != pgtype.Finite {
		return time.Time{}, false, errors.New("decode conversation time: infinite timestamp")
	}
	return value.Time, true, nil
}

func Conversations(ctx context.Context, tx pgcore.Transaction, filter conversationstore.ConversationQuery) (conversationstore.ConversationPage, error) {
	if filter.Limit <= 0 || filter.Limit > corestore.MaxPageSize {
		return conversationstore.ConversationPage{}, corestore.ErrInvalidPage
	}
	if filter.ProjectID != "" && len(filter.ProjectIDs) > 0 {
		return conversationstore.ConversationPage{}, corestore.ErrInvalidPage
	}
	args := []any{tx.Organization}
	where := ` WHERE c.deleted_at IS NULL AND c.organization_id=$1 AND c.origin='user' AND c.archived=false AND (c.visibility='shared' OR c.owner_principal_id=$2) AND (c.read_audience='' OR c.read_audience=$3)`
	args = append(args, filter.PrincipalID, filter.ReadAudience)
	add := func(expression string, values ...any) { where += expression; args = append(args, values...) }
	if filter.GrantCredentialID != "" {
		add(fmt.Sprintf(` AND EXISTS (
 SELECT 1 FROM api_tokens credential
 JOIN projects project ON project.organization_id=credential.organization_id AND project.id=c.project_id AND project.deleted_at IS NULL
 WHERE credential.organization_id=c.organization_id AND credential.id=$%d AND credential.revoked_at IS NULL AND credential.scope IN ('operator','admin')
 AND ((credential.scope='admin' AND NOT credential.native_only) OR EXISTS (
  SELECT 1 FROM token_grants allowed WHERE allowed.organization_id=credential.organization_id AND allowed.token_id=credential.id AND allowed.project_id=c.project_id
 )))`, len(args)+1), filter.GrantCredentialID)
	}

	if filter.ProjectID != "" {
		add(fmt.Sprintf(" AND c.project_id=$%d", len(args)+1), filter.ProjectID)
	}
	if filter.ProjectIDs != nil {
		if len(filter.ProjectIDs) == 0 {
			return conversationstore.ConversationPage{Items: []conversationstore.Conversation{}}, nil
		}
		projects := make([]string, len(filter.ProjectIDs))
		for i, id := range filter.ProjectIDs {
			projects[i] = string(id)
		}
		add(fmt.Sprintf(" AND c.project_id=ANY($%d::text[])", len(args)+1), projects)
	}
	if filter.Title != "" {
		add(fmt.Sprintf(" AND lower(c.title) LIKE $%d ESCAPE '\\'", len(args)+1), pgConversationTitlePattern(filter.Title))
	}
	if filter.SubjectWorkItemID != "" {
		add(fmt.Sprintf(" AND c.subject_work_item_id=$%d AND c.owner_principal_id=$%d AND c.visibility='private'", len(args)+1, len(args)+2), filter.SubjectWorkItemID, filter.PrincipalID)
	}
	if filter.Settled != nil {
		state := conversation.StatusActive
		if *filter.Settled {
			state = conversation.StatusSettled
		}
		add(fmt.Sprintf(" AND c.status=$%d", len(args)+1), state)
	}
	if filter.Cursor != "" {
		cursor, err := decodePGConversationCursor(filter.Cursor)
		if err != nil {
			return conversationstore.ConversationPage{}, corestore.ErrInvalidCursor
		}
		add(fmt.Sprintf(" AND (CASE WHEN c.status='settled' THEN 1 ELSE 0 END>$%d OR (CASE WHEN c.status='settled' THEN 1 ELSE 0 END=$%d AND (COALESCE(c.last_message_at,c.updated_at)<$%d OR (COALESCE(c.last_message_at,c.updated_at)=$%d AND c.id<$%d))))", len(args)+1, len(args)+2, len(args)+3, len(args)+4, len(args)+5), cursor.Settled, cursor.Settled, cursor.Activity, cursor.Activity, cursor.ID)
	}
	args = append(args, filter.Limit+1)
	rows, err := tx.DB.Query(ctx, conversationSelect+where+fmt.Sprintf(" ORDER BY CASE WHEN c.status='settled' THEN 1 ELSE 0 END,COALESCE(c.last_message_at,c.updated_at) DESC,c.id DESC LIMIT $%d", len(args)), args...)
	if err != nil {
		return conversationstore.ConversationPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.ConversationPage{Items: make([]conversationstore.Conversation, 0, filter.Limit)}
	for rows.Next() {
		record, err := scanPGConversation(ctx, rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, record)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > filter.Limit {
		page.Items = page.Items[:filter.Limit]
		last := page.Items[len(page.Items)-1]
		activity := last.UpdatedAt
		if last.LastMessageAt != nil {
			activity = *last.LastMessageAt
		}
		settled := 0
		if last.Status == conversation.StatusSettled {
			settled = 1
		}
		encoded, err := json.Marshal(pgConversationCursor{Activity: activity.UTC().Format(time.RFC3339Nano), ID: last.ID, Settled: settled})
		if err != nil {
			return page, fmt.Errorf("encode conversation cursor: %w", err)
		}
		page.Next = base64.RawURLEncoding.EncodeToString(encoded)
	}
	return page, nil
}

func LifecycleConversations(ctx context.Context, tx pgcore.Transaction, filter conversationstore.LifecycleQuery) (conversationstore.ConversationPage, error) {
	if err := checkPage(filter.Limit); err != nil {
		return conversationstore.ConversationPage{}, err
	}
	where := ` WHERE c.deleted_at IS NULL AND c.organization_id=$1`
	args := []any{tx.Organization}
	switch filter.Kind {
	case conversationstore.LifecycleRestart:
		if filter.Before.IsZero() {
			where += ` AND c.work_item_id IS NULL AND (` +
				`c.execution_status IN ('starting','running','waiting_input','interrupting')` +
				` OR EXISTS (SELECT 1 FROM conversation_messages m WHERE m.organization_id=c.organization_id AND m.conversation_id=c.id AND m.delivery IN ('sending','sent','responding'))` +
				` OR EXISTS (SELECT 1 FROM conversation_questions q WHERE q.organization_id=c.organization_id AND q.conversation_id=c.id AND q.status IN ('pending','sending'))` +
				` OR EXISTS (SELECT 1 FROM conversation_commands cmd WHERE cmd.organization_id=c.organization_id AND cmd.conversation_id=c.id AND cmd.receipt_status IN ('sending','sent','responding'))` +
				`)`
		} else {
			args = append(args, filter.Before)
			beforeArg := len(args)
			where += fmt.Sprintf(` AND c.work_item_id IS NULL AND (`+
				`(c.execution_status IN ('starting','running','waiting_input','interrupting') AND COALESCE(c.execution_updated_at,c.updated_at)<$%[1]d)`+
				` OR EXISTS (SELECT 1 FROM conversation_messages m WHERE m.organization_id=c.organization_id AND m.conversation_id=c.id AND m.delivery IN ('sending','sent','responding') AND m.updated_at<$%[1]d)`+
				` OR EXISTS (SELECT 1 FROM conversation_questions q WHERE q.organization_id=c.organization_id AND q.conversation_id=c.id AND q.status IN ('pending','sending') AND q.updated_at<$%[1]d)`+
				` OR EXISTS (SELECT 1 FROM conversation_commands cmd WHERE cmd.organization_id=c.organization_id AND cmd.conversation_id=c.id AND cmd.receipt_status IN ('sending','sent','responding') AND COALESCE(cmd.receipt_updated_at,cmd.updated_at)<$%[1]d)`+
				`)`, beforeArg)
		}
	case conversationstore.LifecycleExecution:
		where += ` AND (c.execution_status IN ('starting','running','waiting_input','interrupting') OR (c.execution_status IN ('completed','interrupted','failed','unknown') AND c.execution_settled=false AND c.execution_lease_id IS NOT NULL))`
	case conversationstore.LifecycleSettle:
		if filter.Before.IsZero() {
			return conversationstore.ConversationPage{}, corestore.ErrInvalidPage
		}
		args = append(args, filter.Before)
		where += fmt.Sprintf(` AND c.status='active' AND COALESCE(c.last_message_at,c.updated_at)<$%d AND c.execution_status IN ('idle','completed','interrupted','failed','unknown')`, len(args))
	default:
		return conversationstore.ConversationPage{}, corestore.ErrInvalidPage
	}
	if filter.AfterID != "" {
		args = append(args, filter.AfterID)
		where += fmt.Sprintf(" AND c.id>$%d", len(args))
	}
	args = append(args, filter.Limit+1)
	rows, err := tx.DB.Query(ctx, conversationSelect+where+fmt.Sprintf(" ORDER BY c.id LIMIT $%d", len(args)), args...)
	if err != nil {
		return conversationstore.ConversationPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.ConversationPage{Items: make([]conversationstore.Conversation, 0, filter.Limit)}
	for rows.Next() {
		record, err := scanPGConversation(ctx, rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, record)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > filter.Limit {
		page.Items = page.Items[:filter.Limit]
		page.Next = page.Items[len(page.Items)-1].ID
	}
	return page, nil
}

func PendingConversations(ctx context.Context, tx pgcore.Transaction, afterID string, limit int) (conversationstore.PendingConversationPage, error) {
	if err := checkPage(limit); err != nil {
		return conversationstore.PendingConversationPage{}, err
	}
	rows, err := tx.DB.Query(ctx, `WITH candidates AS MATERIALIZED (
SELECT organization_id,id,work_item_id,deleted_at FROM conversations
WHERE organization_id=$1 AND id>$2 ORDER BY id LIMIT $3
)
SELECT c.id,c.work_item_id IS NOT NULL,
c.deleted_at IS NULL AND (COALESCE(message.pending,false) OR COALESCE(command.pending,false))
FROM candidates c
LEFT JOIN LATERAL (
SELECT true AS pending FROM conversation_messages m
WHERE m.organization_id=c.organization_id AND m.conversation_id=c.id
AND m.role='user' AND m.delivery IN ('saved','queued') LIMIT 1
) message ON c.deleted_at IS NULL
LEFT JOIN LATERAL (
SELECT true AS pending FROM conversation_commands command
WHERE command.organization_id=c.organization_id AND command.conversation_id=c.id
AND command.kind='cancel' AND command.receipt_status='saved' LIMIT 1
) command ON c.deleted_at IS NULL
ORDER BY c.id`, tx.Organization, afterID, limit+1)
	if err != nil {
		return conversationstore.PendingConversationPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.PendingConversationPage{Items: make([]conversationstore.PendingConversation, 0, limit)}
	examined := 0
	boundary := ""
	for rows.Next() {
		var item conversationstore.PendingConversation
		var pending bool
		if err := rows.Scan(&item.ID, &item.Linked, &pending); err != nil {
			return page, pgcore.MapError(ctx, err)
		}
		if examined == limit {
			page.Next = boundary
			break
		}
		examined++
		boundary = item.ID
		if pending {
			page.Items = append(page.Items, item)
		}
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	return page, nil
}

type pgConversationCursor struct {
	Activity string `json:"a"`
	ID       string `json:"i"`
	Settled  int    `json:"s"`
}

func decodePGConversationCursor(value string) (pgConversationCursor, error) {
	var cursor pgConversationCursor
	data, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return cursor, err
	}
	if err := json.Unmarshal(data, &cursor); err != nil || cursor.ID == "" || cursor.Settled < 0 || cursor.Settled > 1 {
		return cursor, corestore.ErrInvalidCursor
	}
	if _, err := time.Parse(time.RFC3339Nano, cursor.Activity); err != nil {
		return cursor, err
	}
	return cursor, nil
}

func pgConversationTitlePattern(value string) string {
	pattern := "%"
	return pattern + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.ToLower(value)) + "%"
}

func Messages(ctx context.Context, tx pgcore.Transaction, id string, beforeSequence int64, limit int) (conversationstore.MessagePage, error) {
	if err := checkPage(limit); err != nil {
		return conversationstore.MessagePage{}, err
	}
	var rows pgx.Rows
	var err error
	if beforeSequence > 0 {
		rows, err = tx.DB.Query(ctx, `SELECT organization_id,conversation_id,id,seq,role,kind,text,data_json,delivery,attempt_id,thread_id,turn_id,provider_item_id,actor_json,command_key,created_at,updated_at,content_attachment_id,revision,COALESCE(text_bytes,0),stored_text_bytes,tool_name,tool_item_id,tool_status,operator_action_id,operator_action_agent,operator_action_result,actor_kind,actor_principal_id FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND seq<$3 ORDER BY seq DESC LIMIT $4`, tx.Organization, id, beforeSequence, limit+1)
	} else {
		rows, err = tx.DB.Query(ctx, `SELECT organization_id,conversation_id,id,seq,role,kind,text,data_json,delivery,attempt_id,thread_id,turn_id,provider_item_id,actor_json,command_key,created_at,updated_at,content_attachment_id,revision,COALESCE(text_bytes,0),stored_text_bytes,tool_name,tool_item_id,tool_status,operator_action_id,operator_action_agent,operator_action_result,actor_kind,actor_principal_id FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 ORDER BY seq DESC LIMIT $3`, tx.Organization, id, limit+1)
	}
	if err != nil {
		return conversationstore.MessagePage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.MessagePage{Items: make([]conversationstore.Message, 0, limit)}
	for rows.Next() {
		m, err := ScanMessage(rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, m)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > limit {
		page.Next = page.Items[limit-1].Sequence
		page.Items = page.Items[:limit]
	}
	for left, right := 0, len(page.Items)-1; left < right; left, right = left+1, right-1 {
		page.Items[left], page.Items[right] = page.Items[right], page.Items[left]
	}
	return page, nil
}

func FilteredMessages(ctx context.Context, tx pgcore.Transaction, filter conversationstore.MessageFilter) (conversationstore.MessagePage, error) {
	if err := checkPage(filter.Limit); err != nil {
		return conversationstore.MessagePage{}, err
	}
	if strings.TrimSpace(filter.ConversationID) == "" {
		return conversationstore.MessagePage{}, errors.New("conversation ID is required")
	}
	conditions := []string{"organization_id=$1", "conversation_id=$2"}
	args := []any{tx.Organization, filter.ConversationID}
	add := func(condition string, value any) {
		args = append(args, value)
		conditions = append(conditions, fmt.Sprintf(condition, len(args)))
	}
	if filter.OperatorActionID != "" {
		add("operator_action_id=$%d", filter.OperatorActionID)
	}
	if filter.OperatorResult != "" {
		add("operator_action_result=$%d", filter.OperatorResult)
	}
	if filter.AttemptID != "" {
		add("attempt_id=$%d", filter.AttemptID)
	}
	if filter.ProviderItemID != "" {
		add("provider_item_id=$%d", filter.ProviderItemID)
	}
	if filter.TurnID != "" {
		add("turn_id=$%d", filter.TurnID)
	}
	if filter.Role != "" {
		add("role=$%d", filter.Role)
	}
	if filter.Kind != "" {
		add("kind=$%d", filter.Kind)
	}
	if filter.BeforeSequence > 0 {
		add("seq<$%d", filter.BeforeSequence)
	}
	if filter.AfterSequence > 0 {
		add("seq>$%d", filter.AfterSequence)
	}
	if !filter.UpdatedBefore.IsZero() {
		add("updated_at<$%d", filter.UpdatedBefore)
	}
	if len(filter.Deliveries) > 0 {
		deliveries := make([]string, len(filter.Deliveries))
		for i, delivery := range filter.Deliveries {
			deliveries[i] = string(delivery)
		}
		args = append(args, deliveries)
		conditions = append(conditions, fmt.Sprintf("delivery=ANY($%d)", len(args)))
	}
	args = append(args, filter.Limit+1)
	order := "DESC"
	if filter.Oldest {
		order = "ASC"
	}
	query := `SELECT organization_id,conversation_id,id,seq,role,kind,text,data_json,delivery,attempt_id,thread_id,turn_id,provider_item_id,actor_json,command_key,created_at,updated_at,content_attachment_id,revision,COALESCE(text_bytes,0),stored_text_bytes,tool_name,tool_item_id,tool_status,operator_action_id,operator_action_agent,operator_action_result,actor_kind,actor_principal_id FROM conversation_messages WHERE ` + strings.Join(conditions, " AND ") + fmt.Sprintf(" ORDER BY seq %s LIMIT $%d", order, len(args))
	rows, err := tx.DB.Query(ctx, query, args...)
	if err != nil {
		return conversationstore.MessagePage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.MessagePage{Items: make([]conversationstore.Message, 0, filter.Limit)}
	for rows.Next() {
		message, err := ScanMessage(rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, message)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > filter.Limit {
		page.Next = page.Items[filter.Limit-1].Sequence
		page.Items = page.Items[:filter.Limit]
	}
	for left, right := 0, len(page.Items)-1; left < right; left, right = left+1, right-1 {
		page.Items[left], page.Items[right] = page.Items[right], page.Items[left]
	}
	return page, nil
}

func ScanMessage(row interface{ Scan(...any) error }) (conversationstore.Message, error) {
	var m conversationstore.Message
	var actor []byte
	var actorKind, actorPrincipal pgtype.Text
	var toolName, toolID, toolStatus, actionID, actionAgent, actionResult pgtype.Text
	var storedTextBytes pgtype.Int8
	err := row.Scan(&m.OrganizationID, &m.ConversationID, &m.ID, &m.Sequence, &m.Role, &m.Kind, &m.Text, &m.Data, &m.Delivery, &m.AttemptID, &m.ThreadID, &m.TurnID, &m.ProviderItemID, &actor, &m.CommandKey, &m.CreatedAt, &m.UpdatedAt, &m.ContentReference, &m.Revision, &m.TextBytes, &storedTextBytes, &toolName, &toolID, &toolStatus, &actionID, &actionAgent, &actionResult, &actorKind, &actorPrincipal)
	if err != nil {
		return m, err
	}
	m.StoredTextBytes, m.StoredTextBytesUnknown = storedTextBytes.Int64, !storedTextBytes.Valid
	if actorKind.Valid && actorKind.String != "" && actorPrincipal.Valid {
		m.Actor.Kind, m.Actor.PrincipalID = conversation.ActorKind(actorKind.String), actorPrincipal.String
	} else if err := json.Unmarshal(actor, &m.Actor); err != nil {
		return m, fmt.Errorf("decode conversation message actor: %w", err)
	}
	m.ToolName = pgStringPtr(toolName)
	m.ToolItemID = pgStringPtr(toolID)
	m.ToolStatus = pgStringPtr(toolStatus)
	m.OperatorActionID = pgStringPtr(actionID)
	m.OperatorAgent = pgStringPtr(actionAgent)
	m.OperatorResult = pgStringPtr(actionResult)
	return m, nil
}

func pgStringPtr(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	text := value.String
	return &text
}

func Message(ctx context.Context, tx pgcore.Transaction, conversationID, id string) (conversationstore.Message, error) {
	row := tx.DB.QueryRow(ctx, `SELECT organization_id,conversation_id,id,seq,role,kind,text,data_json,delivery,attempt_id,thread_id,turn_id,provider_item_id,actor_json,command_key,created_at,updated_at,content_attachment_id,revision,COALESCE(text_bytes,0),stored_text_bytes,tool_name,tool_item_id,tool_status,operator_action_id,operator_action_agent,operator_action_result,actor_kind,actor_principal_id FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND id=$3`, tx.Organization, conversationID, id)
	return ScanMessage(row)
}

func MessageByCommandKey(ctx context.Context, tx pgcore.Transaction, conversationID, key string) (conversationstore.Message, bool, error) {
	row := tx.DB.QueryRow(ctx, `SELECT organization_id,conversation_id,id,seq,role,kind,text,data_json,delivery,attempt_id,thread_id,turn_id,provider_item_id,actor_json,command_key,created_at,updated_at,content_attachment_id,revision,COALESCE(text_bytes,0),stored_text_bytes,tool_name,tool_item_id,tool_status,operator_action_id,operator_action_agent,operator_action_result,actor_kind,actor_principal_id FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND command_key=$3 ORDER BY seq LIMIT 1`, tx.Organization, conversationID, key)
	message, err := ScanMessage(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return conversationstore.Message{}, false, nil
	}
	return message, err == nil, pgcore.MapError(ctx, err)
}

func ConversationEvents(ctx context.Context, tx pgcore.Transaction, conversationID string, after int64, limit int) (conversationstore.EventPage, error) {
	if err := checkPage(limit); err != nil {
		return conversationstore.EventPage{}, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,conversation_id,seq,type,body_json,created_at,content_attachment_id FROM conversation_events WHERE organization_id=$1 AND conversation_id=$2 AND seq>$3 ORDER BY seq LIMIT $4`, tx.Organization, conversationID, after, limit+1)
	if err != nil {
		return conversationstore.EventPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.EventPage{Items: make([]conversationstore.Event, 0, limit)}
	for rows.Next() {
		var e conversationstore.Event
		if err := rows.Scan(&e.OrganizationID, &e.ConversationID, &e.Seq, &e.Type, &e.Data, &e.CreatedAt, &e.ContentReference); err != nil {
			return page, pgcore.MapError(ctx, err)
		}
		page.Items = append(page.Items, e)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > limit {
		page.Next = page.Items[limit-1].Seq
		page.Items = page.Items[:limit]
	}
	return page, nil
}

func Question(ctx context.Context, tx pgcore.Transaction, conversationID, id string) (conversationstore.Question, error) {
	row := tx.DB.QueryRow(ctx, `SELECT organization_id,conversation_id,id,message_id,request_id,attempt_id,thread_id,turn_id,status,prompts_json,answers_json,answered_by,expires_at,created_at,updated_at,content_attachment_id FROM conversation_questions WHERE organization_id=$1 AND conversation_id=$2 AND id=$3`, tx.Organization, conversationID, id)
	return scanPGQuestion(ctx, row)
}

func Questions(ctx context.Context, tx pgcore.Transaction, conversationID, attemptID string, limit int) ([]conversationstore.Question, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,conversation_id,id,message_id,request_id,attempt_id,thread_id,turn_id,status,prompts_json,answers_json,answered_by,expires_at,created_at,updated_at,content_attachment_id FROM conversation_questions WHERE organization_id=$1 AND conversation_id=$2 AND ($3='' OR attempt_id=$3) ORDER BY created_at,id LIMIT $4`, tx.Organization, conversationID, attemptID, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	out := make([]conversationstore.Question, 0, limit)
	for rows.Next() {
		q, err := scanPGQuestion(ctx, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, pgcore.MapError(ctx, rows.Err())
}

func OutstandingQuestions(ctx context.Context, tx pgcore.Transaction, conversationID, attemptID, turnID, afterID string, limit int) (conversationstore.QuestionPage, error) {
	if err := checkPage(limit); err != nil {
		return conversationstore.QuestionPage{}, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,conversation_id,id,message_id,request_id,attempt_id,thread_id,turn_id,status,prompts_json,answers_json,answered_by,expires_at,created_at,updated_at,content_attachment_id FROM conversation_questions WHERE organization_id=$1 AND conversation_id=$2 AND ($3='' OR attempt_id=$3) AND ($4='' OR turn_id=$4) AND id>$5 AND status IN ('pending','sending','sent') ORDER BY id LIMIT $6`, tx.Organization, conversationID, attemptID, turnID, afterID, limit+1)
	if err != nil {
		return conversationstore.QuestionPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.QuestionPage{Items: make([]conversationstore.Question, 0, limit)}
	for rows.Next() {
		question, err := scanPGQuestion(ctx, rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, question)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > limit {
		page.Next = page.Items[limit-1].ID
		page.Items = page.Items[:limit]
	}
	return page, nil
}

func RestartQuestions(ctx context.Context, tx pgcore.Transaction, conversationID, afterID string, before time.Time, limit int) (conversationstore.QuestionPage, error) {
	if err := checkPage(limit); err != nil {
		return conversationstore.QuestionPage{}, err
	}
	args := []any{tx.Organization, conversationID, afterID}
	where := `WHERE organization_id=$1 AND conversation_id=$2 AND id>$3 AND status IN ('pending','sending')`
	if !before.IsZero() {
		args = append(args, before)
		where += fmt.Sprintf(" AND updated_at<$%d", len(args))
	}
	args = append(args, limit+1)
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,conversation_id,id,message_id,request_id,attempt_id,thread_id,turn_id,status,prompts_json,answers_json,answered_by,expires_at,created_at,updated_at,content_attachment_id FROM conversation_questions `+where+fmt.Sprintf(" ORDER BY id LIMIT $%d", len(args)), args...)
	if err != nil {
		return conversationstore.QuestionPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.QuestionPage{Items: make([]conversationstore.Question, 0, limit)}
	for rows.Next() {
		question, err := scanPGQuestion(ctx, rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, question)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > limit {
		page.Next = page.Items[limit-1].ID
		page.Items = page.Items[:limit]
	}
	return page, nil
}

func scanPGQuestion(ctx context.Context, row interface{ Scan(...any) error }) (conversationstore.Question, error) {
	var q conversationstore.Question
	var prompts, answers []byte
	var expires pgtype.Timestamptz
	err := row.Scan(&q.OrganizationID, &q.ConversationID, &q.ID, &q.MessageID, &q.RequestID, &q.Owner.AttemptID, &q.Owner.ThreadID, &q.Owner.TurnID, &q.Status, &prompts, &answers, &q.AnsweredBy, &expires, &q.CreatedAt, &q.UpdatedAt, &q.ContentReference)
	if err != nil {
		return q, pgcore.MapError(ctx, err)
	}
	if err = json.Unmarshal(prompts, &q.Prompts); err != nil {
		return q, fmt.Errorf("decode question prompts: %w", err)
	}
	if err = json.Unmarshal(answers, &q.Answers); err != nil {
		return q, fmt.Errorf("decode question answers: %w", err)
	}
	if expires.Valid {
		q.ExpiresAt = &expires.Time
	}
	return q, nil
}

func Command(ctx context.Context, tx pgcore.Transaction, conversationID, key string) (conversationstore.Command, bool, error) {
	c, err := scanPGConversationCommand(ctx, tx.DB.QueryRow(ctx, `SELECT organization_id,conversation_id,key,kind,request_hash,receipt_json,created_at,updated_at,content_attachment_id,target_turn_id,receipt_status,receipt_key,receipt_kind,receipt_message_id,receipt_question_id,receipt_error_code,receipt_error_message,receipt_updated_at FROM conversation_commands WHERE organization_id=$1 AND conversation_id=$2 AND key=$3`, tx.Organization, conversationID, key))
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, corestore.ErrNotFound) {
		return c, false, nil
	}
	return c, err == nil, err
}

func scanPGConversationCommand(ctx context.Context, row interface{ Scan(...any) error }) (conversationstore.Command, error) {
	var c conversationstore.Command
	var receipt []byte
	var status, key, kind, message, question, code, failure pgtype.Text
	var updated pgtype.Timestamptz
	if err := row.Scan(&c.OrganizationID, &c.ConversationID, &c.Key, &c.Kind, &c.RequestHash, &receipt, &c.CreatedAt, &c.UpdatedAt, &c.ContentReference, &c.TargetTurnID, &status, &key, &kind, &message, &question, &code, &failure, &updated); err != nil {
		return c, pgcore.MapError(ctx, err)
	}
	if err := json.Unmarshal(receipt, &c.Receipt); err != nil {
		return c, fmt.Errorf("decode command receipt: %w", err)
	}
	if key.Valid {
		if !status.Valid || !kind.Valid || !message.Valid || !question.Valid || !updated.Valid || updated.InfinityModifier != pgtype.Finite || code.Valid != failure.Valid {
			return c, errors.New("conversation receipt metadata is incomplete")
		}
		c.Receipt = conversation.Receipt{Key: key.String, Kind: conversation.CommandKind(kind.String), Status: conversation.Delivery(status.String), MessageID: message.String, QuestionID: question.String, UpdatedAt: updated.Time}
		if code.Valid {
			c.Receipt.Error = &conversation.ReceiptError{Code: code.String, Message: failure.String}
		}
	}
	return c, nil
}

func PendingCommands(ctx context.Context, tx pgcore.Transaction, conversationID, afterKey string, before time.Time, limit int) (conversationstore.CommandPage, error) {
	return pendingConversationCommands(ctx, tx, conversationID, afterKey, before, limit, false)
}

func PendingCoordinatorCommands(ctx context.Context, tx pgcore.Transaction, conversationID, afterKey string, limit int) (conversationstore.CommandPage, error) {
	return pendingConversationCommands(ctx, tx, conversationID, afterKey, time.Time{}, limit, true)
}

func pendingConversationCommands(ctx context.Context, tx pgcore.Transaction, conversationID, afterKey string, before time.Time, limit int, coordinator bool) (conversationstore.CommandPage, error) {
	if err := checkPage(limit); err != nil {
		return conversationstore.CommandPage{}, err
	}
	var predicate string
	var args []any
	if coordinator {
		predicate = "kind='cancel' AND receipt_status='saved' ORDER BY key LIMIT $4"
		args = []any{tx.Organization, conversationID, afterKey, limit + 1}
	} else {
		args = []any{tx.Organization, conversationID, afterKey, []string{"sending", "sent", "responding"}}
		predicate = "receipt_status=ANY($4)"
		if !before.IsZero() {
			args = append(args, before)
			predicate += fmt.Sprintf(" AND COALESCE(receipt_updated_at,updated_at)<$%d", len(args))
		}
		args = append(args, limit+1)
		predicate += fmt.Sprintf(" ORDER BY key LIMIT $%d", len(args))
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,conversation_id,key,kind,request_hash,receipt_json,created_at,updated_at,content_attachment_id,target_turn_id,receipt_status,receipt_key,receipt_kind,receipt_message_id,receipt_question_id,receipt_error_code,receipt_error_message,receipt_updated_at FROM conversation_commands WHERE organization_id=$1 AND conversation_id=$2 AND key>$3 AND `+predicate, args...)
	if err != nil {
		return conversationstore.CommandPage{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	page := conversationstore.CommandPage{Items: make([]conversationstore.Command, 0, limit)}
	for rows.Next() {
		command, err := scanPGConversationCommand(ctx, rows)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, command)
	}
	if err := rows.Err(); err != nil {
		return page, pgcore.MapError(ctx, err)
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.Next = page.Items[len(page.Items)-1].Key
	}
	return page, nil
}

func TurnBatch(ctx context.Context, tx pgcore.Transaction, attemptID, batchKey string) (int64, bool, error) {
	var sequence int64
	err := tx.DB.QueryRow(ctx, `SELECT event_seq FROM conversation_turn_batches WHERE organization_id=$1 AND attempt_id=$2 AND batch_key=$3`, tx.Organization, attemptID, batchKey).Scan(&sequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, pgcore.MapError(ctx, err)
	}
	return sequence, true, nil
}

func HasConversationStart(ctx context.Context, tx pgcore.Transaction, conversationID string) (bool, error) {
	var exists bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_starts WHERE organization_id=$1 AND conversation_id=$2)`, tx.Organization, conversationID).Scan(&exists)
	return exists, pgcore.MapError(ctx, err)
}

func MessageReferences(ctx context.Context, tx pgcore.Transaction, conversationID, messageID string) ([]conversationstore.MessageReference, error) {
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,conversation_id,message_id,position,target_kind,target_id,label,created_at FROM message_references WHERE organization_id=$1 AND conversation_id=$2 AND message_id=$3 ORDER BY position`, tx.Organization, conversationID, messageID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	out := []conversationstore.MessageReference{}
	for rows.Next() {
		var r conversationstore.MessageReference
		if err := rows.Scan(&r.OrganizationID, &r.ConversationID, &r.MessageID, &r.Position, &r.Kind, &r.TargetID, &r.Label, &r.CreatedAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		out = append(out, r)
	}
	return out, pgcore.MapError(ctx, rows.Err())
}

func ToolRevisions(ctx context.Context, tx pgcore.Transaction, conversationID, messageID string, limit int) ([]conversationstore.ToolRevision, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT organization_id,conversation_id,message_id,revision,text,tool,item_id,status,content_attachment_id FROM conversation_tool_revisions WHERE organization_id=$1 AND conversation_id=$2 AND message_id=$3 ORDER BY revision DESC LIMIT $4`, tx.Organization, conversationID, messageID, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	out := []conversationstore.ToolRevision{}
	for rows.Next() {
		var r conversationstore.ToolRevision
		if err := rows.Scan(&r.OrganizationID, &r.ConversationID, &r.MessageID, &r.Revision, &r.Text, &r.Tool, &r.ItemID, &r.Status, &r.ContentReference); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		out = append(out, r)
	}
	return out, pgcore.MapError(ctx, rows.Err())
}

func PendingUserMessages(ctx context.Context, tx pgcore.Transaction, conversationID string) (int, error) {
	var pending int
	err := tx.DB.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2 AND role='user' AND delivery IN ('saved','queued','sending')`, tx.Organization, conversationID).Scan(&pending)
	return pending, pgcore.MapError(ctx, err)
}

func ConversationContent(ctx context.Context, tx pgcore.Transaction, id string) (conversationstore.ContentObject, error) {
	var object conversationstore.ContentObject
	var ref attachment.ArchiveReference
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,id,archive_id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at FROM conversation_content_objects WHERE organization_id=$1 AND id=$2`, tx.Organization, id).Scan(
		&object.OrganizationID, &object.ID, &object.ArchiveID, &ref.Key, &ref.SHA256, &ref.CompressedSize, &ref.UncompressedSize, &ref.Codec, &ref.SchemaVersion, &ref.Kind, &ref.Retention, &ref.BindingID, &ref.CustomerOwned, &object.CreatedAt)
	if err != nil {
		return object, pgcore.MapError(ctx, err)
	}
	object.Reference = ref
	if err := ref.Validate(string(tx.Organization)); err != nil {
		return conversationstore.ContentObject{}, corestore.ErrInvalidPage
	}
	return object, nil
}

func PutConversationContent(ctx context.Context, tx pgcore.Transaction, archives ArchiveHost, object conversationstore.ContentObject) error {
	if err := tx.CheckOrganization(object.OrganizationID); err != nil {
		return err
	}
	if err := object.Reference.Validate(string(tx.Organization)); err != nil || object.ID != ContentID(string(tx.Organization), object.Reference) || object.CreatedAt.IsZero() {
		return corestore.ErrInvalidPage
	}
	ref := object.Reference
	archiveObject, err := archives.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: object.OrganizationID, ID: object.ID, Reference: ref, CreatedAt: object.CreatedAt})
	if err != nil {
		return err
	}
	object.ArchiveID = archiveObject.ID
	_, err = tx.DB.Exec(ctx, `INSERT INTO conversation_content_objects (organization_id,id,archive_id,object_key,sha256,compressed_size,uncompressed_size,codec,schema_version,kind,retention,binding_id,customer_owned,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) ON CONFLICT (organization_id,id) DO NOTHING`, object.OrganizationID, object.ID, object.ArchiveID, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, ref.Codec, ref.SchemaVersion, ref.Kind, ref.Retention, ref.BindingID, ref.CustomerOwned, object.CreatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if err := archives.AddArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: object.OrganizationID, ArchiveID: object.ArchiveID, Kind: "conversation-content", ID: object.ID, CreatedAt: object.CreatedAt}); err != nil {
		return err
	}
	stored, err := ConversationContent(ctx, tx, object.ID)
	if err != nil {
		return err
	}
	if stored.Reference != ref || stored.ArchiveID != object.ArchiveID {
		return corestore.ErrUniqueViolation
	}
	return nil
}

func ContentID(organization string, ref attachment.ArchiveReference) string {
	return "att_" + artifact.Digest([]byte(organization + "\n" + ref.Key))[:32]
}

func CreateConversation(ctx context.Context, tx pgcore.Transaction, c conversationstore.Conversation) (conversationstore.Conversation, error) {
	if err := tx.CheckOrganization(c.OrganizationID); err != nil {
		return c, err
	}
	if err := validatePGConversation(&c); err != nil {
		return c, err
	}
	execution, err := json.Marshal(c.Execution)
	if err != nil {
		return c, err
	}
	preferences, err := json.Marshal(c.Preferences)
	if err != nil {
		return c, err
	}
	if c.ContentReference != "" {
		execution, preferences = []byte(`{}`), []byte(`{}`)
	}
	_, err = tx.DB.Exec(ctx, `INSERT INTO conversations (organization_id,id,creation_key,creation_hash,project_id,owner_principal_id,owner_subject,origin,title,visibility,status,subject_work_item_id,work_item_id,linked_at,revision,provider_thread_id,provider_thread_runner_id,provider_thread_origin,execution_json,execution_status,execution_lease_id,execution_settled,event_seq,preferences_json,read_audience,created_at,updated_at,last_message_at,settled_at,archived,content_attachment_id,execution_continuation,execution_attempt_id,execution_run_id,execution_fencing_token,execution_runner_id,execution_machine_id,execution_thread_id,execution_turn_id,execution_resume,execution_can_steer,execution_can_interrupt,execution_can_answer,execution_can_continue,execution_error,execution_updated_at,preference_model,preference_effort,preference_access) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,NULLIF($12,''),NULLIF($13,''),$14,$15,$16,$17,$18,$19,$20,NULLIF($21,''),$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,$43,$44,$45,$46,$47,$48,$49)`, c.OrganizationID, c.ID, c.CreationKey, c.CreationHash, c.ProjectID, c.OwnerPrincipalID, c.OwnerSubject, c.Origin, c.Title, c.Visibility, c.Status, c.SubjectWorkItemID, c.WorkItemID, c.LinkedAt, c.Revision, c.ProviderThreadID, c.ProviderThreadRunnerID, c.ProviderThreadOrigin, string(execution), c.Execution.Status, c.Execution.Owner.LeaseID, c.Execution.Settled, c.EventSequence, string(preferences), c.ReadAudience, c.CreatedAt, c.UpdatedAt, c.LastMessageAt, c.SettledAt, c.Archived, c.ContentReference, c.ExecutionContinuation, c.Execution.Owner.AttemptID, c.Execution.Owner.RunID, c.Execution.Owner.FencingToken, c.Execution.Owner.RunnerID, c.Execution.Owner.MachineID, c.Execution.Owner.ThreadID, c.Execution.Owner.TurnID, c.Execution.Resume, c.Execution.Capabilities.Steer, c.Execution.Capabilities.Interrupt, c.Execution.Capabilities.Answer, c.Execution.Capabilities.Continue, c.Execution.Error, c.Execution.UpdatedAt, c.Preferences.Model, c.Preferences.ReasoningEffort, c.Preferences.Access)
	if err != nil {
		return c, pgcore.MapError(ctx, err)
	}
	return c, nil
}

func UpdateConversation(ctx context.Context, tx pgcore.Transaction, c conversationstore.Conversation, expected int64) (conversationstore.Conversation, error) {
	if err := tx.CheckOrganization(c.OrganizationID); err != nil {
		return c, err
	}
	if err := validatePGConversation(&c); err != nil {
		return c, err
	}
	execution, err := json.Marshal(c.Execution)
	if err != nil {
		return c, err
	}
	preferences, err := json.Marshal(c.Preferences)
	if err != nil {
		return c, err
	}
	if c.ContentReference != "" {
		execution, preferences = []byte(`{}`), []byte(`{}`)
	}
	err = tx.DB.QueryRow(ctx, `UPDATE conversations SET owner_principal_id=$1,owner_subject=$2,title=$3,visibility=$4,status=$5,subject_work_item_id=NULLIF($6,''),work_item_id=NULLIF($7,''),linked_at=$8,revision=revision+1,provider_thread_id=$9,provider_thread_runner_id=$10,provider_thread_origin=$11,execution_json=$12,execution_status=$13,execution_lease_id=NULLIF($14,''),execution_settled=$15,preferences_json=$16,read_audience=$17,updated_at=$18,last_message_at=$19,settled_at=$20,archived=$21,content_attachment_id=$22,execution_continuation=$23,execution_attempt_id=$28,execution_run_id=$29,execution_fencing_token=$30,execution_runner_id=$31,execution_machine_id=$32,execution_thread_id=$33,execution_turn_id=$34,execution_resume=$35,execution_can_steer=$36,execution_can_interrupt=$37,execution_can_answer=$38,execution_can_continue=$39,execution_error=$40,execution_updated_at=$41,preference_model=$42,preference_effort=$43,preference_access=$44 WHERE organization_id=$24 AND project_id=$25 AND id=$26 AND revision=$27 RETURNING revision,event_seq`, c.OwnerPrincipalID, c.OwnerSubject, c.Title, c.Visibility, c.Status, c.SubjectWorkItemID, c.WorkItemID, c.LinkedAt, c.ProviderThreadID, c.ProviderThreadRunnerID, c.ProviderThreadOrigin, string(execution), c.Execution.Status, c.Execution.Owner.LeaseID, c.Execution.Settled, string(preferences), c.ReadAudience, c.UpdatedAt, c.LastMessageAt, c.SettledAt, c.Archived, c.ContentReference, c.ExecutionContinuation, c.OrganizationID, c.ProjectID, c.ID, expected, c.Execution.Owner.AttemptID, c.Execution.Owner.RunID, c.Execution.Owner.FencingToken, c.Execution.Owner.RunnerID, c.Execution.Owner.MachineID, c.Execution.Owner.ThreadID, c.Execution.Owner.TurnID, c.Execution.Resume, c.Execution.Capabilities.Steer, c.Execution.Capabilities.Interrupt, c.Execution.Capabilities.Answer, c.Execution.Capabilities.Continue, c.Execution.Error, c.Execution.UpdatedAt, c.Preferences.Model, c.Preferences.ReasoningEffort, c.Preferences.Access).Scan(&c.Revision, &c.EventSequence)
	if err != nil {
		return c, pgcore.Updated(ctx, err)
	}
	return c, nil
}

func CreateMessage(ctx context.Context, tx pgcore.Transaction, m conversationstore.Message) (conversationstore.Message, error) {
	if err := tx.CheckOrganization(m.OrganizationID); err != nil {
		return m, err
	}
	if err := validatePGMessage(&m); err != nil {
		return m, err
	}
	if m.Sequence != 0 {
		return m, corestore.ErrInvalidPage
	}
	var lockedID string
	if err := tx.DB.QueryRow(ctx, `SELECT id FROM conversations WHERE organization_id=$1 AND id=$2 FOR UPDATE`, m.OrganizationID, m.ConversationID).Scan(&lockedID); err != nil {
		return m, pgcore.MapError(ctx, err)
	}
	if err := tx.DB.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0)+1 FROM conversation_messages WHERE organization_id=$1 AND conversation_id=$2`, m.OrganizationID, m.ConversationID).Scan(&m.Sequence); err != nil {
		return m, pgcore.MapError(ctx, err)
	}
	actor, err := json.Marshal(m.Actor)
	if err != nil {
		return m, err
	}
	if m.ContentReference != "" {
		actor = []byte(`{}`)
	}
	if len(m.Data) == 0 {
		m.Data = json.RawMessage(`{}`)
	}
	if m.Revision == 0 {
		m.Revision = 1
	}
	err = tx.DB.QueryRow(ctx, `INSERT INTO conversation_messages (organization_id,conversation_id,id,seq,role,kind,text,data_json,delivery,attempt_id,thread_id,turn_id,provider_item_id,actor_json,command_key,created_at,updated_at,content_attachment_id,revision,text_bytes,stored_text_bytes,tool_name,tool_item_id,tool_status,operator_action_id,operator_action_agent,operator_action_result,actor_kind,actor_principal_id) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29) RETURNING revision`, m.OrganizationID, m.ConversationID, m.ID, m.Sequence, m.Role, m.Kind, m.Text, string(m.Data), m.Delivery, m.AttemptID, m.ThreadID, m.TurnID, m.ProviderItemID, string(actor), m.CommandKey, m.CreatedAt, m.UpdatedAt, m.ContentReference, m.Revision, m.TextBytes, m.StoredTextBytes, m.ToolName, m.ToolItemID, m.ToolStatus, m.OperatorActionID, m.OperatorAgent, m.OperatorResult, m.Actor.Kind, m.Actor.PrincipalID).Scan(&m.Revision)
	if err != nil {
		return m, pgcore.MapError(ctx, err)
	}
	return m, nil
}

func UpdateMessage(ctx context.Context, tx pgcore.Transaction, m conversationstore.Message, expected int64) (conversationstore.Message, error) {
	if err := tx.CheckOrganization(m.OrganizationID); err != nil {
		return m, err
	}
	if err := validatePGMessage(&m); err != nil {
		return m, err
	}
	actor, err := json.Marshal(m.Actor)
	if err != nil {
		return m, err
	}
	if m.ContentReference != "" {
		actor = []byte(`{}`)
	}
	if len(m.Data) == 0 {
		m.Data = json.RawMessage(`{}`)
	}
	err = tx.DB.QueryRow(ctx, `WITH locked_conversation AS MATERIALIZED (
 SELECT id FROM conversations WHERE organization_id=$22 AND id=$23 FOR UPDATE
), previous AS MATERIALIZED (
 SELECT m.delivery FROM conversation_messages m JOIN locked_conversation c ON c.id=m.conversation_id
 WHERE m.organization_id=$22 AND m.conversation_id=$23 AND m.id=$24 AND m.revision=$25 FOR UPDATE OF m
), changed AS (
UPDATE conversation_messages SET role=$1,kind=$2,text=$3,data_json=$4,delivery=$5,attempt_id=$6,thread_id=$7,turn_id=$8,provider_item_id=$9,actor_json=$10,command_key=$11,updated_at=$12,content_attachment_id=$13,revision=revision+1,text_bytes=$14,stored_text_bytes=$15,tool_name=$16,tool_item_id=$17,tool_status=$18,operator_action_id=$19,operator_action_agent=$20,operator_action_result=$21,actor_kind=$26,actor_principal_id=$27 WHERE organization_id=$22 AND conversation_id=$23 AND id=$24 AND revision=$25 AND EXISTS (SELECT 1 FROM previous) RETURNING revision
), invalidated AS (
 UPDATE conversations c SET
 compaction_content_scanned_sequence=LEAST(c.compaction_content_scanned_sequence,e.before_delta),
 compaction_scanned_sequence=LEAST(c.compaction_scanned_sequence,e.before_delta)
 FROM (SELECT seq-1 AS before_delta FROM conversation_events WHERE organization_id=$22 AND conversation_id=$23 AND message_id=$24 AND type='message.delta' ORDER BY seq LIMIT 1) e
 WHERE c.organization_id=$22 AND c.id=$23 AND $5 IN ('delivered','completed','interrupted','failed','rejected','unknown')
 AND EXISTS (SELECT 1 FROM previous WHERE delivery NOT IN ('delivered','completed','interrupted','failed','rejected','unknown'))
 AND EXISTS (SELECT 1 FROM changed)
 RETURNING c.id
)
SELECT revision FROM changed`, m.Role, m.Kind, m.Text, string(m.Data), m.Delivery, m.AttemptID, m.ThreadID, m.TurnID, m.ProviderItemID, string(actor), m.CommandKey, m.UpdatedAt, m.ContentReference, m.TextBytes, m.StoredTextBytes, m.ToolName, m.ToolItemID, m.ToolStatus, m.OperatorActionID, m.OperatorAgent, m.OperatorResult, m.OrganizationID, m.ConversationID, m.ID, expected, m.Actor.Kind, m.Actor.PrincipalID).Scan(&m.Revision)
	if err != nil {
		return m, pgcore.Updated(ctx, err)
	}
	return m, nil
}

func UpsertQuestion(ctx context.Context, tx pgcore.Transaction, q conversationstore.Question) error {
	if err := tx.CheckOrganization(q.OrganizationID); err != nil {
		return err
	}
	if err := conversation.ValidateQuestionID(q.ID); err != nil || !q.Status.Valid() || q.ConversationID == "" {
		return corestore.ErrInvalidPage
	}
	prompts, err := json.Marshal(q.Prompts)
	if err != nil {
		return err
	}
	answers, err := json.Marshal(q.Answers)
	if err != nil {
		return err
	}
	if q.ContentReference != "" {
		prompts, answers = []byte(`[]`), []byte(`{}`)
	}
	_, err = tx.DB.Exec(ctx, `INSERT INTO conversation_questions (organization_id,conversation_id,id,message_id,request_id,attempt_id,thread_id,turn_id,status,prompts_json,answers_json,answered_by,expires_at,created_at,updated_at,content_attachment_id) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) ON CONFLICT (organization_id,conversation_id,id) DO UPDATE SET message_id=excluded.message_id,request_id=excluded.request_id,attempt_id=excluded.attempt_id,thread_id=excluded.thread_id,turn_id=excluded.turn_id,status=excluded.status,prompts_json=excluded.prompts_json,answers_json=excluded.answers_json,answered_by=excluded.answered_by,expires_at=excluded.expires_at,updated_at=excluded.updated_at,content_attachment_id=excluded.content_attachment_id`, q.OrganizationID, q.ConversationID, q.ID, q.MessageID, q.RequestID, q.Owner.AttemptID, q.Owner.ThreadID, q.Owner.TurnID, q.Status, string(prompts), string(answers), q.AnsweredBy, q.ExpiresAt, q.CreatedAt, q.UpdatedAt, q.ContentReference)
	return pgcore.MapError(ctx, err)
}

func ReserveCommand(ctx context.Context, tx pgcore.Transaction, c conversationstore.Command) (conversationstore.Command, bool, error) {
	if err := tx.CheckOrganization(c.OrganizationID); err != nil {
		return c, false, err
	}
	if strings.TrimSpace(c.Key) == "" || len(c.Key) > conversation.MaxCommandKeyBytes || !c.Kind.Valid() || !c.Receipt.Status.Valid() {
		return c, false, corestore.ErrInvalidPage
	}
	receipt, err := json.Marshal(c.Receipt)
	if err != nil {
		return c, false, err
	}
	var errorCode, errorMessage any
	if c.Receipt.Error != nil {
		errorCode, errorMessage = c.Receipt.Error.Code, c.Receipt.Error.Message
	}
	if c.ContentReference != "" {
		receipt = []byte(`{}`)
	}
	result, err := tx.DB.Exec(ctx, `INSERT INTO conversation_commands (organization_id,conversation_id,key,kind,request_hash,receipt_json,created_at,updated_at,content_attachment_id,receipt_status,target_turn_id,receipt_key,receipt_kind,receipt_message_id,receipt_question_id,receipt_error_code,receipt_error_message,receipt_updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18) ON CONFLICT (organization_id,conversation_id,key) DO NOTHING`, c.OrganizationID, c.ConversationID, c.Key, c.Kind, c.RequestHash, string(receipt), c.CreatedAt, c.UpdatedAt, c.ContentReference, c.Receipt.Status, c.TargetTurnID, c.Receipt.Key, c.Receipt.Kind, c.Receipt.MessageID, c.Receipt.QuestionID, errorCode, errorMessage, c.Receipt.UpdatedAt)
	if err != nil {
		return c, false, pgcore.MapError(ctx, err)
	}
	inserted := result.RowsAffected()
	stored, ok, readErr := Command(ctx, tx, c.ConversationID, c.Key)
	if readErr != nil {
		return c, false, readErr
	}
	if !ok {
		return c, false, corestore.ErrNotFound
	}
	if stored.RequestHash != c.RequestHash {
		return stored, false, corestore.ErrUniqueViolation
	}
	return stored, inserted == 1, nil
}

func UpdateCommand(ctx context.Context, tx pgcore.Transaction, c conversationstore.Command) error {
	if err := tx.CheckOrganization(c.OrganizationID); err != nil {
		return err
	}
	receipt, err := json.Marshal(c.Receipt)
	if err != nil {
		return err
	}
	var errorCode, errorMessage any
	if c.Receipt.Error != nil {
		errorCode, errorMessage = c.Receipt.Error.Code, c.Receipt.Error.Message
	}
	if c.ContentReference != "" {
		receipt = []byte(`{}`)
	}
	result, err := tx.DB.Exec(ctx, `UPDATE conversation_commands SET receipt_json=$1,receipt_status=$2,updated_at=$3,content_attachment_id=$4,receipt_key=$8,receipt_kind=$9,receipt_message_id=$10,receipt_question_id=$11,receipt_error_code=$12,receipt_error_message=$13,receipt_updated_at=$14 WHERE organization_id=$5 AND conversation_id=$6 AND key=$7`, string(receipt), c.Receipt.Status, c.UpdatedAt, c.ContentReference, c.OrganizationID, c.ConversationID, c.Key, c.Receipt.Key, c.Receipt.Kind, c.Receipt.MessageID, c.Receipt.QuestionID, errorCode, errorMessage, c.Receipt.UpdatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	if count == 0 {
		return corestore.ErrNotFound
	}
	return nil
}

func AppendConversationEvent(ctx context.Context, tx pgcore.Transaction, e conversationstore.Event) (conversationstore.Event, error) {
	if err := tx.CheckOrganization(e.OrganizationID); err != nil {
		return e, err
	}
	if len(e.Data) == 0 {
		e.Data = json.RawMessage(`{}`)
	}
	if !e.Type.Valid() || !json.Valid(e.Data) {
		return e, corestore.ErrInvalidPage
	}
	metadata, group, err := conversationEventMetadataArguments(e)
	if err != nil {
		return e, err
	}
	counter := `UPDATE conversations SET event_seq=event_seq+1 WHERE organization_id=$1 AND id=$2 RETURNING event_seq`
	counterArgs := []any{e.OrganizationID, e.ConversationID}
	switch e.Type {
	case conversation.EventMessageUpdated, conversation.EventExecutionUpdated:
		if group != "" {
			counter = `UPDATE conversations SET event_seq=event_seq+1,compaction_scanned_sequence=LEAST(compaction_scanned_sequence,COALESCE((SELECT seq-1 FROM conversation_events WHERE organization_id=$1 AND conversation_id=$2 AND type=$3 AND compaction_group_key=$4 ORDER BY seq DESC LIMIT 1),compaction_scanned_sequence)) WHERE organization_id=$1 AND id=$2 RETURNING event_seq`
			counterArgs = append(counterArgs, e.Type, group)
		}
	case conversation.EventConversationUpdated:
		counter = `UPDATE conversations SET event_seq=event_seq+1,compaction_scanned_sequence=LEAST(compaction_scanned_sequence,COALESCE((SELECT seq-1 FROM conversation_events WHERE organization_id=$1 AND conversation_id=$2 AND type=$3 ORDER BY seq DESC LIMIT 1),compaction_scanned_sequence)) WHERE organization_id=$1 AND id=$2 RETURNING event_seq`
		counterArgs = append(counterArgs, e.Type)
	}
	err = tx.DB.QueryRow(ctx, counter, counterArgs...).Scan(&e.Seq)
	if err != nil {
		return e, pgcore.Updated(ctx, err)
	}
	body := e.Data
	if e.ContentReference != "" {
		body = json.RawMessage(`{}`)
	}
	args := append([]any{e.OrganizationID, e.ConversationID, e.Seq, e.Type, string(body), e.CreatedAt, e.ContentReference}, metadata...)
	_, err = tx.DB.Exec(ctx, `INSERT INTO conversation_events (organization_id,conversation_id,seq,type,body_json,created_at,content_attachment_id,query_metadata_version,
message_id,object_id,message_role,message_kind,attempt_id,execution_status,thread_id,turn_id,snapshot_title,snapshot_visibility,snapshot_status,snapshot_subject_work_item_id,snapshot_work_item_id,snapshot_linked_at,delta_offset,delta_bytes,message_revision,snapshot_preferences_key,snapshot_model,snapshot_effort,snapshot_access,compaction_group_key)
VALUES ($1,$2,$3,$4,$5,$6,$7,1,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29)`, args...)
	return e, pgcore.MapError(ctx, err)
}

func RecordStart(ctx context.Context, tx pgcore.Transaction, attemptID, conversationID string, at time.Time) error {
	if attemptID == "" || conversationID == "" {
		return corestore.ErrInvalidPage
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO conversation_starts (organization_id,attempt_id,conversation_id,created_at) VALUES ($1,$2,$3,$4)`, tx.Organization, attemptID, conversationID, at)
	return pgcore.MapError(ctx, err)
}

func RecordAudience(ctx context.Context, tx pgcore.Transaction, conversationID, actor string, from, to conversation.Visibility, at time.Time) error {
	if conversationID == "" || actor == "" || !from.Valid() || !to.Valid() || from == to {
		return corestore.ErrInvalidPage
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO conversation_audience_events (organization_id,id,conversation_id,actor_principal_id,from_visibility,to_visibility,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`, tx.Organization, conversation.NewMessageID(), conversationID, actor, from, to, at)
	return pgcore.MapError(ctx, err)
}

func RecordTurnBatch(ctx context.Context, tx pgcore.Transaction, attemptID, batchKey string, eventSequence int64, at time.Time) error {
	if attemptID == "" || batchKey == "" || len(batchKey) > 128 || eventSequence < 0 {
		return corestore.ErrInvalidPage
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO conversation_turn_batches (organization_id,attempt_id,batch_key,event_seq,created_at) VALUES ($1,$2,$3,$4,$5)`, tx.Organization, attemptID, batchKey, eventSequence, at)
	return pgcore.MapError(ctx, err)
}

func PruneTerminalTurnBatches(ctx context.Context, tx pgcore.Transaction, now time.Time, limit int) (int64, error) {
	if now.IsZero() || limit < 1 {
		return 0, corestore.ErrInvalidPage
	}
	result, err := tx.DB.Exec(ctx, `DELETE FROM conversation_turn_batches b USING (
SELECT t.attempt_id,t.batch_key FROM conversation_turn_batches t
JOIN native_attempts a ON a.organization_id=t.organization_id AND a.id=t.attempt_id
JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
WHERE t.organization_id=$1 AND (a.status<>'running' OR l.released_at IS NOT NULL OR l.expires_at<=$2)
LIMIT $3) retired
WHERE b.organization_id=$1 AND b.attempt_id=retired.attempt_id AND b.batch_key=retired.batch_key`, tx.Organization, now, limit)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	return result.RowsAffected(), nil
}

func ReplaceMessageReferences(ctx context.Context, tx pgcore.Transaction, conversationID, messageID string, references []conversationstore.MessageReference, at time.Time) error {
	if len(references) > conversation.MaxReferences {
		return corestore.ErrInvalidPage
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM message_references WHERE organization_id=$1 AND conversation_id=$2 AND message_id=$3`, tx.Organization, conversationID, messageID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for position, r := range references {
		if r.OrganizationID != tx.Organization {
			return corestore.ErrTenantMismatch
		}
		if r.ConversationID != conversationID || r.MessageID != messageID || r.TargetID == "" || (r.Kind != conversation.ReferenceIssue && r.Kind != conversation.ReferenceConversation) {
			return corestore.ErrInvalidPage
		}
		r.Position = int64(position)
		if _, err := tx.DB.Exec(ctx, `INSERT INTO message_references (organization_id,conversation_id,message_id,position,target_kind,target_id,label,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, r.OrganizationID, r.ConversationID, r.MessageID, r.Position, r.Kind, r.TargetID, r.Label, at); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func PutToolRevision(ctx context.Context, tx pgcore.Transaction, r conversationstore.ToolRevision) error {
	if err := tx.CheckOrganization(r.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO conversation_tool_revisions (organization_id,conversation_id,message_id,revision,text,tool,item_id,status,content_attachment_id) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (organization_id,conversation_id,message_id,revision) DO UPDATE SET text=excluded.text,tool=excluded.tool,item_id=excluded.item_id,status=excluded.status,content_attachment_id=excluded.content_attachment_id`, r.OrganizationID, r.ConversationID, r.MessageID, r.Revision, r.Text, r.Tool, r.ItemID, r.Status, r.ContentReference)
	return pgcore.MapError(ctx, err)
}

func validatePGConversation(c *conversationstore.Conversation) error {
	if c.OrganizationID == "" || c.ProjectID == "" || c.OwnerPrincipalID == "" {
		return corestore.ErrInvalidPage
	}
	if c.ID == "" {
		c.ID = conversation.NewConversationID()
	}
	if err := conversation.ValidateConversationID(c.ID); err != nil {
		return corestore.ErrInvalidPage
	}
	if c.Origin == "" {
		c.Origin = "user"
	}
	if c.Origin != "user" && c.Origin != "worker" || !c.Visibility.Valid() || !c.Status.Valid() {
		return corestore.ErrInvalidPage
	}
	if c.SubjectWorkItemID != "" && (c.WorkItemID != "" || c.Visibility != conversation.VisibilityPrivate) {
		return corestore.ErrInvalidPage
	}
	if c.WorkItemID != "" && c.LinkedAt == nil {
		return corestore.ErrInvalidPage
	}
	if c.Execution.Status == "" {
		c.Execution.Status = conversation.ExecutionIdle
	}
	if !c.Execution.Status.Valid() {
		return corestore.ErrInvalidPage
	}
	if c.Revision == 0 {
		c.Revision = 1
	}
	if c.Revision < 1 {
		return corestore.ErrInvalidPage
	}
	if c.Preferences == (conversation.Preferences{}) {
		c.Preferences = conversation.DefaultPreferences()
	} else {
		c.Preferences = c.Preferences.Normalized()
	}
	if c.CreatedAt.IsZero() || c.UpdatedAt.IsZero() {
		return corestore.ErrInvalidPage
	}
	return nil
}

func validatePGMessage(m *conversationstore.Message) error {
	if m.OrganizationID == "" || m.ConversationID == "" || m.CreatedAt.IsZero() || m.UpdatedAt.IsZero() || !m.Role.Valid() || !m.Kind.Valid() || !m.Delivery.Valid() || !m.Actor.Kind.Valid() {
		return corestore.ErrInvalidPage
	}
	if m.ID == "" {
		m.ID = conversation.NewMessageID()
	}
	if err := conversation.ValidateMessageID(m.ID); err != nil {
		return corestore.ErrInvalidPage
	}
	if len(m.Data) == 0 {
		m.Data = json.RawMessage(`{}`)
	}
	if !json.Valid(m.Data) {
		return corestore.ErrInvalidPage
	}
	if m.TextBytes == 0 {
		m.TextBytes = int64(len(m.Text))
	}
	if m.StoredTextBytes == 0 {
		m.StoredTextBytes = int64(len(m.Text))
	}
	if m.Revision == 0 {
		m.Revision = 1
	}
	return nil
}
