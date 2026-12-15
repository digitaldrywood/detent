//go:build windows

package procgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func Configure(_ context.Context, cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		return TerminateTree(cmd, 0)
	}
}

type windowsJob struct {
	job     windows.Handle
	process windows.Handle
}

var windowsJobs = struct {
	sync.Mutex
	byPID map[int]windowsJob
}{byPID: make(map[int]windowsJob)}

func Start(cmd *exec.Cmd) error {
	return startWindows(cmd, windows.AssignProcessToJobObject, resumeWindowsProcess)
}

func startAcknowledged(cmd *exec.Cmd, acknowledge func(Identity) error) error {
	return startWindows(cmd, windows.AssignProcessToJobObject, func(pid int) error {
		identity, err := Inspect(cmd)
		if err != nil {
			return err
		}
		if err := acknowledge(identity); err != nil {
			return fmt.Errorf("acknowledge worker launch: %w", err)
		}
		return resumeWindowsProcess(pid)
	})
}

func Wait(cmd *exec.Cmd) error {
	groupID := GroupID(cmd)
	return errors.Join(waitWindowsJob(cmd, groupID))
}

func WaitOwned(_ context.Context, cmd *exec.Cmd, identity Identity) (error, error) {
	return waitWindowsJob(cmd, identity.GroupID)
}

func RetireOwned(_ context.Context, _ *exec.Cmd, identity Identity) error {
	return Cleanup(identity.GroupID)
}

func waitWindowsJob(cmd *exec.Cmd, groupID int) (error, error) {
	return cmd.Wait(), Cleanup(groupID)
}

func startWindows(cmd *exec.Cmd, assign func(windows.Handle, windows.Handle) error, resume func(int) error) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create worker job: %w", err)
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return errors.Join(fmt.Errorf("configure worker job: %w", err), windows.CloseHandle(job))
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	flags := cmd.SysProcAttr.CreationFlags
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	defer func() { cmd.SysProcAttr.CreationFlags = flags }()

	windowsJobs.Lock()
	err = cmd.Start()
	if err != nil {
		windowsJobs.Unlock()
		return errors.Join(err, windows.CloseHandle(job))
	}
	process, err := openProcess(cmd.Process.Pid, windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE)
	if err == nil {
		err = assign(job, process)
	}
	if err == nil {
		windowsJobs.byPID[cmd.Process.Pid] = windowsJob{job: job, process: process}
	}
	windowsJobs.Unlock()
	if err == nil {
		if err = resume(cmd.Process.Pid); err == nil {
			return nil
		}
		killErr := TerminateTree(cmd, cmd.Process.Pid)
		cleanupErr := Cleanup(cmd.Process.Pid)
		_ = cmd.Wait()
		launchErr := fmt.Errorf("start worker job: %w", err)
		if cleanupErr := errors.Join(killErr, cleanupErr); cleanupErr != nil {
			return launchRollbackError{launch: launchErr, cleanup: cleanupErr}
		}
		return launchErr
	}
	killErr := cmd.Process.Kill()
	jobCloseErr := windows.CloseHandle(job)
	_ = cmd.Wait()
	var closeErr error
	if process != 0 {
		closeErr = windows.CloseHandle(process)
	}
	return errors.Join(fmt.Errorf("start worker job: %w", err), killErr, jobCloseErr, closeErr)
}

func resumeWindowsProcess(pid int) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("inspect suspended worker threads: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err := windows.Thread32First(snapshot, &entry); ; err = windows.Thread32Next(snapshot, &entry) {
		if err != nil {
			return fmt.Errorf("find suspended worker thread: %w", err)
		}
		if entry.OwnerProcessID != uint32(pid) {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return fmt.Errorf("open suspended worker thread: %w", err)
		}
		_, resumeErr := windows.ResumeThread(thread)
		return errors.Join(resumeErr, windows.CloseHandle(thread))
	}
}

