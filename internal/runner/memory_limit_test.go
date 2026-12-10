package runner

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func TestObserveAgentRSS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		rssBytes   uint64
		readErr    error
		wantBreach bool
		wantUpdate bool
	}{
		{name: "below ceiling", rssBytes: 511, wantUpdate: true},
		{name: "at ceiling", rssBytes: 512, wantUpdate: true},
		{name: "above ceiling", rssBytes: 513, wantBreach: true, wantUpdate: true},
		{name: "read failure is fail open", readErr: errors.New("rss unavailable")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var updates []AgentUpdate
			request := AgentTurnRequest{
				MaxRSSBytes: 512,
				TempDir:     "attempt-scratch",
				processRSS: func(context.Context, procgroup.Identity) (uint64, error) {
					return tt.rssBytes, tt.readErr
				},
			}
			err := observeAgentRSS(t.Context(), request, procgroup.Identity{PID: 1899}, func(_ context.Context, update AgentUpdate) error {
				if update.workerScratchPath != request.TempDir {
					t.Fatalf("RSS update lost worker scratch ownership: %q", update.workerScratchPath)
				}
				updates = append(updates, update)
				return nil
			})
			if got := errors.Is(err, ErrSessionMemoryCeilingExceeded); got != tt.wantBreach {
				t.Fatalf("observeAgentRSS() error = %v, breach = %v, want %v", err, got, tt.wantBreach)
			}
			if got := len(updates) == 1; got != tt.wantUpdate {
				t.Fatalf("updates = %#v, present = %v, want %v", updates, got, tt.wantUpdate)
			}
			if tt.wantUpdate && (updates[0].RSSBytes != tt.rssBytes || updates[0].RSSCeilingBytes != 512) {
				t.Fatalf("resource update = %#v, want RSS %d and ceiling 512", updates[0], tt.rssBytes)
			}
		})
	}
}

func TestRunAgentBackendTurnStopsOnInitialMemoryBreach(t *testing.T) {
	t.Parallel()

	backend := processStartingAgentBackend{identity: procgroup.Identity{PID: 1899}}
	_, err, cleanupErr := runAgentBackendTurnWithToolsUsingLimit(
		t.Context(),
		backend,
		AgentTurnRequest{
			MaxRSSBytes: 512,
			processRSS: func(context.Context, procgroup.Identity) (uint64, error) {
				return 513, nil
			},
		},
		nil,
		nil,
		nil,
		nil,
	)
	if !errors.Is(err, ErrSessionMemoryCeilingExceeded) {
		t.Fatalf("runAgentBackendTurnWithToolsUsingLimit() error = %v, want memory ceiling", err)
	}
	var memoryErr *SessionMemoryCeilingError
	if !errors.As(err, &memoryErr) || memoryErr.RSSBytes != 513 || memoryErr.CeilingBytes != 512 {
		t.Fatalf("memory error = %#v, want RSS 513 and ceiling 512", memoryErr)
	}
	if cleanupErr != nil {
		t.Fatalf("cleanup error = %v, want nil", cleanupErr)
	}
}

type processStartingAgentBackend struct {
	identity procgroup.Identity
}

func (b processStartingAgentBackend) RunTurn(_ context.Context, _ AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if onUpdate == nil {
		return AgentTurnResult{}, nil
	}
	return AgentTurnResult{}, onUpdate(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: b.identity})
}

func TestRunAgentBackendTurnMemoryGovernorTracksRetriedProcess(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		firstPolled := make(chan struct{})
		secondPolled := make(chan struct{})
		polls := 0
		backend := retriedProcessAgentBackend{
			first:        procgroup.Identity{PID: 1899},
			second:       procgroup.Identity{PID: 2900},
			afterFirst:   firstPolled,
			beforeReturn: secondPolled,
		}
		_, err, cleanupErr := runAgentBackendTurnWithToolsUsingLimit(
			t.Context(),
			backend,
			AgentTurnRequest{
				MaxRSSBytes:     512,
				RSSPollInterval: time.Second,
				processRSS: func(_ context.Context, identity procgroup.Identity) (uint64, error) {
					polls++
					if identity.PID == 1899 {
						if polls == 1 {
							close(firstPolled)
						}
						return 256, nil
					}
					if identity.PID == 2900 && polls >= 3 {
						close(secondPolled)
						return 600, nil
					}
					return 256, nil
				},
			},
			nil,
			nil,
			nil,
			nil,
		)
		if !errors.Is(err, ErrSessionMemoryCeilingExceeded) {
			t.Fatalf("runAgentBackendTurnWithToolsUsingLimit() error = %v, want memory ceiling on retried process", err)
		}
		if cleanupErr != nil {
			t.Fatalf("cleanup error = %v, want nil", cleanupErr)
		}
	})
}

type retriedProcessAgentBackend struct {
	first        procgroup.Identity
	second       procgroup.Identity
	afterFirst   <-chan struct{}
	beforeReturn <-chan struct{}
}

func (b retriedProcessAgentBackend) RunTurn(ctx context.Context, _ AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if err := onUpdate(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: b.first}); err != nil {
		return AgentTurnResult{}, err
	}
	<-b.afterFirst
	if err := onUpdate(AgentUpdate{Type: AgentUpdateProcessStarted, WorkerProcess: b.second}); err != nil {
		return AgentTurnResult{}, err
	}
	select {
	case <-b.beforeReturn:
		<-ctx.Done()
		return AgentTurnResult{}, ctx.Err()
	case <-ctx.Done():
		return AgentTurnResult{}, ctx.Err()
	}
}
