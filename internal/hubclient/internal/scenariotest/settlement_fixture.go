package scenariotest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type SettlementChecks struct {
	Observe           func(context.Context, runner.Execution) error
	SetConversation   func(runner.Execution)
	DisableBatching   func(runner.Execution)
	ReplayPublication func(context.Context, runner.Execution) error
	TamperPublication func(runner.Execution, string)
	StoreDiff         func(context.Context, runner.Execution, int64) error
	HasDiffSource     func(runner.Execution) bool
}

func FixtureHead(label string) string { return NativeChangeFixtureHead(label) }
func FixtureDiff(head string, files ...string) runner.AttemptDiffSource {
	return NativeChangeDiff(head, files...)
}
func (e *OwnedExecution) finalizationSource() *tracker.NativeChangeReference {
	if v := e.CompletionSnapshot().PreparedFinalization; v != nil {
		return v.SourceVersion
	}
	return nil
}

type ExecutionTransport struct {
	Next http.RoundTripper
	Drop atomic.Bool
	down atomic.Bool
}

func (t *ExecutionTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if t.down.Load() {
		return nil, errors.New("injected Hub outage")
	}
	response, err := t.Next.RoundTrip(request)
	if err == nil && strings.HasSuffix(request.URL.Path, "/events") && t.Drop.Swap(false) {
		if closeErr := response.Body.Close(); closeErr != nil {
			return nil, closeErr
		}
		return nil, errors.New("injected acknowledgment loss after commit")
	}
	return response, err
}
