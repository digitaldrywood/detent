//go:build unix

package procgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const workerNiceDelta = 5

func Configure(ctx context.Context, cmd *exec.Cmd) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	if err := configureSandboxCapabilities(ctx, cmd); err != nil {
		cmd.Err = errors.Join(cmd.Err, err)
	}
	terminationCtx := context.WithoutCancel(ctx)
	cmd.Cancel = func() error {
		identity, err := Inspect(cmd)
		if err != nil {
			return TerminateTree(cmd, GroupID(cmd))
		}
		_, err = Terminate(terminationCtx, identity, DefaultTerminationGrace)
		return err
	}
}

func WaitOwned(ctx context.Context, cmd *exec.Cmd, identity Identity) (error, error) {
	return waitOwned(ctx, cmd, identity, Terminate)
}

func RetireOwned(ctx context.Context, cmd *exec.Cmd, identity Identity) error {
	return retireOwned(ctx, cmd, identity, Terminate)
}

func waitOwned(ctx context.Context, cmd *exec.Cmd, identity Identity, terminate func(context.Context, Identity, time.Duration) (TerminationOutcome, error)) (error, error) {
	waitErr := Wait(cmd)
	return waitErr, retireOwned(ctx, cmd, identity, terminate)
}

func retireOwned(ctx context.Context, cmd *exec.Cmd, identity Identity, terminate func(context.Context, Identity, time.Duration) (TerminationOutcome, error)) error {
	outcome, cleanupErr := terminate(context.WithoutCancel(ctx), identity, DefaultTerminationGrace)
	if identity.PID == identity.GroupID {
		cleanupErr = ReapedGroupSignalError(cmd.ProcessState, identity.GroupID, cleanupErr)
	}
	if cleanupErr != nil {
		return fmt.Errorf("retire owned process group: %w", cleanupErr)
	}
	if outcome == TerminationOutcomeStaleIdentity {
		return errors.New("owned process group identity changed before retirement")
	}
	return nil
}

func GroupID(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil || pgid <= 0 {
		return cmd.Process.Pid
	}
	return pgid
}

func Deprioritize(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return ErrProcessNotRunning
	}
	current, err := processNice(os.Getpid())
	if err != nil {
		return fmt.Errorf("read Detent process priority: %w", err)
	}
	target := min(19, current+workerNiceDelta)
	if err := unix.Setpriority(unix.PRIO_PROCESS, cmd.Process.Pid, target); errors.Is(err, syscall.ESRCH) {
		return nil
	} else if err != nil {
		return fmt.Errorf("set worker process %d priority: %w", cmd.Process.Pid, err)
	}
	return nil
}

func TerminateTree(cmd *exec.Cmd, processGroupID int) error {
	return terminateTree(cmd, processGroupID, syscall.Kill, inspectProcessGroup)
}

