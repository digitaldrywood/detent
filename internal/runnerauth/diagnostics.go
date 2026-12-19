package runnerauth

import (
	"errors"
	"slices"
	"strings"
	"time"
)

type BackendSignIn struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Home   string `json:"home,omitempty"`
}

type SigningKeyOwnership struct {
	GitHubHost        string `json:"github_host"`
	GitHubAccount     string `json:"github_account"`
	GitHubKeyID       int64  `json:"github_key_id"`
	Fingerprint       string `json:"fingerprint"`
	State             string `json:"state"`
	CleanupError      string `json:"cleanup_error,omitempty"`
	CleanupAuthorized bool   `json:"cleanup_authorized,omitempty"`
}

func ValidateGitHubHost(raw string) error {
	host := strings.TrimSpace(raw)
	if host == "" || len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return errors.New("signing key GitHub host is invalid")
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("signing key GitHub host is invalid")
		}
		for i := range len(label) {
			c := label[i]
			isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if isAlphaNum {
				continue
			}
			if c == '-' && i > 0 && i < len(label)-1 {
				continue
			}
			return errors.New("signing key GitHub host is invalid")
		}
	}
	return nil
}

func (k SigningKeyOwnership) Validate() error {
	account := strings.TrimSpace(k.GitHubAccount)
	fp := strings.TrimSpace(k.Fingerprint)
	if err := ValidateGitHubHost(k.GitHubHost); err != nil {
		return err
	}
	if account == "" || len(account) > 200 || strings.ContainsAny(account, " \t\r\n\x00") {
		return errors.New("signing key GitHub account is invalid")
	}
	if k.GitHubKeyID < 0 {
		return errors.New("signing key GitHub ID must be non-negative")
	}
	if fp == "" || len(fp) > 200 || !strings.HasPrefix(fp, "SHA256:") || strings.ContainsAny(fp, " \t\r\n\x00") || strings.Contains(strings.ToUpper(fp), "PRIVATE KEY") {
		return errors.New("signing key fingerprint is invalid")
	}
	switch k.State {
	case "active":
		if k.GitHubKeyID <= 0 {
			return errors.New("signing key GitHub ID must be positive")
		}
	case "creating", "cleanup_pending", "cleanup_uncertain", "cleaned":
	default:
		return errors.New("signing key state is invalid")
	}
	if len(k.CleanupError) > 500 || strings.ContainsAny(k.CleanupError, "\r\n\x00") || strings.Contains(strings.ToUpper(k.CleanupError), "PRIVATE KEY") {
		return errors.New("signing key cleanup error is invalid")
	}
	return nil
}

const (
	BackendSignedIn       = "signed_in"
	BackendSignInFailed   = "failed"
	BackendSignInUnknown  = "unknown"
	MaxBackendSignIns     = 64
	MaxBackendIDBytes     = 256
	MaxBackendHomeBytes   = 1024
	RunnerLoginMinVersion = "0.225.0"
)

const (
	defaultProviderSignInHint              = "Sign in on this runner, then wait for its next heartbeat."
	legacyAntigravityDefaultHomeSignInHint = "Run agy once and sign in (with AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 HOME=<options.home> agy if options.home is configured)."
)

func RunnerLoginCommand(backendID string) string {
	backendID = strings.TrimSpace(backendID)
	if backendID == "" {
		return ""
	}
	return "detent hub runner login " + shellQuoteArg(backendID)
}

func ProviderSignInFix(backendID, kind, home string, supportsRunnerLogin bool) (string, string) {
	if supportsRunnerLogin {
		target := strings.TrimSpace(backendID)
		switch kind {
		case "codex":
			if target == "" {
				target = "codex"
			}
			return RunnerLoginCommand(target), defaultProviderSignInHint
		case "claude_code":
			if target == "" {
				target = "claude"
			}
			return RunnerLoginCommand(target), defaultProviderSignInHint
		case "antigravity":
			if target == "" {
				target = "antigravity"
			}
			return RunnerLoginCommand(target), defaultProviderSignInHint
		default:
			return "", ""
		}
	}
	switch kind {
	case "codex":
		return "codex login --device-auth", defaultProviderSignInHint
	case "claude_code":
		return "claude auth login", defaultProviderSignInHint
	case "antigravity":
		hint := defaultProviderSignInHint
		if strings.TrimSpace(home) == "" {
			hint = legacyAntigravityDefaultHomeSignInHint
		}
		return AntigravityLoginCommand(home), hint
	default:
		return "", ""
	}
}

func AntigravityLoginCommand(home string) string {
	home = strings.TrimSpace(home)
	if home == "" {
		return "agy"
	}
	return "HOME=" + shellQuoteArg(home) + " agy"
}

func shellQuoteArg(value string) string {
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._/:@%+=-", r) {
			continue
		}
		return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
	}
	return value
}

