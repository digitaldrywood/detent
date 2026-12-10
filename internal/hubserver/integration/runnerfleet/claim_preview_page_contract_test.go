package runnerfleet_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeClaimPreviewPageBytes(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	runner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runner.Enroll(t)
	runner.ReportCapacity(t)
	want := map[tracker.NativeWorkItemID]tracker.NativeIssue{}
	var largeID tracker.NativeWorkItemID
	for index := range 6 {
		issue := f.Create(t, fmt.Sprintf("Example candidate %d", index))
		preamble := strings.Repeat("ordinary description ", 12000)
		switch index {
		case 2:
			preamble = strings.Repeat("\"", 250<<10)
		case 3:
			preamble = strings.Repeat("<>&", 80000)
		}
		issue.Body = preamble + "\n\n```detent-agent\nschema: 1\nmodel: example-model\n```\n\n" + issue.Body
		if index == 2 {
			largeID = issue.WorkItemID
			const source = "https://github.com/example-org/example-project/issues/7"
			issue.LinkedSource = &tracker.LinkedIssueSource{URL: source, Status: "complete", Snapshot: &tracker.GitHubIssueSnapshot{
				URL: source, Title: issue.Title, Body: issue.Body, Provenance: tracker.Provenance{Provider: "github", ExternalID: "7", AuthorID: "example"},
			}}
			issue.Workpad = &tracker.NativeWorkpad{Body: strings.Repeat("Review notes. ", 3000)}
		}
		issue.Revision++
		seedClaimPreviewRevision(t, f, issue)
		want[issue.WorkItemID] = issue
	}

	request := tracker.NativeCapacityPreview{NativeClaim: tracker.NativeClaim{PolicyID: hubfixture.Policy().ID, MachineID: runner.Binding.MachineID}}
	seen := map[tracker.NativeWorkItemID]bool{}
	for pageNumber := 1; ; pageNumber++ {
		resp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims/preview?pretty", runner.Redemption.Credential, request)
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		if resp.Body.Len() > 1<<20 {
			t.Fatalf("page %d has %d bytes, exceeds installed runner limit", pageNumber, resp.Body.Len())
		}
		var page tracker.NativeCapacityPage
		if err := json.Unmarshal(resp.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == 0 {
			t.Fatalf("page %d contains no candidates", pageNumber)
		}
		for _, got := range page.Items {
			expected, ok := want[got.WorkItemID]
			if !ok || seen[got.WorkItemID] {
				t.Fatalf("unexpected or repeated candidate %s", got.WorkItemID)
			}
			if got.Workpad != nil {
				t.Fatalf("preview exposed workpad for %s", got.WorkItemID)
			}
			if !reflect.DeepEqual(got.IssueContract, expected.IssueContract) || got.Actor.PrincipalID != expected.Actor.PrincipalID || got.Body != expected.Body || got.Revision != expected.Revision || got.Title != expected.Title || got.State != expected.State || !got.DependencyReady {
				t.Fatalf("candidate %s lost scheduling inputs", got.WorkItemID)
			}
			seen[got.WorkItemID] = true
		}
		if page.Next == 0 {
			if len(seen) != len(want) || pageNumber < 2 {
				t.Fatalf("saw %d of %d candidates in %d pages", len(seen), len(want), pageNumber)
			}
			break
		}
		if page.Next == request.After || pageNumber >= len(want) {
			t.Fatalf("continuation stopped progressing on page %d", pageNumber)
		}
		request.After = page.Next
	}
	claim := request.NativeClaim
	claim.WorkItemID, claim.SessionID, claim.TTLSeconds = largeID, "large-candidate", 90
	claim.ProtocolMajor, claim.Capabilities = tracker.NativeProtocolMajor, []string{"native_issues", "scoped_collaboration"}
	resp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", runner.Redemption.Credential, claim)
	hubfixture.RequireStatus(t, resp, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, resp, &lease)
	if lease.WorkItemID != largeID || lease.FencingToken == 0 || resp.Body.Len() > 1<<20 {
		t.Fatalf("large candidate lease item=%s bytes=%d", lease.WorkItemID, resp.Body.Len())
	}
}

func TestNativeClaimPreviewOversizedSchedulingInputs(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	runner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runner.Enroll(t)
	runner.ReportCapacity(t)

	otherProject := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "Other project")
	foreignProject := hubfixture.NewNativeInOrganization(t, f.Hub)

	otherProjectRunner := hubfixture.PrepareRunner(t, otherProject, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	otherProjectRunner.Enroll(t)
	foreignRunner := hubfixture.PrepareRunner(t, foreignProject, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	foreignRunner.Enroll(t)
	noReadRunner := hubfixture.PrepareRunner(t, f, runnerauth.Heartbeat)
	noReadRunner.Enroll(t)
	peerRunner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	peerRunner.Enroll(t)

	large := f.Create(t, "Oversized scheduling candidate")
	large.Body = strings.Repeat("\x01", 200<<10) + "\n\n```detent-agent\nschema: 1\nmodel: example-oversized-model\n```\n\n" + large.Body
	large.Revision++
	seedClaimPreviewRevision(t, f, large)

	successor := f.Create(t, "Successor candidate")

	request := tracker.NativeCapacityPreview{NativeClaim: tracker.NativeClaim{PolicyID: hubfixture.Policy().ID, MachineID: runner.Binding.MachineID}}

	legacyResp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims/preview", runner.Redemption.Credential, request)
	if legacyResp.Code == http.StatusOK {
		var legacyPage tracker.NativeCapacityPage
		if err := json.Unmarshal(legacyResp.Body.Bytes(), &legacyPage); err == nil {
			for _, item := range legacyPage.Items {
				if item.WorkItemID == large.WorkItemID && item.Body == "" {
					t.Fatal("legacy runner without fragment opt-in received omitted body")
				}
			}
		}
	}

	encodedRequest, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	previewReq := httptest.NewRequest(http.MethodPost, f.Base+"/claims/preview", bytes.NewReader(encodedRequest))
	previewReq.Header.Set("Authorization", "Bearer "+runner.Redemption.Credential)
	previewReq.Header.Set("Content-Type", "application/json")
	previewReq.Header.Set("X-Detent-Preview-Body", "fragments")
	previewResp := httptest.NewRecorder()
	f.Hub.Handler().ServeHTTP(previewResp, previewReq)
	hubfixture.RequireStatus(t, previewResp, http.StatusOK)
	if previewResp.Body.Len() > 1<<20 {
		t.Fatalf("preview page has %d bytes, exceeds 1 MiB limit", previewResp.Body.Len())
	}

	var page tracker.NativeCapacityPage
	if err := json.Unmarshal(previewResp.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("preview items = %d, want 2 (large + successor)", len(page.Items))
	}
	if page.Items[0].WorkItemID != large.WorkItemID || page.Items[1].WorkItemID != successor.WorkItemID {
		t.Fatalf("continuation order = [%s, %s], want [%s, %s]", page.Items[0].WorkItemID, page.Items[1].WorkItemID, large.WorkItemID, successor.WorkItemID)
	}
	gotLarge := page.Items[0]
	if gotLarge.Body != "" || gotLarge.BodyRead == nil || !slices.Contains(gotLarge.OmittedFields, "body") {
		t.Fatalf("oversized candidate did not use body fragments: body=%d read=%+v omitted=%v", len(gotLarge.Body), gotLarge.BodyRead, gotLarge.OmittedFields)
	}
	if !reflect.DeepEqual(gotLarge.IssueContract, large.IssueContract) || gotLarge.Actor.PrincipalID != large.Actor.PrincipalID || gotLarge.Revision != large.Revision || gotLarge.Title != large.Title || !gotLarge.DependencyReady {
		t.Fatalf("oversized candidate lost scheduling metadata: got=%+v", gotLarge)
	}

	cursor := gotLarge.BodyRead.Cursor
	for _, unauthorized := range []struct {
		name   string
		token  string
		status int
	}{
		{name: "other organization runner", token: foreignRunner.Redemption.Credential, status: http.StatusUnauthorized},
		{name: "unassigned project runner", token: otherProjectRunner.Redemption.Credential, status: http.StatusNotFound},
		{name: "runner without read scope", token: noReadRunner.Redemption.Credential, status: http.StatusForbidden},
		{name: "peer runner replaying cursor", token: peerRunner.Redemption.Credential, status: http.StatusUnprocessableEntity},
	} {
		t.Run(unauthorized.name, func(t *testing.T) {
			path := f.Base + "/work-items/" + string(large.WorkItemID) + "?view=recovery&limit=1&cursor=" + url.QueryEscape(cursor)
			resp := f.Hub.Request(t, http.MethodGet, path, unauthorized.token, nil)
			if resp.Code != unauthorized.status {
				t.Fatalf("status = %d, want %d (body=%s)", resp.Code, unauthorized.status, resp.Body.String())
			}
		})
	}

	var assembled []byte
	fragments := 0
	for int64(len(assembled)) < gotLarge.BodyRead.TotalBytes {
		path := f.Base + "/work-items/" + string(large.WorkItemID) + "?view=recovery&limit=1&cursor=" + url.QueryEscape(cursor)
		resp := f.Hub.Request(t, http.MethodGet, path, runner.Redemption.Credential, nil)
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		if resp.Body.Len() > 1<<20 {
			t.Fatalf("fragment %d has %d bytes, exceeds 1 MiB limit", fragments, resp.Body.Len())
		}
		var fragment tracker.NativeRecovery
		hubfixture.Decode(t, resp, &fragment)
		if fragment.Continuation == nil || fragment.Continuation.Section != "issue_body" || fragment.Continuation.Revision != large.Revision || fragment.Continuation.Offset != int64(len(assembled)) {
			t.Fatalf("unexpected fragment %d: %+v", fragments, fragment.Continuation)
		}
		assembled = append(assembled, fragment.Continuation.Data...)
		cursor = fragment.Continuation.NextCursor
		fragments++
	}
	digest := sha256.Sum256(assembled)
	if hex.EncodeToString(digest[:]) != gotLarge.BodyRead.SHA256 {
		t.Fatal("assembled body digest mismatch")
	}
	var restoredBody string
	if err := json.Unmarshal(assembled, &restoredBody); err != nil {
		t.Fatalf("unmarshal restored body: %v", err)
	}
	if restoredBody != large.Body {
		t.Fatal("restored body does not match stored revision")
	}

	claim := request.NativeClaim
	claim.WorkItemID, claim.SessionID, claim.TTLSeconds = large.WorkItemID, "oversized-candidate", 90
	claim.ProtocolMajor, claim.Capabilities = tracker.NativeProtocolMajor, []string{"native_issues", "scoped_collaboration"}
	claimResp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", runner.Redemption.Credential, claim)
	hubfixture.RequireStatus(t, claimResp, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, claimResp, &lease)
	if lease.WorkItemID != large.WorkItemID || lease.FencingToken == 0 || claimResp.Body.Len() > 1<<20 {
		t.Fatalf("oversized candidate lease item=%s fence=%d bytes=%d", lease.WorkItemID, lease.FencingToken, claimResp.Body.Len())
	}

	large.Revision++
	seedClaimPreviewRevision(t, f, large)
	stalePath := f.Base + "/work-items/" + string(large.WorkItemID) + "?view=recovery&limit=1&cursor=" + url.QueryEscape(gotLarge.BodyRead.Cursor)
	staleResp := f.Hub.Request(t, http.MethodGet, stalePath, runner.Redemption.Credential, nil)
	if staleResp.Code != http.StatusConflict {
		t.Fatalf("stale revision cursor status = %d, want 409", staleResp.Code)
	}

	t.Run("legacy runner receives final single-item page at exact base 1 MiB limit without fragment header", func(t *testing.T) {
		bf := hubfixture.NewDefaultNative(t, hubfixture.Config{})
		legacyRunner := hubfixture.PrepareRunner(t, bf, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
		legacyRunner.Enroll(t)
		legacyRunner.ReportCapacity(t)

		candidate := bf.Create(t, "Legacy boundary candidate")
		if candidate.Actor.Kind == "" {
			t.Fatal("expected created candidate to have non-empty actor kind")
		}
		req := tracker.NativeCapacityPreview{NativeClaim: tracker.NativeClaim{PolicyID: hubfixture.Policy().ID, MachineID: legacyRunner.Binding.MachineID}}

		const pageLimit = 1 << 20
		body := strings.Repeat("\x01", 170<<10) + "\n\n```detent-agent\nschema: 1\nmodel: example-legacy-boundary\n```\n\n" + candidate.Body
		candidate.Body = body
		candidate.Revision++
		seedClaimPreviewRevision(t, bf, candidate)

		probe := bf.Hub.Request(t, http.MethodPost, bf.Base+"/claims/preview", legacyRunner.Redemption.Credential, req)
		hubfixture.RequireStatus(t, probe, http.StatusOK)
		var probePage tracker.NativeCapacityPage
		if err := json.Unmarshal(probe.Body.Bytes(), &probePage); err != nil {
			t.Fatalf("decode probe page: %v", err)
		}
		if len(probePage.Items) != 1 {
			t.Fatalf("probe items = %d, want 1", len(probePage.Items))
		}
		item := probePage.Items[0]
		baseProjected := tracker.NativeIssue{
			NativeReference: item.NativeReference, Title: item.Title, Body: item.Body, State: item.State,
			Actor: tracker.Actor{PrincipalID: item.Actor.PrincipalID}, IssueContract: item.IssueContract,
			ReleaseDelivery: item.ReleaseDelivery, ListChange: item.ListChange,
			CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt, ClosedAt: item.ClosedAt, Terminal: item.Terminal,
			Priority: item.Priority, Labels: item.Labels, Assignees: item.Assignees,
			IgnoreDependencies: item.IgnoreDependencies, DependencyReady: item.DependencyReady, BlockersTruncated: item.BlockersTruncated,
			Dependencies: item.Dependencies, Blockers: []tracker.NativeDependency{}, Dependents: item.Dependents, OmittedFields: item.OmittedFields,
		}
		if item.Provenance != nil {
			baseProjected.Provenance = &tracker.Provenance{AuthorID: item.Provenance.AuthorID}
		}
		baseProjected.Revision++
		var baseBuf bytes.Buffer
		enc := json.NewEncoder(&baseBuf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(tracker.NativeCapacityPage{Items: []tracker.NativeIssue{baseProjected}}); err != nil {
			t.Fatalf("encode base projected page: %v", err)
		}
		baseBytes := bytes.TrimSuffix(baseBuf.Bytes(), []byte("\n"))
		delta := pageLimit - len(baseBytes)
		if delta <= 0 {
			t.Fatalf("unexpected non-positive base delta %d (baseBytes=%d)", delta, len(baseBytes))
		}

		candidate.Body += strings.Repeat("a", delta)
		candidate.Revision++
		seedClaimPreviewRevision(t, bf, candidate)

		finalResp := bf.Hub.Request(t, http.MethodPost, bf.Base+"/claims/preview", legacyRunner.Redemption.Credential, req)
		hubfixture.RequireStatus(t, finalResp, http.StatusOK)
		if finalResp.Body.Len() != pageLimit {
			t.Fatalf("final legacy boundary page length = %d, want exact base limit %d", finalResp.Body.Len(), pageLimit)
		}

		var finalPage tracker.NativeCapacityPage
		if err := json.Unmarshal(finalResp.Body.Bytes(), &finalPage); err != nil {
			t.Fatalf("decode final legacy page: %v", err)
		}
		if len(finalPage.Items) != 1 || finalPage.Next != 0 {
			t.Fatalf("final legacy page items=%d next=%d, want 1 and 0", len(finalPage.Items), finalPage.Next)
		}
		got := finalPage.Items[0]
		if got.WorkItemID != candidate.WorkItemID || got.Body != candidate.Body || got.BodyRead != nil || got.Revision != candidate.Revision || got.Actor.Kind != "" || got.Actor.PrincipalID != candidate.Actor.PrincipalID {
			t.Fatalf("legacy boundary candidate lost base projection: id=%s bodyMatch=%t read=%+v rev=%d actor=%+v", got.WorkItemID, got.Body == candidate.Body, got.BodyRead, got.Revision, got.Actor)
		}
	})
}

func seedClaimPreviewRevision(t *testing.T, f hubfixture.Native, issue tracker.NativeIssue) {
	t.Helper()
	raw, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	content := eventstore.NewContent(f.Hub.Config.RunDetails)
	version, err := content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
		OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, WorkItemID: issue.WorkItemID, RecordID: string(issue.WorkItemID), Revision: int64(issue.Revision),
	}, raw)
	if err != nil {
		t.Fatal(err)
	}
	var linked *eventstore.LinkedSource
	if issue.LinkedSource != nil {
		source := eventstore.LinkedSource{OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, WorkItemID: issue.WorkItemID, URL: issue.LinkedSource.URL}
		if issue.LinkedSource.Snapshot != nil {
			ref, err := content.PrepareLinkedIssueSnapshot(t.Context(), f.Project.OrganizationID, *issue.LinkedSource.Snapshot)
			if err != nil {
				t.Fatal(err)
			}
			source.SnapshotObjectKey, source.SnapshotSHA256, source.SnapshotBytes, source.SnapshotContentBytes = ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize
		}
		linked = &source
	}
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		row, err := w.WorkItem(t.Context(), f.Project.ID, issue.WorkItemID)
		if err != nil {
			return err
		}
		if _, err := w.UpdateWorkItem(t.Context(), row); err != nil {
			return err
		}
		if _, err := w.CreateCollaborationVersion(t.Context(), version); err != nil {
			return err
		}
		if linked != nil {
			_, err = w.CreateLinkedSource(t.Context(), *linked)
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
