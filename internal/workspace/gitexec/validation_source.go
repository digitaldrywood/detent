package gitexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

var ErrValidationSourceSize = errors.New("private validation source exceeds scratch budget")

const validationHistoryLimit = 16384

type ValidationSourceLimit struct {
	Bytes  uint64
	Inodes uint64
}

func CopyValidationSource(ctx context.Context, source, destination, head, base, baseRef string, limit ValidationSourceLimit) error {
	if !ValidHead(head) || base != "" && (!ValidHead(base) || len(base) != len(head)) {
		return errors.New("private validation source requires exact commits")
	}
	tips := []string{head}
	if base != "" && base != head {
		tips = append(tips, base)
	}
	return withPublicationGit(ctx, source, "", func(repository string, source publicationSource) error {
		shallow, mergeBases, err := validationShallowBoundary(ctx, repository, tips)
		if err != nil {
			return fmt.Errorf("select private validation history: %w", err)
		}
		if err := os.WriteFile(filepath.Join(repository, "shallow"), []byte(shallow), 0o600); err != nil {
			return fmt.Errorf("write private validation history boundary: %w", err)
		}
		if len(mergeBases) != 0 {
			retained, err := validationMergeBases(ctx, repository, tips)
			if err != nil {
				return err
			}
			if !slices.Equal(mergeBases, retained) {
				return errors.New("private validation history cannot preserve the comparison merge bases")
			}
		}
		if err := checkValidationSourceSize(ctx, repository, tips, limit); err != nil {
			return fmt.Errorf("size private validation checkout: %w", err)
		}

		if err := os.Mkdir(destination, 0o700); err != nil {
			return fmt.Errorf("create private validation checkout: %w", err)
		}
		if err := InitScratch(ctx, destination, "--object-format="+source.format); err != nil {
			return fmt.Errorf("initialize private validation checkout: %w", err)
		}
		fetch := []string{"-c", "core.hooksPath=" + os.DevNull,
			"-c", "protocol.allow=never", "-c", "protocol.file.allow=always", "fetch",
			"--update-shallow", "--no-recurse-submodules", "--no-tags", "--no-auto-maintenance", "--",
			repository, head}
		if base != "" {
			if baseRef != "" {
				base += ":" + baseRef
			}
			fetch = append(fetch, base)
		}
		if _, err := runValidationGit(ctx, destination, "file", "", fetch...); err != nil {
			return fmt.Errorf("fetch private validation source: %w", err)
		}
		info := filepath.Join(destination, ".git", "info")
		if err := os.MkdirAll(info, 0o700); err != nil {
			return fmt.Errorf("prepare private validation Git info: %w", err)
		}
		attributes := filepath.Join(info, "attributes")
		if err := os.WriteFile(attributes, []byte("* -ident -text -filter -working-tree-encoding\n"), 0o600); err != nil {
			return fmt.Errorf("configure byte-preserving validation checkout: %w", err)
		}
		if _, err := readValidationGit(ctx, destination, "", "-c", "core.hooksPath="+os.DevNull, "-c", "core.autocrlf=false", "checkout", "--detach", head); err != nil {
			return fmt.Errorf("checkout private validation source: %w", err)
		}
		return nil
	})
}

func validationMergeBases(ctx context.Context, repository string, tips []string) ([]string, error) {
	if len(tips) < 2 {
		return nil, nil
	}
	args := append([]string{"merge-base", "--all"}, tips...)
	output, err := readValidationGit(ctx, repository, "", args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && ctx.Err() == nil {
		return nil, nil
	}
	bases := strings.Fields(output)
	if len(bases) > validationHistoryLimit {
		return nil, ErrValidationSourceSize
	}
	slices.Sort(bases)
	return bases, err
}

func validationShallowBoundary(ctx context.Context, repository string, tips []string) (string, []string, error) {
	bases, err := validationMergeBases(ctx, repository, tips)
	if err != nil {
		return "", nil, err
	}
	if len(bases) == 0 {
		return strings.Join(tips, "\n") + "\n", nil, nil
	}

	parents, err := readValidationGit(ctx, repository, strings.Join(bases, "\n")+"\n",
		"rev-list", "--parents", "--no-walk=unsorted", "--stdin")
	if err != nil {
		return "", nil, err
	}
	rows := strings.Split(strings.TrimSpace(parents), "\n")
	if len(rows) != len(bases) {
		return "", nil, errors.New("invalid private validation merge base parents")
	}
	var exclude strings.Builder
	parentCount := 0
	for i, line := range rows {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != bases[i] {
			return "", nil, errors.New("invalid private validation merge base parents")
		}
		parentCount += len(fields) - 1
		if parentCount > validationHistoryLimit {
			return "", nil, ErrValidationSourceSize
		}
		for _, parent := range fields[1:] {
			exclude.WriteString("^" + parent + "\n")
		}
	}
	args := append([]string{"rev-list", "--parents", "--max-count=" + strconv.Itoa(validationHistoryLimit+1), "--stdin"}, tips...)
	output, err := readValidationGit(ctx, repository, exclude.String(), args...)
	if err != nil {
		return "", nil, err
	}
	commits := make(map[string][]string)
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return "", nil, errors.New("invalid private validation history")
		}
		commits[fields[0]] = fields[1:]
		if len(commits) > validationHistoryLimit {
			return "", nil, ErrValidationSourceSize
		}
	}
	var shallow strings.Builder
	for commit, parents := range commits {
		for _, parent := range parents {
			if _, present := commits[parent]; !present {
				shallow.WriteString(commit + "\n")
				break
			}
		}
	}
	if err := appendValidationShallowBoundary(filepath.Join(repository, "shallow"), commits, &shallow); err != nil {
		return "", nil, err
	}
	return shallow.String(), bases, nil
}

