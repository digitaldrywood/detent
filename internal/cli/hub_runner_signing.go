package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

type runnerSigningDeps struct {
	homeDir         func() (string, error)
	hostname        func() (string, error)
	authorityFor    func(host string) signing.SigningKeyAuthority
	refreshAuth     func(ctx context.Context, host string, stdin io.Reader, stdout, stderr io.Writer) error
	lookupOwnership func(ctx context.Context, homeDir, identityPath, configPath string) (*signing.ManagedKeyOwnership, error)
	reportToHub     func(ctx context.Context, homeDir, identityPath, configPath, version string, ownership *runnerauth.SigningKeyOwnership, report signing.Report) error
}

func defaultRunnerSigningDeps() runnerSigningDeps {
	return runnerSigningDeps{
		homeDir:  os.UserHomeDir,
		hostname: os.Hostname,
		authorityFor: func(host string) signing.SigningKeyAuthority {
			return signing.NewGitHubAuthority(signing.GitHubAuthorityOptions{
				Host: host,
				Token: func(ctx context.Context) (string, error) {
					cmd := exec.CommandContext(ctx, "gh")
					cmd.Args = []string{"gh", "auth", "token", "--hostname", host}
					out, err := cmd.Output()
					if err != nil {
						return "", fmt.Errorf("gh auth token: %w", err)
					}
					return strings.TrimSpace(string(out)), nil
				},
			})
		},
		refreshAuth: func(ctx context.Context, host string, stdin io.Reader, stdout, stderr io.Writer) error {
			cmd := exec.CommandContext(ctx, "gh")
			cmd.Args = []string{"gh", "auth", "refresh", "--hostname", host, "--scopes", "read:ssh_signing_key,write:ssh_signing_key"}
			cmd.Stdin = stdin
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			return cmd.Run()
		},
		lookupOwnership: lookupRunnerSigningOwnershipFromHub,
		reportToHub:     reportRunnerSigningToHub,
	}
}

