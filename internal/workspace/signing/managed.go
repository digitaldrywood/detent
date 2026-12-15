package signing

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

const (
	DefaultManagedKeyFilename     = "detent_signing_ed25519"
	defaultManagedRollbackTimeout = 15 * time.Second
)

type ManagedKeyOwnership struct {
	GitHubHost        string `json:"github_host"`
	GitHubAccount     string `json:"github_account"`
	GitHubKeyID       int64  `json:"github_key_id"`
	Fingerprint       string `json:"fingerprint"`
	KeyPath           string `json:"key_path,omitempty"`
	Title             string `json:"title,omitempty"`
	State             string `json:"state,omitempty"`
	CleanupError      string `json:"cleanup_error,omitempty"`
	CleanupAuthorized bool   `json:"cleanup_authorized,omitempty"`
}

type SetupManagedOptions struct {
	MemberName        string
	HomeDir           string
	KeyPath           string
	GitConfigPath     string
	Authority         SigningKeyAuthority
	ExistingOwnership *ManagedKeyOwnership
	RecordOwnership   func(context.Context, ManagedKeyOwnership) error
	RollbackTimeout   time.Duration
}

type SetupManagedResult struct {
	Ownership    ManagedKeyOwnership
	Report       Report
	ReusedKey    bool
	ReusedManual bool
	CreatedKey   bool
}

