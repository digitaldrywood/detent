package runnerops

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerupdate"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

func TestHubOperatorConflictProjection(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, code, message string
		err                 error
		revision            int64
	}{
		{"private revision details", "revision_conflict", "Resource has changed; read its current revision before retrying", &hubapi.NativeError{Code: "revision_conflict", Message: "credential-secret", CurrentRevision: 42, Status: http.StatusConflict}, 42},
		{"public update refusal", "revision_conflict", "Read get_runner_update", hubapi.FromFeatureError(runnerupdate.Conflict(42, "Read get_runner_update")), 42},
		{"private retry details", "idempotency_conflict", "The request_id was already used with different content", &hubapi.NativeError{Code: "idempotency_conflict", Message: "credential-secret", Status: http.StatusConflict}, 0},
		{"owner retry conflict", "idempotency_conflict", "The request_id was already used with different content", mutation.ErrConflict, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := safeHubOperatorError(fmt.Errorf("private owner context: %w", test.err))
			var conflict *operatortool.ConflictError
			if !errors.As(err, &conflict) || conflict.Code != test.code || conflict.Message != test.message || conflict.CurrentRevision != test.revision || !errors.Is(err, mutation.ErrConflict) {
				t.Fatalf("projected conflict=%+v error=%v", conflict, err)
			}
		})
	}
}

func TestHubOperatorRefusalProjection(t *testing.T) {
	t.Parallel()
	for _, public := range []bool{false, true} {
		t.Run(fmt.Sprintf("public=%t", public), func(t *testing.T) {
			failure := &hubapi.NativeError{Code: "invalid_request", Message: "Drain the runner before removing it", Status: http.StatusUnprocessableEntity, PublicMessage: public}
			err := safeHubOperatorError(fmt.Errorf("private-context: %w", failure))
			var request *operatortool.RequestError
			if !public {
				if errors.As(err, &request) || !errors.Is(err, ErrOperatorUnavailable) {
					t.Fatalf("private refusal exposed: %v", err)
				}
				return
			}
			if !errors.As(err, &request) || request.Code != "invalid_request" || request.Message != "Drain the runner before removing it" {
				t.Fatalf("refusal = %#v, error = %v", request, err)
			}
		})
	}
}
