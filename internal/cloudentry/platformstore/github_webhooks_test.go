package platformstore

import (
	"testing"
	"time"
)

func TestGitHubWebhookDeferredDeliveriesLifecycle(t *testing.T) {
	r := repository(t, template.Database(t), testConfig(t))
	ctx := t.Context()

	for _, org := range []Organization{
		{ID: "org_alpha", ProviderID: "prov_alpha", Name: "Alpha", State: "ready", Endpoint: "unix:/tmp/alpha.sock", Generation: 1},
		{ID: "org_beta", ProviderID: "prov_beta", Name: "Beta", State: "ready", Endpoint: "unix:/tmp/beta.sock", Generation: 1},
		{ID: "org_gamma", ProviderID: "prov_gamma", Name: "Gamma", State: "ready", Endpoint: "unix:/tmp/gamma.sock", Generation: 1},
		{ID: "org_disabled", ProviderID: "prov_disabled", Name: "Disabled", State: "disabled", Endpoint: "unix:/tmp/disabled.sock", Generation: 1},
	} {
		if _, err := r.Register(ctx, org); err != nil {
			t.Fatalf("Register(%s) error = %v", org.ID, err)
		}
	}

	alpha, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_alpha", 0)
	if err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(alpha) error = %v", err)
	}
	if alpha.OrganizationID != "org_alpha" || alpha.SinceSeq != 0 || alpha.EventSeq <= 0 {
		t.Fatalf("alpha unresolved = %+v", alpha)
	}
	if _, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_disabled", 0); err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(disabled) error = %v", err)
	}

	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	seq1, err := r.RecordGitHubWebhookDeferredDelivery(ctx, GitHubWebhookDeferredDelivery{
		DeliveryID:       "del-1",
		Repository:       "Owner/Shared",
		Path:             "/internal/v1/github/webhook?delivery_id=del-1",
		PayloadObjectKey: "platform/github-webhooks/deferred/del-1.json",
		PayloadSHA256:    "1111111111111111111111111111111111111111111111111111111111111111",
		PayloadBytes:     61,
		ReceivedAt:       t0,
	}, []string{"org_beta"}, nil)
	if err != nil {
		t.Fatalf("RecordGitHubWebhookDeferredDelivery(1) error = %v", err)
	}

	gamma, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_gamma", seq1)
	if err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(gamma) error = %v", err)
	}
	if gamma.SinceSeq != seq1 {
		t.Fatalf("gamma.SinceSeq = %d, want %d", gamma.SinceSeq, seq1)
	}

	seq2, err := r.RecordGitHubWebhookDeferredDelivery(ctx, GitHubWebhookDeferredDelivery{
		DeliveryID:       "del-2",
		Repository:       "owner/shared",
		Path:             "/internal/v1/github/webhook?delivery_id=del-2",
		PayloadObjectKey: "platform/github-webhooks/deferred/del-2.json",
		PayloadSHA256:    "2222222222222222222222222222222222222222222222222222222222222222",
		PayloadBytes:     61,
		ReceivedAt:       t0.Add(time.Minute),
	}, []string{"org_beta"}, []GitHubWebhookUnresolvedEnsure{{OrganizationID: "org_gamma"}})
	if err != nil {
		t.Fatalf("RecordGitHubWebhookDeferredDelivery(2) error = %v", err)
	}
	gammaEnsured, foundGammaEnsured, err := r.GetGitHubWebhookUnresolvedOrg(ctx, "org_gamma")
	if err != nil || !foundGammaEnsured || gammaEnsured.SinceSeq != seq1 {
		t.Fatalf("GetGitHubWebhookUnresolvedOrg(gamma ensured) = %+v found=%v err=%v, want since_seq=%d", gammaEnsured, foundGammaEnsured, err, seq1)
	}

	unresolved, err := r.ListGitHubWebhookUnresolvedOrgs(ctx)
	if err != nil {
		t.Fatalf("ListGitHubWebhookUnresolvedOrgs() error = %v", err)
	}
	if len(unresolved) != 2 || unresolved[0].OrganizationID != "org_alpha" || unresolved[1].OrganizationID != "org_gamma" {
		t.Fatalf("unresolved = %+v, want only ready orgs alpha and gamma", unresolved)
	}

	maxSeq, err := r.MaxGitHubWebhookDeferredSeq(ctx)
	if err != nil || maxSeq != seq2 {
		t.Fatalf("MaxGitHubWebhookDeferredSeq() = %d, %v; want %d", maxSeq, err, seq2)
	}

	alphaItems, err := r.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, "org_alpha", alpha.SinceSeq, maxSeq, []string{"owner/shared"}, 10)
	if err != nil {
		t.Fatalf("ListGitHubWebhookDeferredDeliveriesForOrg(alpha) error = %v", err)
	}
	if len(alphaItems) != 2 || alphaItems[0].Seq != seq1 || alphaItems[1].Seq != seq2 || alphaItems[0].PayloadObjectKey != "platform/github-webhooks/deferred/del-1.json" {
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

	alphaBumped, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_alpha", seq2)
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

	prunedKeys, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, 10)
	if err != nil || len(prunedKeys) != 1 || prunedKeys[0] != "platform/github-webhooks/deferred/del-1.json" {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries() = %v, %v; want del-1 key", prunedKeys, err)
	}
	if _, foundDisabled, err := r.GetGitHubWebhookUnresolvedOrg(ctx, "org_disabled"); err != nil || foundDisabled {
		t.Fatalf("GetGitHubWebhookUnresolvedOrg(disabled) = found=%v err=%v, want deleted by prune", foundDisabled, err)
	}

	prunedWhileNeeded, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, 10)
	if err != nil || len(prunedWhileNeeded) != 0 {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(needed) = %v, %v; want empty while alpha and gamma remain unresolved", prunedWhileNeeded, err)
	}

	if err := r.DeleteGitHubWebhookUnresolvedOrg(ctx, "org_gamma"); err != nil {
		t.Fatalf("DeleteGitHubWebhookUnresolvedOrg(gamma) error = %v", err)
	}
	if _, foundGamma, err := r.GetGitHubWebhookUnresolvedOrg(ctx, "org_gamma"); err != nil || foundGamma {
		t.Fatalf("GetGitHubWebhookUnresolvedOrg(gamma) = found=%v err=%v, want deleted", foundGamma, err)
	}

	resolved, err = r.CompleteGitHubWebhookUnresolvedOrg(ctx, "org_alpha", alphaBumped.EventSeq, seq2)
	if err != nil || !resolved {
		t.Fatalf("CompleteGitHubWebhookUnresolvedOrg(alpha final) = %v, %v; want true", resolved, err)
	}

	prunedAfterResolve, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, 10)
	if err != nil || len(prunedAfterResolve) != 1 || prunedAfterResolve[0] != "platform/github-webhooks/deferred/del-2.json" {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(after resolve) = %v, %v; want del-2 key", prunedAfterResolve, err)
	}
}
