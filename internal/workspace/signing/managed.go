package signing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

const DefaultManagedKeyFilename = "detent_signing_ed25519"

type ManagedKeyOwnership struct {
	GitHubHost    string `json:"github_host"`
	GitHubAccount string `json:"github_account"`
	GitHubKeyID   int64  `json:"github_key_id"`
	Fingerprint   string `json:"fingerprint"`
	KeyPath       string `json:"key_path,omitempty"`
	Title         string `json:"title,omitempty"`
}

type SetupManagedOptions struct {
	MemberName      string
	HomeDir         string
	KeyPath         string
	GitConfigPath   string
	Authority       SigningKeyAuthority
	RecordOwnership func(context.Context, ManagedKeyOwnership) error
}

type SetupManagedResult struct {
	Ownership    ManagedKeyOwnership
	Report       Report
	ReusedKey    bool
	ReusedManual bool
	CreatedKey   bool
}

type CleanupManagedOptions struct {
	HomeDir       string
	KeyPath       string
	GitConfigPath string
	Ownership     ManagedKeyOwnership
	Authority     SigningKeyAuthority
}

type CleanupOutcome string

const (
	CleanupOutcomeCleaned     CleanupOutcome = "cleaned"
	CleanupOutcomePending     CleanupOutcome = "cleanup_pending"
	CleanupOutcomeUncertain   CleanupOutcome = "cleanup_uncertain"
	CleanupOutcomeNotRequired CleanupOutcome = "not_required"
)

type CleanupManagedResult struct {
	Outcome        CleanupOutcome
	AlreadyDeleted bool
	LocalRemoved   bool
}

func DefaultManagedKeyPath(homeDir string) string {
	return filepath.Join(homeDir, ".ssh", DefaultManagedKeyFilename)
}

func managedGitConfigPath(homeDir, explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	return filepath.Join(homeDir, ".gitconfig")
}

