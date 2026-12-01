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

const (
	buildPinDirectory  = "go-build-pins"
	validationPinOwner = ".go-validation-pin-owner"
	pinScanEntries     = 512
)

type buildPinOwner struct {
	procgroup.Identity
	caller   int
	exports  bool
	producer procgroup.Identity
}

func BindValidationPinOwner(scratch string, identity procgroup.Identity) error {
	owner := buildPinOwner{Identity: identity, exports: true}
	return os.WriteFile(filepath.Join(scratch, validationPinOwner), []byte(owner.directory()), 0o600)
}

func readValidationPinOwner(scratch *os.Root) (procgroup.Identity, error) {
	file, _, err := openRegularCacheEntry(scratch, validationPinOwner)
	if errors.Is(err, os.ErrNotExist) {
		return procgroup.Identity{}, nil
	}
	if err != nil {
		return procgroup.Identity{}, err
	}
	const maxOwnerLength = 128
	data, err := io.ReadAll(io.LimitReader(file, maxOwnerLength+1))
	if err := errors.Join(err, file.Close()); err != nil {
		return procgroup.Identity{}, err
	}
	owner, ok := parseBuildPinOwner(string(data))
	if !ok || !owner.exports || len(data) > maxOwnerLength {
		return procgroup.Identity{}, errors.New("invalid validation pin owner")
	}
	return owner.Identity, nil
}

func currentBuildPinOwner() buildPinOwner {
	pid := os.Getppid()
	process, err := procgroup.InspectPID(pid)
	if err != nil {
		return buildPinOwner{}
	}
	caller, args := processInvocation(pid)
	if alive, err := procgroup.Alive(process); err != nil || !alive || os.Getppid() != pid || caller <= 0 {
		return buildPinOwner{}
	}
	switch goSubcommand(args) {
	case "build", "test", "run", "install", "vet":
		return buildPinOwner{Identity: process, caller: caller}
	}
	scope := process
	if process.PID == process.GroupID && caller > 1 {
		if parent, err := procgroup.InspectPID(caller); err == nil && !parent.StartedAt.After(process.StartedAt) {
			scope = parent
		}
	}
	owner := buildPinOwner{Identity: scope, caller: caller, exports: true, producer: process}
	if leader, err := procgroup.InspectPID(scope.GroupID); err == nil &&
		leader.PID > 1 && leader.GroupID == scope.GroupID && !leader.StartedAt.After(scope.StartedAt) {
		owner.Identity = leader
	}
	return owner
}

func goSubcommand(args []string) string {
	if len(args) < 2 {
		return ""
	}
	args = args[1:]
	if args[0] == "-C" && len(args) > 2 {
		return args[2]
	}
	if strings.HasPrefix(args[0], "-C=") && len(args) > 1 {
		return args[1]
	}
	return args[0]
}

func (owner buildPinOwner) directory() string {
	if owner.exports {
		return fmt.Sprintf("%d-%d-%d-%d-export", owner.PID, owner.GroupID, owner.StartedAt.UnixNano(), owner.GroupID)
	}
	return fmt.Sprintf("%d-%d-%d-%d-%s", owner.PID, owner.GroupID, owner.StartedAt.UnixNano(), owner.caller, rand.Text())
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
	if owner.exports {
		return len(members) == 0
	}
	var callerBeforeBuild bool
	for _, member := range members {
		if member.PID == owner.caller {
			callerBeforeBuild = member.StartedAt.Before(owner.StartedAt)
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
		if callerBeforeBuild && current.caller == owner.caller && member.PID == current.producer.PID &&
			member.StartedAt.Equal(current.producer.StartedAt) && member.ParentPID == current.caller {
			continue
		}
		return false
	}
	return true
}

func retireAbandonedBuildPins(scratch *os.Root, current buildPinOwner, names []string, cursors pinRemovalCursors) error {
	return retireBuildPinBatch(scratch, current, names, cursors, procgroup.LiveGroupSnapshot)
}

func retireBuildPinBatch(scratch *os.Root, current buildPinOwner, names []string, cursors pinRemovalCursors, snapshot func(map[int]struct{}) (map[int][]procgroup.GroupMember, error)) (resultErr error) {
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
	resultErr = cursors.prune(scratch)
	if len(abandoned) == 0 {
		return resultErr
	}
	observed, err := snapshot(groups)
	if err != nil {
		return errors.Join(resultErr, err)
	}
	released := abandoned[:0]
	for _, entry := range abandoned {
		if entry.owner.released(observed[entry.owner.GroupID], current) {
			released = append(released, entry)
		}
	}
	budget := pinUnlinkBudget
	for index, entry := range released {
		if budget == 0 {
			break
		}
		share := budget / (len(released) - index)
		used, err := cursors.remove(scratch, entry.name, share)
		budget -= used
		resultErr = errors.Join(resultErr, err)
	}
	return resultErr
}