func newHubRunnerSetupSigningCommand(version string, resolveIdentity func() (string, error), deps runnerSigningDeps) *cobra.Command {
	var host, memberName, configPath, keyPath, gitConfigPath string
	var nonInteractive bool
	cmd := &cobra.Command{
		Use:   "setup-signing",
		Short: "Generate a per-runner SSH signing key, register its public key on GitHub, and verify signing",
		Args:  NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := deps.homeDir()
			if err != nil {
				return fmt.Errorf("resolve home directory: %w", err)
			}
			if strings.TrimSpace(memberName) == "" {
				if name, hostErr := deps.hostname(); hostErr == nil {
					memberName = strings.TrimSpace(name)
				}
			}
			if strings.TrimSpace(host) == "" {
				host = signing.DefaultGitHubHost
			}
			authority := deps.authorityFor(host)
			var identityPath string
			if identityFlag := cmd.Flags().Lookup("identity-file"); identityFlag != nil {
				if identityFlag.Changed {
					identityPath = strings.TrimSpace(identityFlag.Value.String())
				}
			} else if resolveIdentity != nil {
				if resolved, identityErr := resolveIdentity(); identityErr == nil {
					identityPath = strings.TrimSpace(resolved)
				}
			}

			var existingOwnership *signing.ManagedKeyOwnership
			if deps.lookupOwnership != nil {
				if lookedUp, lookupErr := deps.lookupOwnership(cmd.Context(), home, identityPath, configPath); lookupErr == nil {
					existingOwnership = lookedUp
				} else if !errors.Is(lookupErr, errRunnerSigningOwnershipNotRecorded) {
					slog.Warn("lookup existing signing key ownership from hub", slog.Any("error", lookupErr))
				}
			}

			runSetup := func() (signing.SetupManagedResult, error) {
				return signing.SetupManagedSigning(cmd.Context(), signing.SetupManagedOptions{
					MemberName:        memberName,
					HomeDir:           home,
					KeyPath:           keyPath,
					GitConfigPath:     gitConfigPath,
					Authority:         authority,
					ExistingOwnership: existingOwnership,
					RecordOwnership: func(ctx context.Context, owned signing.ManagedKeyOwnership) error {
						if deps.reportToHub == nil {
							return nil
						}
						state := owned.State
						if state == "" {
							state = "active"
						}
						return deps.reportToHub(ctx, home, identityPath, configPath, version, &runnerauth.SigningKeyOwnership{
							GitHubHost:    owned.GitHubHost,
							GitHubAccount: owned.GitHubAccount,
							GitHubKeyID:   owned.GitHubKeyID,
							Fingerprint:   owned.Fingerprint,
							State:         state,
							CleanupError:  owned.CleanupError,
						}, signing.Report{Signing: "ssh"})
					},
				})
			}

			res, err := runSetup()
			if errors.Is(err, signing.ErrInsufficientSigningPermissions) && !nonInteractive && deps.refreshAuth != nil {
				if refreshErr := deps.refreshAuth(cmd.Context(), host, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()); refreshErr != nil {
					return fmt.Errorf("authorize GitHub signing-key scopes: %w", refreshErr)
				}
				res, err = runSetup()
			}
			if err != nil {
				return err
			}

			if deps.reportToHub != nil && res.Report.Signing != "" {
				var owned *runnerauth.SigningKeyOwnership
				if !res.ReusedManual && res.Ownership.GitHubKeyID > 0 {
					owned = &runnerauth.SigningKeyOwnership{
						GitHubHost:    res.Ownership.GitHubHost,
						GitHubAccount: res.Ownership.GitHubAccount,
						GitHubKeyID:   res.Ownership.GitHubKeyID,
						Fingerprint:   res.Ownership.Fingerprint,
						State:         "active",
					}
				}
				if reportErr := deps.reportToHub(cmd.Context(), home, identityPath, configPath, version, owned, res.Report); reportErr != nil {
					slog.Warn("report signing status to hub", slog.Any("error", reportErr))
				}
			}

			output, err := OutputForCommand(cmd)
			if err != nil {
				return err
			}
			return output.Write(func(w io.Writer) error {
				if res.ReusedManual {
					_, err := fmt.Fprintf(w, "Preserved existing manual %s commit signing (%s <%s>).\n", res.Report.Signing, res.Report.Identity.Name, res.Report.Identity.Email)
					return err
				}
				action := "Configured"
				if res.ReusedKey {
					action = "Verified existing"
				}
				_, err := fmt.Fprintf(w, "%s per-runner SSH commit signing for %s on %s (key ID %d, %s).\n", action, res.Ownership.GitHubAccount, res.Ownership.GitHubHost, res.Ownership.GitHubKeyID, res.Ownership.Fingerprint)
				return err
			}, res)
		},
	}
	cmd.Flags().StringVar(&host, "hostname", signing.DefaultGitHubHost, "GitHub hostname")
	cmd.Flags().StringVar(&memberName, "name", "", "runner or Sprite member name for the GitHub signing key title")
	cmd.Flags().StringVar(&configPath, "config", "", "runner global configuration path")
	cmd.Flags().StringVar(&keyPath, "key-path", "", "managed Ed25519 private key path (default: ~/.ssh/detent_signing_ed25519)")
	cmd.Flags().StringVar(&gitConfigPath, "git-config", "", "target global git config file (default: ~/.gitconfig)")
	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, "do not invoke interactive gh auth refresh when signing-key scopes are missing")
	return cmd
}

