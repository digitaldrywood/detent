package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	hubclientapi "github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestCheckDoctorHubConnectivity(t *testing.T) {
	t.Parallel()

	var cfg globalconfig.Config
	cfg.Client.URL = "https://hub.example.test"

	t.Run("reachable with no recent failures is OK", func(t *testing.T) {
		t.Parallel()
		check := checkDoctorHubConnectivity(context.Background(), cfg, doctorDeps{
			hubConnectivityProbe: func(context.Context, globalconfig.Config) (hubclientapi.ConnectivityProbeResult, *runnerauth.ConnectivitySummary) {
				return hubclientapi.ConnectivityProbeResult{
					Reachable:  true,
					StatusCode: 200,
					Timings: hubclientapi.RequestTimings{
						RequestID: "req_healthy",
						DNS:       2 * time.Millisecond,
						Connect:   5 * time.Millisecond,
						TLS:       8 * time.Millisecond,
						FirstByte: 12 * time.Millisecond,
						Total:     30 * time.Millisecond,
					},
				}, nil
			},
		})
		if check.Status != doctorOK {
			t.Fatalf("Status = %s, want OK (%s)", check.Status, check.Detail)
		}
		if check.HubConnectivity == nil || check.HubConnectivity.RequestID != "req_healthy" || check.HubConnectivity.TotalMS != 30 {
			t.Fatalf("unexpected HubConnectivity: %+v", check.HubConnectivity)
		}
		if !strings.Contains(check.Detail, "request_id=req_healthy") {
			t.Fatalf("Detail missing request_id: %q", check.Detail)
		}
	})

	t.Run("reachable with recent failures is WARN with summary", func(t *testing.T) {
		t.Parallel()
		check := checkDoctorHubConnectivity(context.Background(), cfg, doctorDeps{
			hubConnectivityProbe: func(context.Context, globalconfig.Config) (hubclientapi.ConnectivityProbeResult, *runnerauth.ConnectivitySummary) {
				return hubclientapi.ConnectivityProbeResult{
						Reachable:  true,
						StatusCode: 200,
						Timings: hubclientapi.RequestTimings{
							RequestID: "req_recovered",
							Total:     25 * time.Millisecond,
						},
					}, &runnerauth.ConnectivitySummary{
						RecentFailureCount: 4,
						LongestStallMS:     30000,
						LastClassification: runnerauth.ConnectivityClassificationRouteToHub,
						LastFailurePhase:   runnerauth.ConnectivityPhaseWaitFirstByte,
						PhaseCounts: runnerauth.ConnectivityPhaseCounts{
							WaitFirstByte: 3,
							Connect:       1,
						},
					}
			},
		})
		if check.Status != doctorWarn {
			t.Fatalf("Status = %s, want WARN (%s)", check.Status, check.Detail)
		}
		for _, want := range []string{"recent failures=4", "longest stall=30000ms", "classification=route_to_hub", "wait_first_byte=3", "connect=1"} {
			if !strings.Contains(check.Detail, want) {
				t.Fatalf("Detail %q missing %q", check.Detail, want)
			}
		}
	})

	t.Run("unreachable is FAIL with classification hint", func(t *testing.T) {
		t.Parallel()
		check := checkDoctorHubConnectivity(context.Background(), cfg, doctorDeps{
			hubConnectivityProbe: func(context.Context, globalconfig.Config) (hubclientapi.ConnectivityProbeResult, *runnerauth.ConnectivitySummary) {
				return hubclientapi.ConnectivityProbeResult{
					Reachable:      false,
					Classification: runnerauth.ConnectivityClassificationLocalNetwork,
					Timings: hubclientapi.RequestTimings{
						RequestID: "req_down",
						Phase:     runnerauth.ConnectivityPhaseDNS,
						Total:     3000 * time.Millisecond,
					},
				}, nil
			},
		})
		if check.Status != doctorFail {
			t.Fatalf("Status = %s, want FAIL", check.Status)
		}
		if !strings.Contains(check.Detail, "classification=local_network") || !strings.Contains(check.Detail, "phase=dns") {
			t.Fatalf("unexpected Detail: %q", check.Detail)
		}
		if !strings.Contains(check.Hint, "local network") {
			t.Fatalf("unexpected Hint: %q", check.Hint)
		}
	})
}

func TestRunnerConnectivityProbeConfig(t *testing.T) {
	t.Parallel()

	defaultCfg := runnerConnectivityProbeConfig(func(string) string { return "" })
	if defaultCfg.ControlURL != hubclientapi.DefaultConnectivityControlURL {
		t.Fatalf("default ControlURL = %q, want %q", defaultCfg.ControlURL, hubclientapi.DefaultConnectivityControlURL)
	}
	offCfg := runnerConnectivityProbeConfig(func(string) string { return "off" })
	if offCfg.ControlURL != "off" {
		t.Fatalf("off ControlURL = %q, want off", offCfg.ControlURL)
	}
}