func appendValidationShallowBoundary(path string, commits map[string][]string, shallow *strings.Builder) (err error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 66), 66)
	for count := 0; scanner.Scan(); count++ {
		boundary := scanner.Text()
		if count >= maxShallowBoundaryRecords || !ValidHead(boundary) {
			return errors.New("invalid private validation shallow boundary")
		}
		if _, present := commits[boundary]; present {
			shallow.WriteString(boundary + "\n")
		}
	}
	return scanner.Err()
}

func checkValidationSourceSize(ctx context.Context, repository string, tips []string, limit ValidationSourceLimit) error {
	const checkoutOverhead = 1 << 20
	const gitInodes = 256
	if limit.Bytes < checkoutOverhead || limit.Inodes < gitInodes {
		return ErrValidationSourceSize
	}
	remaining := limit.Bytes - checkoutOverhead
	inodes := limit.Inodes - gitInodes
	objectArgs := append([]string{"rev-list", "--objects", "--no-object-names"}, tips...)
	objects, err := readValidationGit(ctx, repository, "", objectArgs...)
	if err != nil {
		return err
	}
	sizes, err := readValidationGit(ctx, repository, objects, "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return err
	}
	for size := range strings.FieldsSeq(sizes) {
		if err := chargeValidationBytes(size, 128, &remaining); err != nil {
			return err
		}
	}
	tree, err := readValidationGit(ctx, repository, "", "ls-tree", "-r", "-t", "-l", "-z", tips[0])
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(tree, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		if inodes == 0 {
			return ErrValidationSourceSize
		}
		inodes--
		metadata, _, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(metadata)
		if len(fields) != 4 {
			return errors.New("invalid private validation tree entry")
		}
		if err := chargeValidationBytes(fields[3], 8192, &remaining); err != nil {
			return err
		}
	}
	return nil
}

func chargeValidationBytes(size string, overhead uint64, remaining *uint64) error {
	var bytes uint64
	if size != "-" {
		var err error
		bytes, err = strconv.ParseUint(size, 10, 64)
		if err != nil {
			return errors.New("invalid private validation source size")
		}
	}
	if *remaining < overhead || *remaining-overhead < bytes {
		return ErrValidationSourceSize
	}
	*remaining -= overhead + bytes
	return nil
}

func readValidationGit(ctx context.Context, repository, input string, args ...string) (string, error) {
	return runValidationGit(ctx, repository, "", input, args...)
}

func runValidationGit(ctx context.Context, repository, protocol, input string, args ...string) (string, error) {
	const outputLimit = 32 << 20
	env := append(IsolatedEnvironment(), "GIT_ALLOW_PROTOCOL="+protocol)
	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	output := &validationGitOutput{
		boundedLimitWriter: boundedLimitWriter{
			limit:      outputLimit - 1,
			onTruncate: func() { cancel(context.Canceled) },
		},
	}
	if runtime.GOOS == "darwin" {
		env = append(env, "GIT_ALLOC_LIMIT=67108864")
	}
	args = append([]string{"-c", "core.packedGitWindowSize=16m", "-c", "core.packedGitLimit=128m", "-c", "pack.threads=1",
		"-c", "pack.windowMemory=128m", "-c", "core.deltaBaseCacheLimit=64m"}, args...)
	_, err := withCommandEnvironment(ctx, repository, env, false, input, func(ctx context.Context, cmd *exec.Cmd) error {
		cmd.Stdout, cmd.Stderr = output, io.Discard
		if runtime.GOOS == "linux" {
			if err := limitValidationGitMemory(cmd); err != nil {
				return err
			}
		}
		if runtime.GOOS == "darwin" {
			return runObservedValidationGit(ctx, cancel, cmd)
		}
		return runOwnedGitCommand(ctx, cmd)
	}, args...)
	result, truncated := output.snapshot()
	if truncated {
		return "", errors.Join(ErrValidationSourceSize, parent.Err(), nonTruncationCommandError(err))
	}
	if err != nil {
		return "", err
	}
	return result, nil
}

type validationGitOutput struct {
	boundedLimitWriter
}

func (w *validationGitOutput) Write(p []byte) (int, error) {
	written, err := w.boundedLimitWriter.Write(p)
	w.mu.Lock()
	truncated := w.truncated
	w.mu.Unlock()
	if truncated {
		return written, context.Canceled
	}
	return written, err
}

func limitValidationGitMemory(cmd *exec.Cmd) error {
	if cmd.Err != nil {
		return cmd.Err
	}
	limiter, err := exec.LookPath("prlimit")
	if err != nil {
		return fmt.Errorf("locate validation Git resource limiter: %w", err)
	}
	cmd.Args = append([]string{"prlimit", "--as=1073741824:1073741824", "--", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = limiter
	return nil
}