func newHubRunnerCleanupSigningCommand(deps runnerSigningDeps) *cobra.Command {
	var host, account, fingerprint, state, keyPath, gitConfigPath string
	var keyID int64
	cmd := &cobra.Command{
		Use:   "cleanup-signing",
		Short: "Remove the exact Detent-owned GitHub SSH signing key and local managed key files",
		Args:  NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := deps.homeDir()
			if err != nil {
				return fmt.Errorf("resolve home directory: %w", err)
			}
			if strings.TrimSpace(host) == "" {
				host = signing.DefaultGitHubHost
			}
			if keyID <= 0 && strings.TrimSpace(fingerprint) == "" {
				return errors.New("cleanup-signing requires --key-id or --fingerprint to identify a Detent-owned signing key")
			}
			cleanupState := strings.TrimSpace(state)
			if cleanupState == "" && keyID <= 0 && strings.TrimSpace(fingerprint) != "" {
				cleanupState = "cleanup_uncertain"
			}
			res, err := signing.CleanupManagedSigning(cmd.Context(), signing.CleanupManagedOptions{
				HomeDir:       home,
				KeyPath:       keyPath,
				GitConfigPath: gitConfigPath,
				Ownership: signing.ManagedKeyOwnership{
					GitHubHost:    host,
					GitHubAccount: strings.TrimSpace(account),
					GitHubKeyID:   keyID,
					Fingerprint:   strings.TrimSpace(fingerprint),
					State:         cleanupState,
				},
				Authority: deps.authorityFor(host),
			})
			if err != nil {
				return err
			}
			output, err := OutputForCommand(cmd)
			if err != nil {
				return err
			}
			return output.Write(func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "Signing key cleanup outcome: %s (key ID %d).\n", res.Outcome, keyID)
				return err
			}, res)
		},
	}
	cmd.Flags().StringVar(&host, "hostname", signing.DefaultGitHubHost, "GitHub hostname")
	cmd.Flags().StringVar(&account, "account", "", "expected GitHub account login owning the signing key")
	cmd.Flags().Int64Var(&keyID, "key-id", 0, "exact numeric GitHub SSH signing key ID to delete")
	cmd.Flags().StringVar(&fingerprint, "fingerprint", "", "expected public key SHA256 fingerprint")
	cmd.Flags().StringVar(&state, "state", "", "recorded signing key ownership state")
	cmd.Flags().StringVar(&keyPath, "key-path", "", "managed Ed25519 private key path (default: ~/.ssh/detent_signing_ed25519)")
	cmd.Flags().StringVar(&gitConfigPath, "git-config", "", "target global git config file (default: ~/.gitconfig)")
	return cmd
}

func resolveRunnerHubClient(homeDir, identityPath, configPath string) (*hubclient.Client, globalconfig.Config, runnerauth.File, error) {
	if strings.TrimSpace(homeDir) == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			homeDir = resolved
		}
	}
	if strings.TrimSpace(configPath) == "" && strings.TrimSpace(homeDir) != "" {
		candidate := filepath.Join(homeDir, ".config", "detent-runner", "global.yaml")
		if _, statErr := os.Stat(candidate); statErr == nil {
			configPath = candidate
		}
	}
	var cfg globalconfig.Config
	if strings.TrimSpace(configPath) != "" {
		loaded, err := globalconfig.Read(configPath)
		if err == nil {
			cfg = loaded
		}
	}
	if strings.TrimSpace(identityPath) == "" {
		if cfg.Client.IdentityFile != "" && fileExists(cfg.Client.IdentityFile) {
			identityPath = cfg.Client.IdentityFile
		} else if strings.TrimSpace(homeDir) != "" {
			for _, candidate := range []string{
				filepath.Join(homeDir, ".config", "detent-runner", "identity.json"),
				filepath.Join(homeDir, ".config", "detent", "runner", "identity.json"),
			} {
				if fileExists(candidate) {
					identityPath = candidate
					break
				}
			}
		}
		if strings.TrimSpace(identityPath) == "" {
			if hostHome, homeErr := os.UserHomeDir(); homeErr == nil && filepath.Clean(homeDir) == filepath.Clean(hostHome) {
				if root, dirErr := os.UserConfigDir(); dirErr == nil {
					candidate := filepath.Join(root, "detent", "runner", "identity.json")
					if fileExists(candidate) {
						identityPath = candidate
					}
				}
			}
		}
	}
	if strings.TrimSpace(identityPath) == "" || !fileExists(identityPath) {
		return nil, cfg, runnerauth.File{}, errors.New("runner identity file not found; enroll this runner before configuring managed signing")
	}
	file, err := runnerauth.Load(identityPath)
	if err != nil {
		return nil, cfg, runnerauth.File{}, fmt.Errorf("load runner identity: %w", err)
	}
	hubURL := strings.TrimSpace(cfg.Client.URL)
	if hubURL == "" {
		hubURL = strings.TrimSpace(file.HubURL)
	}
	if hubURL == "" {
		return nil, cfg, file, errors.New("runner Hub URL is not configured; cannot communicate signing key ownership")
	}
	client, err := hubclient.New(hubclient.Config{URL: hubURL, IdentityFile: identityPath})
	if err != nil {
		return nil, cfg, file, fmt.Errorf("create hub client: %w", err)
	}
	return client, cfg, file, nil
}

