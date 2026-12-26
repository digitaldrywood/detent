package runnersigning

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

type Deps struct {
	HomeDir         func() (string, error)
	Hostname        func() (string, error)
	AuthorityFor    func(host string) signing.SigningKeyAuthority
	RefreshAuth     func(ctx context.Context, host string, stdin io.Reader, stdout, stderr io.Writer) error
	LookupOwnership func(ctx context.Context, homeDir, identityPath, configPath string) (*signing.ManagedKeyOwnership, error)
	ReportToHub     func(ctx context.Context, homeDir, identityPath, configPath string, ownership runnerauth.SigningKeyOwnership) error
	Args            cobra.PositionalArgs
	WriteOutput     func(cmd *cobra.Command, text func(io.Writer) error, value any) error
}

func DefaultDeps(args cobra.PositionalArgs, writeOutput func(cmd *cobra.Command, text func(io.Writer) error, value any) error) Deps {
	return Deps{
		HomeDir:  os.UserHomeDir,
		Hostname: os.Hostname,
		AuthorityFor: func(host string) signing.SigningKeyAuthority {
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
		RefreshAuth: func(ctx context.Context, host string, stdin io.Reader, stdout, stderr io.Writer) error {
			cmd := exec.CommandContext(ctx, "gh")
			cmd.Args = []string{"gh", "auth", "refresh", "--hostname", host, "--scopes", "admin:ssh_signing_key"}
			cmd.Stdin = stdin
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			return cmd.Run()
		},
		LookupOwnership: lookupRunnerSigningOwnershipFromHub,
		ReportToHub:     reportRunnerSigningToHub,
		Args:            args,
		WriteOutput:     writeOutput,
	}
}

func writeOutput(cmd *cobra.Command, deps Deps, text func(io.Writer) error, value any) error {
	if deps.WriteOutput != nil {
		return deps.WriteOutput(cmd, text, value)
	}
	return text(cmd.OutOrStdout())
}

func NewSetupCommand(resolveIdentity func() (string, error), deps Deps) *cobra.Command {
	var host, memberName, configPath, keyPath, gitConfigPath string
	var nonInteractive bool
	args := deps.Args
	if args == nil {
		args = cobra.NoArgs
	}
	cmd := &cobra.Command{
		Use:     "setup-signing",
		Short:   "Generate a per-runner SSH signing key, register its public key on GitHub, and verify signing",
		Example: "detent hub runner setup-signing --name sprite-example",
		Args:    args,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := deps.HomeDir()
			if err != nil {
				return fmt.Errorf("resolve home directory: %w", err)
			}
			if strings.TrimSpace(memberName) == "" {
				if name, hostErr := deps.Hostname(); hostErr == nil {
					memberName = strings.TrimSpace(name)
				}
			}
			if strings.TrimSpace(host) == "" {
				host = signing.DefaultGitHubHost
			}
			authority := deps.AuthorityFor(host)
			identityPath := resolveCommandIdentityPath(cmd, resolveIdentity)

			var existingOwnership *signing.ManagedKeyOwnership
			if deps.LookupOwnership != nil {
				lookedUp, lookupErr := deps.LookupOwnership(cmd.Context(), home, identityPath, configPath)
				if lookupErr != nil && !errors.Is(lookupErr, errRunnerSigningOwnershipNotRecorded) {
					return fmt.Errorf("lookup existing signing key ownership from hub: %w", lookupErr)
				}
				existingOwnership = lookedUp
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
						if deps.ReportToHub == nil {
							return nil
						}
						state := owned.State
						if state == "" {
							state = "active"
						}
						return deps.ReportToHub(ctx, home, identityPath, configPath, runnerauth.SigningKeyOwnership{
							GitHubHost:    owned.GitHubHost,
							GitHubAccount: owned.GitHubAccount,
							GitHubKeyID:   owned.GitHubKeyID,
							Fingerprint:   owned.Fingerprint,
							State:         state,
							CleanupError:  owned.CleanupError,
						})
					},
				})
			}

			res, err := runSetup()
			if errors.Is(err, signing.ErrInsufficientSigningPermissions) && !nonInteractive && deps.RefreshAuth != nil {
				if refreshErr := deps.RefreshAuth(cmd.Context(), host, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()); refreshErr != nil {
					return fmt.Errorf("authorize GitHub signing-key scopes: %w", refreshErr)
				}
				res, err = runSetup()
			}
			if err != nil {
				return err
			}

			return writeOutput(cmd, deps, func(w io.Writer) error {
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

func resolveCommandIdentityPath(cmd *cobra.Command, resolveIdentity func() (string, error)) string {
	if identityFlag := cmd.Flags().Lookup("identity-file"); identityFlag != nil {
		if identityFlag.Changed {
			return strings.TrimSpace(identityFlag.Value.String())
		}
		return ""
	}
	if resolveIdentity != nil {
		if resolved, err := resolveIdentity(); err == nil {
			return strings.TrimSpace(resolved)
		}
	}
	return ""
}

func NewCleanupCommand(resolveIdentity func() (string, error), deps Deps) *cobra.Command {
	var host, account, fingerprint, state, configPath, keyPath, gitConfigPath string
	var keyID int64
	args := deps.Args
	if args == nil {
		args = cobra.NoArgs
	}
	cmd := &cobra.Command{
		Use:     "cleanup-signing",
		Short:   "Remove the exact Detent-owned GitHub SSH signing key and local managed key files",
		Example: "detent hub runner cleanup-signing",
		Args:    args,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := deps.HomeDir()
			if err != nil {
				return fmt.Errorf("resolve home directory: %w", err)
			}
			if deps.LookupOwnership == nil {
				return errors.New("cleanup-signing requires Hub retirement ownership verification")
			}
			identityPath := resolveCommandIdentityPath(cmd, resolveIdentity)
			hubOwned, err := deps.LookupOwnership(cmd.Context(), home, identityPath, configPath)
			if err != nil {
				if errors.Is(err, errRunnerSigningOwnershipNotRecorded) {
					return errors.New("cleanup-signing refused: Hub has no recorded Detent-owned signing key for this runner")
				}
				return fmt.Errorf("verify Hub signing key retirement ownership: %w", err)
			}
			if hubOwned == nil {
				return errors.New("cleanup-signing refused: Hub has no recorded Detent-owned signing key for this runner")
			}
			if !hubOwned.CleanupAuthorized {
				return errors.New("cleanup-signing refused: Hub has not authorized retirement cleanup for this runner (member must be retiring and drained of active work)")
			}
			targetHost := strings.TrimSpace(hubOwned.GitHubHost)
			if targetHost == "" {
				targetHost = signing.DefaultGitHubHost
			}
			targetAccount := strings.TrimSpace(hubOwned.GitHubAccount)
			targetFP := strings.TrimSpace(hubOwned.Fingerprint)
			targetState := strings.TrimSpace(hubOwned.State)
			if targetAccount == "" || (hubOwned.GitHubKeyID <= 0 && targetFP == "") {
				return errors.New("cleanup-signing refused: Hub signing key ownership record is incomplete")
			}
			if flag := cmd.Flags().Lookup("hostname"); flag != nil && flag.Changed {
				reqHost := strings.TrimSpace(host)
				if reqHost == "" {
					reqHost = signing.DefaultGitHubHost
				}
				if !strings.EqualFold(reqHost, targetHost) {
					return fmt.Errorf("cleanup-signing refused: requested hostname %q does not match Hub-authorized target %q", reqHost, targetHost)
				}
			}
			if reqAccount := strings.TrimSpace(account); reqAccount != "" && !strings.EqualFold(reqAccount, targetAccount) {
				return fmt.Errorf("cleanup-signing refused: requested account %q does not match Hub-authorized target %q", reqAccount, targetAccount)
			}
			if flag := cmd.Flags().Lookup("key-id"); flag != nil && flag.Changed {
				if keyID != hubOwned.GitHubKeyID {
					return fmt.Errorf("cleanup-signing refused: requested key ID %d does not match Hub-authorized target %d", keyID, hubOwned.GitHubKeyID)
				}
			}
			if reqFP := strings.TrimSpace(fingerprint); reqFP != "" && targetFP != "" && reqFP != targetFP {
				return errors.New("cleanup-signing refused: requested fingerprint does not match Hub-authorized target")
			}
			if reqState := strings.TrimSpace(state); reqState != "" && targetState != "" && reqState != targetState {
				return fmt.Errorf("cleanup-signing refused: requested state %q does not match Hub-authorized target %q", reqState, targetState)
			}
			target := signing.ManagedKeyOwnership{
				GitHubHost:        targetHost,
				GitHubAccount:     targetAccount,
				GitHubKeyID:       hubOwned.GitHubKeyID,
				Fingerprint:       targetFP,
				State:             targetState,
				CleanupError:      hubOwned.CleanupError,
				CleanupAuthorized: true,
			}
			res, err := signing.CleanupManagedSigning(cmd.Context(), signing.CleanupManagedOptions{
				HomeDir:       home,
				KeyPath:       keyPath,
				GitConfigPath: gitConfigPath,
				Ownership:     target,
				Authority:     deps.AuthorityFor(targetHost),
				RecordOwnership: func(ctx context.Context, owned signing.ManagedKeyOwnership) error {
					if deps.ReportToHub == nil {
						return nil
					}
					return deps.ReportToHub(ctx, home, identityPath, configPath, runnerauth.SigningKeyOwnership{
						GitHubHost:    owned.GitHubHost,
						GitHubAccount: owned.GitHubAccount,
						GitHubKeyID:   owned.GitHubKeyID,
						Fingerprint:   owned.Fingerprint,
						State:         owned.State,
						CleanupError:  owned.CleanupError,
					})
				},
			})
			if err != nil {
				return err
			}
			return writeOutput(cmd, deps, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "Signing key cleanup outcome: %s (key ID %d).\n", res.Outcome, target.GitHubKeyID)
				return err
			}, res)
		},
	}
	cmd.Flags().StringVar(&host, "hostname", signing.DefaultGitHubHost, "GitHub hostname")
	cmd.Flags().StringVar(&account, "account", "", "expected GitHub account login owning the signing key")
	cmd.Flags().Int64Var(&keyID, "key-id", 0, "exact numeric GitHub SSH signing key ID to delete")
	cmd.Flags().StringVar(&fingerprint, "fingerprint", "", "expected public key SHA256 fingerprint")
	cmd.Flags().StringVar(&state, "state", "", "recorded signing key ownership state")
	cmd.Flags().StringVar(&configPath, "config", "", "runner global configuration path")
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
		GitHubHost:        identity.SigningKey.GitHubHost,
		GitHubAccount:     identity.SigningKey.GitHubAccount,
		GitHubKeyID:       identity.SigningKey.GitHubKeyID,
		Fingerprint:       identity.SigningKey.Fingerprint,
		State:             identity.SigningKey.State,
		CleanupError:      identity.SigningKey.CleanupError,
		CleanupAuthorized: identity.SigningKey.CleanupAuthorized,
	}, nil
}

func reportRunnerSigningToHub(ctx context.Context, homeDir, identityPath, configPath string, ownership runnerauth.SigningKeyOwnership) error {
	client, _, _, err := resolveRunnerHubClient(homeDir, identityPath, configPath)
	if err != nil {
		return err
	}
	identity, err := client.UpdateRunnerSigningKey(ctx, ownership)
	if err != nil {
		return err
	}
	if ownership.State != "cleaned" && identity.SigningKey == nil {
		return errors.New("hub did not confirm durable signing key ownership")
	}
	return nil
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}
