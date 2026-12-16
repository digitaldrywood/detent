package platformstore

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
)

func TestLoginConsumption(t *testing.T) {
	db := template.Database(t)
	cfg := testConfig(t)
	first := repository(t, db, cfg)
	second := replicaRepository(t, first, cfg)
	for _, tc := range []struct {
		name        string
		expire      time.Duration
		wrongID     bool
		wantSuccess int
		support     bool
	}{
		{"one consumer", time.Minute, false, 1, false}, {"expired boundary", 0, false, 0, false}, {"past expiration", -time.Minute, false, 0, false}, {"wrong transaction", time.Minute, true, 0, false}, {"support handoff", time.Minute, false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := LoginTransaction{Hash: tc.name, ID: "transaction_" + tc.name, State: "state", Verifier: "private-verifier", InvitationToken: "private-invitation", SupportActor: "support@example.com", SupportSession: "support_session", SupportReason: "example reason", ExpiresAt: first.now().Add(time.Minute)}
			if tc.support {
				item.State, item.Verifier, item.SupportReason = "", "", "customer-request"
			}
			if err := first.CreateLogin(t.Context(), item); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(t.Context(), `UPDATE platform.transactions SET expires_at=$1 WHERE token_hash=$2`, first.now().Add(tc.expire), item.Hash); err != nil {
				t.Fatal(err)
			}
			var verifier, invitation string
			if err := db.QueryRowContext(t.Context(), `SELECT verifier,invitation_token FROM platform.transactions WHERE token_hash=$1`, item.Hash).Scan(&verifier, &invitation); err != nil {
				t.Fatal(err)
			}
			if item.Verifier != "" && verifier == item.Verifier || invitation == item.InvitationToken {
				t.Fatal("login secret stored in plaintext")
			}
			if tc.wrongID {
				item.ID = "wrong"
			}
			type outcome struct {
				item LoginTransaction
				err  error
			}
			results := make(chan outcome, 2)
			start := make(chan struct{})
			var workers sync.WaitGroup
			for _, r := range []*Repository{first, second} {
				workers.Go(func() {
					<-start
					got, err := r.ConsumeLogin(t.Context(), item.Hash, item.ID)
					results <- outcome{got, err}
				})
			}
			close(start)
			workers.Wait()
			close(results)
			successes := 0
			for result := range results {
				if result.err == nil {
					successes++
					if result.item.Verifier != item.Verifier || result.item.InvitationToken != item.InvitationToken || result.item.SupportReason != item.SupportReason {
						t.Fatalf("lost login fields: %+v", result.item)
					}
				} else if !errors.Is(result.err, ErrNoSession) {
					t.Fatal(result.err)
				}
			}
			if successes != tc.wantSuccess {
				t.Fatalf("successes=%d want=%d", successes, tc.wantSuccess)
			}
			if successes == 1 {
				if _, err := first.ConsumeLogin(t.Context(), item.Hash, item.ID); !errors.Is(err, ErrNoSession) {
					t.Fatalf("replay: %v", err)
				}
				if err := db.QueryRowContext(t.Context(), `SELECT verifier,invitation_token FROM platform.transactions WHERE token_hash=$1`, item.Hash).Scan(&verifier, &invitation); err != nil {
					t.Fatal(err)
				}
				if verifier != "" || invitation != "" {
					t.Fatal("consumed secrets retained")
				}
			}
		})
	}
}

