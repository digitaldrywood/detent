package hubserver

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	connectorgithub "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
)

func TestScheduledClassificationVerificationErrorPreservesRetryableStatus(t *testing.T) {
	t.Parallel()
	invalid := hubapi.NativePublicInvalid("CI classification requires a verified job from the scheduled workflow")
	for _, tc := range []struct {
		name           string
		err            error
		wantStatus     int
		wantCode       string
		wantRetryAfter int
	}{
		{
			name:           "reserved REST budget",
			err:            &connectorgithub.StatusError{StatusCode: http.StatusTooManyRequests, Err: connectorgithub.ErrRESTBudgetReserved, RetryAfter: 45 * time.Second},
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "limit_reached",
			wantRetryAfter: 45,
		},
		{
			name:           "provider rate limit",
			err:            &connectorgithub.StatusError{StatusCode: http.StatusForbidden, Err: connectorgithub.ErrRateLimited, RetryAfter: 90 * time.Second},
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "limit_reached",
			wantRetryAfter: 90,
		},
		{
			name:           "fanout deferral",
			err:            &connectorgithub.RESTFanoutDeferralError{RetryAfter: 30 * time.Second},
			wantStatus:     http.StatusTooManyRequests,
			wantCode:       "limit_reached",
			wantRetryAfter: 30,
		},
		{
			name:           "transient upstream failure",
			err:            &connectorgithub.StatusError{StatusCode: http.StatusBadGateway, Err: connectorgithub.ErrTransient, RetryAfter: 5 * time.Second},
			wantStatus:     http.StatusServiceUnavailable,
			wantCode:       "service_unavailable",
			wantRetryAfter: 5,
		},
		{
			name:       "generic retryable transport failure",
			err:        connector.NewRetryableError("connection reset"),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "service_unavailable",
		},
		{
			name:       "github integration permission error",
			err:        &connectorgithub.StatusError{StatusCode: http.StatusForbidden, Err: connectorgithub.ErrAuthenticationFailed},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "service_unavailable",
		},
		{
			name:       "confirmed unknown job returns 422",
			err:        &connectorgithub.StatusError{StatusCode: http.StatusNotFound, Err: connectorgithub.ErrNotFound},
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "invalid_request",
		},
		{
			name:       "evidence mismatch returns 422",
			err:        errors.New("scheduled occurrence does not match a failed job in the run attempt"),
			wantStatus: http.StatusUnprocessableEntity,
			wantCode:   "invalid_request",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotErr := scheduledVerificationError(tc.err, invalid)
			var native *hubapi.NativeError
			if !errors.As(gotErr, &native) {
				t.Fatalf("scheduledVerificationError(%v) = %T, want *hubapi.NativeError", tc.err, gotErr)
			}
			if native.Status != tc.wantStatus || native.Code != tc.wantCode || native.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("got status=%d code=%q retry_after=%d, want status=%d code=%q retry_after=%d",
					native.Status, native.Code, native.RetryAfter, tc.wantStatus, tc.wantCode, tc.wantRetryAfter)
			}
		})
	}
}