type CleanupManagedOptions struct {
	HomeDir         string
	KeyPath         string
	GitConfigPath   string
	Ownership       ManagedKeyOwnership
	Authority       SigningKeyAuthority
	RecordOwnership func(context.Context, ManagedKeyOwnership) error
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
	ResolvedKeyID  int64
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
	explicitGitConfig := strings.TrimSpace(opts.GitConfigPath)
	gitConfig := managedGitConfigPath(homeDir, explicitGitConfig)

	preserved, report, err := detectExistingManualSigning(ctx, homeDir, explicitGitConfig, keyPath, pubPath, opts.ExistingOwnership)
	if err != nil {
		return SetupManagedResult{}, err
	}
	if preserved {
		return SetupManagedResult{Report: report, ReusedManual: true}, nil
	}

	authority, err := bindSigningKeyAuthority(ctx, opts.Authority)
	if err != nil {
		return SetupManagedResult{}, err
	}
	user, err := authority.AuthenticatedUser(ctx)
	if err != nil {
		return SetupManagedResult{}, err
	}
	existingEmail, hasExistingEmail, emailErr := getEffectiveGitConfig(ctx, homeDir, explicitGitConfig, "--get", "user.email")
	if emailErr != nil {
		return SetupManagedResult{}, fmt.Errorf("read git user.email: %w", emailErr)
	}
	if hasExistingEmail && existingEmail != "" && strings.TrimSpace(user.Email) != "" && !strings.EqualFold(existingEmail, strings.TrimSpace(user.Email)) {
		return SetupManagedResult{}, fmt.Errorf("%w: existing git user.email conflicts with authenticated GitHub account", ErrSigningKeyAccountMismatch)
	}
	if opts.ExistingOwnership != nil && opts.ExistingOwnership.State != "" && opts.ExistingOwnership.State != "cleaned" {
		existingHost := strings.TrimSpace(opts.ExistingOwnership.GitHubHost)
		if existingHost == "" {
			existingHost = DefaultGitHubHost
		}
		if !strings.EqualFold(existingHost, strings.TrimSpace(authority.Host())) {
			return SetupManagedResult{}, fmt.Errorf("%w: existing signing key owned on %s", ErrSigningKeyAccountMismatch, existingHost)
		}
		if existingAccount := strings.TrimSpace(opts.ExistingOwnership.GitHubAccount); existingAccount != "" && !strings.EqualFold(existingAccount, strings.TrimSpace(user.Login)) {
			return SetupManagedResult{}, fmt.Errorf("%w: existing signing key owned by %s", ErrSigningKeyAccountMismatch, existingAccount)
		}
	}
	existingKeys, err := authority.ListSigningKeys(ctx)
	if err != nil {
		return SetupManagedResult{}, err
	}
	if hasOutstandingUncertainCreate(opts.ExistingOwnership) {
		outstandingFP := strings.TrimSpace(opts.ExistingOwnership.Fingerprint)
		if _, found := findSigningKeyByFingerprint(existingKeys, outstandingFP); !found {
			return SetupManagedResult{}, fmt.Errorf("outstanding GitHub signing key %s from earlier create is not yet visible: %w", outstandingFP, ErrSigningKeyWriteUncertain)
		}
	}

	if fileExistsAt(keyPath) || fileExistsAt(pubPath) {
		if !localKeyOwnedByMember(keyPath, pubPath, opts.ExistingOwnership) {
			return SetupManagedResult{}, fmt.Errorf("%w: existing local key at %s", ErrSigningKeyNotOwned, keyPath)
		}
	}
	generatedFresh, err := ensureManagedKeyPair(ctx, keyPath, pubPath, opts.MemberName, user.Email)
	if err != nil {
		return SetupManagedResult{}, err
	}
	cleanupFreshKeyPair := func() {
		if !generatedFresh {
			return
		}
		for _, path := range []string{keyPath, pubPath} {
			if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				slog.Warn("remove freshly generated signing key file", slog.Any("error", rmErr))
			}
		}
	}
	rawPub, err := os.ReadFile(pubPath)
	if err != nil {
		cleanupFreshKeyPair()
		return SetupManagedResult{}, fmt.Errorf("read managed signing public key: %w", err)
	}
	normalizedPub := normalizePublicKey(string(rawPub))
	fingerprint, err := publicKeyFingerprint(ctx, pubPath)
	if err != nil {
		cleanupFreshKeyPair()
		return SetupManagedResult{}, err
	}

	memberName := strings.TrimSpace(opts.MemberName)
	if memberName == "" {
		memberName = "runner"
	}
	title := fmt.Sprintf("Detent %s signing", memberName)
	rollbackTimeout := opts.RollbackTimeout
	if rollbackTimeout <= 0 {
		rollbackTimeout = defaultManagedRollbackTimeout
	}
	recordRollbackOwnership := func(owned ManagedKeyOwnership, logMsg string) {
		if opts.RecordOwnership == nil {
			return
		}
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if recordErr := opts.RecordOwnership(recordCtx, owned); recordErr != nil {
			slog.Warn(logMsg, slog.Any("error", recordErr))
		}
	}
	restoreConfigBounded := func(prev gitSigningSnapshot) {
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if restoreErr := restoreGitSigningConfig(restoreCtx, gitConfig, prev); restoreErr != nil {
			slog.Warn("restore git signing config", slog.Any("error", restoreErr))
		}
	}

	var matched GitHubSigningKey
	reused := false
	created := false
	recordedPending := false
	if found, ok := findSigningKeyByPublicKey(existingKeys, normalizedPub); ok {
		if !priorOwnershipMatchesKey(opts.ExistingOwnership, authority.Host(), user.Login, fingerprint, found) {
			return SetupManagedResult{}, fmt.Errorf("%w (key ID %d)", ErrSigningKeyNotOwned, found.ID)
		}
		matched = found
		reused = true
	} else {
		if hasOutstandingUncertainCreate(opts.ExistingOwnership) {
			cleanupFreshKeyPair()
			return SetupManagedResult{}, fmt.Errorf("outstanding GitHub signing key %s must be reconciled before creating another key: %w", strings.TrimSpace(opts.ExistingOwnership.Fingerprint), ErrSigningKeyWriteUncertain)
		}
		if opts.RecordOwnership != nil {
			pending := ManagedKeyOwnership{
				GitHubHost:    authority.Host(),
				GitHubAccount: user.Login,
				GitHubKeyID:   0,
				Fingerprint:   fingerprint,
				KeyPath:       pubPath,
				Title:         title,
				State:         "creating",
			}
			if err := opts.RecordOwnership(ctx, pending); err != nil {
				reconcileCtx, cancelReconcile := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
				reconcileErr := opts.RecordOwnership(reconcileCtx, ManagedKeyOwnership{
					GitHubHost:    authority.Host(),
					GitHubAccount: user.Login,
					GitHubKeyID:   0,
					Fingerprint:   fingerprint,
					KeyPath:       pubPath,
					Title:         title,
					State:         "cleaned",
				})
				cancelReconcile()
				cleanupFreshKeyPair()
				if reconcileErr != nil {
					return SetupManagedResult{}, errors.Join(
						fmt.Errorf("record pending signing key ownership: %w", err),
						fmt.Errorf("reconcile pending signing key reservation: %w", reconcileErr),
					)
				}
				return SetupManagedResult{}, fmt.Errorf("record pending signing key ownership: %w", err)
			}
			recordedPending = true
		}
		matched, err = authority.CreateSigningKey(ctx, title, normalizedPub)
		if err != nil {
			if errors.Is(err, ErrSigningKeyAlreadyRegistered) {
				refreshed, listErr := authority.ListSigningKeys(ctx)
				if listErr == nil {
					if found, ok := findSigningKeyByPublicKey(refreshed, normalizedPub); ok {
						if priorOwnershipMatchesKey(opts.ExistingOwnership, authority.Host(), user.Login, fingerprint, found) {
							matched = found
							reused = true
						} else {
							if recordedPending {
								recordRollbackOwnership(ManagedKeyOwnership{
									GitHubHost:    authority.Host(),
									GitHubAccount: user.Login,
									GitHubKeyID:   0,
									Fingerprint:   fingerprint,
									KeyPath:       pubPath,
									Title:         title,
									State:         "cleaned",
								}, "record cleaned signing key ownership")
							}
							cleanupFreshKeyPair()
							return SetupManagedResult{}, fmt.Errorf("%w (key ID %d)", ErrSigningKeyNotOwned, found.ID)
						}
					} else {
						if recordedPending {
							recordRollbackOwnership(ManagedKeyOwnership{
								GitHubHost:    authority.Host(),
								GitHubAccount: user.Login,
								GitHubKeyID:   0,
								Fingerprint:   fingerprint,
								KeyPath:       pubPath,
								Title:         title,
								State:         "cleaned",
							}, "record cleaned signing key ownership")
						}
						cleanupFreshKeyPair()
						return SetupManagedResult{}, err
					}
				} else {
					if recordedPending {
						recordRollbackOwnership(ManagedKeyOwnership{
							GitHubHost:    authority.Host(),
							GitHubAccount: user.Login,
							GitHubKeyID:   0,
							Fingerprint:   fingerprint,
							KeyPath:       pubPath,
							Title:         title,
							State:         "cleaned",
						}, "record cleaned signing key ownership")
					}
					cleanupFreshKeyPair()
					return SetupManagedResult{}, err
				}
			} else if errors.Is(err, ErrSigningKeyWriteUncertain) {
				refreshed, listErr := authority.ListSigningKeys(ctx)
				if listErr != nil {
					if recordedPending {
						recordRollbackOwnership(ManagedKeyOwnership{
							GitHubHost:    authority.Host(),
							GitHubAccount: user.Login,
							GitHubKeyID:   0,
							Fingerprint:   fingerprint,
							KeyPath:       pubPath,
							Title:         title,
							State:         "cleanup_uncertain",
							CleanupError:  "GitHub signing-key creation outcome uncertain",
						}, "record uncertain signing key creation ownership")
					}
					return SetupManagedResult{}, fmt.Errorf("reconcile GitHub signing key creation: %w", errors.Join(ErrSigningKeyWriteUncertain, err, listErr))
				}
				found, ok := findSigningKeyByPublicKey(refreshed, normalizedPub)
				if !ok {
					if recordedPending {
						recordRollbackOwnership(ManagedKeyOwnership{
							GitHubHost:    authority.Host(),
							GitHubAccount: user.Login,
							GitHubKeyID:   0,
							Fingerprint:   fingerprint,
							KeyPath:       pubPath,
							Title:         title,
							State:         "cleanup_uncertain",
							CleanupError:  "GitHub signing-key creation outcome uncertain",
						}, "record uncertain signing key creation ownership")
					}
					return SetupManagedResult{}, fmt.Errorf("GitHub signing key creation outcome uncertain: %w", err)
				}
				matched = found
				created = true
			} else {
				if recordedPending {
					recordRollbackOwnership(ManagedKeyOwnership{
						GitHubHost:    authority.Host(),
						GitHubAccount: user.Login,
						GitHubKeyID:   0,
						Fingerprint:   fingerprint,
						KeyPath:       pubPath,
						Title:         title,
						State:         "cleaned",
					}, "record cleaned signing key ownership")
				}
				cleanupFreshKeyPair()
				return SetupManagedResult{}, err
			}
		} else {
			created = true
		}
	}

	ownership := ManagedKeyOwnership{
		GitHubHost:    authority.Host(),
		GitHubAccount: user.Login,
		GitHubKeyID:   matched.ID,
		Fingerprint:   fingerprint,
		KeyPath:       pubPath,
		Title:         title,
		State:         "active",
	}

	rollbackCreatedKey := func(cause error) error {
		if !created || matched.ID <= 0 {
			if recordedPending {
				recordRollbackOwnership(ManagedKeyOwnership{
					GitHubHost:    ownership.GitHubHost,
					GitHubAccount: ownership.GitHubAccount,
					GitHubKeyID:   ownership.GitHubKeyID,
					Fingerprint:   ownership.Fingerprint,
					KeyPath:       ownership.KeyPath,
					Title:         ownership.Title,
					State:         "cleanup_uncertain",
					CleanupError:  "managed signing key setup failed after key registration",
				}, "record uncertain signing key setup ownership")
			}
			return cause
		}
		rollbackCtx, cancelRollback := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancelRollback()
		delErr := authority.DeleteSigningKey(rollbackCtx, matched.ID)
		confirmedDeleted := delErr == nil || errors.Is(delErr, ErrSigningKeyNotFound)
		if !confirmedDeleted {
			if refreshed, listErr := authority.ListSigningKeys(rollbackCtx); listErr == nil {
				if !hasSigningKeyID(refreshed, matched.ID) {
					confirmedDeleted = true
				}
			}
		} else if errors.Is(delErr, ErrSigningKeyNotFound) {
			if refreshed, listErr := authority.ListSigningKeys(rollbackCtx); listErr != nil || hasSigningKeyID(refreshed, matched.ID) {
				confirmedDeleted = false
			}
		}
		if confirmedDeleted {
			if recordedPending {
				recordRollbackOwnership(ManagedKeyOwnership{
					GitHubHost:    ownership.GitHubHost,
					GitHubAccount: ownership.GitHubAccount,
					GitHubKeyID:   ownership.GitHubKeyID,
					Fingerprint:   ownership.Fingerprint,
					KeyPath:       ownership.KeyPath,
					Title:         ownership.Title,
					State:         "cleaned",
				}, "record cleaned signing key ownership")
			}
			cleanupFreshKeyPair()
			return cause
		}
		recordRollbackOwnership(ManagedKeyOwnership{
			GitHubHost:    ownership.GitHubHost,
			GitHubAccount: ownership.GitHubAccount,
			GitHubKeyID:   ownership.GitHubKeyID,
			Fingerprint:   ownership.Fingerprint,
			KeyPath:       ownership.KeyPath,
			Title:         ownership.Title,
			State:         "cleanup_uncertain",
			CleanupError:  "managed signing key rollback outcome is uncertain",
		}, "record uncertain signing key rollback ownership")
		return errors.Join(cause, fmt.Errorf("rollback created GitHub signing key %d: %w", matched.ID, errors.Join(ErrManagedSigningRollbackUncertain, delErr)))
	}

	prevConfig, err := snapshotGitSigningConfig(ctx, gitConfig)
	if err != nil {
		return SetupManagedResult{}, rollbackCreatedKey(err)
	}
	if err := configureGitSigning(ctx, homeDir, explicitGitConfig, gitConfig, user, pubPath); err != nil {
		restoreConfigBounded(prevConfig)
		return SetupManagedResult{}, rollbackCreatedKey(err)
	}

	report, err = verifyManagedSSHCommitSigning(ctx, homeDir, explicitGitConfig, user, string(rawPub))
	if err != nil {
		restoreConfigBounded(prevConfig)
		return SetupManagedResult{}, rollbackCreatedKey(err)
	}

	if opts.RecordOwnership != nil {
		if err := opts.RecordOwnership(ctx, ownership); err != nil {
			restoreConfigBounded(prevConfig)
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
	targetKeyID := opts.Ownership.GitHubKeyID
	fingerprint := strings.TrimSpace(opts.Ownership.Fingerprint)
	hasPendingFingerprint := targetKeyID <= 0 && fingerprint != "" && opts.Ownership.State != "" && opts.Ownership.State != "cleaned"
	if targetKeyID <= 0 && !hasPendingFingerprint {
		return result, nil
	}

	pendingOutcome := CleanupOutcomePending
	if opts.Ownership.State == "creating" || opts.Ownership.State == "cleanup_uncertain" {
		pendingOutcome = CleanupOutcomeUncertain
	}
	authority, err := bindSigningKeyAuthority(ctx, opts.Authority)
	if err != nil {
		result.Outcome = pendingOutcome
		return result, err
	}
	user, err := authority.AuthenticatedUser(ctx)
	if err != nil {
		result.Outcome = pendingOutcome
		return result, err
	}
	if opts.Ownership.GitHubAccount != "" && !strings.EqualFold(strings.TrimSpace(user.Login), strings.TrimSpace(opts.Ownership.GitHubAccount)) {
		result.Outcome = pendingOutcome
		return result, fmt.Errorf("%w: expected %s", ErrSigningKeyAccountMismatch, opts.Ownership.GitHubAccount)
	}

	if hasPendingFingerprint {
		keys, listErr := authority.ListSigningKeys(ctx)
		if listErr != nil {
			result.Outcome = pendingOutcome
			return result, fmt.Errorf("reconcile pending signing key by fingerprint: %w", listErr)
		}
		if found, ok := findSigningKeyByFingerprint(keys, fingerprint); ok {
			targetKeyID = found.ID
			result.ResolvedKeyID = found.ID
			if opts.RecordOwnership != nil {
				resolved := opts.Ownership
				if strings.TrimSpace(resolved.GitHubHost) == "" {
					resolved.GitHubHost = authority.Host()
				}
				if strings.TrimSpace(resolved.GitHubAccount) == "" {
					resolved.GitHubAccount = user.Login
				}
				resolved.GitHubKeyID = found.ID
				resolved.Fingerprint = fingerprint
				resolved.State = "cleanup_pending"
				resolved.CleanupError = ""
				if recordErr := opts.RecordOwnership(ctx, resolved); recordErr != nil {
					result.Outcome = CleanupOutcomeUncertain
					return result, fmt.Errorf("record resolved signing key ID %d before deletion: %w", found.ID, recordErr)
				}
			}
		} else {
			if opts.Ownership.State == "creating" || opts.Ownership.State == "cleanup_uncertain" {
				result.Outcome = CleanupOutcomeUncertain
				return result, fmt.Errorf("pending signing key %s not yet visible: %w", fingerprint, ErrSigningKeyWriteUncertain)
			}
			result.Outcome = CleanupOutcomeCleaned
			result.AlreadyDeleted = true
			if strings.TrimSpace(opts.HomeDir) != "" || strings.TrimSpace(opts.KeyPath) != "" {
				localRemoved, localErr := cleanupLocalManagedKey(ctx, opts.HomeDir, opts.KeyPath, opts.GitConfigPath, fingerprint)
				result.LocalRemoved = localRemoved
				if localErr != nil {
					return result, localErr
				}
			}
			return result, nil
		}
	}

	delErr := authority.DeleteSigningKey(ctx, targetKeyID)
	switch {
	case delErr == nil:
		result.Outcome = CleanupOutcomeCleaned
	case errors.Is(delErr, ErrSigningKeyNotFound):
		keys, listErr := authority.ListSigningKeys(ctx)
		if listErr != nil {
			result.Outcome = CleanupOutcomePending
			return result, fmt.Errorf("verify already-deleted signing key %d: %w", targetKeyID, listErr)
		}
		if hasSigningKeyID(keys, targetKeyID) {
			result.Outcome = CleanupOutcomeUncertain
			return result, fmt.Errorf("signing key %d still listed after not-found delete: %w", targetKeyID, ErrSigningKeyWriteUncertain)
		}
		result.Outcome = CleanupOutcomeCleaned
		result.AlreadyDeleted = true
	case errors.Is(delErr, ErrSigningKeyWriteUncertain):
		keys, listErr := authority.ListSigningKeys(ctx)
		if listErr != nil {
			result.Outcome = CleanupOutcomeUncertain
			return result, errors.Join(delErr, listErr)
		}
		if !hasSigningKeyID(keys, targetKeyID) {
			result.Outcome = CleanupOutcomeCleaned
			result.AlreadyDeleted = true
		} else {
			result.Outcome = CleanupOutcomePending
			return result, fmt.Errorf("signing key %d remains present after uncertain delete: %w", targetKeyID, delErr)
		}
	default:
		result.Outcome = CleanupOutcomePending
		return result, delErr
	}

	if strings.TrimSpace(opts.HomeDir) != "" || strings.TrimSpace(opts.KeyPath) != "" {
		localRemoved, localErr := cleanupLocalManagedKey(ctx, opts.HomeDir, opts.KeyPath, opts.GitConfigPath, fingerprint)
		result.LocalRemoved = localRemoved
		if localErr != nil {
			return result, localErr
		}
	}
	return result, nil
}

func detectExistingManualSigning(ctx context.Context, homeDir, explicitGitConfig, keyPath, pubPath string, existingOwnership *ManagedKeyOwnership) (bool, Report, error) {
	signingKey, hasSigningKey, err := getEffectiveGitConfig(ctx, homeDir, explicitGitConfig, "--get", "user.signingkey")
	if err != nil {
		return false, Report{}, fmt.Errorf("read git user.signingkey: %w", err)
	}
	if hasSigningKey && signingKey != "" {
		signingKey = expandHomePath(signingKey, homeDir)
		if (sameManagedPath(signingKey, keyPath) || sameManagedPath(signingKey, pubPath)) && managedPathOwnedByMember(keyPath, pubPath, existingOwnership) {
			return false, Report{}, nil
		}
		enabled, hasEnabled, err := getEffectiveGitConfig(ctx, homeDir, explicitGitConfig, "--bool", "--get", "commit.gpgsign")
		if err != nil {
			return false, Report{}, fmt.Errorf("read git commit.gpgsign: %w", err)
		}
		if !hasEnabled || enabled != "true" {
			return false, Report{}, fmt.Errorf("%w: existing manual user.signingkey is configured without commit.gpgsign=true", ErrSigningKeyNotOwned)
		}
		report, err := probeReportWithConfig(ctx, homeDir, explicitGitConfig, Identity{})
		if err != nil {
			return false, Report{}, fmt.Errorf("%w: existing manual git signing configuration is unavailable: %w", ErrSigningKeyNotOwned, err)
		}
		if report.Signing == "unsigned" {
			return false, Report{}, fmt.Errorf("%w: existing manual git signing configuration is unavailable", ErrSigningKeyNotOwned)
		}
		return true, report, nil
	}
	enabled, hasEnabled, err := getEffectiveGitConfig(ctx, homeDir, explicitGitConfig, "--bool", "--get", "commit.gpgsign")
	if err != nil {
		return false, Report{}, fmt.Errorf("read git commit.gpgsign: %w", err)
	}
	defaultKeyCmd, hasDefaultKeyCmd, err := getEffectiveGitConfig(ctx, homeDir, explicitGitConfig, "--get", "gpg.ssh.defaultKeyCommand")
	if err != nil {
		return false, Report{}, fmt.Errorf("read git gpg.ssh.defaultKeyCommand: %w", err)
	}
	if !hasEnabled || enabled != "true" {
		if hasDefaultKeyCmd && defaultKeyCmd != "" {
			return false, Report{}, fmt.Errorf("%w: existing manual gpg.ssh.defaultKeyCommand is configured without commit.gpgsign=true", ErrSigningKeyNotOwned)
		}
		return false, Report{}, nil
	}
	report, err := probeReportWithConfig(ctx, homeDir, explicitGitConfig, Identity{})
	if err != nil {
		return false, Report{}, fmt.Errorf("%w: existing manual git signing configuration is unavailable: %w", ErrSigningKeyNotOwned, err)
	}
	if report.Signing == "unsigned" {
		return false, Report{}, fmt.Errorf("%w: existing manual git signing configuration is unavailable", ErrSigningKeyNotOwned)
	}
	return true, report, nil
}

func hasOutstandingUncertainCreate(existing *ManagedKeyOwnership) bool {
	if existing == nil || existing.GitHubKeyID > 0 {
		return false
	}
	return (existing.State == "creating" || existing.State == "cleanup_uncertain") && strings.TrimSpace(existing.Fingerprint) != ""
}

func managedPathOwnedByMember(keyPath, pubPath string, existing *ManagedKeyOwnership) bool {
	if existing == nil || existing.State == "cleaned" {
		return false
	}
	if existing.GitHubKeyID <= 0 && existing.State != "creating" && existing.State != "cleanup_uncertain" {
		return false
	}
	if strings.TrimSpace(existing.Fingerprint) == "" {
		return existing.GitHubKeyID > 0
	}
	return localKeyOwnedByMember(keyPath, pubPath, existing)
}

func localKeyOwnedByMember(keyPath, pubPath string, existing *ManagedKeyOwnership) bool {
	if existing == nil || existing.State == "" || existing.State == "cleaned" {
		return false
	}
	wantFP := strings.TrimSpace(existing.Fingerprint)
	if wantFP == "" {
		return false
	}
	privExists := fileExistsAt(keyPath)
	pubExists := fileExistsAt(pubPath)
	if !privExists && !pubExists {
		return false
	}
	if privExists && !privateKeyMatchesFingerprint(keyPath, wantFP) {
		return false
	}
	if pubExists && !publicKeyFileMatchesFingerprint(pubPath, wantFP) {
		return false
	}
	return true
}

func privateKeyMatchesFingerprint(keyPath, wantFP string) bool {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return false
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return false
	}
	return ssh.FingerprintSHA256(signer.PublicKey()) == wantFP
}