var errRunnerSigningOwnershipNotRecorded = errors.New("runner signing key ownership not recorded")

func lookupRunnerSigningOwnershipFromHub(ctx context.Context, homeDir, identityPath, configPath string) (*signing.ManagedKeyOwnership, error) {
	client, _, _, err := resolveRunnerHubClient(homeDir, identityPath, configPath)
	if err != nil {
		return nil, err
	}
	identity, err := client.RunnerIdentity(ctx)
	if err != nil {
		return nil, fmt.Errorf("read runner identity from hub: %w", err)
	}
	if identity.SigningKey == nil {
		return nil, errRunnerSigningOwnershipNotRecorded
	}
	return &signing.ManagedKeyOwnership{
		GitHubHost:    identity.SigningKey.GitHubHost,
		GitHubAccount: identity.SigningKey.GitHubAccount,
		GitHubKeyID:   identity.SigningKey.GitHubKeyID,
		Fingerprint:   identity.SigningKey.Fingerprint,
		State:         identity.SigningKey.State,
		CleanupError:  identity.SigningKey.CleanupError,
	}, nil
}

func resolveRunnerHeartbeatProjectID(ctx context.Context, client *hubclient.Client, cfg globalconfig.Config, file runnerauth.File) (tracker.ProjectID, error) {
	for _, id := range file.Identity.ProjectIDs {
		if strings.HasPrefix(string(id), "prj_") {
			return id, nil
		}
	}
	if len(cfg.Client.NativeProjects) > 0 {
		names := make([]string, 0, len(cfg.Client.NativeProjects))
		for name := range cfg.Client.NativeProjects {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if id := tracker.ProjectID(strings.TrimSpace(cfg.Client.NativeProjects[name])); strings.HasPrefix(string(id), "prj_") {
				return id, nil
			}
		}
	}
	scope := strings.TrimSpace(file.Identity.Scope)
	if client != nil {
		if refreshed, err := client.RunnerIdentity(ctx); err == nil {
			for _, id := range refreshed.ProjectIDs {
				if strings.HasPrefix(string(id), "prj_") {
					return id, nil
				}
			}
			if strings.TrimSpace(refreshed.Scope) != "" {
				scope = strings.TrimSpace(refreshed.Scope)
			}
		}
	}
	if scope == "organization" {
		return tracker.ProjectID("prj_runner"), nil
	}
	return "", errors.New("runner has no authorized project or organization scope for Hub heartbeat")
}

func reportRunnerSigningToHub(ctx context.Context, homeDir, identityPath, configPath, version string, ownership *runnerauth.SigningKeyOwnership, report signing.Report) error {
	client, cfg, file, err := resolveRunnerHubClient(homeDir, identityPath, configPath)
	if err != nil {
		return err
	}
	projectID, err := resolveRunnerHeartbeatProjectID(ctx, client, cfg, file)
	if err != nil {
		return err
	}
	capacity := cfg.Client.Capacity
	if capacity <= 0 {
		capacity = 1
	}
	machine := hubclient.Machine{
		ID:          file.Identity.MachineID,
		DisplayName: firstNonBlankString(cfg.Client.DisplayName, string(file.Identity.MachineID)),
		Capacity:    capacity,
		Version:     firstNonBlankString(version, "dev"),
		SigningKey:  ownership,
		Problems:    report.Problems(),
	}
	native, err := client.Native(file.Identity.OrganizationID, projectID)
	if err != nil {
		return fmt.Errorf("create native hub client: %w", err)
	}
	return native.HeartbeatMachine(ctx, machine)
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}
