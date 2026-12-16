package runnerauth

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type Problem struct {
	CachedCapabilities bool      `json:"cached_capabilities,omitempty"`
	ProjectID          string    `json:"project_id,omitempty"`
	Subject            string    `json:"subject,omitempty"`
	Check              string    `json:"check,omitempty"`
	ErrorOutput        string    `json:"error_output,omitempty"`
	FixCommand         string    `json:"fix_command,omitempty"`
	ReportedAt         time.Time `json:"reported_at,omitempty"`
	Code               string    `json:"code"`
	Message            string    `json:"message"`
	FixHint            string    `json:"fix_hint"`
	FirstSeen          time.Time `json:"first_seen"`
}

const ProviderSignInCheck = "provider sign-in"
const MaxReportedProblems = 100

func (p Problem) IsProviderSignInFailure() bool {
	return p.Code == "backend_missing" && p.Check == ProviderSignInCheck
}

func (p Problem) IsBackendExecutableMissing() bool {
	return p.Code == "backend_missing" && !p.IsProviderSignInFailure() && p.Message != "not signed in" && !strings.HasPrefix(p.Message, "The backend prerequisite ")
}

func BackendExecutableMissing(problems []Problem, project, id string) bool {
	return slices.ContainsFunc(problems, func(p Problem) bool {
		if !p.IsBackendExecutableMissing() {
			return false
		}
		if p.ProjectID != "" && p.ProjectID != project {
			return false
		}
		return p.Subject == id || p.Subject == project+"/"+id
	})
}

func (p Problem) IsLLMProviderProblem() bool {
	if p.Code == "tier_unavailable" {
		return strings.Contains(p.Message, "no backend has reported isolation support")
	}
	if p.Code != "backend_missing" || strings.HasPrefix(p.Message, "The backend prerequisite ") {
		return false
	}
	if p.IsProviderSignInFailure() || p.Message == "not signed in" || strings.TrimSpace(p.Subject) == "" {
		return true
	}
	for _, segment := range strings.Split(strings.ToLower(strings.TrimSpace(p.Subject)), "/") {
		switch segment {
		case "codex", "claude", "claude_code", "claude-code", "antigravity", "opencode", "pi_agent", "pi-agent", "gemini":
			return true
		}
	}
	return false
}

func WorkflowLoadProblems(projectID string, err error) []Problem {
	if err == nil || errors.Is(err, context.Canceled) {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) && !IsHubConnectivityError(err) {
		return nil
	}
	code := "settings_invalid"
	if IsHubConnectivityError(err) {
		code = "hub_connectivity_degraded"
	}
	p := NewProblem(code)
	p.ProjectID = projectID
	p.Subject = projectID + "/workflow"
	p.Check = "load workflow"
	p.ErrorOutput = err.Error()
	return []Problem{SanitizeProblem(p)}
}

