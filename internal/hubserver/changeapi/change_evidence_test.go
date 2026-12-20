package changeapi

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestValidatorArchiveChecksFenceBeforeLookup(t *testing.T) {
	t.Parallel()
	reader := &validatorArchiveReader{}
	server := NewHTTP(HTTPDeps{
		Repository: validatorArchiveRepository{reader: reader},
		AuthorizeAccessScope: func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error {
			return nil
		},
	})
	scope := hubscope.NativeScope{Organization: "org_example", Project: "prj_example"}
	mutation := tracker.Mutation{LeaseID: "lease_example", FencingToken: 1}
	_, err := server.readValidatorArchive(t.Context(), scope, "wi_example", changerequest.ValidatorArchiveReference{}, mutation)
	if !errors.Is(err, tracker.ErrStaleFencingToken) || reader.archiveLookups != 0 {
		t.Fatalf("archive lookups = %d, error = %v, want no lookup after fence rejection", reader.archiveLookups, err)
	}
}

func TestValidatorArchiveReviewPayloads(t *testing.T) {
	t.Parallel()
	scope := hubscope.NativeScope{Organization: "org_example", Project: "prj_example"}
	mutation := tracker.Mutation{IdempotencyKey: "review-1", LeaseID: "lease_example", FencingToken: 7}
	base := func(review tracker.ReviewChange) changerequest.ValidatorArchive {
		review.Mutation = mutation
		return changerequest.ValidatorArchive{
			OrganizationID: scope.Organization,
			ProjectID:      scope.Project,
			WorkItemID:     "wi_example",
			ChangeID:       "change_example",
			VersionID:      "version_example",
			Review:         review,
		}
	}
	result := &gate.ValidatorResult{VersionID: "version_example", SessionID: 41, Verdict: gate.ValidatorVerdictPass}
	for _, tc := range []struct {
		name    string
		payload changerequest.ValidatorArchive
		want    bool
	}{
		{name: "validator review", payload: base(tracker.ReviewChange{Validator: result}), want: true},
		{name: "implementation review", payload: base(tracker.ReviewChange{ImplementationReview: result}), want: true},
		{name: "neither validator nor implementation review", payload: base(tracker.ReviewChange{}), want: false},
		{name: "both validator and implementation review", payload: base(tracker.ReviewChange{Validator: result, ImplementationReview: result}), want: false},
		{name: "security audit mixed with implementation review", payload: base(tracker.ReviewChange{ImplementationReview: result, SecurityAudit: &tracker.SecurityAuditReview{SessionID: 41}}), want: false},
		{name: "mismatched change identity", payload: func() changerequest.ValidatorArchive {
			p := base(tracker.ReviewChange{ImplementationReview: result})
			p.ChangeID = "change_other"
			return p
		}(), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := validValidatorArchiveReview(scope, "wi_example", "change_example", "version_example", mutation, tc.payload); got != tc.want {
				t.Fatalf("validValidatorArchiveReview() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestValidatorArchiveJSONBounds(t *testing.T) {
	t.Parallel()
	timing := "{\"receipt_id\":\"timing_example\",\"stage\":\"source_finalization\",\"command\":\"make check\",\"head_sha\":\"head\",\"tree_sha\":\"tree\",\"started_at\":\"2026-11-19T00:00:00Z\",\"finished_at\":\"2026-11-19T00:00:01Z\",\"exit_code\":0}"
	timings := strings.Repeat(timing+",", 1023) + timing
	largeTimings := strings.Repeat(timing+",", 3999) + timing
	diffFiles := strings.Repeat("\"src/feature/file_example.go\",", 4999) + "\"src/feature/file_example.go\""
	collectionLimit := attachment.MaxArchiveBytes / int(reflect.TypeFor[gate.CommandResult]().Size())
	for _, tc := range []struct {
		name  string
		input string
		valid bool
	}{
		{name: "long output", input: "{\"output\":\"" + strings.Repeat("{,[\\\"}", 200_000) + "\"}", valid: true},
		{name: "full pipeline timeline", input: "{\"timings\":[" + timings + "]}", valid: true},
		{name: "large validator archive", input: "{\"timings\":[" + largeTimings + "],\"diff_files\":[" + diffFiles + "]}", valid: true},
		{name: "large collection", input: "{\"values\":[" + strings.Repeat("0,", collectionLimit+1) + "0]}"},
		{name: "many scalar object members", input: "{" + strings.Repeat("\"a\":0,", attachment.MaxArchiveBytes/32+1) + "\"output\":\"\"}"},
		{name: "deeply nested bomb", input: "{\"a\":" + strings.Repeat("[", 10_001) + strings.Repeat("]", 10_001) + "}"},
		{name: "invalid UTF-8 in a string", input: "{\"output\":\"\xff\"}"},
		{name: "malformed syntax", input: "{\"review\":"},
		{name: "extra value", input: "{} {}"},
		{name: "wrong root type", input: "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validValidatorArchiveJSON([]byte(tc.input)); got != tc.valid {
				t.Fatalf("validator archive JSON accepted = %t, want %t", got, tc.valid)
			}
		})
	}
}

type validatorArchiveRepository struct {
	tenantstore.Repository
	reader tenantstore.Reader
}

func (r validatorArchiveRepository) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, read func(tenantstore.Reader) error) error {
	return read(r.reader)
}

type validatorArchiveReader struct {
	tenantstore.Reader
	archiveLookups int
}

func (r *validatorArchiveReader) RunnerForLease(context.Context, string) (runnerstore.Identity, error) {
	return runnerstore.Identity{}, tracker.ErrStaleFencingToken
}

func (r *validatorArchiveReader) AttachmentArchive(context.Context, attachmentstore.ArchiveQuery) (attachment.ArchiveReference, error) {
	r.archiveLookups++
	return attachment.ArchiveReference{}, corestore.ErrNotFound
}