func GroupID(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	windowsJobs.Lock()
	defer windowsJobs.Unlock()
	if _, ok := windowsJobs.byPID[cmd.Process.Pid]; ok {
		return cmd.Process.Pid
	}
	return 0
}

func Deprioritize(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return ErrProcessNotRunning
	}
	handle, err := openProcess(cmd.Process.Pid, windows.PROCESS_SET_INFORMATION)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	if err := windows.SetPriorityClass(handle, windows.BELOW_NORMAL_PRIORITY_CLASS); err != nil {
		return fmt.Errorf("set worker process %d priority: %w", cmd.Process.Pid, err)
	}
	return nil
}

func TerminateTree(cmd *exec.Cmd, groupID int) error {
	if groupID <= 0 && cmd != nil && cmd.Process != nil {
		groupID = cmd.Process.Pid
	}
	windowsJobs.Lock()
	defer windowsJobs.Unlock()
	if job, ok := windowsJobs.byPID[groupID]; ok {
		return retireWindowsJob(job.job, DefaultTerminationGrace)
	}
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func Cleanup(groupID int) error {
	windowsJobs.Lock()
	defer windowsJobs.Unlock()
	job, ok := windowsJobs.byPID[groupID]
	if !ok {
		return nil
	}
	retireErr := retireWindowsJob(job.job, DefaultTerminationGrace)
	if err := windows.CloseHandle(job.job); err != nil {
		return errors.Join(retireErr, fmt.Errorf("close worker job: %w", err))
	}
	delete(windowsJobs.byPID, groupID)
	return errors.Join(retireErr, windows.CloseHandle(job.process))
}

func retireWindowsJob(job windows.Handle, grace time.Duration) error {
	var accounting struct {
		UserTime, KernelTime, PeriodUserTime, PeriodKernelTime                int64
		PageFaults, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses uint32
	}
	readAccounting := func() error {
		return windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&accounting)), uint32(unsafe.Sizeof(accounting)), nil)
	}
	if err := readAccounting(); err != nil {
		return fmt.Errorf("read worker job accounting: %w", err)
	}
	total := accounting.TotalProcesses
	processes, err := windowsJobProcesses(job, accounting.ActiveProcesses)
	terminationErr := windows.TerminateJobObject(job, 1)
	defer func() {
		for _, process := range processes {
			_ = windows.CloseHandle(process)
		}
	}()
	if err := errors.Join(err, terminationErr); err != nil {
		return err
	}
	deadline := time.Now().Add(grace)
	for _, process := range processes {
		event, err := windows.WaitForSingleObject(process, uint32(max(0, time.Until(deadline).Milliseconds())))
		if err != nil {
			return fmt.Errorf("wait for worker job member: %w", err)
		}
		if event != windows.WAIT_OBJECT_0 {
			return errors.New("worker job member remained alive after termination")
		}
	}
	if err := readAccounting(); err != nil {
		return fmt.Errorf("verify worker job accounting: %w", err)
	}
	if accounting.TotalProcesses != total {
		return errors.New("worker job membership grew during retirement")
	}
	return nil
}

func windowsJobProcesses(job windows.Handle, active uint32) ([]windows.Handle, error) {
	const headerSize = 2 * unsafe.Sizeof(uint32(0))
	const wordSize = unsafe.Sizeof(uintptr(0))
	headerWords := int(headerSize / wordSize)
	pids := make([]uintptr, headerWords+int(active)+1)
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&pids[0])), uint32(len(pids)*int(wordSize)), nil); err != nil {
		return nil, fmt.Errorf("list worker job members: %w", err)
	}
	counts := (*[2]uint32)(unsafe.Pointer(&pids[0]))
	if counts[0] != counts[1] || counts[1] > uint32(len(pids)-headerWords) {
		return nil, errors.New("worker job member list changed")
	}
	processes := make([]windows.Handle, 0, counts[1])
	for _, pid := range pids[headerWords : headerWords+int(counts[1])] {
		process, err := openProcess(int(pid), windows.SYNCHRONIZE)
		if errors.Is(err, ErrProcessNotRunning) {
			continue
		}
		if err != nil {
			return processes, err
		}
		processes = append(processes, process)
	}
	return processes, nil
}