func NewProblem(code string) Problem {
	p := Problem{Code: code}
	switch code {
	case "tier_unavailable":
		p.Message = "The configured isolation tier is unavailable."
		p.FixHint = "Install or repair the sandbox tooling and check the backend's sandbox support."
	case "backend_probe_failed":
		p.Message = "The backend readiness probe did not complete successfully."
		p.FixHint = "Check the runner's probe execution and let its next heartbeat refresh readiness."
	case "backend_missing":
		p.Message = "A configured agent backend is unavailable."
		p.FixHint = "Install the configured backend and verify its command can run on the runner."
	case "host_service_unreachable":
		p.Message = "A configured host service cannot be reached."
		p.FixHint = "Start the host service and check its configured socket or port."
	case "settings_invalid":
		p.Message = "The runner's local settings are invalid."
		p.FixHint = "Check the local workflow and runner routing settings."
	case "keep_awake_failed":
		p.Message = "The runner could not inhibit host sleep."
		p.FixHint = "Install or repair the host sleep inhibitor and check its permissions."
	case "settings_rejected":
		p.Message = "The runner could not apply the Hub's routing settings."
		p.FixHint = "Check the runner's routing cache permissions and configured host services."
	case "version_unsupported":
		p.Message = "The runner's protocol version is unsupported."
		p.FixHint = "Upgrade the runner to a version compatible with this Hub."
	case "update_applied_not_running":
		p.Message = "The runner control process has not converged to its applied verified release."
		p.FixHint = "Check the runner's update and restart logs; active attempts must finish before its control process restarts."
	case "platform_incompatible":
		p.Message = "This runner's OS or architecture is incompatible with the project's requirements."
		p.FixHint = "Remove this project from this runner or enroll a runner matching the required OS and architecture."
	case "tool_missing":
		p.Message = "A required host tool is missing or below the required version."
		p.FixHint = "Install or upgrade the required tool on this runner host."
	case "hub_connectivity_degraded":
		p.Message = "Hub connectivity is degraded or timing out."
		p.FixHint = "Check network reachability to the Hub, run `detent doctor` for phase timings, and inspect Hub logs with the reported request_id."
	}
	return p
}

func ValidateReportedProblems(problems []Problem) error {
	if len(problems) > MaxReportedProblems {
		return errors.New("too many runner problems")
	}
	for i, problem := range problems {
		if !slices.Contains([]string{"tier_unavailable", "backend_missing", "backend_probe_failed", "host_service_unreachable", "settings_invalid", "keep_awake_failed", "platform_incompatible", "tool_missing", "hub_connectivity_degraded"}, problem.Code) || slices.ContainsFunc(problems[:i], func(p Problem) bool { return sameProblem(p, problem) }) {
			return errors.New("invalid or duplicate runner problem code")
		}
		for _, detail := range []string{problem.Subject, problem.Check, problem.ErrorOutput, problem.FixCommand} {
			if len(detail) > 2000 || strings.ContainsRune(detail, 0) {
				return errors.New("runner problem details must be bounded")
			}
		}
		if strings.TrimSpace(problem.Message) == "" || strings.TrimSpace(problem.FixHint) == "" || len(problem.ProjectID) > 200 || len(problem.Message) > 1000 || len(problem.FixHint) > 1000 || strings.ContainsAny(problem.ProjectID+problem.Message+problem.FixHint, "\x00") {
			return errors.New("runner problems require a bounded message and fix hint")
		}
	}
	return nil
}

func MergeProblems(previous, current []Problem, now time.Time) []Problem {
	result := make([]Problem, 0, len(current))
	for _, problem := range current {
		problem = SanitizeProblem(problem)
		if slices.ContainsFunc(result, func(p Problem) bool { return sameProblem(p, problem) }) {
			continue
		}
		if problem.ReportedAt.IsZero() {
			problem.ReportedAt = now
		}
		problem.FirstSeen = now
		for _, old := range previous {
			if sameProblem(old, problem) && !old.FirstSeen.IsZero() {
				problem.FirstSeen = old.FirstSeen
				break
			}
		}
		result = append(result, problem)
	}
	slices.SortFunc(result, func(a, b Problem) int {
		return strings.Compare(a.Code+"/"+a.ProjectID+"/"+a.Subject+"/"+a.Check, b.Code+"/"+b.ProjectID+"/"+b.Subject+"/"+b.Check)
	})
	return result
}

func sameProblem(a, b Problem) bool {
	return a.Code == b.Code && a.ProjectID == b.ProjectID && a.Subject == b.Subject && a.Check == b.Check
}

