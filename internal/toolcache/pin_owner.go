package toolcache

import (
	"crypto/rand"
	"errors"
	"fmt"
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
	caller        int
	callerStarted time.Time
	exports       bool
	producer      procgroup.Identity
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
	if alive, err := procgroup.Alive(process); err != nil || !alive || os.Getppid() != pid {
		return buildPinOwner{}
	}
	switch args[0] {
	case "build", "test", "run", "install", "vet":
		return buildPinOwner{Identity: process, caller: caller}
	case "list":
		owner := exportPinOwner(caller)
		owner.producer = process
		return owner
	}
	return buildPinOwner{}
}

func exportPinOwner(pid int) buildPinOwner {
	identity, err := procgroup.InspectPID(pid)
	if err != nil || pid <= 1 {
		return buildPinOwner{}
	}
	parent, args := processInvocation(pid)
	for depth := 0; shellInvocation(args) && parent > 1; depth++ {
		if depth == 8 {
			return buildPinOwner{}
		}
		ancestor, err := procgroup.InspectPID(parent)
		if err != nil || ancestor.GroupID != identity.GroupID || ancestor.StartedAt.After(identity.StartedAt) {
			break
		}
		next, parentArgs := processInvocation(parent)
		if !shellInvocation(parentArgs) {
			break
		}
		identity, parent, args = ancestor, next, parentArgs
	}
	if alive, err := procgroup.Alive(identity); err == nil && alive {
		owner := buildPinOwner{Identity: identity, caller: parent, exports: true}
		anchor, err := procgroup.InspectPID(parent)
		if err == nil && parent > 1 && anchor.GroupID == identity.GroupID && !anchor.StartedAt.After(identity.StartedAt) {
			owner.callerStarted = anchor.StartedAt
		}
		return owner
	}
	return buildPinOwner{}
}

func shellInvocation(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch strings.TrimPrefix(filepath.Base(args[0]), "-") {
	case "sh", "bash", "dash", "zsh", "ksh", "fish":
		return true
	}
	return false
}

func (owner buildPinOwner) directory() string {
	suffix := "export"
	if !owner.exports {
		suffix = rand.Text()
	} else if !owner.callerStarted.IsZero() {
		suffix += "-" + strconv.FormatInt(owner.callerStarted.UnixNano(), 10)
	}
	return fmt.Sprintf("%d-%d-%d-%d-%s", owner.PID, owner.GroupID, owner.StartedAt.UnixNano(), owner.caller, suffix)
}

func parseBuildPinOwner(name string) (buildPinOwner, bool) {
	parts := strings.Split(name, "-")
	if len(parts) != 5 && len(parts) != 6 || parts[4] != "export" && len(parts[4]) != 26 {
		return buildPinOwner{}, false
	}
	pid, pidErr := strconv.Atoi(parts[0])
	group, groupErr := strconv.Atoi(parts[1])
	start, startErr := strconv.ParseInt(parts[2], 10, 64)
	caller, callerErr := strconv.Atoi(parts[3])
	if pidErr != nil || groupErr != nil || startErr != nil || callerErr != nil || pid <= 1 || group <= 0 || start <= 0 || caller <= 0 {
		return buildPinOwner{}, false
	}
	owner := buildPinOwner{Identity: procgroup.Identity{PID: pid, GroupID: group, StartedAt: time.Unix(0, start)}, caller: caller, exports: parts[4] == "export"}
	if len(parts) == 6 {
		callerStart, err := strconv.ParseInt(parts[5], 10, 64)
		if err != nil || !owner.exports || caller <= 1 || callerStart <= 0 || callerStart > start {
			return buildPinOwner{}, false
		}
		owner.callerStarted = time.Unix(0, callerStart)
	}
	return owner, true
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
	var verifiedCaller bool
	for _, member := range members {
		if member.PID == owner.caller {
			callerBeforeBuild = member.StartedAt.Before(owner.StartedAt)
			verifiedCaller = !owner.callerStarted.IsZero() && member.StartedAt.Equal(owner.callerStarted)
			break
		}
	}
	var byPID map[int]procgroup.GroupMember
	if verifiedCaller {
		byPID = make(map[int]procgroup.GroupMember, len(members))
		for _, member := range members {
			byPID[member.PID] = member
		}
	}
	for _, member := range members {
		if member.PID == os.Getpid() || member.StartedAt.Before(owner.StartedAt) {
			continue
		}
		if verifiedCaller && owner.isSiblingBranch(member, byPID) {
			continue
		}
		if callerBeforeBuild && member.PID == current.PID && member.StartedAt.Equal(current.StartedAt) &&
			member.ParentPID == owner.caller && member.ParentPID == current.caller {
			continue
		}
		if callerBeforeBuild && current.caller == owner.caller && member.PID == current.producer.PID &&
			member.StartedAt.Equal(current.producer.StartedAt) && member.ParentPID == current.PID {
			continue
		}
		return false
	}
	return true
}

func (owner buildPinOwner) isSiblingBranch(member procgroup.GroupMember, byPID map[int]procgroup.GroupMember) bool {
	for range 32 {
		if member.PID == owner.PID {
			return false
		}
		if member.ParentPID == owner.caller {
			return true
		}
		parent, ok := byPID[member.ParentPID]
		if !ok || parent.StartedAt.After(member.StartedAt) {
			return false
		}
		member = parent
	}
	return false
}

func retireAbandonedBuildPins(scratch *os.Root, current buildPinOwner) error {
	return scanBuildPinBatch(scratch, func(names []string) error {
		return retireBuildPinBatch(scratch, current, names, procgroup.LiveGroupSnapshot)
	})
}

func retireBuildPinBatch(scratch *os.Root, current buildPinOwner, names []string, snapshot func(map[int]struct{}) (map[int][]procgroup.GroupMember, error)) (resultErr error) {
	groups := make(map[int]struct{})
	type claim struct {
		name  string
		owner buildPinOwner
	}
	var abandoned []claim
	for _, name := range names {
		owner, ok := parseBuildPinOwner(name)
		if ok && owner.exited() {
			abandoned = append(abandoned, claim{name: name, owner: owner})
			groups[owner.GroupID] = struct{}{}
		}
	}
	if len(abandoned) == 0 {
		return nil
	}
	observed, err := snapshot(groups)
	if err != nil {
		return err
	}
	budget := pinUnlinkBudget
	for _, entry := range abandoned {
		if budget == 0 {
			break
		}
		if entry.owner.released(observed[entry.owner.GroupID], current) {
			used, err := removeReleasedBuildPins(scratch, entry.name, budget)
			budget -= used
			resultErr = errors.Join(resultErr, err)
		}
	}
	return resultErr
}
