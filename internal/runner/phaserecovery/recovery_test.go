package phaserecovery

import (
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestCurrentBaseRework(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	diagnostic := "scripts/check-landing.py:12: base gate changed"
	baseObs := &failureattribution.Observation{Command: "make check-landing", HeadSHA: baseSHA, ExitCode: 1, Output: diagnostic, Complete: true}

	for _, tc := range []struct {
		name               string
		recovery           tracker.NativeRecovery
		wantLandingRework  bool
		wantCurrentBaseReq bool
	}{
		{
			name: "ordinary retry without landing or base failure",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{Status: "failed"}},
			},
		},
		{
			name: "landing conflict requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalConflict},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing base_moved with base SHA requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalBaseMoved, BaseSHA: baseSHA},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing base_moved without base SHA stays transient",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{RefusalKind: workspace.LandRefusalBaseMoved},
						},
					},
				}},
			},
		},
		{
			name: "landing gate failure attributed to base requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								GateFailed: true,
								Gate: &gate.CommandResult{
									Command:     "make check-landing",
									HeadSHA:     headSHA,
									ExitCode:    1,
									Attribution: failureattribution.Independent,
								},
							},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing gate failure classified from base reproduction requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								GateFailed: true,
								Gate: &gate.CommandResult{
									Command:          "make check-landing",
									HeadSHA:          headSHA,
									ExitCode:         1,
									Output:           diagnostic,
									FinishedAt:       time.Unix(200, 0),
									BaseReproduction: baseObs,
								},
							},
						},
					},
				}},
			},
			wantLandingRework:  true,
			wantCurrentBaseReq: true,
		},
		{
			name: "landing gate failure attributed to issue does not require current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Landing: &tracker.NativeLandingReceipt{
								GateFailed: true,
								Gate: &gate.CommandResult{
									Command:     "make check-landing",
									HeadSHA:     headSHA,
									ExitCode:    1,
									Attribution: failureattribution.Change,
								},
							},
						},
					},
				}},
			},
		},
		{
			name: "finalization base_moved requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "succeeded",
					NativeRunData: tracker.NativeRunData{
						Finalization: &tracker.NativeFinalization{
							VersionCode: workspace.LandRefusalBaseMoved,
						},
					},
				}},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "validation gate failure attributed to base without repair dependencies requires current base",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "failed",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Validation: &gate.CommandResult{
								Command:     "make check-landing",
								HeadSHA:     headSHA,
								ExitCode:    1,
								Attribution: failureattribution.Independent,
							},
						},
					},
				}},
			},
			wantCurrentBaseReq: true,
		},
		{
			name: "validation gate failure with repair dependencies preserves independent gate resume",
			recovery: tracker.NativeRecovery{
				Attempts: []tracker.NativeAttempt{{
					Status: "failed",
					NativeRunData: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							RepairDependencies: []tracker.NativeWorkItemID{"wi_repair"},
							Validation: &gate.CommandResult{
								Command:     "make check-landing",
								HeadSHA:     headSHA,
								ExitCode:    1,
								Attribution: failureattribution.Independent,
							},
						},
					},
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := LandingNeedsRework(tc.recovery); got != tc.wantLandingRework {
				t.Fatalf("LandingNeedsRework() = %t, want %t", got, tc.wantLandingRework)
			}
			if got := CurrentBaseRework(tc.recovery); got != tc.wantCurrentBaseReq {
				t.Fatalf("CurrentBaseRework() = %t, want %t", got, tc.wantCurrentBaseReq)
			}
		})
	}
}
