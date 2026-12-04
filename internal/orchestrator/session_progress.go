package orchestrator

import (
	"context"

	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
)

func (o *Orchestrator) sessionProgressProbe(issue connector.Issue) runpkg.SessionProgressProbe {
	reader, ok := o.connector.(connector.IssueCommentReader)
	if !ok {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		comments, err := reader.FetchIssueComments(ctx, issue)
		if err != nil {
			return "", err
		}
		return artifactCompletionReceiptHash(comments), nil
	}
}
