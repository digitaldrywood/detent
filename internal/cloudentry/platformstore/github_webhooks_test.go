package platformstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

	t0 := r.now().UTC()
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

	prunedKeys, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, GitHubWebhookPruneCursor{}, 10)
	if err != nil || len(prunedKeys.DeletedObjectKeys) != 1 || prunedKeys.DeletedObjectKeys[0] != "platform/github-webhooks/deferred/del-1.json" {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries() = %+v, %v; want del-1 key", prunedKeys, err)
	}
	if _, foundDisabled, err := r.GetGitHubWebhookUnresolvedOrg(ctx, "org_disabled"); err != nil || foundDisabled {
		t.Fatalf("GetGitHubWebhookUnresolvedOrg(disabled) = found=%v err=%v, want deleted by prune", foundDisabled, err)
	}

	prunedWhileNeeded, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, GitHubWebhookPruneCursor{}, 10)
	if err != nil || len(prunedWhileNeeded.DeletedObjectKeys) != 0 {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(needed) = %+v, %v; want empty while alpha and gamma remain unresolved", prunedWhileNeeded, err)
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

	prunedAfterResolve, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, GitHubWebhookPruneCursor{}, 10)
	if err != nil || len(prunedAfterResolve.DeletedObjectKeys) != 1 || prunedAfterResolve.DeletedObjectKeys[0] != "platform/github-webhooks/deferred/del-2.json" {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(after resolve) = %+v, %v; want del-2 key", prunedAfterResolve, err)
	}
}

func TestMapCommitErrorClassification(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, tc := range []struct {
		name      string
		ctx       context.Context
		err       error
		uncertain bool
	}{
		{name: "eof", ctx: t.Context(), err: io.ErrUnexpectedEOF, uncertain: true},
		{name: "context canceled", ctx: canceledCtx, err: context.Canceled, uncertain: true},
		{name: "pg connection failure", ctx: t.Context(), err: &pgconn.PgError{Code: "08006"}, uncertain: true},
		{name: "pg admin shutdown", ctx: t.Context(), err: &pgconn.PgError{Code: "57P01"}, uncertain: true},
		{name: "pg serialization failure", ctx: t.Context(), err: &pgconn.PgError{Code: "40001"}, uncertain: false},
		{name: "pg unique violation", ctx: t.Context(), err: &pgconn.PgError{Code: "23505"}, uncertain: false},
		{name: "pg query canceled", ctx: t.Context(), err: &pgconn.PgError{Code: "57014"}, uncertain: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapped := mapCommitError(tc.ctx, tc.err)
			if got := errors.Is(mapped, ErrCommitOutcomeUncertain); got != tc.uncertain {
				t.Fatalf("errors.Is(mapCommitError(%v), ErrCommitOutcomeUncertain) = %v, want %v", tc.err, got, tc.uncertain)
			}
		})
	}
}