func SetupManagedSigning(ctx context.Context, opts SetupManagedOptions) (SetupManagedResult, error) {
	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return SetupManagedResult{}, fmt.Errorf("resolve home directory: %w", err)
		}
	}
	keyPath := strings.TrimSpace(opts.KeyPath)
	if keyPath == "" {
		keyPath = DefaultManagedKeyPath(homeDir)
	}
	pubPath := keyPath + ".pub"
	gitConfig := managedGitConfigPath(homeDir, opts.GitConfigPath)

	if preserved, report, ok := detectExistingManualSigning(ctx, homeDir, gitConfig, keyPath, pubPath); ok && preserved {
		return SetupManagedResult{Report: report, ReusedManual: true}, nil
	}

	if opts.Authority == nil {
		return SetupManagedResult{}, ErrSigningKeyAuthorityUnavailable
	}
	user, err := opts.Authority.AuthenticatedUser(ctx)
	if err != nil {
		return SetupManagedResult{}, err
	}
	existingKeys, err := opts.Authority.ListSigningKeys(ctx)
	if err != nil {
		return SetupManagedResult{}, err
	}

	if err := ensureManagedKeyPair(ctx, keyPath, pubPath, opts.MemberName, user.Email); err != nil {
		return SetupManagedResult{}, err
	}
	rawPub, err := os.ReadFile(pubPath)
	if err != nil {
		return SetupManagedResult{}, fmt.Errorf("read managed signing public key: %w", err)
	}
	normalizedPub := normalizePublicKey(string(rawPub))
	fingerprint, err := publicKeyFingerprint(ctx, pubPath)
	if err != nil {
		return SetupManagedResult{}, err
	}

	memberName := strings.TrimSpace(opts.MemberName)
	if memberName == "" {
		memberName = "runner"
	}
	title := fmt.Sprintf("Detent %s signing", memberName)

	var matched GitHubSigningKey
	reused := false
	created := false
	if found, ok := findSigningKeyByPublicKey(existingKeys, normalizedPub); ok {
		matched = found
		reused = true
	} else {
		matched, err = opts.Authority.CreateSigningKey(ctx, title, normalizedPub)
		if err != nil {
			if errors.Is(err, ErrSigningKeyWriteUncertain) || errors.Is(err, ErrSigningKeyAlreadyRegistered) {
				refreshed, listErr := opts.Authority.ListSigningKeys(ctx)
				if listErr != nil {
					return SetupManagedResult{}, fmt.Errorf("reconcile GitHub signing key creation: %w", errors.Join(ErrSigningKeyWriteUncertain, err, listErr))
				}
				found, ok := findSigningKeyByPublicKey(refreshed, normalizedPub)
				if !ok {
					if errors.Is(err, ErrSigningKeyAlreadyRegistered) {
						return SetupManagedResult{}, err
					}
					return SetupManagedResult{}, fmt.Errorf("GitHub signing key creation did not commit: %w", err)
				}
				matched = found
				created = !errors.Is(err, ErrSigningKeyAlreadyRegistered)
				reused = errors.Is(err, ErrSigningKeyAlreadyRegistered)
			} else {
				return SetupManagedResult{}, err
			}
		} else {
			created = true
		}
	}

	ownership := ManagedKeyOwnership{
		GitHubHost:    opts.Authority.Host(),
		GitHubAccount: user.Login,
		GitHubKeyID:   matched.ID,
		Fingerprint:   fingerprint,
		KeyPath:       pubPath,
		Title:         title,
	}

	rollbackCreatedKey := func(cause error) error {
		if !created || matched.ID <= 0 {
			return cause
		}
		rollbackCtx := context.WithoutCancel(ctx)
		delErr := opts.Authority.DeleteSigningKey(rollbackCtx, matched.ID)
		if delErr == nil || errors.Is(delErr, ErrSigningKeyNotFound) {
			return cause
		}
		if refreshed, listErr := opts.Authority.ListSigningKeys(rollbackCtx); listErr == nil {
			if !hasSigningKeyID(refreshed, matched.ID) {
				return cause
			}
		}
		return errors.Join(cause, fmt.Errorf("rollback created GitHub signing key %d: %w", matched.ID, errors.Join(ErrManagedSigningRollbackUncertain, delErr)))
	}

	prevConfig, err := snapshotGitSigningConfig(ctx, gitConfig)
	if err != nil {
		return SetupManagedResult{}, rollbackCreatedKey(err)
	}
	if err := configureGitSigning(ctx, gitConfig, user, pubPath); err != nil {
		if restoreErr := restoreGitSigningConfig(context.WithoutCancel(ctx), gitConfig, prevConfig); restoreErr != nil {
			slog.Warn("restore git signing config", slog.Any("error", restoreErr))
		}
		return SetupManagedResult{}, rollbackCreatedKey(err)
	}

	report, err := verifyManagedSSHCommitSigning(ctx, homeDir, gitConfig, user, string(rawPub))
	if err != nil {
		if restoreErr := restoreGitSigningConfig(context.WithoutCancel(ctx), gitConfig, prevConfig); restoreErr != nil {
			slog.Warn("restore git signing config", slog.Any("error", restoreErr))
		}
		return SetupManagedResult{}, rollbackCreatedKey(err)
	}

	if opts.RecordOwnership != nil {
		if err := opts.RecordOwnership(ctx, ownership); err != nil {
			if restoreErr := restoreGitSigningConfig(context.WithoutCancel(ctx), gitConfig, prevConfig); restoreErr != nil {
				slog.Warn("restore git signing config", slog.Any("error", restoreErr))
			}
			return SetupManagedResult{}, rollbackCreatedKey(fmt.Errorf("record signing key ownership: %w", err))
		}
	}

	return SetupManagedResult{
		Ownership:  ownership,
		Report:     report,
		ReusedKey:  reused,
		CreatedKey: created,
	}, nil
}