// LocalChecks contains only observed outcomes, never command output or credentials.
// The Hub stamps ObservedAt when an authenticated runner reports these for a project.
type LocalChecks struct {
	CommitName           string          `json:"commit_name,omitempty"`
	CommitEmail          string          `json:"commit_email,omitempty"`
	CommitSigning        string          `json:"commit_signing,omitempty"`
	CheckoutMessage      string          `json:"checkout_message,omitempty"`
	CheckoutFix          string          `json:"checkout_fix,omitempty"`
	RunnerSetupDeclared  *bool           `json:"runner_setup_declared,omitempty"`
	Setup                string          `json:"setup,omitempty"`
	Checkout             string          `json:"checkout"`
	ConfigurationMessage string          `json:"configuration_message,omitempty"`
	ConfigurationFix     string          `json:"configuration_fix,omitempty"`
	Configuration        string          `json:"configuration,omitempty"`
	CheckoutAt           time.Time       `json:"checkout_at,omitzero"`
	ConfigurationAt      time.Time       `json:"configuration_at,omitzero"`
	DoctorAt             time.Time       `json:"doctor_at,omitzero"`
	ProviderAt           time.Time       `json:"provider_at,omitzero"`
	Doctor               string          `json:"doctor"`
	Provider             string          `json:"provider"`
	ProviderKinds        []string        `json:"provider_kinds,omitempty"`
	BackendSignIn        []BackendSignIn `json:"backend_sign_in,omitempty"`
	ObservedAt           time.Time       `json:"observed_at"`
}

func (c LocalChecks) Validate() error {
	if len(c.CommitName)+len(c.CommitEmail) > 500 || strings.ContainsAny(c.CommitName+c.CommitEmail, "\r\n\x00<>") {
		return errors.New("commit identity must be bounded to one line")
	}
	if c.CommitSigning != "" && c.CommitSigning != "unsigned" && c.CommitSigning != "openpgp" && c.CommitSigning != "ssh" && c.CommitSigning != "x509" {
		return errors.New("commit signing mode is invalid")
	}
	if len(c.CheckoutMessage) > 1000 || len(c.CheckoutFix) > 1000 || strings.ContainsAny(c.CheckoutMessage+c.CheckoutFix, "\r\n\x00") {
		return errors.New("checkout guidance must be bounded to one line")
	}
	if len(c.ConfigurationMessage) > 8000 || len(c.ConfigurationFix) > 1000 || strings.ContainsAny(c.ConfigurationMessage+c.ConfigurationFix, "\r\n\x00") {
		return errors.New("configuration guidance must be bounded to one line")
	}
	if c.Setup != "" && !slices.Contains([]string{"passed", "failed", "pending"}, c.Setup) {
		return errors.New("local setup check status is invalid")
	}
	if c.Configuration != "" && !slices.Contains([]string{"passed", "missing", "failed", "pending", "running"}, c.Configuration) {
		return errors.New("local configuration check status is invalid")
	}
	for _, state := range []string{c.Checkout, c.Doctor, c.Provider} {
		if !slices.Contains([]string{"passed", "failed", "pending", "warning", "running"}, state) {
			return errors.New("local check status is invalid")
		}
	}
	for i, kind := range c.ProviderKinds {
		if !slices.Contains([]string{"codex", "claude_code", "claude-code", "pi_agent", "opencode", "antigravity"}, kind) || slices.Contains(c.ProviderKinds[:i], kind) {
			return errors.New("local check provider is invalid")
		}
	}
	if len(c.BackendSignIn) > MaxBackendSignIns {
		return errors.New("backend sign-in report exceeds its item limit")
	}
	seen := make(map[string]bool, len(c.BackendSignIn))
	for _, result := range c.BackendSignIn {
		if len(result.ID) > MaxBackendIDBytes || strings.TrimSpace(result.ID) == "" || strings.ContainsRune(result.ID, 0) || seen[result.ID] {
			return errors.New("invalid or duplicate sign-in backend identifier")
		}
		switch result.Kind {
		case "pi_agent", "opencode":
			if result.Status != BackendSignInUnknown {
				return errors.New("backend has no sign-in probe")
			}
		case "codex", "claude_code", "antigravity":
			if !slices.Contains([]string{BackendSignedIn, BackendSignInFailed, BackendSignInUnknown}, result.Status) {
				return errors.New("invalid backend sign-in status")
			}
		default:
			return errors.New("invalid sign-in backend kind")
		}
		if len(result.Home) > MaxBackendHomeBytes || strings.ContainsAny(result.Home, "\r\n\x00") || (result.Home != "" && result.Kind != "antigravity") {
			return errors.New("invalid sign-in backend home")
		}
		seen[result.ID] = true
	}
	return nil
}

func (c LocalChecks) BackendSignedOut(id string) bool {
	return slices.ContainsFunc(c.BackendSignIn, func(result BackendSignIn) bool {
		return result.ID == id && result.Status == BackendSignInFailed
	})
}

func (c LocalChecks) HasSignedOutBackend() bool {
	return slices.ContainsFunc(c.BackendSignIn, func(result BackendSignIn) bool {
		return result.Status == BackendSignInFailed
	})
}

func (c LocalChecks) ProviderReady() bool {
	return c.Provider == "passed" || c.Provider == "pending" && (slices.Contains(c.ProviderKinds, "pi_agent") || slices.Contains(c.ProviderKinds, "opencode"))
}

func (c LocalChecks) WorkReady() bool {
	return c.setupReady() && c.ProviderReady()
}

func (c LocalChecks) DispatchReady() bool {
	if len(c.BackendSignIn) == 0 {
		return c.WorkReady()
	}
	return c.setupReady() && slices.ContainsFunc(c.BackendSignIn, func(result BackendSignIn) bool {
		return result.Status != BackendSignInFailed
	})
}

func (c LocalChecks) setupReady() bool {
	return (c.Configuration == "" || c.Configuration == "passed") && (c.Setup == "" || c.Setup == "passed") && c.Checkout == "passed" && (c.Doctor == "passed" || c.Doctor == "warning")
}

func (c LocalChecks) Passed() bool {
	return c.WorkReady() && c.Provider == "passed"
}
