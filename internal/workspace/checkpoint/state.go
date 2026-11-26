package checkpoint

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

var ErrUnsafe = errors.New("checkpoint could not be safely published")

var (
	lineContinuationPattern   = regexp.MustCompile(`\\\r?\n[ \t]*|["'\x60][ \t]*(?:[+.][ \t]*)?(?:\r?\n[ \t]*)+(?:[+.][ \t]*)?["'\x60]`)
	encodedLineBreakPattern   = regexp.MustCompile(`\\+(?:[rn]|u000[aAdD]|x0[aAdD])|&#0*(?:10|13);|&#[xX]0*[aAdD];|%0[aAdD]`)
	encodedBase64SlashPattern = regexp.MustCompile(`\\+/|\\+(?:u002[fF]|x2[fF])|&#0*47;|&#[xX]0*2[fF];|%2[fF]`)
	encodedBase64PlusPattern  = regexp.MustCompile(`\\+\+|\\+(?:u002[bB]|x2[bB])|&#0*43;|&#[xX]0*2[bB];|%2[bB]`)
	encodedBase64EqualPattern = regexp.MustCompile(`\\+=|\\+(?:u003[dD]|x3[dD])|&#0*61;|&#[xX]0*3[dD];|%3[dD]`)
	pemPrivateKeyBlockPattern = regexp.MustCompile(`(?s)-----BEGIN (?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY-----.*?\S.*?-----END (?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY-----`)
	pemPrivateKeyPattern      = regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY-----[\s"'+,]+(?:[A-Za-z0-9-]+:[^\r\n]*[\s"'+,]+)*(?:[A-Za-z0-9+/=]{16,}|(?:[A-Za-z0-9+/=]{4,}[\s"'+,]+){2,}[A-Za-z0-9+/=]{4,}|-----END (?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY-----)`)
	secretPattern             = regexp.MustCompile(`(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|AKIA[A-Z0-9]{16}|sk-proj-[A-Za-z0-9_-]{30,})`)
)

type Selection struct {
	HeadSHA  string   `json:"head_sha"`
	Paths    []string `json:"paths"`
	Reviewed bool     `json:"reviewed"`
}

type Plan struct {
	Info      model.Info `json:"workspace"`
	BaseSHA   string     `json:"base_sha"`
	RemoteURL string     `json:"-"`
	Journal   string     `json:"-"`
}

type Record struct {
	Schema        int      `json:"schema"`
	Reason        string   `json:"reason"`
	Status        string   `json:"status"`
	WorkspacePath string   `json:"workspace_path"`
	Branch        string   `json:"branch"`
	HeadSHA       string   `json:"head_sha,omitempty"`
	Paths         []string `json:"paths,omitempty"`
	Published     bool     `json:"published"`
	PullRequest   string   `json:"pull_request,omitempty"`
	Detail        string   `json:"detail"`
}

func WriteRecord(plan Plan, record Record) (returnErr error) {
	if plan.Journal == "" {
		return errors.New("checkpoint journal is unavailable")
	}
	record.Schema = 1
	record.WorkspacePath = plan.Info.Path
	record.Branch = plan.Info.PublishBranch()
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(plan.Journal), "detent-checkpoint-*.json")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(file.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	if err := errors.Join(writeErr, syncErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), plan.Journal)
}

type GitRunner func(context.Context, ...string) (string, error)

func Environment(environment procgroup.Environment) []string {
	env := []string{"GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0"}
	for key, value := range environment.Variables {
		env = append(env, key+"="+value)
	}
	return env
}

func Git(path string, environment procgroup.Environment) GitRunner {
	env := Environment(environment)
	return func(ctx context.Context, args ...string) (string, error) {
		return gitexec.WithEnv(ctx, path, env, args...)
	}
}

func Guard(ctx context.Context, git GitRunner, plan Plan, head string, validate func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validate(ctx); err != nil {
		return err
	}
	branch, err := git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) != plan.Info.Branch {
		return errors.Join(fmt.Errorf("%w: owned branch changed", ErrUnsafe), err)
	}
	current, err := git(ctx, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(current) != head {
		return errors.Join(fmt.Errorf("%w: reviewed head changed", ErrUnsafe), err)
	}
	return nil
}

func RemoteHead(ctx context.Context, git GitRunner, plan Plan) (string, error) {
	output, err := git(ctx, "ls-remote", "--heads", plan.RemoteURL, "refs/heads/"+plan.Info.PublishBranch())
	if err != nil {
		return "", err
	}
	fields := strings.Fields(output)
	if len(fields) == 0 {
		return "", nil
	}
	if len(fields) != 2 || fields[1] != "refs/heads/"+plan.Info.PublishBranch() {
		return "", fmt.Errorf("%w: unexpected remote ref", ErrUnsafe)
	}
	return fields[0], nil
}

type Commit struct {
	SHA     string
	Parents []string
}

func HistoryCommits(ctx context.Context, git GitRunner, base, head string) ([]Commit, error) {
	output, err := git(ctx, "rev-list", "--parents", base+".."+head)
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		commits = append(commits, Commit{SHA: fields[0], Parents: fields[1:]})
	}
	return commits, nil
}

func CommitDiffTreeArgs(ctx context.Context, git GitRunner, base string, commit Commit, formatArgs ...string) ([]string, error) {
	if len(commit.Parents) >= 2 {
		var baseParent string
		baseParents := 0
		for _, parent := range commit.Parents {
			if !gitexec.ValidHead(parent) {
				continue
			}
			if _, err := git(ctx, "merge-base", "--is-ancestor", parent, base); err == nil {
				baseParent = parent
				baseParents++
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		if baseParents == 1 {
			args := []string{"diff-tree", "--no-commit-id"}
			args = append(args, formatArgs...)
			return append(args, "--no-renames", "-r", "-z", baseParent, commit.SHA), nil
		}
		if sameTreeAsCurrentFirstParent(ctx, git, base, commit) {
			args := []string{"diff-tree", "--no-commit-id"}
			args = append(args, formatArgs...)
			return append(args, "--no-renames", "-r", "-z", commit.Parents[0], commit.SHA), nil
		}
	}
	args := []string{"diff-tree", "--root", "--no-commit-id"}
	args = append(args, formatArgs...)
	return append(args, "--no-renames", "-r", "-m", "-z", commit.SHA), nil
}

func sameTreeAsCurrentFirstParent(ctx context.Context, git GitRunner, base string, commit Commit) bool {
	if len(commit.Parents) < 2 || !gitexec.ValidHead(commit.Parents[0]) {
		return false
	}
	commitTree, err := git(ctx, "rev-parse", "--verify", "--quiet", commit.SHA+"^{tree}")
	if err != nil {
		return false
	}
	firstTree, err := git(ctx, "rev-parse", "--verify", "--quiet", commit.Parents[0]+"^{tree}")
	if err != nil || strings.TrimSpace(commitTree) == "" || strings.TrimSpace(commitTree) != strings.TrimSpace(firstTree) {
		return false
	}
	firstBase, err := git(ctx, "merge-base", base, commit.Parents[0])
	if err != nil {
		return false
	}
	firstBase = strings.TrimSpace(firstBase)
	if !gitexec.ValidHead(firstBase) {
		return false
	}
	for _, parent := range commit.Parents[1:] {
		if !gitexec.ValidHead(parent) {
			return false
		}
		parentBase, err := git(ctx, "merge-base", base, parent)
		if err != nil {
			return false
		}
		parentBase = strings.TrimSpace(parentBase)
		if !gitexec.ValidHead(parentBase) {
			return false
		}
		if _, err := git(ctx, "merge-base", "--is-ancestor", parentBase, firstBase); err != nil {
			return false
		}
	}
	return true
}

func History(ctx context.Context, git GitRunner, base, head string, paths []string) error {
	return history(ctx, git, base, head, func(path string) bool {
		return slices.Contains(paths, path)
	}, nil)
}

const (
	phaseBlobLimit    = 32 << 20
	phaseBlobOverhead = 1 << 10
)

func PhaseHistory(ctx context.Context, git GitRunner, base, head string) error {
	remaining := int64(tracker.MaxChangeDiffBytes)
	return history(ctx, git, base, head, func(path string) bool {
		return !strings.HasPrefix(strings.ToLower(path), ".detent/")
	}, &remaining)
}

func history(ctx context.Context, git GitRunner, base, head string, allowed func(string) bool, remaining *int64) error {
	if _, err := git(ctx, "merge-base", "--is-ancestor", base, head); err != nil {
		return fmt.Errorf("%w: checkpoint base changed", ErrUnsafe)
	}
	commits, err := HistoryCommits(ctx, git, base, head)
	if err != nil {
		return err
	}
	scanned := make(map[string]struct{})
	for _, commit := range commits {
		args, err := CommitDiffTreeArgs(ctx, git, base, commit, "--raw", "--no-abbrev")
		if err != nil {
			return err
		}
		changed, err := git(ctx, args...)
		if err != nil {
			return err
		}
		if changed == "" {
			continue
		}
		tokens := strings.Split(strings.TrimSuffix(changed, "\x00"), "\x00")
		if len(tokens)%2 != 0 {
			return fmt.Errorf("%w: selected history must contain regular files", ErrUnsafe)
		}
		for i := 0; i < len(tokens); i += 2 {
			header, path := tokens[i], tokens[i+1]
			if path == "" {
				continue
			}
			if !PathAllowed(path) || !allowed(path) {
				return fmt.Errorf("%w: commit contains an unapproved path %q", ErrUnsafe, path)
			}
			if !strings.HasPrefix(header, ":") {
				return fmt.Errorf("%w: selected history must contain regular files", ErrUnsafe)
			}
			fields := strings.Fields(strings.TrimPrefix(header, ":"))
			if len(fields) < 5 {
				return fmt.Errorf("%w: selected history must contain regular files", ErrUnsafe)
			}
			newMode, newOID := fields[1], fields[3]
			if newMode == "000000" {
				continue
			}
			if newMode != "100644" && newMode != "100755" {
				return fmt.Errorf("%w: selected history must contain regular files", ErrUnsafe)
			}
			if _, ok := scanned[newOID]; ok {
				continue
			}
			if err := scanBlob(ctx, git, newOID, remaining); err != nil {
				return err
			}
			scanned[newOID] = struct{}{}
		}
	}
	return nil
}

func Blob(ctx context.Context, git GitRunner, prefix, path string) error {
	args := []string{"ls-tree", "-z", strings.TrimSuffix(prefix, ":"), "--", path}
	if prefix == ":" {
		args = []string{"ls-files", "--stage", "-z", "--", path}
	}
	entry, err := git(ctx, args...)
	if err != nil {
		return err
	}
	if entry == "" {
		return nil
	}
	header, name, ok := strings.Cut(strings.TrimSuffix(entry, "\x00"), "\t")
	fields := strings.Fields(header)
	if !ok || name != path || len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") {
		return fmt.Errorf("%w: selected history must contain regular files", ErrUnsafe)
	}
	oid := fields[2]
	if prefix == ":" {
		if fields[2] != "0" {
			return fmt.Errorf("%w: selected history must contain regular files", ErrUnsafe)
		}
		oid = fields[1]
	} else if fields[1] != "blob" {
		return fmt.Errorf("%w: selected history must contain regular files", ErrUnsafe)
	}
	return scanBlob(ctx, git, oid, nil)
}

func scanBlob(ctx context.Context, git GitRunner, oid string, remaining *int64) error {
	var (
		blob string
		err  error
	)
	if remaining == nil {
		blob, err = git(ctx, "cat-file", "blob", oid)
	} else {
		blob, err = readPhaseBlob(ctx, git, oid, remaining)
	}
	if err != nil {
		return err
	}
	if containsSecret(blob) {
		return fmt.Errorf("%w: possible credential in selected content", ErrUnsafe)
	}
	return nil
}

func readPhaseBlob(ctx context.Context, git GitRunner, object string, remaining *int64) (string, error) {
	if !gitexec.ValidHead(object) {
		return "", fmt.Errorf("%w: invalid phase source blob identity", ErrUnsafe)
	}
	output, err := git(ctx, "cat-file", "-s", object)
	if err != nil {
		return "", fmt.Errorf("read phase source blob size: %w", err)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
	if err != nil || size < 0 {
		return "", fmt.Errorf("%w: invalid phase source blob size", ErrUnsafe)
	}
	if size > phaseBlobLimit {
		return "", fmt.Errorf("%w: phase source blob exceeds the scan limit", ErrUnsafe)
	}
	cost := size + phaseBlobOverhead
	if cost > *remaining {
		return "", fmt.Errorf("%w: phase source exceeds the aggregate scan limit", ErrUnsafe)
	}
	*remaining -= cost
	return git(ctx, "cat-file", "blob", object)
}

func containsSecret(content string) bool {
	if containsPEMPrivateKey(content) {
		return true
	}
	for _, match := range secretPattern.FindAllString(content, -1) {
		if !syntheticRedactionFixture(match) {
			return true
		}
	}
	return false
}

func containsPEMPrivateKey(content string) bool {
	if !strings.Contains(content, "-----BEGIN") {
		return false
	}
	normalized := lineContinuationPattern.ReplaceAllString(content, "")
	normalized = encodedLineBreakPattern.ReplaceAllString(normalized, "\n")
	if pemPrivateKeyBlockPattern.MatchString(normalized) {
		return true
	}
	normalized = encodedBase64SlashPattern.ReplaceAllString(normalized, "/")
	normalized = encodedBase64PlusPattern.ReplaceAllString(normalized, "+")
	normalized = encodedBase64EqualPattern.ReplaceAllString(normalized, "=")
	return pemPrivateKeyPattern.MatchString(normalized)
}

func syntheticRedactionFixture(match string) bool {
	switch fmt.Sprintf("%x", sha256.Sum256([]byte(match))) {
	case "76f476d0bf47418551fdd8ae355d42706b642301bb4172204a1ad4de12c4b840",
		"c5988f95044fbaa2bd149bfc96340c1bacb8b6095d846468348b0a081594162c",
		"743554670c6065b3f7f13ac4f07e392f977b3556ceb7457411633c454bcbece8":
		return true
	default:
		return false
	}
}

func PathAllowed(path string) bool {
	if path == "" || !filepath.IsLocal(path) || filepath.ToSlash(filepath.Clean(path)) != path || strings.ContainsAny(path, "\\\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(path), "/") {
		if strings.HasPrefix(part, ".env") && !strings.HasSuffix(part, ".example") {
			return false
		}
		if part == ".git" || part == ".ssh" || part == "node_modules" || part == "tmp" || part == "secrets" || part == "credentials.json" || strings.HasPrefix(part, "id_rsa") || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".p12") {
			return false
		}
	}
	return true
}

const CheckpointRefPrefix = tracker.CheckpointRefPrefix

type Ref struct {
	Ref         string
	CommitSHA   string
	HeadSHA     string
	BaseSHA     string
	TreeSHA     string
	Transaction *Transaction `json:"-"`
}

func RefGit(path string, env ...string) GitRunner {
	env = append([]string{
		"GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0",
	}, env...)
	return func(ctx context.Context, args ...string) (string, error) {
		return gitexec.WithEnv(ctx, path, env, args...)
	}
}

// Snapshot writes HEAD plus every uncommitted, non-ignored change
// into the temporary index, leaving excluded paths at their HEAD version.
func Snapshot(ctx context.Context, git, index GitRunner) (head, tree string, included []string, err error) {
	output, err := git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", "", nil, fmt.Errorf("read checkpoint head: %w", err)
	}
	head = strings.TrimSpace(output)
	if _, err := index(ctx, "read-tree", "HEAD"); err != nil {
		return "", "", nil, fmt.Errorf("seed checkpoint index: %w", err)
	}
	if _, err := index(ctx, "add", "-A", "--", "."); err != nil {
		return "", "", nil, fmt.Errorf("stage checkpoint content: %w", err)
	}
	changed, err := index(ctx, "diff", "--cached", "--name-only", "--no-renames", "-z", "HEAD", "--")
	if err != nil {
		return "", "", nil, err
	}
	var excluded []string
	for _, path := range strings.Split(strings.TrimSuffix(changed, "\x00"), "\x00") {
		switch {
		case path == "":
		case !PathAllowed(path) || slices.ContainsFunc(gitexec.HandoffDiffExcludes, func(exclude string) bool { return strings.HasPrefix(path, exclude) }):
			excluded = append(excluded, path)
		default:
			included = append(included, path)
		}
	}
	if len(excluded) != 0 {
		if _, err := index(ctx, append([]string{"reset", "-q", "HEAD", "--"}, excluded...)...); err != nil {
			return "", "", nil, fmt.Errorf("exclude checkpoint paths: %w", err)
		}
	}
	output, err = index(ctx, "write-tree")
	if err != nil {
		return "", "", nil, fmt.Errorf("write checkpoint tree: %w", err)
	}
	return head, strings.TrimSpace(output), included, nil
}

// Matches reports whether an existing worktree already holds the
// checkpoint, so restoring it would only quarantine an identical copy.
func Matches(ctx context.Context, path string, checkpoint *Ref) (matched bool) {
	if checkpoint.Transaction != nil {
		return TransactionMatches(ctx, path, checkpoint.Transaction)
	}
	scratch, err := gitexec.Scratch()
	if err != nil {
		return false
	}
	defer func() { matched = os.RemoveAll(scratch) == nil && matched }()
	head, tree, _, err := Snapshot(ctx, RefGit(path), RefGit(path, "GIT_INDEX_FILE="+filepath.Join(scratch, "index")))
	return err == nil && head == checkpoint.HeadSHA && tree == checkpoint.TreeSHA
}

func RestoreTree(ctx context.Context, path string, checkpoint *Ref) error {
	if checkpoint.Transaction != nil {
		return RestoreTransaction(ctx, path, checkpoint)
	}
	if _, err := gitexec.Run(ctx, path, "-c", "core.hooksPath="+os.DevNull, "read-tree", "-u", "--reset", checkpoint.TreeSHA); err != nil {
		return fmt.Errorf("restore checkpoint tree: %w", err)
	}
	if _, err := gitexec.Run(ctx, path, "reset", "-q", "HEAD"); err != nil {
		return fmt.Errorf("unstage restored checkpoint: %w", err)
	}
	return nil
}
