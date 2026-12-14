package runner

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type recordingRemoteCheckClient struct {
	mu           sync.Mutex
	jobs         map[string]tracker.RemoteCheckJob
	submitCalls  int
	getCalls     int
	cancelCalls  int
	completeOnN  int
	cancelCalled chan string
}

func (c *recordingRemoteCheckClient) SubmitRemoteCheckJob(_ context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.submitCalls++
	if c.jobs == nil {
		c.jobs = make(map[string]tracker.RemoteCheckJob)
	}
	job := tracker.RemoteCheckJob{
		JobID:          "chk_ssh_1",
		IdempotencyKey: req.IdempotencyKey,
		WorkItemID:     req.WorkItemID,
		HeadSHA:        req.HeadSHA,
		GitRef:         req.GitRef,
		Command:        req.Command,
		Status:         tracker.RemoteCheckJobStatusQueued,
	}
	c.jobs[job.JobID] = job
	return job, nil
}

func (c *recordingRemoteCheckClient) GetRemoteCheckJob(_ context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	job := c.jobs[jobID]
	if c.completeOnN > 0 && c.getCalls >= c.completeOnN && job.Status == tracker.RemoteCheckJobStatusQueued {
		exitCode := 0
		job.Status = tracker.RemoteCheckJobStatusCompleted
		job.ExitCode = &exitCode
		job.OutputSummary = "ok"
		c.jobs[jobID] = job
	}
	return job, nil
}

func (c *recordingRemoteCheckClient) CancelRemoteCheckJob(_ context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelCalls++
	job := c.jobs[jobID]
	job.Status = tracker.RemoteCheckJobStatusCancelled
	c.jobs[jobID] = job
	if c.cancelCalled != nil {
		select {
		case c.cancelCalled <- jobID:
		default:
		}
	}
	return job, nil
}

func (c *recordingRemoteCheckClient) ClaimNextRemoteCheckJob(context.Context, tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	return tracker.RemoteCheckJob{}, false, nil
}

func (c *recordingRemoteCheckClient) RenewRemoteCheckJobLease(context.Context, string, tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	return tracker.RemoteCheckJobRenewResponse{}, nil
}

func (c *recordingRemoteCheckClient) CompleteRemoteCheckJob(context.Context, string, tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	return tracker.RemoteCheckJob{}, nil
}

func TestSSHRemoteCheckClientReachesCentralClient(t *testing.T) {
	store := &recordingRemoteCheckClient{completeOnN: 2}
	central := &Runner{remoteCheckClient: store}
	left, right := net.Pipe()
	t.Cleanup(func() { left.Close(); right.Close() })
	centralPeer := NewSSHPeer(t.Context(), left, left, central.SSHCallbackHandler(RunRequest{}))
	t.Cleanup(centralPeer.Close)
	remotePeer := NewSSHPeer(t.Context(), right, right, nil)
	t.Cleanup(remotePeer.Close)
	var remote remotecheck.Client = SSHRemoteCheckClient{Peer: remotePeer}

	if !central.RemoteChecksEnabled() || (&Runner{}).RemoteChecksEnabled() {
		t.Fatal("RemoteChecksEnabled did not match configured client")
	}

	req := tracker.RemoteCheckJobSubmitRequest{
		IdempotencyKey: "key-1",
		WorkItemID:     "wi-1",
		HeadSHA:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		GitRef:         "refs/detent/checks/wi-1/key-1",
		Command:        "make pr-gate",
	}
	job, err := remotecheck.SubmitAndWait(t.Context(), remote, req, remotecheck.SubmitOptions{
		PollInitial: time.Millisecond,
		PollMax:     time.Millisecond,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("SubmitAndWait error = %v", err)
	}
	if job.Status != tracker.RemoteCheckJobStatusCompleted || job.ExitCode == nil || *job.ExitCode != 0 {
		t.Fatalf("job = %+v, want completed exit_code=0", job)
	}

	if _, _, err := remote.ClaimNextRemoteCheckJob(t.Context(), tracker.RemoteCheckJobClaimRequest{}); err == nil {
		t.Fatal("ClaimNextRemoteCheckJob unexpectedly succeeded on SSH client")
	}
	if _, err := remote.RenewRemoteCheckJobLease(t.Context(), job.JobID, tracker.RemoteCheckJobRenewRequest{}); err == nil {
		t.Fatal("RenewRemoteCheckJobLease unexpectedly succeeded on SSH client")
	}
	if _, err := remote.CompleteRemoteCheckJob(t.Context(), job.JobID, tracker.RemoteCheckJobCompleteRequest{}); err == nil {
		t.Fatal("CompleteRemoteCheckJob unexpectedly succeeded on SSH client")
	}

	// Direct RPC calls to worker-side methods or nil central client must fail cleanly.
	if err := remotePeer.Call(t.Context(), "remote_check.claim", nil, tracker.RemoteCheckJobClaimRequest{}); err == nil {
		t.Fatal("direct remote_check.claim RPC unexpectedly succeeded")
	}
	nilCentral := &Runner{}
	nilLeft, nilRight := net.Pipe()
	t.Cleanup(func() { nilLeft.Close(); nilRight.Close() })
	nilCentralPeer := NewSSHPeer(t.Context(), nilLeft, nilLeft, nilCentral.SSHCallbackHandler(RunRequest{}))
	t.Cleanup(nilCentralPeer.Close)
	nilRemotePeer := NewSSHPeer(t.Context(), nilRight, nilRight, nil)
	t.Cleanup(nilRemotePeer.Close)
	if _, err := (SSHRemoteCheckClient{Peer: nilRemotePeer}).SubmitRemoteCheckJob(t.Context(), req); err == nil {
		t.Fatal("SubmitRemoteCheckJob unexpectedly succeeded when central remoteCheckClient is nil")
	}
}

func TestSSHRemoteCheckClientForwardsCancellation(t *testing.T) {
	store := &recordingRemoteCheckClient{cancelCalled: make(chan string, 1)}
	central := &Runner{remoteCheckClient: store}
	left, right := net.Pipe()
	t.Cleanup(func() { left.Close(); right.Close() })
	centralPeer := NewSSHPeer(t.Context(), left, left, central.SSHCallbackHandler(RunRequest{}))
	t.Cleanup(centralPeer.Close)
	remotePeer := NewSSHPeer(t.Context(), right, right, nil)
	t.Cleanup(remotePeer.Close)
	remote := SSHRemoteCheckClient{Peer: remotePeer}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := remotecheck.SubmitAndWait(ctx, remote, tracker.RemoteCheckJobSubmitRequest{
		IdempotencyKey: "key-cancel",
		WorkItemID:     "wi-2",
		HeadSHA:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		GitRef:         "refs/detent/checks/wi-2/key-cancel",
		Command:        "make pr-gate",
	}, remotecheck.SubmitOptions{
		PollInitial: time.Millisecond,
		PollMax:     time.Millisecond,
		Sleep: func(ctx context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		},
	})
	if err == nil {
		t.Fatal("SubmitAndWait error = nil, want context cancellation")
	}
	select {
	case jobID := <-store.cancelCalled:
		if jobID != "chk_ssh_1" {
			t.Fatalf("cancelled job = %q, want chk_ssh_1", jobID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CancelRemoteCheckJob was not forwarded to central client")
	}
}
