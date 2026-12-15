package landing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/changesource"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func captureIncorporationObjects(ctx context.Context, directory, base, head, target string) (pack []byte, err error) {
	changed, err := runGitAt(ctx, directory, "diff", "--name-only", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", base, head, "--")
	if err != nil {
		return nil, err
	}
	paths := make(map[string]bool)
	for _, path := range strings.Split(changed, "\x00") {
		paths[path] = true
	}
	var objects []string
	for _, commit := range []string{base, head, target} {
		tree, err := runGitAt(ctx, directory, "rev-parse", commit+"^{tree}")
		if err != nil {
			return nil, err
		}
		entries, err := runGitAt(ctx, directory, "ls-tree", "-r", "-t", "-z", "--format=%(objecttype)%x09%(objectname)%x09%(path)", commit)
		if err != nil {
			return nil, err
		}
		objects = append(objects, commit, strings.TrimSpace(tree))
		for line := range strings.SplitSeq(entries, "\x00") {
			fields := strings.SplitN(line, "\t", 3)
			if len(fields) != 3 {
				continue
			}
			if fields[0] == "tree" || fields[0] == "blob" && (paths[fields[2]] || filepath.Base(fields[2]) == ".gitattributes") {
				objects = append(objects, fields[1])
			}
		}
	}
	slices.Sort(objects)
	objects = slices.Compact(objects)
	scratch, err := changeSourceScratch()
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	prefix := filepath.Join(scratch, "incorporation")
	hash, err := runGitAtWithInput(ctx, directory, nil, false, strings.Join(objects, "\n")+"\n", "pack-objects", "--delta-base-offset", prefix)
	if err != nil {
		return nil, err
	}
	path := prefix + "-" + strings.TrimSpace(hash) + ".pack"
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > tracker.MaxChangeSourceBytes {
		return nil, errors.New("incorporation objects exceed source limit")
	}
	return os.ReadFile(path)
}

var ErrInvalidIncorporation = errors.New("invalid landing incorporation")

type incorporationInitFunc func(ctx context.Context, dir string, args ...string) error

type incorporationGitFunc func(ctx context.Context, dir string, input []byte, args ...string) (string, error)

func runIncorporationGit(ctx context.Context, dir string, input []byte, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git")
	command.Args = append(command.Args, "-C", dir)
	command.Args = append(command.Args, args...)
	command.Env = append(gitexec.IsolatedEnvironment(), "LC_ALL=C", "LANGUAGE=C")
	command.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	command.WaitDelay = workspaceCommandWaitDelay
	procgroup.Configure(ctx, command)
	err := commandshell.RunCommand(ctx, command)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return stdout.String(), &gitexec.CommandError{
				Command:  "git",
				Args:     slices.Clone(args),
				ExitCode: exitErr.ExitCode(),
				Output:   stderr.String(),
				Err:      err,
			}
		}
	}
	return stdout.String(), err
}

func VerifyLandingIncorporation(ctx context.Context, proof tracker.LandingIncorporation, pack []byte) error {
	return verifyLandingIncorporation(ctx, proof, pack, gitexec.InitScratch, runIncorporationGit)
}

func verifyLandingIncorporation(ctx context.Context, proof tracker.LandingIncorporation, pack []byte, initScratch incorporationInitFunc, runGit incorporationGitFunc) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validLandingHead(proof.SourceBaseSHA) || !validLandingHead(proof.SourceHeadSHA) || !validLandingHead(proof.TargetHeadSHA) || len(pack) == 0 || len(pack) > tracker.MaxChangeSourceBytes {
		return fmt.Errorf("%w: incorporation requires immutable identities and bounded objects", ErrInvalidIncorporation)
	}
	if err := changesource.PackBudget(ctx, pack); err != nil {
		if errors.Is(err, changesource.ErrInvalidSource) {
			return fmt.Errorf("%w: %w", ErrInvalidIncorporation, err)
		}
		return err
	}
	scratch, err := changeSourceScratch()
	if err != nil {
		return fmt.Errorf("create landing incorporation scratch: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	if err := initScratch(ctx, scratch, "--bare"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("initialize landing incorporation repository: %w", err)
	}
	if _, err := runGit(ctx, scratch, pack, "-c", "pack.threads=1", "index-pack", "--stdin", "--fsck-objects"); err != nil {
		if gitexec.IsObjectRejection(ctx, err, false) {
			return fmt.Errorf("%w: invalid incorporation objects", ErrInvalidIncorporation)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("index landing incorporation objects: %w", err)
	}
	tree, err := runGit(ctx, scratch, nil, "rev-parse", proof.TargetHeadSHA+"^{tree}")
	if err != nil {
		if gitexec.IsObjectRejection(ctx, err, false) {
			return fmt.Errorf("%w: incorporation target tree differs", ErrInvalidIncorporation)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("resolve landing incorporation target tree: %w", err)
	}
	if strings.TrimSpace(tree) != proof.TargetTreeSHA {
		return fmt.Errorf("%w: incorporation target tree differs", ErrInvalidIncorporation)
	}
	merged, err := runGit(ctx, scratch, nil, "merge-tree", "--write-tree", "--merge-base="+proof.SourceBaseSHA, proof.TargetHeadSHA, proof.SourceHeadSHA)
	if err != nil {
		if gitexec.IsObjectRejection(ctx, err, true) {
			return fmt.Errorf("%w: reviewed source is not incorporated into target", ErrInvalidIncorporation)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("verify landing incorporation merge tree: %w", err)
	}
	if strings.TrimSpace(merged) != proof.MergeTreeSHA || proof.MergeTreeSHA != proof.TargetTreeSHA {
		return fmt.Errorf("%w: reviewed source is not incorporated into target", ErrInvalidIncorporation)
	}
	return nil
}

func (r LandResult) MarshalJSON() ([]byte, error) {
	type landing LandResult
	var objects []byte
	if r.Incorporation != nil {
		objects = r.Incorporation.Objects
	}
	return json.Marshal(struct {
		landing
		Objects []byte `json:"incorporation_objects,omitempty"`
	}{landing: landing(r), Objects: objects})
}

func (r *LandResult) UnmarshalJSON(data []byte) error {
	type landing LandResult
	var decoded struct {
		landing
		Objects []byte `json:"incorporation_objects,omitempty"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*r = LandResult(decoded.landing)
	if r.Incorporation != nil {
		r.Incorporation.Objects = decoded.Objects
	}
	return nil
}
