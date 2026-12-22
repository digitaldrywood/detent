package pgtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func snapshotCacheRoot() string {
	if os.Getenv("DETENT_TEST_POSTGRES_NO_SNAPSHOT") == "1" {
		return ""
	}
	if dir := strings.TrimSpace(os.Getenv("DETENT_PGTEST_SNAPSHOT_DIR")); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("DETENT_TOOLS_CACHE")); dir != "" {
		return filepath.Join(dir, "pgtest-snapshots")
	}
	if os.Getenv("DETENT_WORKSPACE") != "" {
		return ""
	}
	cache, err := os.UserCacheDir()
	if err != nil || cache == "" {
		return ""
	}
	return filepath.Join(cache, "detent-pgtest-snapshots")
}

func localPostgresMajor(ctx context.Context) (int, error) {
	out, err := exec.CommandContext(ctx, "postgres", "--version").Output()
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 3 {
		return 0, fmt.Errorf("unexpected postgres --version output: %q", string(out))
	}
	majorStr, _, _ := strings.Cut(fields[2], ".")
	major, err := strconv.Atoi(majorStr)
	if err != nil || (major != 17 && major != 18) {
		return 0, fmt.Errorf("unsupported postgres major version: %q", fields[2])
	}
	return major, nil
}

func cloneDataDir(ctx context.Context, src, dst string) error {
	cmd := exec.CommandContext(ctx, "cp")
	switch runtime.GOOS {
	case "darwin":
		cmd.Args = []string{"cp", "-cR", src, dst}
	case "linux":
		cmd.Args = []string{"cp", "--reflink=auto", "-a", src, dst}
	default:
		return errors.New("snapshot clone unsupported on " + runtime.GOOS)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("clone snapshot dir: %w: %s", err, out)
	}
	return nil
}

func startPostgresOnDataDir(ctx context.Context, dir, tempDir string) (_ string, _ func(context.Context) error, resultErr error) {
	if err := checkBinaryIPC(); err != nil {
		return "", nil, fmt.Errorf("native PostgreSQL requires System V shared memory: %w", err)
	}
	socketDir, err := os.MkdirTemp(socketParent(tempDir), "pgs-")
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, os.RemoveAll(socketDir))
		}
	}()
	lifetime, owner, err := os.Pipe()
	if err != nil {
		return "", nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, lifetime.Close()) }()
	processCtx, cancel := cleanupContext(ctx)
	const supervise = `
exec 3<&0
"$@" < /dev/null 3<&- &
postmaster=$!
(
	while IFS= read -r mode; do
		if [ "$mode" = fast ]; then
			kill -INT "$postmaster" 2>/dev/null
		fi
	done
	kill -TERM "$postmaster" 2>/dev/null
	kill -QUIT "$postmaster" 2>/dev/null
) <&3 3<&- &
watchdog=$!
exec 3<&-
wait "$postmaster"
status=$?
kill -TERM "$watchdog" 2>/dev/null
wait "$watchdog" 2>/dev/null
exit "$status"
`
	cmd := exec.CommandContext(processCtx, "/bin/sh")
	cmd.Args = []string{"/bin/sh", "-c", supervise, "pgtest", "postgres", "-D", "data", "-h", "", "-k", socketDir, "-c", "lc_messages=C", "-c", "logging_collector=off", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off", "-c", "autovacuum=off", "-c", "wal_level=minimal", "-c", "max_wal_senders=0", "-c", "max_locks_per_transaction=256", "-c", "checkpoint_timeout=1h", "-c", "max_wal_size=4GB", "-c", "max_connections=" + strconv.Itoa(binaryConnectionLimit())}
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "TMPDIR=" + tempDir}
	cmd.Stdin = lifetime
	procgroup.Configure(processCtx, cmd)
	cmd.Cancel = func() error {
		if err := owner.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			return err
		}
		return nil
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return "", nil, errors.Join(err, owner.Close())
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, errors.Join(err, owner.Close())
	}
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(drainStderr(stderr, ready), cmd.Wait())
	}()
	stop := func(ctx context.Context) error {
		ctx, finish := cleanupContext(ctx)
		defer finish()
		defer cancel()
		_, writeErr := io.WriteString(owner, "fast\n")
		select {
		case err := <-done:
			return errors.Join(writeErr, owner.Close(), err, os.RemoveAll(socketDir))
		case <-ctx.Done():
			cancel()
			<-done
			return errors.Join(ctx.Err(), os.RemoveAll(socketDir))
		}
	}
	select {
	case <-ready:
		return "postgres://detent_test@127.0.0.1:5432/postgres?host=" + url.QueryEscape(socketDir), stop, nil
	case err := <-done:
		cancel()
		return "", nil, errors.Join(fmt.Errorf("disposable PostgreSQL exited before readiness: %w", err), owner.Close())
	case <-ctx.Done():
		return "", nil, errors.Join(ctx.Err(), stop(ctx))
	}
}