const (
	problemSecretKeyName           = `(?:[a-z0-9_]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z0-9_]*|[a-z0-9_]*_auth|[a-z0-9_]+[_-]pwd[a-z0-9_]*|\b(?:[a-z0-9_]*_)?pass\b|\b[a-z0-9_]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z0-9_]*|(?:proxy[_-])?authorization|(?:set[_-])?cookie)`
	problemSecretXMLTagName        = `(?:[a-z0-9_.-]+:)?(?:[a-z0-9_-]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z0-9_-]*|(?:[a-z0-9_-]*[_-])?auth|[a-z0-9_-]+[_-]pwd[a-z0-9_-]*|\b(?:[a-z0-9_-]*[_-])?pass\b|\b[a-z0-9_-]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z0-9_-]*|(?:proxy[_-])?authorization|(?:set[_-])?cookie)`
	problemAuthScalarKeyName       = `\bauth\b`
	problemSecretHeaderField       = `(?:name|key|header)`
	problemSecretHeaderName        = `(?:(?:proxy[_-])?authorization|(?:set[_-])?cookie|[a-z0-9_-]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z0-9_-]*|[a-z0-9_-]+[_-]pwd[a-z0-9_-]*|\b(?:[a-z0-9_-]*[_-])?pass\b|\b[a-z0-9_-]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z0-9_-]*)`
	problemSecretHeaderValue       = `(?:"` + problemSecretHeaderName + `"|'` + problemSecretHeaderName + `'|` + problemSecretHeaderName + `\b)`
	problemSecretHeaderRecordValue = `(?:` + problemSecretStructuredArray + `|` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `|[^\s"'\\,}\]]+)`
	problemSecretFlagName          = `(?:[a-z_-]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z_-]*|[a-z_-]*_auth|[a-z_-]+[_-]pwd[a-z_-]*|(?:[a-z_-]*[_-])?pass\b|[a-z_-]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z_-]*)`
	problemSecretSingleQuoted      = `(?:'[^']*'|'[^'\r\n]*)`
	problemSecretDoubleQuoted      = `(?:"(?:\\[\s\S]|[^"\\])*"|"(?:\\[^\r\n]|[^"\\\r\n])*)`
	problemSecretShellTail         = `(?:\\[^\r\n]|` + problemSecretSingleQuoted + `|` + problemSecretDoubleQuoted + `|[^\s"'\\]+)*`
	problemSecretShellValue        = `(?:` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `|\\[^\r\n]|[^\s"'\\]+)` + problemSecretShellTail
	problemSecretStructuredArray   = `(?:\[(?:` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `|[^\]])*\]|\[(?:[\s,]*(?:` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `))*[ \t,]*[^\]\r\n]*)`
	problemSecretStructuredValue   = `(?:` + problemSecretStructuredArray + `|(?:` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `|\\[^\r\n])(?:` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `|\\[^\r\n]|[^\s"'\\,}\]]+)*|[^\s"'\\,}\]][^\r\n,}\]]*)`
	problemSecretYAMLCommentLines  = `(?:[ \t]*(?:#[^\r\n]*)?\r?\n)*[ \t]*`
	problemSecretColonSep          = `[ \t]*:(?:[ \t]+#[^\r\n]*\r?\n` + problemSecretYAMLCommentLines + `|[ \t]*\r?\n` + problemSecretYAMLCommentLines + `|[ \t]*)`
	problemBasicAuthSingleQuoted   = `(?:'[^'\r\n:]*:[^']*'|'[^'\r\n:]*:[^'\r\n]*)`
	problemBasicAuthDoubleQuoted   = `(?:"(?:\\[^\r\n]|[^"\\\r\n:])*:(?:\\[\s\S]|[^"\\])*"|"(?:\\[^\r\n]|[^"\\\r\n:])*:(?:\\[^\r\n]|[^"\\\r\n])*)`
	problemBasicAuthPair           = `(?:(?:` + problemBasicAuthDoubleQuoted + `|` + problemBasicAuthSingleQuoted + `)` + problemSecretShellTail + `|[^\s"'\\:]*:` + problemSecretShellTail + `)`
	problemCookieSingleQuoted      = `(?:'[^'\r\n=]*=[^']*'|'[^'\r\n=]*=[^'\r\n]*)`
	problemCookieDoubleQuoted      = `(?:"(?:\\[^\r\n]|[^"\\\r\n=])*=(?:\\[\s\S]|[^"\\])*"|"(?:\\[^\r\n]|[^"\\\r\n=])*=(?:\\[^\r\n]|[^"\\\r\n])*)`
	problemCookiePair              = `(?:(?:` + problemCookieDoubleQuoted + `|` + problemCookieSingleQuoted + `)` + problemSecretShellTail + `|[^\s"'\\=]+=` + problemSecretShellTail + `)`
	problemConnStringKey           = `(?:dsn|filedsn|driver|server|host|data[ \t]+source|database|initial[ \t]+catalog|catalog|provider|uid|user(?:[ \t]+id)?|port|service|encrypt|trustservercertificate|sslmode|trusted_connection|integrated[ \t]+security|persist[ \t]+security[ \t]+info|attachdbfilename|address|addr|network[ \t]+address)`
	problemConnStringBracedValue   = `\{(?:[^}]|\}\})*(?:\}|$)`
	problemConnStringEscQuoted     = `\\"(?:\\[^"]|[^"\\])*(?:\\"|$)`
	problemConnStringUnquoted      = `(?:\\[^"\r\n]|[^;\r\n"'\\])+`
	problemConnStringValue         = `(?:` + problemConnStringBracedValue + `|` + problemConnStringEscQuoted + `|` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `|` + problemConnStringUnquoted + `)`
)

