package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRemoteCheckJobsLifecycleAndTenantIsolation(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())

	orgA := tracker.OrganizationID("org_alpha")
	orgB := tracker.OrganizationID("org_beta")
	prjA := tracker.ProjectID("prj_alpha")
	prjB := tracker.ProjectID("prj_beta")
	baseTime := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	headSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	withStore := func(t *testing.T, org tracker.OrganizationID, fn func(context.Context, leasestore.RemoteCheckJobStore) error) {
		t.Helper()
		err := repository.Write(t.Context(), org, corestore.Serving, func(s corestore.Writer) error {
			store, ok := s.(leasestore.RemoteCheckJobStore)
			if !ok {
				t.Fatalf("session %T does not implement RemoteCheckJobStore", s)
			}
			return fn(t.Context(), store)
		})
		if err != nil {
			t.Fatalf("Write(%s) failed: %v", org, err)
		}
	}

	// Submit jobs in two separate organizations with identical job/idempotency keys.
	var jobA, jobB tracker.RemoteCheckJob
	withStore(t, orgA, func(ctx context.Context, store leasestore.RemoteCheckJobStore) error {
		var err error
		jobA, err = store.SubmitRemoteCheckJob(ctx, prjA, "chk_1", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:     "idem-1",
			HeadSHA:            headSHA,
			GitRef:             "refs/detent/checkpoints/item-1",
			Command:            "make check-landing",
			RequiredCapability: "gate",
			RequiredOS:         "linux",
			RequiredArch:       "amd64",
			MaxAttempts:        2,
		}, baseTime)
		return err
	})
	withStore(t, orgB, func(ctx context.Context, store leasestore.RemoteCheckJobStore) error {
		var err error
		jobB, err = store.SubmitRemoteCheckJob(ctx, prjB, "chk_1", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:     "idem-1",
			HeadSHA:            headSHA,
			Command:            "go test ./...",
			RequiredCapability: "gate",
			RequiredOS:         "linux",
			RequiredArch:       "amd64",
		}, baseTime)
		return err
	})
	if jobA.Status != tracker.RemoteCheckJobStatusQueued || jobB.Status != tracker.RemoteCheckJobStatusQueued {
		t.Fatalf("unexpected initial statuses: A=%q B=%q", jobA.Status, jobB.Status)
	}

	// Idempotent replay succeeds; conflicting command fails with ErrConflict.
	withStore(t, orgA, func(ctx context.Context, store leasestore.RemoteCheckJobStore) error {
		replay, err := store.SubmitRemoteCheckJob(ctx, prjA, "chk_other", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:     "idem-1",
			HeadSHA:            headSHA,
			Command:            "make check-landing",
			RequiredCapability: "gate",
			RequiredOS:         "linux",
			RequiredArch:       "amd64",
		}, baseTime.Add(time.Second))
		if err != nil {
			return err
		}
		if replay.JobID != "chk_1" {
			t.Fatalf("idempotent replay returned %q, want chk_1", replay.JobID)
		}
		_, err = store.SubmitRemoteCheckJob(ctx, prjA, "chk_conflict", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:     "idem-1",
			HeadSHA:            headSHA,
			Command:            "different command",
			RequiredCapability: "gate",
			RequiredOS:         "linux",
			RequiredArch:       "amd64",
		}, baseTime.Add(2*time.Second))
		if !errors.Is(err, mutation.ErrConflict) {
			t.Fatalf("conflicting replay err = %v, want ErrConflict", err)
		}
		return nil
	})

	// Darwin runner cannot claim a linux-required job; linux+gate runner claims it.
	withStore(t, orgA, func(ctx context.Context, store leasestore.RemoteCheckJobStore) error {
		_, claimed, err := store.ClaimNextRemoteCheckJob(ctx, prjA, "tok-darwin", tracker.RemoteCheckJobClaimRequest{
			RunnerID:     "mac-1",
			RunnerOS:     "darwin",
			RunnerArch:   "arm64",
			Capabilities: []string{"gate"},
		}, baseTime.Add(3*time.Second))
		if err != nil || claimed {
			t.Fatalf("darwin runner should not claim linux job: claimed=%v err=%v", claimed, err)
		}
		job, claimed, err := store.ClaimNextRemoteCheckJob(ctx, prjA, "tok-sprite-1", tracker.RemoteCheckJobClaimRequest{
			RunnerID:      "sprite-1",
			RunnerOS:      "linux",
			RunnerArch:    "amd64",
			Capabilities:  []string{"gate", "sprite"},
			MaxOrgRunning: 1,
		}, baseTime.Add(4*time.Second))
		if err != nil || !claimed || job.Attempt != 1 || job.ClaimedByRunnerID != "sprite-1" {
			t.Fatalf("sprite-1 claim = (%+v, %v, %v)", job, claimed, err)
		}

		// Org running cap of 1 blocks a second claim in orgA.
		if _, err := store.SubmitRemoteCheckJob(ctx, prjA, "chk_2", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey: "idem-2",
			HeadSHA:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Command:        "make check-landing",
			RequiredOS:     "linux",
			RequiredArch:   "amd64",
		}, baseTime.Add(5*time.Second)); err != nil {
			return err
		}
		_, blocked, err := store.ClaimNextRemoteCheckJob(ctx, prjA, "tok-sprite-2", tracker.RemoteCheckJobClaimRequest{
			RunnerID:      "sprite-2",
			RunnerOS:      "linux",
			RunnerArch:    "amd64",
			Capabilities:  []string{"gate"},
			MaxOrgRunning: 1,
		}, baseTime.Add(6*time.Second))
		if err != nil || blocked {
			t.Fatalf("org cap should block second claim: claimed=%v err=%v", blocked, err)
		}

		// SBD/instance failure on attempt 1 automatically requeues chk_1.
		if _, err := store.RenewRemoteCheckJobLease(ctx, prjA, "chk_1", tracker.RemoteCheckJobRenewRequest{
			RunnerID:            "sprite-1",
			LeaseToken:          "tok-sprite-1",
			LeaseDurationSecond: 60,
			OutputSummary:       "attempt-1 output\n",
			OutputTruncated:     true,
			OutputBytes:         4096,
		}, baseTime.Add(8*time.Second)); err != nil {
			return err
		}
		requeued, err := store.CompleteRemoteCheckJob(ctx, prjA, "chk_1", tracker.RemoteCheckJobCompleteRequest{
			RunnerID:           "sprite-1",
			LeaseToken:         "tok-sprite-1",
			ExitCode:           137,
			OutputSummary:      "EXT4-fs (nbd0): read-only",
			RunnerOS:           "linux",
			RunnerArch:         "amd64",
			FailureAttribution: tracker.RemoteCheckFailureInstance,
		}, baseTime.Add(10*time.Second))
		if err != nil {
			return err
		}
		if requeued.Status != tracker.RemoteCheckJobStatusQueued || requeued.ClaimedByRunnerID != "" {
			t.Fatalf("instance failure did not requeue: %+v", requeued)
		}

		// sprite-2 claims attempt 2 and completes with exit 0.
		job2, claimed, err := store.ClaimNextRemoteCheckJob(ctx, prjA, "tok-sprite-2", tracker.RemoteCheckJobClaimRequest{
			RunnerID:     "sprite-2",
			RunnerOS:     "linux",
			RunnerArch:   "amd64",
			Capabilities: []string{"gate"},
		}, baseTime.Add(12*time.Second))
		if err != nil || !claimed || job2.JobID != "chk_1" || job2.Attempt != 2 {
			t.Fatalf("sprite-2 claim = (%+v, %v, %v)", job2, claimed, err)
		}
		if job2.OutputSummary != "" || job2.OutputTruncated || job2.OutputBytes != 0 {
			t.Fatalf("retried claim must clear prior attempt output, got summary=%q truncated=%v bytes=%d", job2.OutputSummary, job2.OutputTruncated, job2.OutputBytes)
		}
		completed, err := store.CompleteRemoteCheckJob(ctx, prjA, "chk_1", tracker.RemoteCheckJobCompleteRequest{
			RunnerID:      "sprite-2",
			LeaseToken:    "tok-sprite-2",
			ExitCode:      0,
			OutputSummary: "ok",
			RunnerOS:      "linux",
			RunnerArch:    "amd64",
			GoVersion:     "go1.27.0",
		}, baseTime.Add(20*time.Second))
		if err != nil {
			return err
		}
		if completed.Status != tracker.RemoteCheckJobStatusCompleted || completed.ExitCode == nil || *completed.ExitCode != 0 {
			t.Fatalf("completed job unexpected: %+v", completed)
		}

		// Subsequent submit with AllowReceiptReuse returns the passing linux/amd64 receipt immediately
		// only when OS, arch, and go_version match (INV-5).
		reused, err := store.SubmitRemoteCheckJob(ctx, prjA, "chk_reused", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:    "idem-reuse-linux",
			HeadSHA:           headSHA,
			Command:           "make check-landing",
			RequiredOS:        "linux",
			RequiredArch:      "amd64",
			RequiredGoVersion: "go1.27.0",
			AllowReceiptReuse: true,
		}, baseTime.Add(25*time.Second))
		if err != nil {
			return err
		}
		if !reused.ReusedReceipt || reused.JobID != "chk_1" {
			t.Fatalf("expected reused linux receipt chk_1, got %+v", reused)
		}
		wrongToolchain, err := store.SubmitRemoteCheckJob(ctx, prjA, "chk_wrong_go", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:    "idem-reuse-wrong-go",
			HeadSHA:           headSHA,
			Command:           "make check-landing",
			RequiredOS:        "linux",
			RequiredArch:      "amd64",
			RequiredGoVersion: "go1.26.0",
			AllowReceiptReuse: true,
		}, baseTime.Add(25*time.Second))
		if err != nil {
			return err
		}
		if wrongToolchain.ReusedReceipt || wrongToolchain.JobID != "chk_wrong_go" {
			t.Fatalf("mismatched go_version must not reuse receipt: %+v", wrongToolchain)
		}
		emptyPlatform, err := store.SubmitRemoteCheckJob(ctx, prjA, "chk_empty_plat", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:    "idem-reuse-empty-plat",
			HeadSHA:           headSHA,
			Command:           "make check-landing",
			AllowReceiptReuse: true,
		}, baseTime.Add(25*time.Second))
		if err != nil {
			return err
		}
		if emptyPlatform.ReusedReceipt || emptyPlatform.JobID != "chk_empty_plat" {
			t.Fatalf("empty platform must not reuse receipt: %+v", emptyPlatform)
		}
		darwinJob, err := store.SubmitRemoteCheckJob(ctx, prjA, "chk_darwin", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:    "idem-reuse-darwin",
			HeadSHA:           headSHA,
			Command:           "make check-landing",
			RequiredOS:        "darwin",
			RequiredArch:      "arm64",
			AllowReceiptReuse: true,
		}, baseTime.Add(26*time.Second))
		if err != nil {
			return err
		}
		if darwinJob.ReusedReceipt || darwinJob.JobID != "chk_darwin" {
			t.Fatalf("darwin request must not reuse linux receipt: %+v", darwinJob)
		}

		// Cancel running job and verify renew signals Cancelled=true.
		claimed2, ok, err := store.ClaimNextRemoteCheckJob(ctx, prjA, "tok-cancel", tracker.RemoteCheckJobClaimRequest{
			RunnerID:   "sprite-2",
			RunnerOS:   "linux",
			RunnerArch: "amd64",
		}, baseTime.Add(30*time.Second))
		if err != nil || !ok || claimed2.JobID != "chk_2" {
			t.Fatalf("claim chk_2 = (%+v, %v, %v)", claimed2, ok, err)
		}
		renewOutputResp, err := store.RenewRemoteCheckJobLease(ctx, prjA, "chk_2", tracker.RemoteCheckJobRenewRequest{
			RunnerID:            "sprite-2",
			LeaseToken:          "tok-cancel",
			LeaseDurationSecond: 60,
			OutputSummary:       "step 1\n",
			OutputTruncated:     true,
			OutputBytes:         8192,
		}, baseTime.Add(30*time.Second+500*time.Millisecond))
		if err != nil {
			return err
		}
		if renewOutputResp.Cancelled || renewOutputResp.Job == nil || renewOutputResp.Job.OutputSummary != "step 1\n" || !renewOutputResp.Job.OutputTruncated || renewOutputResp.Job.OutputBytes != 8192 {
			t.Fatalf("renew with output = %+v", renewOutputResp)
		}
		renewRepeatedResp, err := store.RenewRemoteCheckJobLease(ctx, prjA, "chk_2", tracker.RemoteCheckJobRenewRequest{
			RunnerID:            "sprite-2",
			LeaseToken:          "tok-cancel",
			LeaseDurationSecond: 60,
			OutputSummary:       "step 1\n",
			OutputTruncated:     true,
			OutputBytes:         16384,
		}, baseTime.Add(30*time.Second+650*time.Millisecond))
		if err != nil {
			return err
		}
		if renewRepeatedResp.Cancelled || renewRepeatedResp.Job == nil || renewRepeatedResp.Job.OutputSummary != "step 1\n" || !renewRepeatedResp.Job.OutputTruncated || renewRepeatedResp.Job.OutputBytes != 16384 {
			t.Fatalf("renew with repeated summary and higher output_bytes = %+v", renewRepeatedResp)
		}
		silentRenewResp, err := store.RenewRemoteCheckJobLease(ctx, prjA, "chk_2", tracker.RemoteCheckJobRenewRequest{
			RunnerID:            "sprite-2",
			LeaseToken:          "tok-cancel",
			LeaseDurationSecond: 60,
		}, baseTime.Add(30*time.Second+800*time.Millisecond))
		if err != nil {
			return err
		}
		if silentRenewResp.Cancelled || silentRenewResp.Job == nil || silentRenewResp.Job.OutputSummary != "step 1\n" || !silentRenewResp.Job.OutputTruncated || silentRenewResp.Job.OutputBytes != 16384 {
			t.Fatalf("silent renew must preserve prior output_summary and output_bytes, got %+v", silentRenewResp)
		}
		if silentRenewResp.Job.LeaseExpiresAt == nil || !silentRenewResp.Job.LeaseExpiresAt.After(*renewRepeatedResp.Job.LeaseExpiresAt) {
			t.Fatalf("silent renew did not advance lease_expires_at: before=%v after=%v", renewRepeatedResp.Job.LeaseExpiresAt, silentRenewResp.Job.LeaseExpiresAt)
		}
		if _, err := store.CancelRemoteCheckJob(ctx, prjA, "chk_2", baseTime.Add(31*time.Second)); err != nil {
			return err
		}
		renewResp, err := store.RenewRemoteCheckJobLease(ctx, prjA, "chk_2", tracker.RemoteCheckJobRenewRequest{
			RunnerID:   "sprite-2",
			LeaseToken: "tok-cancel",
		}, baseTime.Add(32*time.Second))
		if err != nil {
			return err
		}
		if !renewResp.Cancelled {
			t.Fatalf("expected renewResp.Cancelled=true after cancel, got %+v", renewResp)
		}

		// Exhausted running lease expires into failed (instance) instead of sticking in running.
		if _, err := store.SubmitRemoteCheckJob(ctx, prjA, "chk_expire", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey:     "idem-expire",
			HeadSHA:            "cccccccccccccccccccccccccccccccccccccccc",
			Command:            "make check-landing",
			RequiredCapability: "arm-expire",
			RequiredOS:         "linux",
			RequiredArch:       "arm64",
			MaxAttempts:        1,
		}, baseTime.Add(40*time.Second)); err != nil {
			return err
		}
		if _, err := store.CancelRemoteCheckJob(ctx, prjA, "chk_empty_plat", baseTime.Add(40*time.Second)); err != nil {
			return err
		}
		expClaim, ok, err := store.ClaimNextRemoteCheckJob(ctx, prjA, "tok-exp", tracker.RemoteCheckJobClaimRequest{
			RunnerID:            "sprite-arm",
			RunnerOS:            "linux",
			RunnerArch:          "arm64",
			Capabilities:        []string{"arm-expire"},
			LeaseDurationSecond: 10,
		}, baseTime.Add(41*time.Second))
		if err != nil || !ok || expClaim.JobID != "chk_expire" {
			t.Fatalf("claim chk_expire = (%+v, %v, %v)", expClaim, ok, err)
		}
		if _, _, err := store.ClaimNextRemoteCheckJob(ctx, prjA, "tok-exp-2", tracker.RemoteCheckJobClaimRequest{
			RunnerID:   "sprite-arm",
			RunnerOS:   "linux",
			RunnerArch: "arm64",
		}, baseTime.Add(60*time.Second)); err != nil {
			return err
		}
		expired, err := store.GetRemoteCheckJob(ctx, prjA, "chk_expire")
		if err != nil {
			return err
		}
		if expired.Status != tracker.RemoteCheckJobStatusFailed || expired.FailureAttribution != tracker.RemoteCheckFailureInstance {
			t.Fatalf("expected exhausted lease to fail as instance, got %+v", expired)
		}
		claimable, err := store.CountClaimableRemoteCheckJobs(ctx, prjA, "", baseTime.Add(60*time.Second), 10)
		if err != nil {
			return err
		}
		if claimable != 2 {
			t.Fatalf("CountClaimableRemoteCheckJobs(any) = %d, want 2 (chk_wrong_go + chk_darwin)", claimable)
		}
		linuxClaimable, err := store.CountClaimableRemoteCheckJobs(ctx, prjA, "linux", baseTime.Add(60*time.Second), 10)
		if err != nil {
			return err
		}
		if linuxClaimable != 1 {
			t.Fatalf("CountClaimableRemoteCheckJobs(linux) = %d, want 1 (chk_wrong_go only)", linuxClaimable)
		}
		capped, err := store.CountClaimableRemoteCheckJobs(ctx, prjA, "", baseTime.Add(60*time.Second), 1)
		if err != nil {
			return err
		}
		if capped != 1 {
			t.Fatalf("CountClaimableRemoteCheckJobs(maxCount=1) = %d, want 1", capped)
		}
		serving, err := store.ListRemoteCheckRunners(ctx, []string{"sprite-1", "sprite-2", "sprite-arm", "sprite-never"})
		if err != nil {
			return err
		}
		if !serving["sprite-2"] {
			t.Fatalf("expected sprite-2 (completed job) in ListRemoteCheckRunners, got %+v", serving)
		}
		if serving["sprite-1"] {
			t.Fatalf("expected sprite-1 (requeued instance failure) excluded from ListRemoteCheckRunners, got %+v", serving)
		}
		if serving["sprite-arm"] {
			t.Fatalf("expected sprite-arm (only instance-failed job) excluded from ListRemoteCheckRunners, got %+v", serving)
		}
		if serving["sprite-never"] {
			t.Fatalf("expected sprite-never excluded from ListRemoteCheckRunners, got %+v", serving)
		}
		queueReader, ok := store.(leasestore.RemoteCheckJobQueueReader)
		if !ok {
			t.Fatalf("store %T does not implement RemoteCheckJobQueueReader", store)
		}
		summary, err := queueReader.QueuedRemoteCheckJobSummary(ctx, prjA, baseTime.Add(60*time.Second), 10)
		if err != nil {
			return err
		}
		if summary.Count != 2 || summary.OldestCreatedAt.IsZero() {
			t.Fatalf("QueuedRemoteCheckJobSummary(prjA) = %+v, want count=2 with non-zero OldestCreatedAt", summary)
		}
		return nil
	})
	withStore(t, orgB, func(ctx context.Context, store leasestore.RemoteCheckJobStore) error {
		serving, err := store.ListRemoteCheckRunners(ctx, []string{"sprite-2"})
		if err != nil {
			return err
		}
		if serving["sprite-2"] {
			t.Fatalf("expected orgB ListRemoteCheckRunners to be tenant-isolated, got %+v", serving)
		}
		queueReader, ok := store.(leasestore.RemoteCheckJobQueueReader)
		if !ok {
			t.Fatalf("store %T does not implement RemoteCheckJobQueueReader", store)
		}
		summary, err := queueReader.QueuedRemoteCheckJobSummary(ctx, prjB, baseTime.Add(60*time.Second), 10)
		if err != nil {
			return err
		}
		if summary.Count != 1 || !summary.OldestCreatedAt.Equal(baseTime) {
			t.Fatalf("QueuedRemoteCheckJobSummary(prjB) = %+v, want count=1 oldest=%s", summary, baseTime)
		}
		if _, err := store.CancelRemoteCheckJob(ctx, prjB, "chk_1", baseTime.Add(61*time.Second)); err != nil {
			return err
		}
		empty, err := queueReader.QueuedRemoteCheckJobSummary(ctx, prjB, baseTime.Add(62*time.Second), 10)
		if err != nil {
			return err
		}
		if empty.Count != 0 || !empty.OldestCreatedAt.IsZero() {
			t.Fatalf("QueuedRemoteCheckJobSummary(prjB empty) = %+v, want zero summary", empty)
		}
		return nil
	})
}

