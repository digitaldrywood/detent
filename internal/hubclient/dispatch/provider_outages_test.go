package dispatch

import (
	"testing"

	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestSchedulerProviderOutagesErrorWithoutProjectConnection(t *testing.T) {
	t.Parallel()

	scheduler := &Scheduler{}
	if _, err := scheduler.ListProviderOutages(t.Context(), "prj_missing"); err == nil {
		t.Fatal("ListProviderOutages() error = nil for missing project connection, want error")
	}
	if _, err := scheduler.MutateProviderOutage(t.Context(), "prj_missing", tracker.ProviderOutageMutation{
		Action: "report",
		Scope:  providercapacity.OutageScope{Provider: "openai"},
	}); err == nil {
		t.Fatal("MutateProviderOutage() error = nil for missing project connection, want error")
	}
}