func TestGitHubWebhookDeferredDeliveriesBoundedPruneProgress(t *testing.T) {
	r := repository(t, template.Database(t), testConfig(t))
	ctx := t.Context()

	for _, org := range []Organization{
		{ID: "org_alpha", ProviderID: "prov_alpha", Name: "Alpha", State: "ready", Endpoint: "unix:/tmp/alpha.sock", Generation: 1},
		{ID: "org_beta", ProviderID: "prov_beta", Name: "Beta", State: "ready", Endpoint: "unix:/tmp/beta.sock", Generation: 1},
		{ID: "org_stale_1", ProviderID: "prov_s1", Name: "Stale 1", State: "disabled", Endpoint: "unix:/tmp/s1.sock", Generation: 1},
		{ID: "org_stale_2", ProviderID: "prov_s2", Name: "Stale 2", State: "disabled", Endpoint: "unix:/tmp/s2.sock", Generation: 1},
		{ID: "org_stale_3", ProviderID: "prov_s3", Name: "Stale 3", State: "disabled", Endpoint: "unix:/tmp/s3.sock", Generation: 1},
	} {
		if _, err := r.Register(ctx, org); err != nil {
			t.Fatalf("Register(%s) error = %v", org.ID, err)
		}
	}

	if _, err := r.MarkGitHubWebhookOrgUnresolved(ctx, "org_alpha", 0); err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(alpha) error = %v", err)
	}
	for _, stale := range []string{"org_stale_1", "org_stale_2", "org_stale_3"} {
		if _, err := r.MarkGitHubWebhookOrgUnresolved(ctx, stale, 0); err != nil {
			t.Fatalf("MarkGitHubWebhookOrgUnresolved(%s) error = %v", stale, err)
		}
	}

	t0 := r.now().UTC()
	var retainedSeqs []int64
	for i := 1; i <= 4; i++ {
		key := fmt.Sprintf("platform/github-webhooks/deferred/retained-%d.json", i)
		seq, err := r.RecordGitHubWebhookDeferredDelivery(ctx, GitHubWebhookDeferredDelivery{
			DeliveryID:       fmt.Sprintf("retained-%d", i),
			Repository:       "owner/shared",
			Path:             fmt.Sprintf("/internal/v1/github/webhook?delivery_id=retained-%d", i),
			PayloadObjectKey: key,
			PayloadSHA256:    "1111111111111111111111111111111111111111111111111111111111111111",
			PayloadBytes:     40,
			ReceivedAt:       t0.Add(time.Duration(i) * time.Second),
		}, []string{"org_beta"}, nil)
		if err != nil {
			t.Fatalf("RecordGitHubWebhookDeferredDelivery(retained-%d) error = %v", i, err)
		}
		retainedSeqs = append(retainedSeqs, seq)
	}

	var eligibleKeys []string
	for i := 1; i <= 2; i++ {
		key := fmt.Sprintf("platform/github-webhooks/deferred/eligible-%d.json", i)
		eligibleKeys = append(eligibleKeys, key)
		seq, err := r.RecordGitHubWebhookDeferredDelivery(ctx, GitHubWebhookDeferredDelivery{
			DeliveryID:       fmt.Sprintf("eligible-%d", i),
			Repository:       "owner/shared",
			Path:             fmt.Sprintf("/internal/v1/github/webhook?delivery_id=eligible-%d", i),
			PayloadObjectKey: key,
			PayloadSHA256:    "2222222222222222222222222222222222222222222222222222222222222222",
			PayloadBytes:     40,
			ReceivedAt:       t0.Add(time.Duration(10+i) * time.Second),
		}, []string{"org_beta", "org_alpha"}, nil)
		if err != nil {
			t.Fatalf("RecordGitHubWebhookDeferredDelivery(eligible-%d) error = %v", i, err)
		}
		lookedUpSeq, found, err := r.GetGitHubWebhookDeferredDeliverySeqByObjectKey(ctx, key)
		if err != nil || !found || lookedUpSeq != seq {
			t.Fatalf("GetGitHubWebhookDeferredDeliverySeqByObjectKey(%s) = %d, %v, %v; want %d, true, nil", key, lookedUpSeq, found, err, seq)
		}
	}
	if _, found, err := r.GetGitHubWebhookDeferredDeliverySeqByObjectKey(ctx, "platform/github-webhooks/deferred/missing.json"); err != nil || found {
		t.Fatalf("GetGitHubWebhookDeferredDeliverySeqByObjectKey(missing) = found=%v err=%v, want false, nil", found, err)
	}

	// First bounded batch (limit=2) examines only org_alpha + org_stale_1 and retained-1 + retained-2.
	first, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, GitHubWebhookPruneCursor{}, 2)
	if err != nil {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(1) error = %v", err)
	}
	if len(first.DeletedObjectKeys) != 0 || !first.HasMore || first.NextCursor.AfterDeliverySeq != retainedSeqs[1] || first.NextCursor.AfterOrgID != "org_stale_1" {
		t.Fatalf("first prune result = %+v, want 0 deleted, HasMore=true, afterDeliverySeq=%d, afterOrgID=org_stale_1", first, retainedSeqs[1])
	}
	if _, foundStale2, err := r.GetGitHubWebhookUnresolvedOrg(ctx, "org_stale_2"); err != nil || !foundStale2 {
		t.Fatalf("org_stale_2 should remain untouched after first bounded batch (found=%v err=%v)", foundStale2, err)
	}

	// Advance through remaining bounded batches until the full table scan wraps.
	cursor := first.NextCursor
	var deleted []string
	for steps := range 10 {
		res, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, cursor, 2)
		if err != nil {
			t.Fatalf("PruneGitHubWebhookDeferredDeliveries(step %d) error = %v", steps+2, err)
		}
		deleted = append(deleted, res.DeletedObjectKeys...)
		cursor = res.NextCursor
		if !res.HasMore {
			break
		}
	}
	if cursor != (GitHubWebhookPruneCursor{}) {
		t.Fatalf("final wrapped cursor = %+v, want zero cursor", cursor)
	}
	if len(deleted) != len(eligibleKeys) || deleted[0] != eligibleKeys[0] || deleted[1] != eligibleKeys[1] {
		t.Fatalf("deleted keys = %v, want %v", deleted, eligibleKeys)
	}
	for _, stale := range []string{"org_stale_1", "org_stale_2", "org_stale_3"} {
		if _, found, err := r.GetGitHubWebhookUnresolvedOrg(ctx, stale); err != nil || found {
			t.Fatalf("stale org %s still present after bounded sweep (found=%v err=%v)", stale, found, err)
		}
	}
	remaining, err := r.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, "org_alpha", 0, 100, []string{"owner/shared"}, 10)
	if err != nil {
		t.Fatalf("ListGitHubWebhookDeferredDeliveriesForOrg(alpha) error = %v", err)
	}
	if len(remaining) != 4 {
		t.Fatalf("alpha remaining retained deliveries = %d, want 4", len(remaining))
	}

	agedKey := "platform/github-webhooks/deferred/aged-needed-1.json"
	agedSeq, err := r.RecordGitHubWebhookDeferredDelivery(ctx, GitHubWebhookDeferredDelivery{
		DeliveryID:       "aged-needed-1",
		Repository:       "owner/shared",
		Path:             "/internal/v1/github/webhook?delivery_id=aged-needed-1",
		PayloadObjectKey: agedKey,
		PayloadSHA256:    "3333333333333333333333333333333333333333333333333333333333333333",
		PayloadBytes:     40,
		ReceivedAt:       t0.Add(-25 * time.Hour),
	}, []string{"org_beta"}, nil)
	if err != nil {
		t.Fatalf("RecordGitHubWebhookDeferredDelivery(aged-needed-1) error = %v", err)
	}
	agedPruneRes, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, GitHubWebhookPruneCursor{}, 16)
	if err != nil {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(aged needed) error = %v", err)
	}
	if len(agedPruneRes.DeletedObjectKeys) != 0 {
		t.Fatalf("aged prune while alpha unresolved deleted keys = %v, want none", agedPruneRes.DeletedObjectKeys)
	}
	remainingAfterAgedPrune, err := r.ListGitHubWebhookDeferredDeliveriesForOrg(ctx, "org_alpha", 0, agedSeq, []string{"owner/shared"}, 10)
	if err != nil {
		t.Fatalf("ListGitHubWebhookDeferredDeliveriesForOrg(alpha after aged prune) error = %v", err)
	}
	if len(remainingAfterAgedPrune) != 5 || remainingAfterAgedPrune[4].Seq != agedSeq {
		t.Fatalf("alpha remaining retained deliveries after aged prune = %+v, want 5 ending at seq %d", remainingAfterAgedPrune, agedSeq)
	}
	if err := r.MarkGitHubWebhookDeferredDelivered(ctx, agedSeq, "org_alpha"); err != nil {
		t.Fatalf("MarkGitHubWebhookDeferredDelivered(aged) error = %v", err)
	}
	postDeliveryPruneRes, err := r.PruneGitHubWebhookDeferredDeliveries(ctx, GitHubWebhookPruneCursor{}, 16)
	if err != nil {
		t.Fatalf("PruneGitHubWebhookDeferredDeliveries(post delivery) error = %v", err)
	}
	if len(postDeliveryPruneRes.DeletedObjectKeys) != 1 || postDeliveryPruneRes.DeletedObjectKeys[0] != agedKey {
		t.Fatalf("post-delivery prune deleted keys = %v, want [%s]", postDeliveryPruneRes.DeletedObjectKeys, agedKey)
	}
}