var problemSecrets = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`(?i)["']?` + problemSecretHeaderField + `["']?\s*[:=]\s*` + problemSecretHeaderValue + `(?:[\s,;][^{}]*?)?["']?values?["']?\s*[:=]\s*` + problemSecretHeaderRecordValue),
	regexp.MustCompile(`(?i)["']?values?["']?\s*[:=]\s*` + problemSecretHeaderRecordValue + `[^{}]*?["']?` + problemSecretHeaderField + `["']?\s*[:=]\s*` + problemSecretHeaderValue),
	regexp.MustCompile(`(?i)\[\s*["']` + problemSecretHeaderName + `["']\s*,\s*` + problemSecretHeaderRecordValue + `(?:\s*\])?`),
	regexp.MustCompile(`(?i)["']?` + problemSecretKeyName + `["']?` + problemSecretColonSep + problemSecretStructuredArray),
	regexp.MustCompile(`(?im)^[ \t]*(?:-[ \t]+)?["']?` + problemSecretKeyName + `["']?` + problemSecretColonSep + `(?:` + problemSecretStructuredArray + `|` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `|[^\s"'\\{][^\r\n]*)`),
	regexp.MustCompile(`(?i)["']?` + problemSecretKeyName + `["']?[ \t]*:(?:[ \t]+#[^\r\n]*\r?\n|[ \t]*\r?\n)` + problemSecretYAMLCommentLines + problemSecretStructuredValue),
	regexp.MustCompile(`(?i)(?:(?:proxy-)?authorization|(?:set-)?cookie)\s*:[^\r\n]*`),
	regexp.MustCompile(`(?i)'` + problemSecretKeyName + `=(?:[^']*'|[^'\r\n]*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)"` + problemSecretKeyName + `=(?:(?:\\[\s\S]|[^"\\])*"|(?:\\[^\r\n]|[^"\\\r\n])*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)["']?` + problemSecretKeyName + `["']?\s*=\s*` + problemSecretShellValue),
	regexp.MustCompile(`(?i)["']?` + problemSecretKeyName + `["']?` + problemSecretColonSep + problemSecretStructuredValue),
	regexp.MustCompile(`(?i)["']?` + problemAuthScalarKeyName + `["']?` + problemSecretColonSep + `(?:` + problemSecretStructuredArray + `|` + problemSecretDoubleQuoted + `|` + problemSecretSingleQuoted + `)`),
	regexp.MustCompile(`(?i)["']?` + problemAuthScalarKeyName + `["']?[ \t]*:[ \t]*[^\s"'#{\[\r\n,}\]][^\r\n,}\]]*`),
	regexp.MustCompile(`(?i)'` + problemAuthScalarKeyName + `=(?:[^']*'|[^'\r\n]*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)"` + problemAuthScalarKeyName + `=(?:(?:\\[\s\S]|[^"\\])*"|(?:\\[^\r\n]|[^"\\\r\n])*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)["']?` + problemAuthScalarKeyName + `["']?\s*=\s*` + problemSecretShellValue),
	regexp.MustCompile(`(?i)--` + problemSecretFlagName + `\s+` + problemSecretShellValue),
	regexp.MustCompile(`(?i)'(?:--(?:proxy-)?user=|-[uU][ \t]*)[^'\r\n:]*:(?:[^']*'|[^'\r\n]*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)"(?:--(?:proxy-)?user=|-[uU][ \t]*)(?:\\[^\r\n]|[^"\\\r\n:])*:(?:(?:\\[\s\S]|[^"\\])*"|(?:\\[^\r\n]|[^"\\\r\n])*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)\B--(?:proxy-)?user(?:=|[ \t]+)` + problemBasicAuthPair),
	regexp.MustCompile(`\B-[uU][ \t]*` + problemBasicAuthPair),
	regexp.MustCompile(`(?i)'--cookie=(?:[^']*'|[^'\r\n]*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)"--cookie=(?:(?:\\[\s\S]|[^"\\])*"|(?:\\[^\r\n]|[^"\\\r\n])*)` + problemSecretShellTail),
	regexp.MustCompile(`'-b[ \t]*[^'\r\n=]*=(?:[^']*'|[^'\r\n]*)` + problemSecretShellTail),
	regexp.MustCompile(`"-b[ \t]*(?:\\[^\r\n]|[^"\\\r\n=])*=(?:(?:\\[\s\S]|[^"\\])*"|(?:\\[^\r\n]|[^"\\\r\n])*)` + problemSecretShellTail),
	regexp.MustCompile(`(?i)\B--cookie(?:=|[ \t]+)` + problemSecretShellValue),
	regexp.MustCompile(`\B-b[ \t]*` + problemCookiePair),
	regexp.MustCompile(`(?i)\b(?:machine[ \t]+\S+|default)(?:\s+(?:login|account)[ \t]+\S+)*\s+password[ \t]+` + problemSecretShellValue),
	regexp.MustCompile(`(?im)^[ \t]*(?:(?:login|account)[ \t]+\S+\s+)*password[ \t]+` + problemSecretShellValue),
	regexp.MustCompile(`(?i)bearer\s+[^\s"']+`),
	regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s/?#"]+@`),
	regexp.MustCompile(`(?:sk-[a-zA-Z0-9_-]+|gh[pousr]_[a-zA-Z0-9_]+|eyJ[a-zA-Z0-9_.=-]+)`),
}

