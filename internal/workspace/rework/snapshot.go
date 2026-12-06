package rework

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

func openRegularGitFile(path string) (file *os.File, info os.FileInfo, err error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		err = errors.Join(err, root.Close())
	}()
	linfo, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: git metadata file is not regular", model.ErrMergeResolutionInvalid)
	}
	file, err = os.OpenFile(path, os.O_RDONLY|regularFileOpenFlags, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err = file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		return nil, nil, errors.Join(fmt.Errorf("%w: git metadata file is not regular", model.ErrMergeResolutionInvalid), file.Close())
	}
	return file, info, nil
}

func readRegularGitFile(path string) (data []byte, err error) {
	file, _, err := openRegularGitFile(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()
	return io.ReadAll(file)
}

func hashRegularGitFile(h io.Writer, path string, buf []byte) (err error) {
	file, _, err := openRegularGitFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()
	_, err = io.CopyBuffer(h, file, buf)
	return err
}

func readRegularGitFirstLine(path string) (firstLine string, err error) {
	file, _, err := openRegularGitFile(path)
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()
	line, err := bufio.NewReader(io.LimitReader(file, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func IndexChecksum(ctx context.Context, path string) (checksum string, err error) {
	indexPath, err := gitexec.PathFor(ctx, path, "index")
	if err != nil {
		return "", err
	}
	file, _, err := openRegularGitFile(indexPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, file, make([]byte, 32*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type rebaseSnapshot struct {
	meta  string
	index string
}

func pausedRebaseSnapshot(ctx context.Context, path string) (rebaseSnapshot, error) {
	head, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return rebaseSnapshot{}, err
	}
	gitDir, err := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return rebaseSnapshot{}, err
	}
	gitDir = strings.TrimSpace(gitDir)
	indexSum, err := IndexChecksum(ctx, path)
	if err != nil {
		return rebaseSnapshot{}, err
	}
	rawHead, err := readRegularGitFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return rebaseSnapshot{}, err
	}
	h := sha256.New()
	_, _ = h.Write([]byte(strings.TrimSpace(head)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(rawHead)
	_, _ = h.Write([]byte{0})
	buf := make([]byte, 32*1024)
	for _, rel := range []string{
		"rebase-merge/onto",
		"rebase-merge/head-name",
		"rebase-merge/orig-head",
		"rebase-merge/rewritten-list",
		"rebase-merge/git-rebase-todo",
		"rebase-merge/stopped-sha",
		"rebase-merge/update-refs",
		"rebase-merge/autostash",
		"rebase-merge/strategy",
		"rebase-merge/strategy_opts",
		"rebase-apply/onto",
		"rebase-apply/head-name",
		"rebase-apply/orig-head",
		"rebase-apply/next",
		"rebase-apply/last",
		"rebase-apply/abort-safety",
		"rebase-apply/patch",
		"rebase-apply/update-refs",
		"rebase-apply/autostash",
		"rebase-apply/strategy",
		"rebase-apply/strategy_opts",
	} {
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		if err := hashRegularGitFile(h, filepath.Join(gitDir, filepath.FromSlash(rel)), buf); err != nil {
			return rebaseSnapshot{}, err
		}
		_, _ = h.Write([]byte{0})
	}
	if rawLast, err := readRegularGitFile(filepath.Join(gitDir, "rebase-apply", "last")); err == nil {
		if lastNum, convErr := strconv.Atoi(strings.TrimSpace(string(rawLast))); convErr == nil && lastNum >= 1 && lastNum <= 10000 {
			for i := 1; i <= lastNum; i++ {
				rel := fmt.Sprintf("rebase-apply/%04d", i)
				_, _ = h.Write([]byte(rel))
				_, _ = h.Write([]byte{0})
				if rErr := hashRegularGitFile(h, filepath.Join(gitDir, filepath.FromSlash(rel)), buf); rErr != nil {
					return rebaseSnapshot{}, rErr
				}
				_, _ = h.Write([]byte{0})
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return rebaseSnapshot{}, err
	}
	for _, headNameRel := range []string{"rebase-merge/head-name", "rebase-apply/head-name"} {
		rawHeadName, rErr := readRegularGitFile(filepath.Join(gitDir, filepath.FromSlash(headNameRel)))
		if rErr != nil {
			if !errors.Is(rErr, os.ErrNotExist) {
				return rebaseSnapshot{}, rErr
			}
			continue
		}
		headName := strings.TrimSpace(string(rawHeadName))
		if headName == "" {
			continue
		}
		tip, tipErr := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "--verify", "--quiet", headName+"^{commit}")
		if tipErr != nil {
			var commandErr *gitexec.CommandError
			if !errors.As(tipErr, &commandErr) || commandErr.ExitCode != 1 {
				return rebaseSnapshot{}, tipErr
			}
			tip = ""
		}
		_, _ = h.Write([]byte("head-tip:" + headName))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strings.TrimSpace(tip)))
		_, _ = h.Write([]byte{0})
	}
	return rebaseSnapshot{
		meta:  hex.EncodeToString(h.Sum(nil)),
		index: indexSum,
	}, nil
}
