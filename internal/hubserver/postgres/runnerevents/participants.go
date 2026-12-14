package runnerevents

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
)

func (f *Session) WithRunEventParticipant(_ context.Context, apply func(tenantstore.Writer) error) error {
	return apply(f)
}

func (f *Session) RunnerCompletionFacts() (eventstore.CollaborationVersion, bool, error) {
	if !f.hasEvidence {
		return eventstore.CollaborationVersion{}, false, nil
	}
	return f.host.CollaborationVersionRecord(f.completionVersion.value), true, f.completionVersion.err
}
