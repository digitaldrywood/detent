package changelanding

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestVerifyChangeLandingIncorporation(t *testing.T) {
	t.Parallel()
	baseSHA := strings.Repeat("1", 40)
	headSHA := strings.Repeat("2", 40)
	mergeSHA := strings.Repeat("3", 40)
	treeSHA := strings.Repeat("4", 40)
	version := tracker.ChangeVersion{
		ChangeVersionInput: tracker.ChangeVersionInput{
			BaseSHA: baseSHA,
			HeadSHA: headSHA,
		},
	}
	request := tracker.LandChangeVersion{
		MergeSHA:             mergeSHA,
		IncorporationObjects: []byte("pack-bytes"),
		Receipt: &tracker.NativeLandingReceipt{
			HeadSHA:  headSHA,
			MergeSHA: mergeSHA,
			Incorporation: &tracker.LandingIncorporation{
				SourceBaseSHA: baseSHA,
				SourceHeadSHA: headSHA,
				TargetHeadSHA: mergeSHA,
				TargetTreeSHA: treeSHA,
				MergeTreeSHA:  treeSHA,
			},
		},
	}

	for _, tt := range []struct {
		name           string
		callerTimeout  time.Duration
		cancelAfter    time.Duration
		occupySlot     bool
		verifyDelay    time.Duration
		verifyErr      error
		wantInvalid422 bool
		wantErr        error
	}{
		{
			name:          "slow valid beyond 15s succeeds and releases semaphore",
			callerTimeout: 30 * time.Second,
			verifyDelay:   20 * time.Second,
		},
		{
			name:           "invalid incorporation maps to 422 public invalid",
			callerTimeout:  30 * time.Second,
			verifyErr:      fmt.Errorf("%w: mismatched tree", workspace.ErrInvalidLandingIncorporation),
			wantInvalid422: true,
		},
		{
			name:          "deadline exceeded is not mapped to invalid incorporation",
			callerTimeout: 10 * time.Second,
			verifyDelay:   20 * time.Second,
			wantErr:       context.DeadlineExceeded,
		},
		{
			name:          "canceled context is not mapped to invalid incorporation",
			callerTimeout: 30 * time.Second,
			cancelAfter:   5 * time.Second,
			verifyDelay:   20 * time.Second,
			wantErr:       context.Canceled,
		},
		{
			name:          "infrastructure failure is not mapped to invalid incorporation",
			callerTimeout: 30 * time.Second,
			verifyErr:     exec.ErrNotFound,
			wantErr:       exec.ErrNotFound,
		},
		{
			name:          "occupied semaphore honors cancellation",
			callerTimeout: 30 * time.Second,
			cancelAfter:   1 * time.Second,
			occupySlot:    true,
			wantErr:       context.Canceled,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				slot := make(chan struct{}, 1)
				if tt.occupySlot {
					slot <- struct{}{}
					defer func() { <-slot }()
				}
				ctx, cancel := context.WithTimeout(t.Context(), tt.callerTimeout)
				defer cancel()
				if tt.cancelAfter > 0 {
					go func() {
						select {
						case <-time.After(tt.cancelAfter):
							cancel()
						case <-ctx.Done():
						}
					}()
				}
				landing := NewLanding(LandingDeps{
					SourceVerification: slot,
					VerifyLandingIncorporation: func(ctx context.Context, _ tracker.LandingIncorporation, _ []byte) error {
						if tt.verifyDelay > 0 {
							select {
							case <-time.After(tt.verifyDelay):
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						return tt.verifyErr
					},
				})
				err := landing.verifyChangeLandingIncorporation(ctx, version, request)
				if !tt.occupySlot && len(slot) != 0 {
					t.Fatalf("verification semaphore leaked: len=%d", len(slot))
				}
				if tt.wantErr == nil && !tt.wantInvalid422 {
					if err != nil {
						t.Fatalf("verifyChangeLandingIncorporation() unexpected error = %v", err)
					}
					return
				}
				var nativeErr *hubapi.NativeError
				if tt.wantInvalid422 {
					if !errors.As(err, &nativeErr) || nativeErr.Status != http.StatusUnprocessableEntity {
						t.Fatalf("verifyChangeLandingIncorporation() error = %v, want 422 NativeError", err)
					}
					return
				}
				if errors.As(err, &nativeErr) {
					t.Fatalf("transient/infrastructure failure mapped to client rejection: %v", err)
				}
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("verifyChangeLandingIncorporation() error = %v, want %v", err, tt.wantErr)
				}
			})
		})
	}
}