func terminateTree(
	cmd *exec.Cmd,
	processGroupID int,
	signal func(int, syscall.Signal) error,
	inspect func(int) ([]processGroupMember, error),
) error {
	if processGroupID > 0 {
		err := signal(-processGroupID, syscall.SIGKILL)
		if err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if errors.Is(err, syscall.EPERM) && confirmSignaledGroupExit(processGroupID, signal, inspect) {
			return nil
		}
		return err
	}
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func confirmSignaledGroupExit(
	processGroupID int,
	signal func(int, syscall.Signal) error,
	inspect func(int) ([]processGroupMember, error),
) bool {
	members, err := inspect(processGroupID)
	if err != nil || !processGroupExited(members) {
		return false
	}
	return len(members) > 0 || errors.Is(signal(-processGroupID, 0), syscall.ESRCH)
}

func Cleanup(processGroupID int) error {
	return cleanup(processGroupID, syscall.Kill, inspectProcessGroup)
}

func cleanup(
	processGroupID int,
	signal func(int, syscall.Signal) error,
	inspect func(int) ([]processGroupMember, error),
) error {
	if processGroupID <= 0 {
		return nil
	}
	err := signal(-processGroupID, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if errors.Is(err, syscall.EPERM) && confirmSignaledGroupExit(processGroupID, signal, inspect) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("signal process group %d with SIGKILL: %w", processGroupID, err)
	}
	if waitForProcessGroupExit(processGroupID, DefaultTerminationGrace) {
		return nil
	}
	members, inspectErr := inspect(processGroupID)
	if inspectErr == nil && processGroupExited(members) {
		return nil
	}
	if !processTargetAlive(0, processGroupID) {
		return nil
	}
	if inspectErr == nil {
		members, inspectErr = inspect(processGroupID)
		if inspectErr == nil && processGroupExited(members) {
			return nil
		}
	}
	return fmt.Errorf(
		"process group %d remained alive after SIGKILL: surviving_processes=%s",
		processGroupID,
		describeProcessGroup(members, inspectErr),
	)
}

func waitForProcessGroupExit(processGroupID int, grace time.Duration) bool {
	if grace <= 0 {
		grace = DefaultTerminationGrace
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !processTargetAlive(0, processGroupID) {
			return true
		}
		select {
		case <-timer.C:
			return false
		case <-ticker.C:
		}
	}
}

type processGroupMember struct {
	pid     string
	ppid    string
	state   string
	command string
}

func processGroupExited(members []processGroupMember) bool {
	if len(members) == 0 {
		return true
	}
	for _, member := range members {
		if !strings.HasPrefix(member.state, "Z") {
			return false
		}
	}
	return true
}

func describeProcessGroup(members []processGroupMember, err error) string {
	if err != nil {
		return "unavailable (" + err.Error() + ")"
	}
	if len(members) == 0 {
		return "none listed"
	}
	descriptions := make([]string, 0, len(members))
	for _, member := range members {
		descriptions = append(descriptions, fmt.Sprintf(
			"pid=%s ppid=%s state=%s command=%s",
			member.pid,
			member.ppid,
			member.state,
			member.command,
		))
	}
	return strings.Join(descriptions, "; ")
}

func Terminate(ctx context.Context, identity Identity, grace time.Duration) (TerminationOutcome, error) {
	return terminate(ctx, identity, grace, inspectProcess, processTargetAlive, signalProcessTarget, waitForProcessTargetExit, inspectProcessGroup)
}

func terminate(ctx context.Context, identity Identity, grace time.Duration, inspect func(int) (Identity, error),
	alive func(int, int) bool, signal func(int, int, syscall.Signal) error,
	wait func(context.Context, int, int, time.Duration) bool, inspectGroup func(int) ([]processGroupMember, error),
) (TerminationOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if identity.PID <= 0 {
		return TerminationOutcomeAlreadyExited, nil
	}
	if identity.GroupID <= 0 || identity.StartedAt.IsZero() {
		return TerminationOutcomeStaleIdentity, nil
	}

	if outcome, err := checkTerminationIdentity(identity, inspect); err != nil || outcome != "" {
		return outcome, err
	}
	groupID := identity.GroupID
	if !alive(identity.PID, groupID) {
		return TerminationOutcomeAlreadyExited, nil
	}
	if err := signal(identity.PID, groupID, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) ||
			errors.Is(err, syscall.EPERM) && confirmProcessTargetExit(identity.PID, groupID, signal, inspectGroup) {
			return TerminationOutcomeAlreadyExited, nil
		}
		return "", err
	}
	if wait(ctx, identity.PID, groupID, grace) ||
		confirmProcessTargetExit(identity.PID, groupID, signal, inspectGroup) {
		return TerminationOutcomeTerminated, nil
	}
	if outcome, err := checkTerminationIdentity(identity, inspect); err != nil || outcome != "" {
		return outcome, err
	}
	if err := signal(identity.PID, groupID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		if !errors.Is(err, syscall.EPERM) ||
			!confirmProcessTargetExit(identity.PID, groupID, signal, inspectGroup) {
			return "", err
		}
		return TerminationOutcomeKilled, nil
	}
	if !wait(context.Background(), identity.PID, groupID, grace) &&
		!confirmProcessTargetExit(identity.PID, groupID, signal, inspectGroup) {
		return "", fmt.Errorf("process group %d remained alive after SIGKILL", groupID)
	}
	return TerminationOutcomeKilled, nil
}

func checkTerminationIdentity(identity Identity, inspect func(int) (Identity, error)) (TerminationOutcome, error) {
	current, err := inspect(identity.PID)
	if err != nil && !errors.Is(err, ErrProcessNotRunning) {
		return "", err
	}
	if err == nil && !sameIdentity(current, identity) {
		return TerminationOutcomeStaleIdentity, nil
	}
	return "", nil
}

type observedProcess struct {
	pid      int
	rssBytes int64
	zombie   bool
}

func psCommand(args ...string) (*exec.Cmd, error) {
	path, err := exec.LookPath("ps")
	if err != nil {
		return nil, fmt.Errorf("locate ps: %w", err)
	}
	return &exec.Cmd{
		Path: path,
		Args: append([]string{"ps"}, args...),
		Env:  append(os.Environ(), "LC_ALL=C"),
	}, nil
}