func TestDeleteExpiredLogins(t *testing.T) {
	db := template.Database(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	cfg := testConfig(t)
	cfg.Now = func() time.Time { return now }
	repo := repository(t, db, cfg)
	ctx := t.Context()

	for _, limit := range []int{0, -1} {
		if _, err := repo.DeleteExpiredLogins(ctx, now, limit); !errors.Is(err, ErrInvalid) {
			t.Fatalf("limit=%d error=%v want=%v", limit, err, ErrInvalid)
		}
	}

	cutoff := now.Add(-10 * time.Minute)
	seed := func(hash, id string, expiresAt time.Time, consumedAt *time.Time, support bool) {
		t.Helper()
		item := LoginTransaction{
			Hash:            hash,
			ID:              id,
			State:           "state-" + id,
			Verifier:        "verifier-" + id,
			InvitationToken: "invite-" + id,
			ExpiresAt:       now.Add(10 * time.Minute),
		}
		if support {
			item.State, item.Verifier, item.SupportActor, item.SupportSession, item.SupportReason = "", "", "support@example.com", "session-1", "customer-request"
		}
		if err := repo.CreateLogin(ctx, item); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE platform.transactions SET expires_at=$1, consumed_at=$2 WHERE token_hash=$3`, expiresAt, consumedAt, hash); err != nil {
			t.Fatal(err)
		}
	}

	consumedOldAt := cutoff.Add(-time.Minute)
	consumedRecentAt := cutoff.Add(time.Second)

	seed("expired-oldest", "tx-expired-oldest", cutoff.Add(-3*time.Minute), nil, false)
	seed("expired-support", "tx-expired-support", cutoff.Add(-2*time.Minute), nil, true)
	seed("consumed-old", "tx-consumed-old", now.Add(5*time.Minute), &consumedOldAt, false)
	seed("expired-boundary", "tx-expired-boundary", cutoff, nil, false)
	seed("expired-within-retention", "tx-expired-recent", cutoff.Add(time.Second), nil, false)
	seed("consumed-recent", "tx-consumed-recent", now.Add(5*time.Minute), &consumedRecentAt, false)
	seed("active-login", "tx-active-login", now.Add(5*time.Minute), nil, false)
	seed("active-support", "tx-active-support", now.Add(5*time.Minute), nil, true)

	exists := func(hash string) bool {
		t.Helper()
		var present bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM platform.transactions WHERE token_hash=$1)`, hash).Scan(&present); err != nil {
			t.Fatal(err)
		}
		return present
	}

	lockTx, err := repo.BeginEntry(ctx, corestore.Serving, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lockTx.Rollback(ctx) })
	var lockedHash string
	if err := lockTx.QueryRow(ctx, `SELECT token_hash FROM platform.transactions WHERE token_hash=$1 FOR UPDATE`, "expired-oldest").Scan(&lockedHash); err != nil {
		t.Fatal(err)
	}

	deleted, err := repo.DeleteExpiredLogins(ctx, cutoff, 2)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("first batch with locked oldest row deleted=%d want=1", deleted)
	}
	if !exists("expired-oldest") || exists("expired-support") {
		t.Fatalf("skip locked batch mismatch: expired-oldest=%v expired-support=%v", exists("expired-oldest"), exists("expired-support"))
	}

	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	deleted, err = repo.DeleteExpiredLogins(ctx, cutoff, 2)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 2 {
		t.Fatalf("second batch deleted=%d want=2", deleted)
	}
	if exists("expired-oldest") || exists("consumed-old") || !exists("expired-boundary") {
		t.Fatalf("batch order mismatch: expired-oldest=%v consumed-old=%v expired-boundary=%v", exists("expired-oldest"), exists("consumed-old"), exists("expired-boundary"))
	}

	deleted, err = repo.DeleteExpiredLogins(ctx, cutoff, 10)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("third batch deleted=%d want=1", deleted)
	}
	if exists("expired-boundary") {
		t.Fatal("expired-boundary row was not deleted")
	}

	for _, hash := range []string{"expired-within-retention", "consumed-recent", "active-login", "active-support"} {
		if !exists(hash) {
			t.Fatalf("expected row %q to be preserved", hash)
		}
	}

	deleted, err = repo.DeleteExpiredLogins(ctx, now.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 2 {
		t.Fatalf("future cutoff clamped to now deleted=%d want=2", deleted)
	}
	if exists("expired-within-retention") || exists("consumed-recent") {
		t.Fatal("rows past now were not deleted when cutoff clamped to now")
	}
	if !exists("active-login") || !exists("active-support") {
		t.Fatal("active unexpired transactions were deleted when cutoff was in the future")
	}

	if _, err := repo.ConsumeLogin(ctx, "active-login", "tx-active-login"); err != nil {
		t.Fatalf("consume preserved login transaction: %v", err)
	}
	if _, err := repo.ConsumeLogin(ctx, "active-support", "tx-active-support"); err != nil {
		t.Fatalf("consume preserved support transaction: %v", err)
	}
}
