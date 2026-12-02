package reportrecords

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const costPeriodLayout = "2006-01-02T15:04:05.000000000Z"

func costIdentity(values ...string) string {
	var raw []byte
	for _, value := range values {
		raw = strconv.AppendInt(raw, int64(len(value)), 10)
		raw = append(raw, ':')
		raw = append(raw, value...)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func validRecordPayload(organization tracker.OrganizationID, key, digest string, compressed, content int64) error {
	ref := eventstore.Reference(key, digest, compressed, content)
	if ref.Validate(string(organization)) != nil {
		return eventstore.ErrInvalidRecord
	}
	return nil
}

func recordTime(value time.Time) time.Time {
	if value.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return value.UTC().Truncate(time.Microsecond)
}

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func EventRecord(row pgquery.CollaborationEvent) eventstore.Event {
	return eventstore.Event{HistoryHidden: row.HistoryHidden, ActorEnvelopeKnown: row.ActorEnvelopeKnown, ActorViaKey: row.ActorViaKey, ActorDisplayName: row.ActorDisplayName, ActorAgent: row.ActorAgent, SchedulerOutcome: row.SchedulerOutcome, PushKnown: row.PushKnown, PushChangeID: row.PushChangeID, PushVersionID: row.PushVersionID, PushHeadSHA: row.PushHeadSha, PushExternalEffect: row.PushExternalEffect, PushEffectState: row.PushEffectState, OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, WorkItemID: row.WorkItemID, ID: row.ID, Sequence: row.Sequence, Type: row.Type, SchemaVersion: row.SchemaVersion, ActorKind: row.ActorKind, ActorPrincipalID: row.ActorPrincipalID, EventRevision: row.EventRevision, ChangeID: row.ChangeID, VersionID: row.VersionID, HeadSHA: row.HeadSHA, RunID: row.RunID, AttemptID: row.AttemptID, FromState: row.FromState, ToState: row.ToState, RecordedAt: row.RecordedAt, PayloadObjectKey: row.PayloadObjectKey, PayloadSHA256: row.PayloadSHA256, PayloadBytes: row.PayloadBytes, PayloadContentBytes: row.PayloadContentBytes, PayloadFormatVersion: row.PayloadFormatVersion, LandingWaiting: row.LandingWaiting, LandingChangeID: row.LandingChangeID, LandingVersionID: row.LandingVersionID, LandingHeadSHA: row.LandingHeadSHA, ProjectSequence: row.ProjectSequence}
}

func EvidenceRecord(row pgquery.ChangeEvidence) eventstore.Evidence {
	return eventstore.Evidence{ReviewKind: row.ReviewKind, ReviewLanding: row.ReviewLanding, ReviewSessionKnown: row.ReviewSessionKnown, ReviewSessionID: row.ReviewSessionID, ReviewSessionMachine: tracker.MachineID(row.ReviewSessionMachine), OrganizationID: row.OrganizationID, ChangeID: row.ChangeID, Sequence: row.Sequence, VersionID: row.VersionID, Kind: row.Kind, SourceKey: row.SourceKey, ActorKind: row.ActorKind, ActorPrincipalID: row.ActorPrincipalID, Decision: row.Decision, CreatedAt: row.CreatedAt, PayloadObjectKey: row.PayloadObjectKey, PayloadSHA256: row.PayloadSHA256, PayloadBytes: row.PayloadBytes, PayloadContentBytes: row.PayloadContentBytes, PayloadFormatVersion: row.PayloadFormatVersion}
}

func frozenVersionLanding(row pgquery.ChangeVersion) *eventstore.VersionLanding {
	if row.LandedAt == nil {
		return nil
	}
	return &eventstore.VersionLanding{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ChangeID: row.ChangeID, VersionID: row.ID, At: row.LandedAt.UTC(), HeadSHA: row.LandedHeadSHA, MergeSHA: row.LandedMergeSHA, BaseRef: row.LandedBaseRef, PayloadObjectKey: row.LandedObjectKey, PayloadSHA256: row.LandedSha256, PayloadBytes: row.LandedBytes, PayloadContentBytes: row.LandedContentBytes, PayloadFormatVersion: row.LandedPayloadFormatVersion}
}
