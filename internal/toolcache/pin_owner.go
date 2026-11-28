package toolcache

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/procstart"
)

const buildPinDirectory = "go-build-pins"

type buildPinOwner struct {
	procgroup.Identity
	caller int
}

func currentBuildPinOwner() buildPinOwner {
	pid := os.Getppid()
	process, err := procgroup.InspectPID(pid)
	if err != nil {
		return buildPinOwner{}
	}
	caller, args := processInvocation(pid)
	if len(args) < 2 || filepath.Base(args[0]) != "go" {
		return buildPinOwner{}
	}
	args = args[1:]
	if args[0] == "-C" && len(args) > 2 {
		args = args[2:]
	} else if strings.HasPrefix(args[0], "-C=") && len(args) > 1 {
		args = args[1:]
	}
	switch args[0] {
	case "build", "test", "run", "install", "vet":
		if alive, err := procgroup.Alive(process); err == nil && alive && os.Getppid() == pid {
			return buildPinOwner{Identity: process, caller: caller}
		}
	}
	return buildPinOwner{}
}

func (owner buildPinOwner) directory() string {
	return fmt.Sprintf("%d-%d-%d-%d-%s", owner.PID, owner.GroupID, owner.StartedAt.UnixNano(), owner.caller, rand.Text())
}

func parseBuildPinOwner(name string) (buildPinOwner, bool) {
	parts := strings.Split(name, "-")
	if len(parts) != 5 || len(parts[4]) != 26 {
		return buildPinOwner{}, false
	}
	pid, pidErr := strconv.Atoi(parts[0])
	group, groupErr := strconv.Atoi(parts[1])
	start, startErr := strconv.ParseInt(parts[2], 10, 64)
	caller, callerErr := strconv.Atoi(parts[3])
	if pidErr != nil || groupErr != nil || startErr != nil || callerErr != nil || pid <= 1 || group <= 1 || start <= 0 || caller <= 0 {
		return buildPinOwner{}, false
	}
	return buildPinOwner{Identity: procgroup.Identity{PID: pid, GroupID: group, StartedAt: time.Unix(0, start)}, caller: caller}, true
}

func (owner buildPinOwner) exited() bool {
	_, err := procstart.Identity(owner.PID)
	if errors.Is(err, procstart.ErrNotRunning) {
		return true
	}
	if err != nil {
		return false
	}
	process, err := procgroup.InspectPID(owner.PID)
	return errors.Is(err, procgroup.ErrProcessNotRunning) || err == nil && !process.StartedAt.Equal(owner.StartedAt)
}

func (owner buildPinOwner) released(members []procgroup.GroupMember, current buildPinOwner) bool {
	var callerBeforeBuild bool
	for _, member := range members {
		if member.PID == owner.caller && member.StartedAt.Before(owner.StartedAt) {
			callerBeforeBuild = true
			break
		}
	}
	for _, member := range members {
		if member.PID == os.Getpid() || member.StartedAt.Before(owner.StartedAt) {
			continue
		}
		if callerBeforeBuild && member.PID == current.PID && member.StartedAt.Equal(current.StartedAt) &&
			member.ParentPID == owner.caller && member.ParentPID == current.caller {
			continue
		}
		return false
	}
	return true
}

func retireAbandonedBuildPins(scratch *os.Root, current buildPinOwner) (resultErr error) {
	dir, err := scratch.Open(".")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()
	for {
		entries, err := dir.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return errors.Join(resultErr, err)
		}
		resultErr = errors.Join(resultErr, retireBuildPinBatch(scratch, current, entries))
		if errors.Is(err, io.EOF) {
			return resultErr
		}
	}
}

func retireBuildPinBatch(scratch *os.Root, current buildPinOwner, entries []os.DirEntry) (resultErr error) {
	type observedGroup struct {
		members []procgroup.GroupMember
		err     error
	}
	groups := make(map[int]observedGroup)
	type claim struct {
		name  string
		owner buildPinOwner
	}
	var abandoned []claim
	for _, entry := range entries {
		owner, ok := parseBuildPinOwner(entry.Name())
		if ok && entry.IsDir() && owner.exited() {
			abandoned = append(abandoned, claim{name: entry.Name(), owner: owner})
		}
	}
	for _, entry := range abandoned {
		group, observed := groups[entry.owner.GroupID]
		if !observed {
			members, err := procgroup.LiveGroupMembers(entry.owner.GroupID)
			group = observedGroup{members: members, err: err}
			groups[entry.owner.GroupID] = group
		}
		if group.err == nil && entry.owner.released(group.members, current) {
			resultErr = errors.Join(resultErr, scratch.RemoveAll(entry.name))
		}
	}
	return resultErr
}