func publicKeyFileMatchesFingerprint(pubPath, wantFP string) bool {
	raw, err := os.ReadFile(pubPath)
	if err != nil {
		return false
	}
	fp, ok := publicKeySHA256Fingerprint(string(raw))
	return ok && fp == wantFP
}

func priorOwnershipMatchesKey(existing *ManagedKeyOwnership, host, account, fingerprint string, found GitHubSigningKey) bool {
	if existing == nil || existing.State == "cleaned" {
		return false
	}
	if existingHost := strings.TrimSpace(existing.GitHubHost); existingHost != "" && !strings.EqualFold(existingHost, strings.TrimSpace(host)) {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(existing.GitHubAccount), strings.TrimSpace(account)) {
		return false
	}
	if existing.GitHubKeyID > 0 && existing.GitHubKeyID == found.ID {
		if existingFP := strings.TrimSpace(existing.Fingerprint); existingFP != "" && existingFP != fingerprint {
			return false
		}
		return true
	}
	return (existing.State == "creating" || existing.State == "cleanup_uncertain") && strings.TrimSpace(existing.Fingerprint) != "" && strings.TrimSpace(existing.Fingerprint) == fingerprint
}

func publicKeySHA256Fingerprint(rawPub string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(rawPub))
	if len(fields) < 2 {
		return "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil || len(decoded) == 0 {
		return "", false
	}
	sum := sha256.Sum256(decoded)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), true
}