func observeProcesses(identities []Identity) ([]Observation, error) {
	cmd, err := psCommand("-axo", "pid=,ppid=,pgid=,rss=,stat=")
	if err != nil {
		return nil, err
	}
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("inspect worker processes: %w", err)
	}

	leaders := make(map[int]struct{})
	byGroup := make(map[int][]observedProcess)
	byParent := make(map[int][]int)
	for line := range strings.Lines(string(output)) {
		fields := strings.Fields(line)
		if len(fields) != 5 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		groupID, groupErr := strconv.Atoi(fields[2])
		rssKB, rssErr := strconv.ParseInt(fields[3], 10, 64)
		if pidErr != nil || ppidErr != nil || groupErr != nil || rssErr != nil {
			continue
		}
		process := observedProcess{
			pid:      pid,
			rssBytes: max(rssKB, 0) * 1024,
			zombie:   strings.HasPrefix(fields[4], "Z"),
		}
		leaders[pid] = struct{}{}
		byGroup[groupID] = append(byGroup[groupID], process)
		if !process.zombie && ppid > 0 && pid != ppid {
			byParent[ppid] = append(byParent[ppid], pid)
		}
	}

	observations := make([]Observation, 0, len(identities))
	for _, identity := range identities {
		observation := Observation{Identity: identity, GroupObserved: true}
		if identity.PID <= 0 || identity.StartedAt.IsZero() {
			observations = append(observations, observation)
			continue
		}
		if _, present := leaders[identity.PID]; present {
			outcome, err := checkTerminationIdentity(identity, inspectProcess)
			if err != nil {
				return nil, err
			}
			if outcome == TerminationOutcomeStaleIdentity {
				observation.Stale = true
				observations = append(observations, observation)
				continue
			}
		}
		groupID := identity.GroupID
		if groupID <= 0 {
			groupID = identity.PID
		}
		children := make(map[int]struct{})
		for _, childPID := range byParent[identity.PID] {
			children[childPID] = struct{}{}
		}
		for _, process := range byGroup[groupID] {
			if process.zombie {
				continue
			}
			observation.ProcessCount++
			observation.RSSBytes += process.rssBytes
			if process.pid != identity.PID {
				children[process.pid] = struct{}{}
			}
		}
		observation.ChildCount = len(children)
		observation.Alive = observation.ProcessCount > 0
		observations = append(observations, observation)
	}
	return observations, nil
}

func signalProcessTarget(pid int, groupID int, signal syscall.Signal) error {
	if groupID > 0 {
		return syscall.Kill(-groupID, signal)
	}
	return syscall.Kill(pid, signal)
}

func processTargetAlive(pid int, groupID int) bool {
	err := signalProcessTarget(pid, groupID, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func confirmProcessTargetExit(
	pid int,
	groupID int,
	signal func(int, int, syscall.Signal) error,
	inspect func(int) ([]processGroupMember, error),
) bool {
	if groupID > 0 {
		members, err := inspect(groupID)
		if err == nil && len(members) > 0 {
			return processGroupExited(members)
		}
	}
	return errors.Is(signal(pid, groupID, 0), syscall.ESRCH)
}

func waitForProcessTargetExit(ctx context.Context, pid int, groupID int, grace time.Duration) bool {
	if grace <= 0 {
		grace = DefaultTerminationGrace
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !processTargetAlive(pid, groupID) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-ticker.C:
		}
	}
}

func startAcknowledged(cmd *exec.Cmd, acknowledge func(Identity) error) error {
	if cmd.Err != nil {
		return cmd.Err
	}
	extraFiles := cmd.ExtraFiles
	fd := 3 + len(extraFiles)
	if fd > 9 {
		return errors.New("no descriptor available for worker acknowledgement")
	}
	input, release, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("open worker acknowledgement pipe: %w", err)
	}
	defer func() {
		if closeErr := release.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			_ = closeErr
		}
	}()
	cmd.ExtraFiles = append(cmd.ExtraFiles, input)
	defer func() { cmd.ExtraFiles = extraFiles }()
	script := fmt.Sprintf(`IFS= read -r permission <&%d && [ "$permission" = go ] || exit 1; exec %d<&-; exec "$@"`, fd, fd)
	args := []string{"sh", "-c", script, "sh", cmd.Path}
	if len(cmd.Args) > 0 {
		args = append(args, cmd.Args[1:]...)
	}
	cmd.Args = args
	cmd.Path = "/bin/sh"
	if err := Start(cmd); err != nil {
		return errors.Join(err, input.Close())
	}
	group := GroupID(cmd)
	if err := input.Close(); err != nil {
		return errors.Join(err, release.Close(), TerminateTree(cmd, group), Wait(cmd))
	}
	identity, err := Inspect(cmd)
	if err == nil {
		err = acknowledge(identity)
	}
	if err != nil {
		launchErr := fmt.Errorf("acknowledge worker launch: %w", err)
		closeErr := release.Close()
		waitErr := Wait(cmd)
		if closeErr != nil {
			return launchRollbackError{launch: launchErr, cleanup: errors.Join(closeErr, waitErr)}
		}
		return launchErr
	}
	if _, err := release.WriteString("go\n"); err != nil {
		cleanupErr := errors.Join(release.Close(), TerminateTree(cmd, group))
		waitErr := Wait(cmd)
		if cleanupErr != nil {
			return launchRollbackError{launch: err, cleanup: errors.Join(cleanupErr, waitErr)}
		}
		return err
	}
	return nil
}