func CleanupManagedSigning(ctx context.Context, opts CleanupManagedOptions) (CleanupManagedResult, error) {
	result := CleanupManagedResult{Outcome: CleanupOutcomeNotRequired}
	if opts.Ownership.GitHubKeyID <= 0 {
		localRemoved, err := cleanupLocalManagedKey(ctx, opts.HomeDir, opts.KeyPath, opts.GitConfigPath)
		result.LocalRemoved = localRemoved
		return result, err
	}

	if opts.Authority == nil {
		result.Outcome = CleanupOutcomePending
		return result, ErrSigningKeyAuthorityUnavailable
	}
	user, err := opts.Authority.AuthenticatedUser(ctx)
	if err != nil {
		result.Outcome = CleanupOutcomePending
		return result, err
	}
	if opts.Ownership.GitHubAccount != "" && !strings.EqualFold(strings.TrimSpace(user.Login), strings.TrimSpace(opts.Ownership.GitHubAccount)) {
		result.Outcome = CleanupOutcomePending
		return result, fmt.Errorf("%w: expected %s", ErrSigningKeyAccountMismatch, opts.Ownership.GitHubAccount)
	}

	delErr := opts.Authority.DeleteSigningKey(ctx, opts.Ownership.GitHubKeyID)
	switch {
	case delErr == nil:
		result.Outcome = CleanupOutcomeCleaned
	case errors.Is(delErr, ErrSigningKeyNotFound):
		keys, listErr := opts.Authority.ListSigningKeys(ctx)
		if listErr != nil {
			result.Outcome = CleanupOutcomePending
			return result, fmt.Errorf("verify already-deleted signing key %d: %w", opts.Ownership.GitHubKeyID, listErr)
		}
		if hasSigningKeyID(keys, opts.Ownership.GitHubKeyID) {
			result.Outcome = CleanupOutcomeUncertain
			return result, fmt.Errorf("signing key %d still listed after not-found delete: %w", opts.Ownership.GitHubKeyID, ErrSigningKeyWriteUncertain)
		}
		result.Outcome = CleanupOutcomeCleaned
		result.AlreadyDeleted = true
	case errors.Is(delErr, ErrSigningKeyWriteUncertain):
		keys, listErr := opts.Authority.ListSigningKeys(ctx)
		if listErr != nil {
			result.Outcome = CleanupOutcomeUncertain
			return result, errors.Join(delErr, listErr)
		}
		if !hasSigningKeyID(keys, opts.Ownership.GitHubKeyID) {
			result.Outcome = CleanupOutcomeCleaned
			result.AlreadyDeleted = true
		} else {
			result.Outcome = CleanupOutcomePending
			return result, fmt.Errorf("signing key %d remains present after uncertain delete: %w", opts.Ownership.GitHubKeyID, delErr)
		}
	default:
		result.Outcome = CleanupOutcomePending
		return result, delErr
	}

	if strings.TrimSpace(opts.HomeDir) != "" || strings.TrimSpace(opts.KeyPath) != "" {
		localRemoved, localErr := cleanupLocalManagedKey(ctx, opts.HomeDir, opts.KeyPath, opts.GitConfigPath)
		result.LocalRemoved = localRemoved
		if localErr != nil {
			return result, localErr
		}
	}
	return result, nil
}

func detectExistingManualSigning(ctx context.Context, homeDir, gitConfig, keyPath, pubPath string) (bool, Report, bool) {
	enabled, err := runGitConfig(ctx, gitConfig, "--bool", "--get", "commit.gpgsign")
	if err != nil || strings.TrimSpace(enabled) != "true" {
		return false, Report{}, false
	}
	signingKey, err := runGitConfig(ctx, gitConfig, "--get", "user.signingkey")
	if err != nil || strings.TrimSpace(signingKey) == "" {
		return false, Report{}, false
	}
	signingKey = expandHomePath(strings.TrimSpace(signingKey), homeDir)
	if sameManagedPath(signingKey, keyPath) || sameManagedPath(signingKey, pubPath) {
		return false, Report{}, false
	}
	report, err := probeReportWithConfig(ctx, homeDir, gitConfig, Identity{})
	if err != nil || report.Signing == "unsigned" {
		return false, Report{}, false
	}
	return true, report, true
}

func sameManagedPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ea, errA := filepath.EvalSymlinks(ca)
	eb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ea == eb
}

func expandHomePath(value, homeDir string) string {
	if value == "~" {
		return homeDir
	}
	if strings.HasPrefix(value, "~/") {
		return filepath.Join(homeDir, value[2:])
	}
	return value
}

func ensureManagedKeyPair(ctx context.Context, keyPath, pubPath, memberName, email string) error {
	_, privErr := os.Stat(keyPath)
	_, pubErr := os.Stat(pubPath)
	if privErr == nil && pubErr == nil {
		return nil
	}
	if privErr == nil && errors.Is(pubErr, os.ErrNotExist) {
		cmd := exec.CommandContext(ctx, "ssh-keygen")
		cmd.Args = []string{"ssh-keygen", "-y", "-f", keyPath}
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("derive managed signing public key: %w", err)
		}
		if err := os.WriteFile(pubPath, out, 0o644); err != nil {
			return fmt.Errorf("write managed signing public key: %w", err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return fmt.Errorf("create ssh directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(keyPath), 0o700); err != nil { // #nosec G302 -- ssh directory needs owner execute bit and stays owner-only.
		return fmt.Errorf("restrict ssh directory permissions: %w", err)
	}
	comment := strings.TrimSpace(email)
	if comment == "" {
		comment = "detent-" + strings.TrimSpace(memberName)
	}
	cmd := exec.CommandContext(ctx, "ssh-keygen")
	cmd.Args = []string{"ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", keyPath}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("generate managed ed25519 signing key: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(keyPath, 0o600); err != nil {
		return fmt.Errorf("restrict managed signing private key permissions: %w", err)
	}
	return nil
}

func publicKeyFingerprint(ctx context.Context, pubPath string) (string, error) {
	cmd := exec.CommandContext(ctx, "ssh-keygen")
	cmd.Args = []string{"ssh-keygen", "-lf", pubPath}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("compute signing public key fingerprint: %w", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return "", errors.New("unexpected ssh-keygen fingerprint output")
	}
	return fields[1], nil
}

func findSigningKeyByPublicKey(keys []GitHubSigningKey, normalizedPub string) (GitHubSigningKey, bool) {
	for _, key := range keys {
		if normalizePublicKey(key.Key) == normalizedPub && key.ID > 0 {
			return key, true
		}
	}
	return GitHubSigningKey{}, false
}

func hasSigningKeyID(keys []GitHubSigningKey, keyID int64) bool {
	for _, key := range keys {
		if key.ID == keyID {
			return true
		}
	}
	return false
}

type gitSigningSnapshot struct {
	values map[string]string
}

var managedGitConfigKeys = []string{
	"user.name",
	"user.email",
	"gpg.format",
	"user.signingkey",
	"commit.gpgsign",
}

func snapshotGitSigningConfig(ctx context.Context, gitConfig string) (gitSigningSnapshot, error) {
	snap := gitSigningSnapshot{values: make(map[string]string, len(managedGitConfigKeys))}
	for _, key := range managedGitConfigKeys {
		val, err := runGitConfig(ctx, gitConfig, "--get", key)
		if err == nil {
			snap.values[key] = strings.TrimSpace(val)
		}
	}
	return snap, nil
}

func restoreGitSigningConfig(ctx context.Context, gitConfig string, snap gitSigningSnapshot) error {
	var errs []error
	for _, key := range managedGitConfigKeys {
		if prev, ok := snap.values[key]; ok {
			if _, err := runGitConfig(ctx, gitConfig, key, prev); err != nil {
				errs = append(errs, err)
			}
		} else if err := unsetGitConfig(ctx, gitConfig, key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func configureGitSigning(ctx context.Context, gitConfig string, user GitHubUser, pubPath string) error {
	if err := os.MkdirAll(filepath.Dir(gitConfig), 0o755); err != nil {
		return fmt.Errorf("prepare git config directory: %w", err)
	}
	if existingName, err := runGitConfig(ctx, gitConfig, "--get", "user.name"); err != nil || strings.TrimSpace(existingName) == "" {
		if _, err := runGitConfig(ctx, gitConfig, "user.name", user.Name); err != nil {
			return fmt.Errorf("configure git user.name: %w", err)
		}
	}
	if existingEmail, err := runGitConfig(ctx, gitConfig, "--get", "user.email"); err != nil || strings.TrimSpace(existingEmail) == "" {
		if _, err := runGitConfig(ctx, gitConfig, "user.email", user.Email); err != nil {
			return fmt.Errorf("configure git user.email: %w", err)
		}
	}
	for _, pair := range [][2]string{
		{"gpg.format", "ssh"},
		{"user.signingkey", pubPath},
		{"commit.gpgsign", "true"},
	} {
		if _, err := runGitConfig(ctx, gitConfig, pair[0], pair[1]); err != nil {
			return fmt.Errorf("configure git %s: %w", pair[0], err)
		}
	}
	return nil
}

func verifyManagedSSHCommitSigning(ctx context.Context, homeDir, gitConfig string, user GitHubUser, rawPub string) (_ Report, err error) {
	scratch, err := gitexec.Scratch()
	if err != nil {
		return Report{}, fmt.Errorf("prepare signing verification scratch: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	if err := gitexec.InitScratch(ctx, scratch, "--quiet"); err != nil {
		return Report{}, fmt.Errorf("initialize signing verification repo: %w", err)
	}
	policy, err := probeWithConfig(ctx, scratch, homeDir, gitConfig, Identity{Name: user.Name, Email: user.Email})
	if err != nil {
		return Report{}, fmt.Errorf("probe configured signing policy: %w", err)
	}
	if policy.Report.Signing != "ssh" {
		return Report{}, errors.New("configured SSH commit signing did not verify as ssh")
	}
	env := []string{
		"HOME=" + homeDir,
		"GIT_CONFIG_GLOBAL=" + gitConfig,
		"GIT_CONFIG_NOSYSTEM=1",
	}
	if _, err := policy.Run(ctx, scratch, env, "commit", "--allow-empty", "-m", "Detent signing verification"); err != nil {
		return Report{}, fmt.Errorf("create verified signed commit: %w", err)
	}
	allowedSigners := filepath.Join(scratch, "allowed_signers")
	line := fmt.Sprintf("%s %s\n", policy.Report.Identity.Email, strings.TrimSpace(rawPub))
	if err := os.WriteFile(allowedSigners, []byte(line), 0o600); err != nil {
		return Report{}, fmt.Errorf("write allowed_signers: %w", err)
	}
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = []string{"git", "-C", scratch, "-c", "gpg.format=ssh", "-c", "gpg.ssh.allowedSignersFile=" + allowedSigners, "verify-commit", "HEAD"}
	cmd.Env = append(gitexec.IsolatedEnvironment(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return Report{}, fmt.Errorf("verify signed commit: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return policy.Report, nil
}

func probeWithConfig(ctx context.Context, source, homeDir, gitConfig string, fallback Identity) (Policy, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = []string{"git", "-C", source, "config", "--null", "--list"}
	cmd.Env = append(gitexec.IsolatedEnvironment(),
		"HOME="+homeDir,
		"GIT_CONFIG_GLOBAL="+gitConfig,
		"GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.Output()
	if err != nil {
		return Policy{}, fmt.Errorf("read git signing configuration: %w", err)
	}
	values := make(map[string]string)
	for entry := range strings.SplitSeq(string(out), "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		values[key] = value
	}
	read := func(key string) string { return strings.TrimSpace(values[strings.ToLower(key)]) }
	identity := Identity{Name: read("user.name"), Email: read("user.email")}
	if identity.Name == "" || identity.Email == "" {
		identity = fallback
	}
	if identity.Name == "" || identity.Email == "" {
		identity = Identity{Name: "Detent runner", Email: "runner@detent.invalid"}
	}
	p := Policy{Report: Report{Identity: identity, Signing: "unsigned"}, format: read("gpg.format")}
	if p.format == "" {
		p.format = "openpgp"
	}
	p.program = read("gpg." + p.format + ".program")
	if p.program == "" && p.format == "openpgp" {
		p.program = read("gpg.program")
	}
	if p.program == "" {
		switch p.format {
		case "openpgp":
			p.program = "gpg"
		case "ssh":
			p.program = "ssh-keygen"
		case "x509":
			p.program = "gpgsm"
		default:
			return p, nil
		}
	}
	p.environment = []string{
		"HOME=" + homeDir,
		"GIT_CONFIG_GLOBAL=" + gitConfig,
		"GIT_CONFIG_NOSYSTEM=1",
	}
	p.config = []string{"-c", "gpg.format=" + p.format}
	for _, key := range []string{"user.signingkey", "gpg.ssh.defaultKeyCommand", "gpg.ssh.allowedSignersFile", "gpg.ssh.revocationFile"} {
		if value := read(key); value != "" {
			p.config = append(p.config, "-c", key+"="+value)
		}
	}
	if strings.ToLower(read("commit.gpgsign")) != "true" {
		return p, nil
	}
	p.Report.Signing = p.format
	if attempted, err := p.VerifySigning(ctx); err != nil {
		if !attempted {
			return p, err
		}
		p.Report.Signing = "unsigned"
	}
	return p, nil
}

func probeReportWithConfig(ctx context.Context, homeDir, gitConfig string, fallback Identity) (_ Report, err error) {
	scratch, err := gitexec.Scratch()
	if err != nil {
		return Report{}, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	policy, err := probeWithConfig(ctx, scratch, homeDir, gitConfig, fallback)
	return policy.Report, err
}

func runGitConfig(ctx context.Context, gitConfig string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append([]string{"git", "config", "--file", gitConfig}, args...)
	cmd.Env = append(gitexec.IsolatedEnvironment(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git config %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func unsetGitConfig(ctx context.Context, gitConfig, key string) error {
	_, err := runGitConfig(ctx, gitConfig, "--unset-all", key)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 5 {
		return nil
	}
	return err
}

func cleanupLocalManagedKey(ctx context.Context, homeDir, keyPath, gitConfig string) (bool, error) {
	if strings.TrimSpace(keyPath) == "" && strings.TrimSpace(homeDir) != "" {
		keyPath = DefaultManagedKeyPath(homeDir)
	}
	if strings.TrimSpace(keyPath) == "" {
		return false, nil
	}
	pubPath := keyPath + ".pub"
	removed := false
	for _, path := range []string{keyPath, pubPath} {
		if err := os.Remove(path); err == nil {
			removed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove managed signing key file: %w", err)
		}
	}
	if strings.TrimSpace(homeDir) != "" || strings.TrimSpace(gitConfig) != "" {
		cfgPath := managedGitConfigPath(homeDir, gitConfig)
		signingKey, err := runGitConfig(ctx, cfgPath, "--get", "user.signingkey")
		if err == nil {
			expanded := expandHomePath(strings.TrimSpace(signingKey), homeDir)
			if sameManagedPath(expanded, keyPath) || sameManagedPath(expanded, pubPath) {
				for _, key := range []string{"user.signingkey", "commit.gpgsign", "gpg.format"} {
					if unsetErr := unsetGitConfig(ctx, cfgPath, key); unsetErr != nil {
						return removed, fmt.Errorf("unset managed git %s: %w", key, unsetErr)
					}
				}
			}
		}
	}
	return removed, nil
}