func inspectProcess(pid int) (Identity, error) {
	handle, err := openProcess(pid, windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE)
	if err != nil {
		return Identity{}, err
	}
	defer windows.CloseHandle(handle)
	event, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return Identity{}, fmt.Errorf("inspect process %d exit state: %w", pid, err)
	}
	if event == windows.WAIT_OBJECT_0 {
		return Identity{}, ErrProcessNotRunning
	}
	startedAt, err := processStartedAt(handle)
	if err != nil {
		return Identity{}, fmt.Errorf("inspect process %d start time: %w", pid, err)
	}
	groupID := GroupID(&exec.Cmd{Process: &os.Process{Pid: pid}})
	return Identity{PID: pid, GroupID: groupID, StartedAt: startedAt}, nil
}

func observeProcesses(identities []Identity) ([]Observation, error) {
	observations := make([]Observation, 0, len(identities))
	for _, identity := range identities {
		alive, err := Alive(identity)
		if err != nil {
			return nil, err
		}
		count := 0
		if alive {
			count = 1
		}
		observations = append(observations, Observation{Identity: identity, Alive: alive, ProcessCount: count})
	}
	return observations, nil
}

func Terminate(_ context.Context, identity Identity, grace time.Duration) (TerminationOutcome, error) {
	if identity.PID <= 0 {
		return TerminationOutcomeAlreadyExited, nil
	}
	handle, err := openProcess(identity.PID, windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE)
	if errors.Is(err, ErrProcessNotRunning) {
		return TerminationOutcomeAlreadyExited, nil
	}
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	startedAt, err := processStartedAt(handle)
	if err != nil {
		return "", fmt.Errorf("inspect process %d start time: %w", identity.PID, err)
	}
	groupID := GroupID(&exec.Cmd{Process: &os.Process{Pid: identity.PID}})
	if !sameIdentity(Identity{PID: identity.PID, GroupID: groupID, StartedAt: startedAt}, identity) {
		return TerminationOutcomeStaleIdentity, nil
	}
	if grace <= 0 {
		grace = DefaultTerminationGrace
	}
	windowsJobs.Lock()
	if job, ok := windowsJobs.byPID[identity.PID]; ok {
		err = retireWindowsJob(job.job, grace)
	} else {
		err = windows.TerminateProcess(handle, 1)
	}
	windowsJobs.Unlock()
	if err != nil {
		return "", fmt.Errorf("terminate process %d: %w", identity.PID, err)
	}
	waitMillis := uint32(max(1, grace.Milliseconds()))
	event, err := windows.WaitForSingleObject(handle, waitMillis)
	if err != nil {
		return "", fmt.Errorf("wait for process %d exit: %w", identity.PID, err)
	}
	if event != windows.WAIT_OBJECT_0 {
		return "", fmt.Errorf("process %d remained alive after termination", identity.PID)
	}
	return TerminationOutcomeTerminated, nil
}

func openProcess(pid int, access uint32) (windows.Handle, error) {
	if pid <= 0 {
		return 0, ErrProcessNotRunning
	}
	handle, err := windows.OpenProcess(access, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return 0, ErrProcessNotRunning
	}
	if err != nil {
		return 0, fmt.Errorf("open process %d: %w", pid, err)
	}
	return handle, nil
}

func processStartedAt(handle windows.Handle) (time.Time, error) {
	var created windows.Filetime
	var exited windows.Filetime
	var kernel windows.Filetime
	var user windows.Filetime
	if err := windows.GetProcessTimes(handle, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, created.Nanoseconds()).UTC(), nil
}

func reapedProcessGroupEmpty(int) bool { return false }
