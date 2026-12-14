package postgres

import (
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
)

func eventRecord(row pgquery.CollaborationEvent) eventstore.Event {
	return reportrecords.EventRecord(row)
}

func evidenceRecord(row pgquery.ChangeEvidence) eventstore.Evidence {
	return reportrecords.EvidenceRecord(row)
}
