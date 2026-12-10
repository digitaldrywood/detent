package claimapi

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/issuecontract"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeClaimPreviewPageOversizedBodyFallback(t *testing.T) {
	t.Parallel()

	oversizedBody := strings.Repeat("\x01", 200<<10) + "\n\n```detent-agent\nschema: 1\nmodel: example-model\n```\n"
	baseIssue := func(id tracker.NativeWorkItemID, number int, body string) nativeClaimPreviewIssue {
		return nativeClaimPreviewIssue{
			NativeIssue: tracker.NativeIssue{
				NativeReference: tracker.NativeReference{
					OrganizationID: "org_example",
					ProjectID:      "prj_example",
					WorkItemID:     id,
					Number:         number,
					Revision:       3,
					Profile:        "native",
				},
				Title:           "Example oversized candidate",
				Body:            body,
				State:           "Todo",
				Actor:           tracker.Actor{Kind: "human", PrincipalID: "user_example"},
				Provenance:      &tracker.Provenance{AuthorID: "author_example"},
				IssueContract:   &issuecontract.State{ConfirmedSections: map[string]string{"acceptance criteria": "abc123"}},
				DependencyReady: true,
			},
		}
	}

	t.Run("legacy runner without fragment support fails closed on oversized first item", func(t *testing.T) {
		page := nativeClaimPreviewPage(nativePreviewPagePrefix)
		_, added, err := page.add(baseIssue("wi_large", 1, oversizedBody), nil)
		if added || !errors.Is(err, errPreviewInputsTooLarge) {
			t.Fatalf("add without bodyRead: added=%t err=%v, want errPreviewInputsTooLarge", added, err)
		}
	})

	t.Run("legacy runner accepts final single-item page at exact base 1 MiB limit", func(t *testing.T) {
		probe := baseIssue("wi_boundary", 1, "")
		probe.NativeIssue = tracker.NativeIssue{
			NativeReference: probe.NativeReference, Title: probe.Title, Body: probe.Body, State: probe.State,
			Actor: tracker.Actor{PrincipalID: probe.Actor.PrincipalID}, IssueContract: probe.IssueContract,
			ReleaseDelivery: probe.ReleaseDelivery, ListChange: probe.ListChange,
			CreatedAt: probe.CreatedAt, UpdatedAt: probe.UpdatedAt, ClosedAt: probe.ClosedAt, Terminal: probe.Terminal,
			Priority: probe.Priority, Labels: probe.Labels, Assignees: probe.Assignees,
			IgnoreDependencies: probe.IgnoreDependencies, DependencyReady: probe.DependencyReady, BlockersTruncated: probe.BlockersTruncated,
			Dependencies: probe.Dependencies, Dependents: probe.Dependents, OmittedFields: probe.OmittedFields,
			Provenance: &tracker.Provenance{AuthorID: probe.Provenance.AuthorID},
		}
		baseEncoded, err := encodePreviewIssue(probe)
		if err != nil {
			t.Fatalf("encode base probe: %v", err)
		}
		padLen := nativePreviewPageLimit - len(nativePreviewPagePrefix) - len(`]}`) - len(baseEncoded)
		if padLen <= 0 {
			t.Fatalf("unexpected non-positive padLen %d", padLen)
		}
		boundaryBody := strings.Repeat("b", padLen)
		candidate := baseIssue("wi_boundary", 1, boundaryBody)

		page := nativeClaimPreviewPage(nativePreviewPagePrefix)
		page, added, err := page.add(candidate, nil)
		if err != nil || !added {
			t.Fatalf("add legacy boundary candidate: added=%t err=%v", added, err)
		}
		raw, err := page.finish(0)
		if err != nil {
			t.Fatalf("finish final boundary page: %v", err)
		}
		if len(raw) != nativePreviewPageLimit {
			t.Fatalf("encoded page %d bytes, want exact limit %d", len(raw), nativePreviewPageLimit)
		}
		var decoded tracker.NativeCapacityPage
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		if len(decoded.Items) != 1 || decoded.Next != 0 {
			t.Fatalf("decoded items=%d next=%d, want 1 item and next=0", len(decoded.Items), decoded.Next)
		}
		if decoded.Items[0].Body != boundaryBody || decoded.Items[0].BodyRead != nil || decoded.Items[0].Actor.Kind != "" || decoded.Items[0].Actor.PrincipalID != "user_example" {
			t.Fatalf("legacy boundary item lost base projection: bodyMatch=%t read=%+v actor=%+v", decoded.Items[0].Body == boundaryBody, decoded.Items[0].BodyRead, decoded.Items[0].Actor)
		}
	})

	t.Run("fragment-capable runner omits body with reference and continues to successor", func(t *testing.T) {
		wantRef := &tracker.NativeRecoveryBodyRead{
			Cursor:     "signed-cursor",
			SHA256:     strings.Repeat("a", 64),
			TotalBytes: 1200000,
		}
		var capturedBody string
		bodyRead := func(body string) (*tracker.NativeRecoveryBodyRead, error) {
			capturedBody = body
			return wantRef, nil
		}

		page := nativeClaimPreviewPage(nativePreviewPagePrefix)
		var added bool
		var err error
		page, added, err = page.add(baseIssue("wi_large", 1, oversizedBody), bodyRead)
		if err != nil || !added {
			t.Fatalf("add large candidate: added=%t err=%v", added, err)
		}
		if capturedBody != oversizedBody {
			t.Fatal("bodyRead did not receive the exact candidate body")
		}
		page, added, err = page.add(baseIssue("wi_next", 2, "ordinary body"), bodyRead)
		if err != nil || !added {
			t.Fatalf("add successor candidate: added=%t err=%v", added, err)
		}
		raw, err := page.finish(2)
		if err != nil {
			t.Fatalf("finish: %v", err)
		}
		if len(raw) > nativePreviewPageLimit {
			t.Fatalf("encoded page %d bytes exceeds limit %d", len(raw), nativePreviewPageLimit)
		}

		var decoded tracker.NativeCapacityPage
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		if len(decoded.Items) != 2 || decoded.Next != 2 {
			t.Fatalf("decoded items=%d next=%d, want 2 items and next=2", len(decoded.Items), decoded.Next)
		}
		large := decoded.Items[0]
		if large.WorkItemID != "wi_large" || large.Body != "" || large.BodyRead == nil || *large.BodyRead != *wantRef {
			t.Fatalf("large item body/read = %q / %+v", large.Body, large.BodyRead)
		}
		if !slices.Contains(large.OmittedFields, "body") {
			t.Fatalf("large item omitted_fields = %v, want body", large.OmittedFields)
		}
		if large.Actor.Kind != "human" || large.Actor.PrincipalID != "user_example" || large.Provenance == nil || large.Provenance.AuthorID != "author_example" {
			t.Fatalf("large item lost author: actor=%+v provenance=%+v", large.Actor, large.Provenance)
		}
		if large.IssueContract == nil || large.IssueContract.ConfirmedSections["acceptance criteria"] != "abc123" || large.Revision != 3 {
			t.Fatalf("large item lost contract or revision: contract=%+v rev=%d", large.IssueContract, large.Revision)
		}
		next := decoded.Items[1]
		if next.WorkItemID != "wi_next" || next.Body != "ordinary body" || next.BodyRead != nil {
			t.Fatalf("successor item corrupted: %+v", next)
		}
	})
}