var problemOpaqueSecret = regexp.MustCompile(`[a-zA-Z0-9_./+=-]{32,}`)
var problemYAMLSecretBlockStart = regexp.MustCompile(`(?i)^([ \t]*)(?:-[ \t]+)?(?:["']?` + problemSecretKeyName + `["']?[ \t]*:(?:[ \t]*(?:#[^\r\n]*)?|[ \t]*[^\s"'{\[\\][^\r\n]*)|["']?` + problemAuthScalarKeyName + `["']?[ \t]*:[ \t]*[^\s"'#{\[\\][^\r\n]*)\r?$`)
var problemStructuredSecretObjectStart = regexp.MustCompile(`(?i)["']?` + problemSecretKeyName + `["']?` + problemSecretColonSep + `\{`)
var problemConnStringPwdBeforeKey = regexp.MustCompile(`(?i)\bpwd[ \t]*=[ \t]*` + problemConnStringValue + `([ \t]*;(?:[^\r\n]*?;)?[ \t]*` + problemConnStringKey + `[ \t]*=)`)
var problemConnStringPwdAfterKey = regexp.MustCompile(`(?i)(\b` + problemConnStringKey + `[ \t]*=[^\r\n]*?;[ \t]*)pwd[ \t]*=[ \t]*` + problemConnStringValue)
var problemXMLSecretElementStart = regexp.MustCompile(`(?i)<(` + problemSecretXMLTagName + `)(?:\s+[^<>]*|/)?>`)

