//go:build windows

package reviewcommand_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/reviewcommand"
)

func TestReview1973WindowsHostValidationWaitsForAcknowledgement(t *testing.T) {
	for _, denied := range []bool{false, true} {
		name := "acknowledged"
		if denied {
			name = "denied"
		}
		t.Run(name, func(t *testing.T) {
			source := initSourceRepo(t)
			head := strings.TrimSpace(runGit(t, source, "rev-parse", "HEAD"))
			marker := filepath.Join(t.TempDir(), "provider-effect")
			rejected := errors.New("registration rejected")
			registrations := 0
			runner := newTestRunner(t, "", func(_ context.Context, _ model.Info, scratch string) (reviewcommand.Process, error) {
				return &review1973ValidationProcess{acknowledge: func(identity procgroup.Identity) error {
					if identity.PID == 0 || identity.GroupID == 0 || identity.StartedAt.IsZero() {
						return errors.New("process has no suspended job identity")
					}
					if scratch == "" {
						return nil
					}
					registrations++
					if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
						return errors.New("validation ran before acknowledgement")
					}
					if denied {
						return rejected
					}
					return nil
				}}, nil
			})
			info := model.Info{Path: source}
			req := reviewcommand.Request{HeadSHA: head, NativeAttempt: true}
			result, err := runner.RunReview(t.Context(), info, req, `echo executed>"`+marker+`"`)
			if registrations == 0 {
				t.Fatalf("validation never reached registration: %v", err)
			}
			if denied {
				if !errors.Is(err, rejected) {
					t.Fatalf("validation registration error = %v", err)
				}
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("denied validation ran: %v", err)
				}
			} else if _, statErr := os.Stat(marker); err != nil || result.ExitCode != 0 || statErr != nil {
				t.Fatalf("acknowledged validation exit=%d error=%v marker=%v", result.ExitCode, err, statErr)
			}
		})
	}
}

type review1973ValidationProcess struct {
	acknowledge func(procgroup.Identity) error
}

func (p *review1973ValidationProcess) Started(_ context.Context, identity procgroup.Identity) error {
	return p.acknowledge(identity)
}

func (p *review1973ValidationProcess) Finished(context.Context, gate.CommandResult, error) error {
	return nil
}