func (p *Template) tryOpenSnapshot(ctx context.Context) (*server, string, bool, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil, "", false, nil
	}
	cacheRoot := snapshotCacheRoot()
	if cacheRoot == "" {
		return nil, "", false, nil
	}
	major, err := localPostgresMajor(ctx)
	if err != nil {
		return nil, "", false, nil
	}
	if err := os.MkdirAll(cacheRoot, 0o700); err != nil {
		return nil, "", false, nil
	}
	snapshotDir := filepath.Join(cacheRoot, fmt.Sprintf("pg%d-%s", major, p.sharedKey))
	readyFile := filepath.Join(snapshotDir, "READY")
	templateName := "detent_tpl_" + p.sharedKey

	if _, err := os.Stat(readyFile); err != nil {
		if err := p.buildSnapshot(ctx, cacheRoot, snapshotDir, readyFile, templateName); err != nil {
			return nil, "", false, nil
		}
	}
	tempDir := os.TempDir()
	workDir, err := os.MkdirTemp(tempDir, "pg-snap-")
	if err != nil {
		return nil, "", false, err
	}
	if err := cloneDataDir(ctx, filepath.Join(snapshotDir, "data"), filepath.Join(workDir, "data")); err != nil {
		return nil, "", false, errors.Join(err, os.RemoveAll(workDir))
	}
	selection, stopProc, err := startPostgresOnDataDir(ctx, workDir, tempDir)
	if err != nil {
		return nil, "", false, errors.Join(err, os.RemoveAll(workDir))
	}
	stop := func(ctx context.Context) error {
		return errors.Join(stopProc(ctx), os.RemoveAll(workDir))
	}
	config, err := connectionConfig(selection)
	if err != nil {
		return nil, "", false, errors.Join(err, stop(ctx))
	}
	s := &server{config: config, stop: stop, owned: make(map[string]struct{})}
	s.admin, err = s.database("postgres")
	if err != nil {
		return nil, "", false, errors.Join(err, stop(ctx))
	}
	s.admin.SetMaxOpenConns(adminConnectionLimit)
	s.admin.SetMaxIdleConns(adminConnectionLimit)
	if major >= 18 {
		if _, err := s.admin.ExecContext(ctx, "ALTER DATABASE postgres SET file_copy_method = 'clone'"); err == nil {
			if err := s.admin.Close(); err != nil {
				return nil, "", false, errors.Join(err, stop(ctx))
			}
			if s.admin, err = s.database("postgres"); err != nil {
				return nil, "", false, errors.Join(err, stop(ctx))
			}
			s.admin.SetMaxOpenConns(adminConnectionLimit)
			s.admin.SetMaxIdleConns(adminConnectionLimit)
		}
	}
	return s, templateName, true, nil
}

func (p *Template) buildSnapshot(ctx context.Context, cacheRoot, snapshotDir, readyFile, templateName string) (resultErr error) {
	lockDir := snapshotDir + ".lock"
	acquired := false
	for range 300 {
		if err := os.Mkdir(lockDir, 0o700); err == nil {
			acquired = true
			break
		}
		if _, err := os.Stat(readyFile); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	if !acquired {
		return errors.New("timed out waiting for snapshot build lock")
	}
	defer func() {
		resultErr = errors.Join(resultErr, os.RemoveAll(lockDir))
	}()
	if _, err := os.Stat(readyFile); err == nil {
		return nil
	}
	stageDir, err := os.MkdirTemp(cacheRoot, "stage-")
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, os.RemoveAll(stageDir))
	}()
	init := exec.CommandContext(ctx, "initdb", "-D", "data", "-U", "detent_test", "--auth=trust", "--no-locale", "--encoding=UTF8")
	init.Dir = stageDir
	init.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "TMPDIR=" + os.TempDir()}
	procgroup.Configure(ctx, init)
	if output, err := init.CombinedOutput(); err != nil {
		return fmt.Errorf("initdb snapshot: %w: %s", err, output)
	}
	selection, stopProc, err := startPostgresOnDataDir(ctx, stageDir, os.TempDir())
	if err != nil {
		return err
	}
	config, err := connectionConfig(selection)
	if err != nil {
		return errors.Join(err, stopProc(ctx))
	}
	s := &server{config: config, stop: stopProc, owned: make(map[string]struct{})}
	s.admin, err = s.database("postgres")
	if err != nil {
		return errors.Join(err, stopProc(ctx))
	}
	s.admin.SetMaxOpenConns(adminConnectionLimit)
	s.admin.SetMaxIdleConns(adminConnectionLimit)
	_, migErr := s.ensureSharedTemplate(ctx, p.sharedKey, p.migrate)
	if migErr == nil {
		_, migErr = s.admin.ExecContext(ctx, "CHECKPOINT")
	}
	closeErr := errors.Join(migErr, s.admin.Close(), stopProc(ctx))
	if closeErr != nil {
		return closeErr
	}
	if err := os.WriteFile(filepath.Join(stageDir, "READY"), []byte(templateName+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(stageDir, snapshotDir); err != nil {
		if _, statErr := os.Stat(readyFile); statErr == nil {
			return nil
		}
		return err
	}
	return nil
}