func SanitizeProblem(p Problem) Problem {
	p.Subject = boundedProblemText(p.Subject, false)
	p.Check = boundedProblemText(p.Check, false)
	p.ErrorOutput = boundedProblemText(p.ErrorOutput, true)
	p.FixCommand = boundedProblemText(p.FixCommand, false)
	p.Message = boundedProblemText(p.Message, false)
	p.FixHint = boundedProblemText(p.FixHint, false)
	return p
}

func redactYAMLSecretBlocks(value string) string {
	if !strings.Contains(value, ":") {
		return value
	}
	lines := strings.Split(value, "\n")
	out := make([]string, 0, len(lines))
	inBlock := false
	blockIndent := 0
	for _, line := range lines {
		if inBlock {
			trimmed := strings.TrimSuffix(line, "\r")
			indent := 0
			for indent < len(trimmed) && (trimmed[indent] == ' ' || trimmed[indent] == '\t') {
				indent++
			}
			if indent == len(trimmed) || indent > blockIndent {
				continue
			}
			inBlock = false
		}
		if match := problemYAMLSecretBlockStart.FindStringSubmatchIndex(line); match != nil {
			blockIndent = match[3] - match[2]
			out = append(out, line[:match[3]]+"[redacted]")
			inBlock = true
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func redactStructuredSecretObjects(value string) string {
	if !strings.Contains(value, "{") || !strings.Contains(value, ":") {
		return value
	}
	var out strings.Builder
	rest := value
	for {
		loc := problemStructuredSecretObjectStart.FindStringIndex(rest)
		if loc == nil {
			if out.Len() == 0 {
				return value
			}
			out.WriteString(rest)
			return out.String()
		}
		out.WriteString(rest[:loc[0]])
		out.WriteString("[redacted]")
		rest = rest[loc[1]:]
		depth := 1
		var quote byte
		escaped := false
		consumed := len(rest)
		for i := 0; i < len(rest); i++ {
			c := rest[i]
			if quote != 0 {
				if quote == '"' {
					if escaped {
						escaped = false
						continue
					}
					if c == '\\' {
						escaped = true
						continue
					}
				}
				if c == quote {
					quote = 0
				}
				continue
			}
			switch c {
			case '"', '\'':
				quote = c
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					consumed = i + 1
					i = len(rest)
				}
			}
		}
		rest = rest[consumed:]
	}
}

func redactConnStringPasswords(value string) string {
	if !strings.Contains(value, ";") || !strings.Contains(value, "=") {
		return value
	}
	for {
		next := problemConnStringPwdBeforeKey.ReplaceAllString(value, "[redacted]${1}")
		if next == value {
			break
		}
		value = next
	}
	for {
		next := problemConnStringPwdAfterKey.ReplaceAllString(value, "${1}[redacted]")
		if next == value {
			return value
		}
		value = next
	}
}

func findXMLCloseTag(s, tag string) int {
	tagLen := len(tag)
	for offset := 0; offset < len(s); {
		idx := strings.Index(s[offset:], "</")
		if idx < 0 {
			return -1
		}
		pos := offset + idx + 2
		if pos+tagLen <= len(s) && strings.EqualFold(s[pos:pos+tagLen], tag) {
			end := pos + tagLen
			for end < len(s) && (s[end] == ' ' || s[end] == '\t' || s[end] == '\r' || s[end] == '\n') {
				end++
			}
			if end < len(s) && s[end] == '>' {
				return end + 1
			}
		}
		offset = pos
	}
	return -1
}

func redactXMLSecretElements(value string) string {
	if !strings.Contains(value, "<") {
		return value
	}
	var out strings.Builder
	rest := value
	for {
		loc := problemXMLSecretElementStart.FindStringSubmatchIndex(rest)
		if loc == nil {
			if out.Len() == 0 {
				return value
			}
			out.WriteString(rest)
			return out.String()
		}
		out.WriteString(rest[:loc[0]])
		out.WriteString("[redacted]")
		openTag := rest[loc[0]:loc[1]]
		tag := rest[loc[2]:loc[3]]
		rest = rest[loc[1]:]
		if strings.HasSuffix(strings.TrimSpace(openTag[:len(openTag)-1]), "/") {
			continue
		}
		endIdx := findXMLCloseTag(rest, tag)
		if endIdx < 0 {
			return out.String()
		}
		rest = rest[endIdx:]
	}
}

func isPGPassPort(field string) bool {
	if field == "*" {
		return true
	}
	if len(field) == 0 || len(field) > 5 {
		return false
	}
	for i := range len(field) {
		if field[i] < '0' || field[i] > '9' {
			return false
		}
	}
	return true
}

func pgpassPrefixEnd(s string) int {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) || s[i] == '#' {
		return -1
	}
	for fieldIdx := range 4 {
		start := i
		for i < len(s) {
			if s[i] == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if s[i] == ':' {
				break
			}
			if s[i] == '\r' || s[i] == '\n' {
				return -1
			}
			if fieldIdx < 2 && (s[i] == ' ' || s[i] == '\t') {
				return -1
			}
			i++
		}
		if i >= len(s) || s[i] != ':' {
			return -1
		}
		field := s[start:i]
		if field == "" {
			return -1
		}
		if fieldIdx == 1 && !isPGPassPort(field) {
			return -1
		}
		i++
	}
	rest := strings.TrimRight(s[i:], "\r\n")
	if rest == "" || rest == "[redacted]" {
		return -1
	}
	return i
}

func redactPGPassLine(line string) string {
	if prefixEnd := pgpassPrefixEnd(line); prefixEnd > 0 {
		return line[:prefixEnd] + "[redacted]"
	}
	if strings.Count(line, ":") < 4 {
		return line
	}
	for i := 0; i < len(line); {
		if line[i] == ' ' || line[i] == '\t' {
			for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			continue
		}
		start := i
		if prefixEnd := pgpassPrefixEnd(line[start:]); prefixEnd > 0 {
			return line[:start+prefixEnd] + "[redacted]"
		}
		for i < len(line) && line[i] != ' ' && line[i] != '\t' {
			i++
		}
	}
	return line
}

func redactPGPassLines(value string) string {
	if strings.Count(value, ":") < 4 {
		return value
	}
	lines := strings.Split(value, "\n")
	changed := false
	for i, line := range lines {
		redacted := redactPGPassLine(line)
		if redacted != line {
			lines[i] = redacted
			changed = true
		}
	}
	if !changed {
		return value
	}
	return strings.Join(lines, "\n")
}

func boundedProblemText(value string, redactOpaque bool) string {
	value = strings.Map(func(r rune) rune {
		if r < 32 && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, value)
	value = redactYAMLSecretBlocks(value)
	value = redactStructuredSecretObjects(value)
	value = redactXMLSecretElements(value)
	value = redactPGPassLines(value)
	value = redactConnStringPasswords(value)
	for _, pattern := range problemSecrets {
		value = pattern.ReplaceAllString(value, "[redacted]")
	}
	if redactOpaque {
		value = problemOpaqueSecret.ReplaceAllString(value, "[redacted]")
	}
	if len(value) > 2000 {
		value = value[:1997]
		for !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
		value += "..."
	}
	return strings.TrimSpace(value)
}