func TestSummarizeRemoteCheckJobs(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	pgstoretest.SeedCore(t, admin)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	org := tracker.OrganizationID("org_alpha")
	prjA := tracker.ProjectID("prj_alpha")
	prjB := tracker.ProjectID("prj_beta")

	withStore := func(t *testing.T, fn func(context.Context, leasestore.RemoteCheckJobStore) error) {
		t.Helper()
		if err := repository.Write(t.Context(), org, corestore.Serving, func(s corestore.Writer) error {
			return fn(t.Context(), s.(leasestore.RemoteCheckJobStore))
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Empty project summary is all zeros.
	withStore(t, func(ctx context.Context, store leasestore.RemoteCheckJobStore) error {
		empty, err := store.SummarizeRemoteCheckJobs(ctx, prjA, now.Add(-24*time.Hour), now, 10000)
		if err != nil {
			return err
		}
		if empty.TotalJobs != 0 || empty.SpriteActiveMinutes != 0 || empty.QueueWaitP50Seconds != 0 {
			t.Fatalf("empty summary = %+v, want all zeros", empty)
		}
		return nil
	})

	// Seed jobs for prjA (within 24h + 1 outside 24h) and prjB (isolation check).
	withStore(t, func(ctx context.Context, store leasestore.RemoteCheckJobStore) error {
		submit := func(prj tracker.ProjectID, id string, createdAt time.Time) {
			if _, err := store.SubmitRemoteCheckJob(ctx, prj, id, tracker.RemoteCheckJobSubmitRequest{
				IdempotencyKey: "idem-" + id,
				HeadSHA:        "sha-" + id,
				Command:        "go test ./...",
				MaxAttempts:    1,
			}, createdAt); err != nil {
				t.Fatalf("submit %s: %v", id, err)
			}
		}
		claim := func(prj tracker.ProjectID, token string, claimedAt time.Time) tracker.RemoteCheckJob {
			job, ok, err := store.ClaimNextRemoteCheckJob(ctx, prj, token, tracker.RemoteCheckJobClaimRequest{
				RunnerID:   "sprite-1",
				RunnerOS:   "linux",
				RunnerArch: "amd64",
			}, claimedAt)
			if err != nil || !ok {
				t.Fatalf("claim %s = (%v, %v)", token, ok, err)
			}
			return job
		}
		complete := func(prj tracker.ProjectID, job tracker.RemoteCheckJob, exitCode int, attr string, finishedAt time.Time) {
			if _, err := store.CompleteRemoteCheckJob(ctx, prj, job.JobID, tracker.RemoteCheckJobCompleteRequest{
				RunnerID:           "sprite-1",
				LeaseToken:         job.LeaseToken,
				ExitCode:           exitCode,
				RunnerOS:           "linux",
				RunnerArch:         "amd64",
				FailureAttribution: attr,
			}, finishedAt); err != nil {
				t.Fatalf("complete %s: %v", job.JobID, err)
			}
		}

		// Outside 24h window: should be excluded from 24h summary.
		tOld := now.Add(-30 * time.Hour)
		submit(prjA, "old-1", tOld)
		jOld := claim(prjA, "tok-old", tOld.Add(5*time.Second))
		complete(prjA, jOld, 0, tracker.RemoteCheckFailureNone, tOld.Add(35*time.Second))

		// Job 1: succeeded, queue wait 10s, run duration 60s.
		t1 := now.Add(-2 * time.Hour)
		submit(prjA, "a-ok-1", t1)
		j1 := claim(prjA, "tok-1", t1.Add(10*time.Second))
		complete(prjA, j1, 0, tracker.RemoteCheckFailureNone, t1.Add(70*time.Second))

		// Job 2: failed (source), queue wait 30s, run duration 120s.
		t2 := now.Add(-90 * time.Minute)
		submit(prjA, "a-fail-src", t2)
		j2 := claim(prjA, "tok-2", t2.Add(30*time.Second))
		complete(prjA, j2, 1, tracker.RemoteCheckFailureSource, t2.Add(150*time.Second))

		// Job 3: failed (instance), queue wait 50s, run duration 180s.
		t3 := now.Add(-60 * time.Minute)
		submit(prjA, "a-fail-inst", t3)
		j3 := claim(prjA, "tok-3", t3.Add(50*time.Second))
		complete(prjA, j3, 1, tracker.RemoteCheckFailureInstance, t3.Add(230*time.Second))

		// Job 4: running, queue wait 20s, not finished yet.
		t4 := now.Add(-10 * time.Minute)
		submit(prjA, "a-running", t4)
		_ = claim(prjA, "tok-4", t4.Add(20*time.Second))

		// Job 5: queued, unclaimed.
		t5 := now.Add(-5 * time.Minute)
		submit(prjA, "a-queued", t5)

		// Project B: 1 succeeded job, must not leak into prjA.
		tb := now.Add(-30 * time.Minute)
		submit(prjB, "b-ok-1", tb)
		jb := claim(prjB, "tok-b1", tb.Add(5*time.Second))
		complete(prjB, jb, 0, tracker.RemoteCheckFailureNone, tb.Add(35*time.Second))

		gotA, err := store.SummarizeRemoteCheckJobs(ctx, prjA, now.Add(-24*time.Hour), now, 10000)
		if err != nil {
			return err
		}
		if gotA.TotalJobs != 5 || gotA.QueuedJobs != 1 || gotA.RunningJobs != 1 || gotA.SucceededJobs != 1 || gotA.FailedJobs != 2 {
			t.Fatalf("prjA counts = %+v, want total=5 queued=1 running=1 succeeded=1 failed=2", gotA)
		}
		if gotA.FailedSourceJobs != 1 || gotA.FailedInstanceJobs != 1 || gotA.FailedOtherJobs != 0 {
			t.Fatalf("prjA failure attribution = %+v", gotA)
		}
		if gotA.ClaimedJobs != 4 || gotA.FinishedJobs != 3 {
			t.Fatalf("prjA claimed/finished = %d/%d, want 4/3", gotA.ClaimedJobs, gotA.FinishedJobs)
		}
		// Queue waits: [10, 20, 30, 50] -> p50 = 25, p90 = 44.
		if gotA.QueueWaitP50Seconds != 25 || gotA.QueueWaitP90Seconds != 44 {
			t.Fatalf("prjA queue wait p50=%v p90=%v, want 25, 44", gotA.QueueWaitP50Seconds, gotA.QueueWaitP90Seconds)
		}
		// Run durations: [60, 120, 180] -> p50 = 120, p90 = 168.
		if gotA.RunDurationP50Seconds != 120 || gotA.RunDurationP90Seconds != 168 {
			t.Fatalf("prjA run duration p50=%v p90=%v, want 120, 168", gotA.RunDurationP50Seconds, gotA.RunDurationP90Seconds)
		}
		// Active minutes: (60 + 120 + 180) / 60 = 6.0.
		if gotA.SpriteActiveMinutes != 6 {
			t.Fatalf("prjA sprite active minutes = %v, want 6", gotA.SpriteActiveMinutes)
		}

		gotB, err := store.SummarizeRemoteCheckJobs(ctx, prjB, now.Add(-24*time.Hour), now, 10000)
		if err != nil {
			return err
		}
		if gotB.TotalJobs != 1 || gotB.SucceededJobs != 1 || gotB.SpriteActiveMinutes != 0.5 {
			t.Fatalf("prjB summary = %+v, want total=1 succeeded=1 active=0.5", gotB)
		}
		return nil
	})
}
