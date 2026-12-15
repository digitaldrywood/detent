package changefiles_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/changefiles"
	"github.com/digitaldrywood/detent/internal/hubserver/changefiles/sourcetest"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestChangeSourceVerificationSlot(t *testing.T) {
	t.Parallel()
	input := hubtest.ChangeInput(hubtest.PolicyDescriptor().ID)
	bundle := sourcetest.Source(t, &input, bytes.Repeat([]byte("retained source\n"), 100000))
	slot := make(chan struct{}, 1)
	t.Run("occupied verification slot honors cancellation", func(t *testing.T) {
		slot <- struct{}{}
		defer func() { <-slot }()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := changefiles.VerifySource(ctx, slot, *input.Source, bundle); !errors.Is(err, context.Canceled) {
			t.Fatalf("occupied verification slot ignored cancellation: %v", err)
		}
	})
}

func TestVerifySourceErrorClassification(t *testing.T) {
	t.Parallel()
	input := hubtest.ChangeInput(hubtest.PolicyDescriptor().ID)
	bundle := sourcetest.Source(t, &input, bytes.Repeat([]byte("retained source\n"), 1024))

	for _, tt := range []struct {
		name           string
		callerTimeout  time.Duration
		cancelAfter    time.Duration
		verifyDelay    time.Duration
		verifyErr      error
		wantInvalid422 bool
		wantErr        error
	}{
		{
			name:          "slow valid beyond 15s succeeds and releases slot",
			callerTimeout: 30 * time.Second,
			verifyDelay:   20 * time.Second,
		},
		{
			name:           "invalid source maps to 422 rejection",
			callerTimeout:  30 * time.Second,
			verifyErr:      fmt.Errorf("%w: corrupt pack", workspace.ErrInvalidChangeSource),
			wantInvalid422: true,
		},
		{
			name:          "deadline exceeded is not mapped to invalid rejection",
			callerTimeout: 10 * time.Second,
			verifyDelay:   20 * time.Second,
			wantErr:       context.DeadlineExceeded,
		},
		{
			name:          "canceled context is not mapped to invalid rejection",
			callerTimeout: 30 * time.Second,
			cancelAfter:   5 * time.Second,
			verifyDelay:   20 * time.Second,
			wantErr:       context.Canceled,
		},
		{
			name:          "infrastructure failure is not mapped to invalid rejection",
			callerTimeout: 30 * time.Second,
			verifyErr:     exec.ErrNotFound,
			wantErr:       exec.ErrNotFound,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				slot := make(chan struct{}, 1)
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
				verify := func(ctx context.Context, _ tracker.ChangeSource, _ []byte) error {
					if tt.verifyDelay > 0 {
						select {
						case <-time.After(tt.verifyDelay):
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return tt.verifyErr
				}
				err := changefiles.VerifySourceWith(ctx, slot, *input.Source, bundle, verify)
				if len(slot) != 0 {
					t.Fatalf("verification slot leaked: len=%d", len(slot))
				}
				if tt.wantErr == nil && !tt.wantInvalid422 {
					if err != nil {
						t.Fatalf("VerifySourceWith() unexpected error = %v", err)
					}
					return
				}
				var featureErr *hubapi.Error
				if tt.wantInvalid422 {
					if !errors.As(err, &featureErr) || featureErr.Status != http.StatusUnprocessableEntity {
						t.Fatalf("VerifySourceWith() error = %v, want 422 hubapi.Error", err)
					}
					return
				}
				if errors.As(err, &featureErr) {
					t.Fatalf("transient/infrastructure failure mapped to client rejection: %v", err)
				}
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("VerifySourceWith() error = %v, want %v", err, tt.wantErr)
				}
			})
		})
	}
}
