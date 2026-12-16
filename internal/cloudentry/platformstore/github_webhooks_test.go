package platformstore

import (
	"bytes"
	"testing"
	"time"
)

func TestGitHubWebhookDeferredDeliveriesLifecycle(t *testing.T) {
	r := repository(t, template.Database(t), testConfig(t))
	ctx := t.Context()

	alpha, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_alpha")
	if err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(alpha) error = %v", err)
	}
	if alpha.OrganizationID != "org_alpha" || alpha.SinceSeq != 0 || alpha.EventSeq <= 0 {
		t.Fatalf("alpha unresolved = %+v", alpha)
	}

	seq1, err := r.RecordGitHubWebhookDeferredDelivery(ctx, GitHubWebhookDeferredDelivery{
		DeliveryID: "del-1",
		Repository: "Owner/Shared",
		Path:       "/internal/v1/github/webhook?delivery_id=del-1",
		Payload:    []byte(`{"repository":{"full_name":"owner/shared"},"action":"opened"}`),
		ReceivedAt: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC),
	}, []string{"org_beta"})
	if err != nil {
		t.Fatalf("RecordGitHubWebhookDeferredDelivery(1) error = %v", err)
	}

	gamma, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_gamma")
	if err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(gamma) error = %v", err)
	}
	if gamma.SinceSeq != seq1 {
		t.Fatalf("gamma.SinceSeq = %d, want %d", gamma.SinceSeq, seq1)
	}

	seq2, err := r.RecordGitHubWebhookDeferredDelivery(ctx, GitHubWebhookDeferredDelivery{
		DeliveryID: "del-2",
		Repository: "owner/shared",
		Path:       "/internal/v1/github/webhook?delivery_id=del-2",
		Payload:    []byte(`{"repository":{"full_name":"owner/shared"},"action":"edited"}`),
		ReceivedAt: time.Date(2026, 12, 16, 10, 1, 0, 0, time.UTC),
	}, []string{"org_beta"})
	if err != nil {
		t.Fatalf("RecordGitHubWebhookDeferredDelivery(2) error = %v", err)
	}

	unresolved, err := r.ListGitHubWebhookUnresolvedOrgs(ctx)
	if err != nil {
		t.Fatalf("ListGitHubWebhookUnresolvedOrgs() error = %v", err)
	}
	if len(unresolved) != 2 || unresolved[0].OrganizationID != "org_alpha" || unresolved[1].OrganizationID != "org_gamma" {
		t.Fatalf("unresolved = %+v", unresolved)
	}

	maxSeq, err := r.MaxGitHubWebhookDeferredSeq(ctx)
	if err != nil || maxSeq != seq2 {
		t.Fatalf("MaxGitHubWebhookDeferredSeq() = %d, %v; want %d", maxSeq, err, seq2)
	}

	alphaItems, err := r.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, "org_alpha", alpha.SinceSeq, maxSeq, []string{"owner/shared"}, 10)
	if err != nil {
		t.Fatalf("ListGitHubWebhookDeferredDeliveriesForOrg(alpha) error = %v", err)
	}
	if len(alphaItems) != 2 || alphaItems[0].Seq != seq1 || alphaItems[1].Seq != seq2 || !bytes.Contains(alphaItems[0].Payload, []byte("opened")) {
		t.Fatalf("alpha items = %+v", alphaItems)
	}

	betaItems, err := r.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, "org_beta", 0, maxSeq, []string{"owner/shared"}, 10)
	if err != nil {
		t.Fatalf("ListGitHubWebhookDeferredDeliveriesForOrg(beta) error = %v", err)
	}
	if len(betaItems) != 0 {
		t.Fatalf("beta already delivered items = %+v, want empty", betaItems)
	}

	gammaItems, err := r.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, "org_gamma", gamma.SinceSeq, maxSeq, []string{"owner/shared"}, 10)
	if err != nil {
		t.Fatalf("ListGitHubWebhookDeferredDeliveriesForOrg(gamma) error = %v", err)
	}
	if len(gammaItems) != 1 || gammaItems[0].Seq != seq2 {
		t.Fatalf("gamma items = %+v, want only seq %d", gammaItems, seq2)
	}

	if err := r.MarkGitHubWebhookDeferredDelivered(ctx, seq1, "org_alpha"); err != nil {
		t.Fatalf("MarkGitHubWebhookDeferredDelivered() error = %v", err)
	}
	alphaRemaining, err := r.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, "org_alpha", alpha.SinceSeq, maxSeq, []string{"owner/shared"}, 10)
	if err != nil {
		t.Fatalf("ListGitHubWebhookDeferredDeliveriesForOrg(alpha remaining) error = %v", err)
	}
	if len(alphaRemaining) != 1 || alphaRemaining[0].Seq != seq2 {
		t.Fatalf("alpha remaining = %+v, want only seq %d", alphaRemaining, seq2)
	}

	alphaBumped, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_alpha")
	if err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(alpha bump) error = %v", err)
	}
	if alphaBumped.EventSeq <= alpha.EventSeq || alphaBumped.SinceSeq != alpha.SinceSeq {
		t.Fatalf("alphaBumped = %+v, prev = %+v", alphaBumped, alpha)
	}

	resolved, err := r.CompleteGitHubWebhookUnresolvedOrg(ctx, "org_alpha", alpha.EventSeq, seq1)
	if err != nil {
		t.Fatalf("CompleteGitHubWebhookUnresolvedOrg(stale event) error = %v", err)
	}
	if resolved {
		t.Fatal("expected stale event_seq to keep alpha unresolved while advancing since_seq")
	}
	alphaAfterAdvance, found, err := r.GetGitHubWebhookUnresolvedOrg(ctx, "org_alpha")
	if err != nil || !found || alphaAfterAdvance.SinceSeq != seq1 {
		t.Fatalf("alphaAfterAdvance = %+v found=%v err=%v, want since_seq=%d", alphaAfterAdvance, found, err, seq1)
	}

	pruned, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, 10)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries() = %d, %v; want 1", pruned, err)
	}

	resolved, err = r.CompleteGitHubWebhookUnresolvedOrg(ctx, "org_alpha", alphaBumped.EventSeq, seq2)
	if err != nil || !resolved {
		t.Fatalf("CompleteGitHubWebhookUnresolvedOrg(alpha final) = %v, %v; want true", resolved, err)
	}
	resolved, err = r.CompleteGitHubWebhookUnresolvedOrg(ctx, "org_gamma", gamma.EventSeq, seq2)
	if err != nil || !resolved {
		t.Fatalf("CompleteGitHubWebhookUnresolvedOrg(gamma final) = %v, %v; want true", resolved, err)
	}

	pruned, err = r.PruneGitHubWebhookDeferredDeliveries(ctx, 10)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(final) = %d, %v; want 1", pruned, err)
	}
}