func findSigningKeyByFingerprint(keys []GitHubSigningKey, fingerprint string) (GitHubSigningKey, bool) {
	want := strings.TrimSpace(fingerprint)
	if want == "" {
		return GitHubSigningKey{}, false
	}
	for _, key := range keys {
		if key.ID <= 0 {
			continue
		}
		if fp, ok := publicKeySHA256Fingerprint(key.Key); ok && fp == want {
			return key, true
		}
	}
	return GitHubSigningKey{}, false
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

func ensureManagedKeyPair(ctx context.Context, keyPath, pubPath, memberName, email string) (bool, error) {
	_, privErr := os.Stat(keyPath)
	_, pubErr := os.Stat(pubPath)
	if privErr == nil && pubErr == nil {
		return false, nil
	}
	if privErr == nil && errors.Is(pubErr, os.ErrNotExist) {
		cmd := exec.CommandContext(ctx, "ssh-keygen")
		cmd.Args = []string{"ssh-keygen", "-y", "-f", keyPath}
		out, err := cmd.Output()
		if err != nil {
			return false, fmt.Errorf("derive managed signing public key: %w", err)
		}
		if err := os.WriteFile(pubPath, out, 0o644); err != nil {
			return false, fmt.Errorf("write managed signing public key: %w", err)
		}
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return false, fmt.Errorf("create ssh directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(keyPath), 0o700); err != nil { // #nosec G302 -- ssh directory needs owner execute bit and stays owner-only.
		return false, fmt.Errorf("restrict ssh directory permissions: %w", err)
	}
	comment := strings.TrimSpace(email)
	if comment == "" {
		comment = "detent-" + strings.TrimSpace(memberName)
	}
	cmd := exec.CommandContext(ctx, "ssh-keygen")
	cmd.Args = []string{"ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", keyPath}
	if out, err := cmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("generate managed ed25519 signing key: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	if err := os.Chmod(keyPath, 0o600); err != nil {
		return true, fmt.Errorf("restrict managed signing private key permissions: %w", err)
	}
	return true, nil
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
	if err := ctx.Err(); err != nil {
		return gitSigningSnapshot{}, err
	}
	snap := gitSigningSnapshot{values: make(map[string]string, len(managedGitConfigKeys))}
	if _, err := os.Stat(gitConfig); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return gitSigningSnapshot{}, fmt.Errorf("stat git config: %w", err)
	}
	for _, key := range managedGitConfigKeys {
		val, found, err := getGitConfig(ctx, gitConfig, key)
		if err != nil {
			return gitSigningSnapshot{}, fmt.Errorf("snapshot git config %s: %w", key, err)
		}
		if found {
			snap.values[key] = val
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

func configureGitSigning(ctx context.Context, homeDir, explicitGitConfig, gitConfig string, user GitHubUser, pubPath string) error {
	if err := os.MkdirAll(filepath.Dir(gitConfig), 0o755); err != nil {
		return fmt.Errorf("prepare git config directory: %w", err)
	}
	existingName, hasName, err := getEffectiveGitConfig(ctx, homeDir, explicitGitConfig, "--get", "user.name")
	if err != nil {
		return fmt.Errorf("read git user.name: %w", err)
	}
	if !hasName || existingName == "" {
		if _, err := runGitConfig(ctx, gitConfig, "user.name", user.Name); err != nil {
			return fmt.Errorf("configure git user.name: %w", err)
		}
	}
	existingEmail, hasEmail, err := getEffectiveGitConfig(ctx, homeDir, explicitGitConfig, "--get", "user.email")
	if err != nil {
		return fmt.Errorf("read git user.email: %w", err)
	}
	if !hasEmail || existingEmail == "" {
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

func verifyManagedSSHCommitSigning(ctx context.Context, homeDir, explicitGitConfig string, user GitHubUser, rawPub string) (_ Report, err error) {
	scratch, err := gitexec.Scratch()
	if err != nil {
		return Report{}, fmt.Errorf("prepare signing verification scratch: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	if err := gitexec.InitScratch(ctx, scratch, "--quiet"); err != nil {
		return Report{}, fmt.Errorf("initialize signing verification repo: %w", err)
	}
	policy, err := probeWithConfig(ctx, scratch, homeDir, explicitGitConfig, Identity{Name: user.Name, Email: user.Email})
	if err != nil {
		return Report{}, fmt.Errorf("probe configured signing policy: %w", err)
	}
	if policy.Report.Signing != "ssh" {
		return Report{}, errors.New("configured SSH commit signing did not verify as ssh")
	}
	expectedEmail := strings.TrimSpace(user.Email)
	if expectedEmail != "" && !strings.EqualFold(strings.TrimSpace(policy.Report.Identity.Email), expectedEmail) {
		return Report{}, fmt.Errorf("%w: configured git user.email does not match authenticated GitHub account", ErrSigningKeyAccountMismatch)
	}
	env := gitGlobalPolicyEnv(homeDir, explicitGitConfig)
	if _, err := policy.Run(ctx, scratch, env, "commit", "--allow-empty", "-m", "Detent signing verification"); err != nil {
		return Report{}, fmt.Errorf("create verified signed commit: %w", err)
	}
	signerEmail := expectedEmail
	if signerEmail == "" {
		signerEmail = strings.TrimSpace(policy.Report.Identity.Email)
	}
	allowedSigners := filepath.Join(scratch, "allowed_signers")
	line := fmt.Sprintf("%s %s\n", signerEmail, strings.TrimSpace(rawPub))
	if err := os.WriteFile(allowedSigners, []byte(line), 0o600); err != nil {
		return Report{}, fmt.Errorf("write allowed_signers: %w", err)
	}
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = []string{"git", "-C", scratch, "-c", "gpg.format=ssh", "-c", "gpg.ssh.allowedSignersFile=" + allowedSigners, "verify-commit", "HEAD"}
	cmd.Env = gitGlobalConfigEnv(homeDir, explicitGitConfig)
	if out, err := cmd.CombinedOutput(); err != nil {
		return Report{}, fmt.Errorf("verify signed commit: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return policy.Report, nil
}

func probeWithConfig(ctx context.Context, source, homeDir, explicitGitConfig string, fallback Identity) (Policy, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Dir = source
	cmd.Args = []string{"git", "-C", source, "config", "--null", "--list"}
	cmd.Env = append(gitGlobalConfigEnv(homeDir, explicitGitConfig), "GIT_CEILING_DIRECTORIES="+source)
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
	p.environment = gitGlobalPolicyEnv(homeDir, explicitGitConfig)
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

func probeReportWithConfig(ctx context.Context, homeDir, explicitGitConfig string, fallback Identity) (_ Report, err error) {
	scratch, err := gitexec.Scratch()
	if err != nil {
		return Report{}, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	policy, err := probeWithConfig(ctx, scratch, homeDir, explicitGitConfig, fallback)
	return policy.Report, err
}

func gitGlobalConfigEnv(homeDir, explicitGitConfig string) []string {
	explicitGitConfig = strings.TrimSpace(explicitGitConfig)
	stripXDG := explicitGitConfig != "" || shouldIsolateXDGConfig(homeDir)
	base := gitexec.IsolatedEnvironment()
	env := make([]string, 0, len(base)+2)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if upper == "GIT_CONFIG_GLOBAL" || upper == "HOME" || (stripXDG && upper == "XDG_CONFIG_HOME") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "HOME="+homeDir)
	if explicitGitConfig != "" {
		env = append(env, "GIT_CONFIG_GLOBAL="+explicitGitConfig)
	}
	return env
}

func gitGlobalPolicyEnv(homeDir, explicitGitConfig string) []string {
	explicitGitConfig = strings.TrimSpace(explicitGitConfig)
	env := []string{
		"HOME=" + homeDir,
		"GIT_CONFIG_NOSYSTEM=1",
	}
	if explicitGitConfig != "" {
		env = append(env, "GIT_CONFIG_GLOBAL="+explicitGitConfig)
	}
	return env
}

func shouldIsolateXDGConfig(homeDir string) bool {
	if strings.TrimSpace(homeDir) == "" {
		return false
	}
	hostHome, err := os.UserHomeDir()
	if err == nil && filepath.Clean(homeDir) == filepath.Clean(hostHome) {
		return false
	}
	xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if xdg == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(homeDir), filepath.Clean(xdg))
	if err != nil {
		return true
	}
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func getEffectiveGitConfig(ctx context.Context, homeDir, explicitGitConfig string, args ...string) (_ string, _ bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	scratch, err := gitexec.Scratch()
	if err != nil {
		return "", false, fmt.Errorf("prepare git config lookup scratch: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	cmd := exec.CommandContext(ctx, "git")
	cmd.Dir = scratch
	cmd.Args = append([]string{"git", "-C", scratch, "config", "--includes"}, args...)
	cmd.Env = append(gitGlobalConfigEnv(homeDir, explicitGitConfig), "GIT_CEILING_DIRECTORIES="+scratch)
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		return strings.TrimSpace(string(out)), true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", false, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1 {
		return "", false, nil
	}
	return "", false, fmt.Errorf("git config %s: %w (%s)", strings.Join(args, " "), runErr, strings.TrimSpace(string(out)))
}

func getGitConfig(ctx context.Context, gitConfig, key string) (string, bool, error) {
	return getGitConfigWithFlags(ctx, gitConfig, "--get", key)
}

func getGitConfigWithFlags(ctx context.Context, gitConfig string, args ...string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if _, err := os.Stat(gitConfig); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	val, err := runGitConfig(ctx, gitConfig, args...)
	if err == nil {
		return strings.TrimSpace(val), true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", false, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "", false, nil
	}
	return "", false, err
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

func cleanupLocalManagedKey(ctx context.Context, homeDir, keyPath, gitConfig, expectedFingerprint string) (bool, error) {
	wantFP := strings.TrimSpace(expectedFingerprint)
	if wantFP == "" {
		return false, nil
	}
	if strings.TrimSpace(keyPath) == "" && strings.TrimSpace(homeDir) != "" {
		keyPath = DefaultManagedKeyPath(homeDir)
	}
	if strings.TrimSpace(keyPath) == "" {
		return false, nil
	}
	pubPath := keyPath + ".pub"
	privOwned := fileExistsAt(keyPath) && privateKeyMatchesFingerprint(keyPath, wantFP)
	pubOwned := fileExistsAt(pubPath) && publicKeyFileMatchesFingerprint(pubPath, wantFP)
	if !privOwned && !pubOwned {
		return false, nil
	}
	removed := false
	if privOwned {
		if err := os.Remove(keyPath); err == nil {
			removed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove managed signing key file: %w", err)
		}
	}
	if pubOwned {
		if err := os.Remove(pubPath); err == nil {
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
			shouldUnset := (privOwned && sameManagedPath(expanded, keyPath)) ||
				(pubOwned && sameManagedPath(expanded, pubPath))
			if shouldUnset {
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

func fileExistsAt(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}
