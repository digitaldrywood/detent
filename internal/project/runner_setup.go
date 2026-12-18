package project

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const (
	runnerSetupOutputLimit          = 1500
	runnerSetupGitOutputBufferLimit = 64 * 1024
	runnerSetupPEMMarkerOverlap     = 96
	runnerSetupCleanupTimeout       = 15 * time.Second
	runnerSetupMaxSymlinkHops       = 40
	runnerSetupSecretKeyName        = `(?:[a-z0-9_]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z0-9_]*|[a-z0-9_]*_auth|[a-z0-9_]+[_-]pwd[a-z0-9_]*|\b(?:[a-z0-9_]*_)?pass\b|\b[a-z0-9_]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z0-9_]*|(?:proxy[_-])?authorization|(?:set[_-])?cookie)`
	runnerSetupAuthScalarKeyName    = `\bauth\b`
	runnerSetupSecretHeaderName     = `(?:(?:proxy[_-])?authorization|(?:set[_-])?cookie|[a-z0-9_-]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z0-9_-]*|[a-z0-9_-]+[_-]pwd[a-z0-9_-]*|\b(?:[a-z0-9_-]*[_-])?pass\b|\b[a-z0-9_-]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z0-9_-]*)`
	runnerSetupSecretXMLTagName     = `(?:[a-z0-9_.-]+:)?(?:[a-z0-9_-]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z0-9_-]*|(?:[a-z0-9_-]*[_-])?auth|[a-z0-9_-]+[_-]pwd[a-z0-9_-]*|\b(?:[a-z0-9_-]*[_-])?pass\b|\b[a-z0-9_-]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z0-9_-]*|(?:proxy[_-])?authorization|(?:set[_-])?cookie)`
	runnerSetupSecretFlagName       = `(?:[a-z_-]*(?:token|secret|password|passphrase|passwd|private[_-]?key|api[_-]?key|credential)[a-z_-]*|[a-z_-]*_auth|[a-z_-]+[_-]pwd[a-z_-]*|(?:[a-z_-]*[_-])?pass\b|[a-z_-]*(?:ssh|pg|db|sql|mysql|ftp|smtp|imap|pop|ldap|redis|mongo|git|sudo|key|store|trust|user|root|admin|proxy|auth|vault|basic|http|https|registry|npm|pypi|docker|maven|gradle)pass[a-z_-]*)`
)

type runnerSetupTupleState uint8

const (
	runnerSetupTupleNone runnerSetupTupleState = iota
	runnerSetupTupleOpen
	runnerSetupTupleName
)

var (
	runnerSetupURLCredentials          = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/?#"]+@`)
	runnerSetupPEMBegin                = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----`)
	runnerSetupPEMEnd                  = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----`)
	runnerSetupXMLSecretTagStart       = regexp.MustCompile(`(?i)<(` + runnerSetupSecretXMLTagName + `)(?:\s+[^<>]*|/)?>`)
	runnerSetupQuotedSecretStart       = regexp.MustCompile(`(?i)(?:'(?:` + runnerSetupSecretKeyName + `|` + runnerSetupAuthScalarKeyName + `)=|"(?:` + runnerSetupSecretKeyName + `|` + runnerSetupAuthScalarKeyName + `)=|["']?(?:` + runnerSetupSecretKeyName + `|` + runnerSetupAuthScalarKeyName + `)["']?\s*[:=]\s*['"]|["']?(?:` + runnerSetupSecretKeyName + `|` + runnerSetupAuthScalarKeyName + `)["']?\s*:\s*\[|--` + runnerSetupSecretFlagName + `\s+['"]|\B--(?:proxy-)?user(?:=|[ \t]+)['"]|\B-[uU][ \t]*(?:'[^'\r\n:]*:|"[^"\r\n:]*:)|\B--cookie(?:=|[ \t]+)['"]|(?-i:\B-b[ \t]*(?:'[^'\r\n=]*=|"[^"\r\n=]*=))|\b(?:machine[ \t]+\S+|default)(?:[ \t]+(?:login|account)[ \t]+\S+)*[ \t]+password[ \t]+['"]|(?m:^[ \t]*(?:(?:login|account)[ \t]+\S+[ \t]+)*password[ \t]+['"]))`)
	runnerSetupStructuredSecretPending = regexp.MustCompile(`(?i)["']?` + runnerSetupSecretKeyName + `["']?[ \t]*:`)
	runnerSetupAuthPlainSecret         = regexp.MustCompile(`(?i)["']?` + runnerSetupAuthScalarKeyName + `["']?[ \t]*:[ \t]*[^\s"'#{\[\r\n]`)
	runnerSetupYAMLSecretBlockStart    = regexp.MustCompile(`(?i)^([ \t]*)(?:-[ \t]+)?["']?(?:` + runnerSetupSecretKeyName + `|` + runnerSetupAuthScalarKeyName + `)["']?[ \t]*:[ \t]*[|>](?:[+-][1-9]?|[1-9][+-]?)?[ \t]*(?:#[^\r\n]*)?\r?\n`)
	runnerSetupYAMLBlockIndicator      = regexp.MustCompile(`^[|>](?:[+-][1-9]?|[1-9][+-]?)?[ \t]*(?:#[^\r\n]*)?\r?\n`)
	runnerSetupHeaderNameStart         = regexp.MustCompile(`(?i)["']?(?:name|key|header)["']?\s*[:=]\s*(?:"` + runnerSetupSecretHeaderName + `"|'` + runnerSetupSecretHeaderName + `'|` + runnerSetupSecretHeaderName + `\b)`)
	runnerSetupTupleHeaderNameStart    = regexp.MustCompile(`(?i)^(?:"` + runnerSetupSecretHeaderName + `"|'` + runnerSetupSecretHeaderName + `')`)
	runnerSetupHeaderFieldStart        = regexp.MustCompile(`(?i)["']?(?:name|key|header)["']?\s*[:=]`)
	runnerSetupHeaderValueStart        = regexp.MustCompile(`(?i)["']?values?["']?\s*[:=]\s*`)
	runnerSetupSecretEnvKey            = regexp.MustCompile(`(?i)^(?:` + runnerSetupSecretKeyName + `|` + runnerSetupAuthScalarKeyName + `)$`)
	runnerSetupDiagnosticCode          = regexp.MustCompile(`\b(?:ERR_[A-Z0-9_]{2,48}|MODULE_NOT_FOUND|E(?:NOENT|ACCES|PERM|ISDIR|NOTDIR|EXIST|NOSPC|NOMEM|MFILE|CONNREFUSED|CONNRESET|TIMEDOUT|NOTFOUND|AI_AGAIN|PIPE|RESOLVE|LIFECYCLE|TARGET|401|403|404|500|502|503))\b`)
	runnerSetupDiagnosticClass         = regexp.MustCompile(`\b(SyntaxError|TypeError|ReferenceError|RangeError|ModuleNotFoundError|FileNotFoundError|PermissionError|ImportError|OSError|AssertionError)\b(?:\s*:|$)`)
	runnerSetupDiagnosticHTTP          = regexp.MustCompile(`(?i)\b(?:HTTP(?:/[0-9.]+)?|status(?:\s+code)?)\s+([45][0-9]{2})\b`)
	runnerSetupSafePathChars           = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)
	runnerSetupSafePathExtension       = regexp.MustCompile(`(?i)\.(?:ts|tsx|js|jsx|mjs|cjs|json|sh|bash|zsh|py|go|yaml|yml|toml|lock|txt|md)$`)
	runnerSetupSecretPathFragment      = regexp.MustCompile(`(?i)(?:token|secret|password|passphrase|passwd|credential|auth|cookie|apikey|api[_-]key|private[_-]key)`)
	runnerSetupSourceLock              = workspace.AcquireGitCommonDirLockForPath
	runnerSetupRemoveRetiredTree       = os.RemoveAll
)

type runnerSetupOutput struct {
	mu                     sync.Mutex
	data                   []byte
	pending                []byte
	envSecrets             [][]byte
	envSecretMaxLen        int
	inPEM                  bool
	secretXMLTag           string
	inShellTrace           bool
	shellTraceQuote        byte
	shellTraceEscaped      bool
	secretQuote            byte
	secretEscaped          bool
	secretTail             bool
	secretStructured       bool
	secretContainerOpen    byte
	secretContainerClose   byte
	secretContainerDepth   int
	secretContainerQuote   byte
	secretContainerEscaped bool
	secretHeaderRecord     bool
	secretTupleState       runnerSetupTupleState
	secretValuePending     bool
	secretPlainScalar      bool
	secretPlainFlow        bool
	secretBlockActive      bool
	secretBlockSkipLine    bool
	secretBlockIndent      int
	lineIndent             int
	lineFlowDepth          int
	midLine                bool
	truncated              bool
}

func (b *runnerSetupOutput) Write(p []byte) (int, error) {
	b.append(p)
	return len(p), nil
}

func (b *runnerSetupOutput) append(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(p) > 0 {
		chunk := p
		if len(chunk) > runnerSetupOutputLimit {
			chunk = p[:runnerSetupOutputLimit]
		}
		if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
			b.pending = append(b.pending, chunk[:idx+1]...)
			b.processLine(b.pending)
			b.pending = b.pending[:0]
			p = p[idx+1:]
			continue
		}
		b.pending = append(b.pending, chunk...)
		p = p[len(chunk):]
		if len(b.pending) > runnerSetupOutputLimit {
			b.flushOversizedPending()
		}
	}
}

func (b *runnerSetupOutput) consumeSecrets(buf []byte) []byte {
	for len(buf) > 0 {
		if b.secretBlockSkipLine {
			if idx := bytes.IndexByte(buf, '\n'); idx >= 0 {
				b.secretBlockSkipLine = false
				buf = buf[idx+1:]
				continue
			}
			return nil
		}
		if b.secretBlockActive {
			ws := leadingIndent(buf)
			if ws == len(buf) {
				if ws > b.secretBlockIndent {
					b.secretBlockSkipLine = true
					return nil
				}
				return buf
			}
			if buf[ws] == '\r' || buf[ws] == '\n' {
				if idx := bytes.IndexByte(buf[ws:], '\n'); idx >= 0 {
					buf = buf[ws+idx+1:]
					continue
				}
				return nil
			}
			if ws > b.secretBlockIndent {
				b.secretBlockSkipLine = true
				continue
			}
			b.secretBlockActive = false
		}
		if b.inPEM {
			loc := runnerSetupPEMEnd.FindIndex(buf)
			if loc == nil {
				return buf
			}
			b.inPEM = false
			buf = buf[loc[1]:]
			continue
		}
		if b.secretXMLTag != "" {
			endIdx := findRunnerSetupXMLCloseTag(buf, b.secretXMLTag)
			if endIdx < 0 {
				return buf
			}
			b.secretXMLTag = ""
			buf = buf[endIdx:]
			continue
		}
		if b.secretContainerDepth > 0 {
			consumed, closed := consumeStructuredContainerBytes(buf, b.secretContainerOpen, b.secretContainerClose, &b.secretContainerDepth, &b.secretContainerQuote, &b.secretContainerEscaped)
			if !closed {
				return nil
			}
			b.secretContainerOpen = 0
			b.secretContainerClose = 0
			b.secretContainerDepth = 0
			b.secretContainerQuote = 0
			b.secretContainerEscaped = false
			buf = buf[consumed:]
			continue
		}
		if b.secretQuote != 0 {
			consumed, closed := consumeQuotedSecretBytes(buf, b.secretQuote, &b.secretEscaped)
			if !closed {
				return nil
			}
			b.secretQuote = 0
			b.secretEscaped = false
			b.secretTail = true
			buf = buf[consumed:]
			continue
		}
		if b.secretTail {
			consumed, nextQuote, done := consumeSecretShellTail(buf, &b.secretEscaped, b.secretStructured)
			buf = buf[consumed:]
			if nextQuote != 0 {
				b.secretTail = false
				b.secretQuote = nextQuote
				b.secretEscaped = false
				continue
			}
			if !done {
				return nil
			}
			b.secretTail = false
			b.secretStructured = false
			continue
		}
		if b.secretPlainScalar {
			stop := "\r\n"
			if b.secretPlainFlow {
				stop = "\r\n,}]"
			}
			if idx := bytes.IndexAny(buf, stop); idx >= 0 {
				isFlow := b.secretPlainFlow
				b.secretPlainScalar = false
				b.secretPlainFlow = false
				if !isFlow {
					b.appendRing([]byte("\n"))
					b.secretBlockActive = true
					if buf[idx] == '\r' {
						if idx+1 < len(buf) && buf[idx+1] == '\n' {
							buf = buf[idx+2:]
						} else {
							b.secretBlockSkipLine = true
							buf = buf[idx+1:]
						}
					} else {
						buf = buf[idx+1:]
					}
					continue
				}
				buf = buf[idx:]
				continue
			}
			return nil
		}
		if b.secretValuePending {
			rest := bytes.TrimLeft(buf, " \t\r\n")
			if len(rest) == 0 {
				return nil
			}
			if rest[0] == '#' {
				if idx := bytes.IndexByte(rest, '\n'); idx >= 0 {
					buf = rest[idx+1:]
					continue
				}
				b.secretBlockSkipLine = true
				return nil
			}
			b.secretValuePending = false
			switch rest[0] {
			case '[':
				b.secretPlainFlow = false
				b.secretContainerOpen = '['
				b.secretContainerClose = ']'
				b.secretContainerDepth = 1
				b.secretContainerQuote = 0
				b.secretContainerEscaped = false
				buf = rest[1:]
			case '"', '\'':
				b.secretPlainFlow = false
				b.secretQuote = rest[0]
				b.secretEscaped = false
				b.secretStructured = true
				buf = rest[1:]
			case '{':
				b.secretPlainFlow = false
				b.secretContainerOpen = '{'
				b.secretContainerClose = '}'
				b.secretContainerDepth = 1
				b.secretContainerQuote = 0
				b.secretContainerEscaped = false
				buf = rest[1:]
			case ',', '}', ']':
				if b.secretPlainFlow {
					b.secretPlainFlow = false
					buf = rest
				} else {
					b.secretPlainScalar = true
					buf = rest
				}
			case '|', '>':
				if loc := runnerSetupYAMLBlockIndicator.FindIndex(rest); loc != nil {
					b.appendRing([]byte("\n"))
					b.secretPlainFlow = false
					b.secretBlockActive = true
					buf = rest[loc[1]:]
				} else {
					b.secretPlainScalar = true
					buf = rest
				}
			default:
				b.secretPlainScalar = true
				buf = rest
			}
			continue
		}
		if b.secretHeaderRecord {
			closeIdx := bytes.IndexByte(buf, '}')
			valLoc := runnerSetupHeaderValueStart.FindIndex(buf)
			fieldLoc := runnerSetupHeaderFieldStart.FindIndex(buf)
			if valLoc != nil && (closeIdx < 0 || valLoc[0] < closeIdx) && (fieldLoc == nil || valLoc[0] < fieldLoc[0]) {
				b.appendRing(buf[:valLoc[0]])
				b.appendRing([]byte("[redacted]"))
				b.secretHeaderRecord = false
				b.secretValuePending = true
				b.secretPlainFlow = true
				buf = buf[valLoc[1]:]
				continue
			}
			if closeIdx >= 0 && (fieldLoc == nil || closeIdx < fieldLoc[0]) {
				b.appendRing(buf[:closeIdx+1])
				b.secretHeaderRecord = false
				buf = buf[closeIdx+1:]
				continue
			}
			if fieldLoc != nil {
				b.appendRing(buf[:fieldLoc[0]])
				b.secretHeaderRecord = false
				buf = buf[fieldLoc[0]:]
				continue
			}
			return buf
		}
		if b.secretTupleState == runnerSetupTupleOpen {
			wsLen := len(buf) - len(bytes.TrimLeft(buf, " \t\r\n"))
			if wsLen > 0 {
				b.appendRing(buf[:wsLen])
				buf = buf[wsLen:]
			}
			if len(buf) == 0 {
				return nil
			}
			if buf[0] == '[' {
				b.appendRing(buf[:1])
				buf = buf[1:]
				continue
			}
			if loc := runnerSetupTupleHeaderNameStart.FindIndex(buf); loc != nil {
				b.appendRing(buf[:loc[1]])
				b.secretTupleState = runnerSetupTupleName
				buf = buf[loc[1]:]
				continue
			}
			if (buf[0] == '"' || buf[0] == '\'') && len(buf) < runnerSetupPEMMarkerOverlap && bytes.IndexByte(buf, '\n') < 0 && bytes.IndexByte(buf[1:], buf[0]) < 0 {
				return buf
			}
			b.secretTupleState = runnerSetupTupleNone
			continue
		}
		if b.secretTupleState == runnerSetupTupleName {
			wsLen := len(buf) - len(bytes.TrimLeft(buf, " \t\r\n"))
			if wsLen > 0 {
				b.appendRing(buf[:wsLen])
				buf = buf[wsLen:]
			}
			if len(buf) == 0 {
				return nil
			}
			if buf[0] == ',' {
				b.appendRing(buf[:1])
				b.appendRing([]byte("[redacted]"))
				b.secretTupleState = runnerSetupTupleNone
				b.secretValuePending = true
				b.secretPlainFlow = true
				buf = buf[1:]
				continue
			}
			b.secretTupleState = runnerSetupTupleNone
			continue
		}
		hasColon := bytes.IndexByte(buf, ':') >= 0
		if hasColon && bytes.ContainsAny(buf, "|>") {
			if yamlBlockLoc := runnerSetupYAMLSecretBlockStart.FindSubmatchIndex(buf); yamlBlockLoc != nil {
				b.appendRing(buf[:yamlBlockLoc[3]])
				b.appendRing([]byte("[redacted]\n"))
				b.secretBlockActive = true
				b.secretBlockIndent = yamlBlockLoc[3] - yamlBlockLoc[2]
				buf = buf[yamlBlockLoc[1]:]
				continue
			}
		}
		var pemLoc []int
		if bytes.Contains(buf, []byte("-----BEGIN ")) {
			pemLoc = runnerSetupPEMBegin.FindIndex(buf)
		}
		var xmlLoc []int
		if bytes.IndexByte(buf, '<') >= 0 && bytes.IndexByte(buf, '>') >= 0 {
			xmlLoc = runnerSetupXMLSecretTagStart.FindSubmatchIndex(buf)
		}
		tupleOpenIdx := bytes.IndexByte(buf, '[')
		hasQuote := bytes.ContainsAny(buf, `'"`)
		var quotedLoc []int
		if hasQuote || (hasColon && tupleOpenIdx >= 0) {
			quotedLoc = runnerSetupQuotedSecretStart.FindIndex(buf)
		}
		var headerNameLoc []int
		if hasColon || bytes.IndexByte(buf, '=') >= 0 {
			headerNameLoc = runnerSetupHeaderNameStart.FindIndex(buf)
		}
		var pendingLoc []int
		var authPlainLoc []int
		if hasColon {
			pendingLoc = runnerSetupStructuredSecretPending.FindIndex(buf)
			authPlainLoc = runnerSetupAuthPlainSecret.FindIndex(buf)
		}
		if pemLoc == nil && xmlLoc == nil && quotedLoc == nil && headerNameLoc == nil && pendingLoc == nil && authPlainLoc == nil && tupleOpenIdx < 0 {
			return buf
		}
		if xmlLoc != nil &&
			(pemLoc == nil || xmlLoc[0] < pemLoc[0]) &&
			(quotedLoc == nil || xmlLoc[0] < quotedLoc[0]) &&
			(headerNameLoc == nil || xmlLoc[0] < headerNameLoc[0]) &&
			(pendingLoc == nil || xmlLoc[0] < pendingLoc[0]) &&
			(authPlainLoc == nil || xmlLoc[0] < authPlainLoc[0]) &&
			(tupleOpenIdx < 0 || xmlLoc[0] < tupleOpenIdx) {
			b.appendRing(buf[:xmlLoc[0]])
			b.appendRing([]byte("[redacted]"))
			openTag := buf[xmlLoc[0]:xmlLoc[1]]
			if !bytes.HasSuffix(bytes.TrimSpace(openTag[:len(openTag)-1]), []byte("/")) {
				b.secretXMLTag = strings.ToLower(string(buf[xmlLoc[2]:xmlLoc[3]]))
			}
			buf = buf[xmlLoc[1]:]
			continue
		}
		if tupleOpenIdx >= 0 &&
			(pemLoc == nil || tupleOpenIdx < pemLoc[0]) &&
			(quotedLoc == nil || tupleOpenIdx < quotedLoc[0]) &&
			(headerNameLoc == nil || tupleOpenIdx < headerNameLoc[0]) &&
			(pendingLoc == nil || tupleOpenIdx < pendingLoc[0]) &&
			(authPlainLoc == nil || tupleOpenIdx < authPlainLoc[0]) {
			b.appendRing(buf[:tupleOpenIdx+1])
			b.secretTupleState = runnerSetupTupleOpen
			buf = buf[tupleOpenIdx+1:]
			continue
		}
		if headerNameLoc != nil &&
			(pemLoc == nil || headerNameLoc[0] < pemLoc[0]) &&
			(quotedLoc == nil || headerNameLoc[0] < quotedLoc[0]) &&
			(pendingLoc == nil || headerNameLoc[0] < pendingLoc[0]) &&
			(authPlainLoc == nil || headerNameLoc[0] < authPlainLoc[0]) {
			b.appendRing(buf[:headerNameLoc[1]])
			b.secretHeaderRecord = true
			buf = buf[headerNameLoc[1]:]
			continue
		}
		if pendingLoc != nil &&
			(pemLoc == nil || pendingLoc[0] < pemLoc[0]) &&
			(quotedLoc == nil || pendingLoc[0] < quotedLoc[0]) &&
			(authPlainLoc == nil || pendingLoc[0] <= authPlainLoc[0]) {
			b.appendRing(buf[:pendingLoc[0]])
			b.secretPlainFlow = b.lineFlowDepth > 0
			b.secretBlockIndent = b.lineIndent
			b.appendRing([]byte("[redacted]"))
			b.secretValuePending = true
			buf = buf[pendingLoc[1]:]
			continue
		}
		if authPlainLoc != nil &&
			(pemLoc == nil || authPlainLoc[0] < pemLoc[0]) &&
			(quotedLoc == nil || authPlainLoc[0] < quotedLoc[0]) {
			b.appendRing(buf[:authPlainLoc[0]])
			b.secretPlainFlow = b.lineFlowDepth > 0
			b.secretBlockIndent = b.lineIndent
			b.appendRing([]byte("[redacted]"))
			b.secretPlainScalar = true
			buf = buf[authPlainLoc[1]:]
			continue
		}
		if pemLoc != nil && (quotedLoc == nil || pemLoc[0] <= quotedLoc[0]) {
			b.appendRing(buf[:pemLoc[0]])
			b.appendRing([]byte("[redacted]"))
			b.inPEM = true
			buf = buf[pemLoc[1]:]
			continue
		}
		match := buf[quotedLoc[0]:quotedLoc[1]]
		quote := match[len(match)-1]
		if quote == '[' {
			b.appendRing(buf[:quotedLoc[0]])
			b.appendRing([]byte("[redacted]"))
			b.secretContainerOpen = '['
			b.secretContainerClose = ']'
			b.secretContainerDepth = 1
			b.secretContainerQuote = 0
			b.secretContainerEscaped = false
			buf = buf[quotedLoc[1]:]
			continue
		}
		switch quote {
		case '=', ':':
			if idx := bytes.IndexAny(match, `'"`); idx >= 0 {
				quote = match[idx]
			}
		}
		b.appendRing(buf[:quotedLoc[0]])
		b.appendRing([]byte("[redacted]"))
		b.secretQuote = quote
		b.secretEscaped = false
		b.secretStructured = isStructuredSecretStart(match)
		buf = buf[quotedLoc[1]:]
	}
	return nil
}

func consumeStructuredContainerBytes(buf []byte, open, close byte, depth *int, quote *byte, escaped *bool) (int, bool) {
	for i, c := range buf {
		if *quote != 0 {
			if *quote == '"' {
				if *escaped {
					*escaped = false
					continue
				}
				if c == '\\' {
					*escaped = true
					continue
				}
			}
			if c == *quote {
				*quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			*quote = c
		case open:
			*depth++
		case close:
			*depth--
			if *depth == 0 {
				return i + 1, true
			}
		}
	}
	return len(buf), false
}

func consumeQuotedSecretBytes(buf []byte, quote byte, escaped *bool) (int, bool) {
	for i, c := range buf {
		if quote == '"' {
			if *escaped {
				*escaped = false
				continue
			}
			if c == '\\' {
				*escaped = true
				continue
			}
		}
		if c == quote {
			return i + 1, true
		}
	}
	return len(buf), false
}

func isStructuredSecretStart(match []byte) bool {
	if len(match) < 2 {
		return false
	}
	last := match[len(match)-1]
	if last != '\'' && last != '"' {
		return false
	}
	prefix := bytes.TrimRight(match[:len(match)-1], " \t\r\n")
	return len(prefix) > 0 && prefix[len(prefix)-1] == ':'
}

func consumeSecretShellTail(buf []byte, escaped *bool, structured bool) (int, byte, bool) {
	for i, c := range buf {
		if *escaped {
			*escaped = false
			if c == '\n' || c == '\r' {
				return i, 0, true
			}
			continue
		}
		switch c {
		case '\'', '"':
			return i + 1, c, false
		case '\\':
			*escaped = true
		case ' ', '\t', '\n', '\r':
			return i, 0, true
		case ',', '}', ']':
			if structured {
				return i, 0, true
			}
		}
	}
	return len(buf), 0, false
}

func leadingIndent(buf []byte) int {
	i := 0
	for i < len(buf) && (buf[i] == ' ' || buf[i] == '\t') {
		i++
	}
	return i
}

func isRunnerSetupShellTraceLine(line []byte) bool {
	i := 0
	for i < len(line) && line[i] == '+' {
		i++
	}
	return i > 0 && i < len(line) && (line[i] == ' ' || line[i] == '\t')
}

func findRunnerSetupXMLCloseTag(buf []byte, tag string) int {
	tagLen := len(tag)
	for offset := 0; offset < len(buf); {
		idx := bytes.Index(buf[offset:], []byte("</"))
		if idx < 0 {
			return -1
		}
		pos := offset + idx + 2
		if pos+tagLen <= len(buf) && strings.EqualFold(string(buf[pos:pos+tagLen]), tag) {
			end := pos + tagLen
			for end < len(buf) && (buf[end] == ' ' || buf[end] == '\t' || buf[end] == '\r' || buf[end] == '\n') {
				end++
			}
			if end < len(buf) && buf[end] == '>' {
				return end + 1
			}
		}
		offset = pos
	}
	return -1
}

func (b *runnerSetupOutput) atPlainLineStart() bool {
	return !b.inPEM && b.secretXMLTag == "" && b.secretQuote == 0 && !b.secretTail && b.secretContainerDepth == 0 && !b.secretValuePending && !b.secretPlainScalar && !b.secretBlockActive && !b.secretBlockSkipLine
}

func (b *runnerSetupOutput) consumeShellTrace(buf []byte) []byte {
	for i, c := range buf {
		if b.shellTraceQuote != 0 {
			if b.shellTraceQuote == '"' {
				if b.shellTraceEscaped {
					b.shellTraceEscaped = false
					continue
				}
				if c == '\\' {
					b.shellTraceEscaped = true
					continue
				}
			}
			if c == b.shellTraceQuote {
				b.shellTraceQuote = 0
			}
			continue
		}
		if b.shellTraceEscaped {
			b.shellTraceEscaped = false
			if c == '\n' {
				b.inShellTrace = false
				return buf[i+1:]
			}
			continue
		}
		switch c {
		case '\\':
			b.shellTraceEscaped = true
		case '\'', '"':
			b.shellTraceQuote = c
		case '\n':
			b.inShellTrace = false
			return buf[i+1:]
		}
	}
	return nil
}

func isRunnerSetupPGPassPort(field []byte) bool {
	if len(field) == 1 && field[0] == '*' {
		return true
	}
	if len(field) == 0 || len(field) > 5 {
		return false
	}
	for _, c := range field {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func runnerSetupPGPassPrefixEnd(line []byte) int {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) || line[i] == '#' {
		return -1
	}
	for fieldIdx := range 4 {
		start := i
		for i < len(line) {
			if line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if line[i] == ':' {
				break
			}
			if line[i] == '\r' || line[i] == '\n' {
				return -1
			}
			if fieldIdx < 2 && (line[i] == ' ' || line[i] == '\t') {
				return -1
			}
			i++
		}
		if i >= len(line) || line[i] != ':' {
			return -1
		}
		field := line[start:i]
		if len(field) == 0 {
			return -1
		}
		if fieldIdx == 1 && !isRunnerSetupPGPassPort(field) {
			return -1
		}
		i++
	}
	rest := bytes.TrimRight(line[i:], "\r\n")
	if len(rest) == 0 || bytes.Equal(rest, []byte("[redacted]")) {
		return -1
	}
	return i
}

func runnerSetupPGPassLinePrefixEnd(line []byte) int {
	if prefixEnd := runnerSetupPGPassPrefixEnd(line); prefixEnd > 0 {
		return prefixEnd
	}
	if bytes.Count(line, []byte{':'}) < 4 {
		return -1
	}
	for i := 0; i < len(line); {
		if line[i] == ' ' || line[i] == '\t' {
			for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			continue
		}
		start := i
		if prefixEnd := runnerSetupPGPassPrefixEnd(line[start:]); prefixEnd > 0 {
			return start + prefixEnd
		}
		for i < len(line) && line[i] != ' ' && line[i] != '\t' {
			i++
		}
	}
	return -1
}

func newRunnerSetupOutput(env []string) *runnerSetupOutput {
	secrets := runnerSetupEnvSecrets(env)
	maxLen := 0
	if len(secrets) > 0 {
		maxLen = len(secrets[0])
	}
	return &runnerSetupOutput{
		envSecrets:      secrets,
		envSecretMaxLen: maxLen,
	}
}

func runnerSetupEnvSecrets(env []string) [][]byte {
	seen := make(map[string]struct{})
	var secrets [][]byte
	addValue := func(raw string) {
		for _, candidate := range []string{raw, strings.TrimSpace(raw)} {
			if strings.TrimSpace(candidate) == "" {
				continue
			}
			if _, ok := seen[candidate]; !ok {
				seen[candidate] = struct{}{}
				secrets = append(secrets, []byte(candidate))
			}
		}
		if strings.Contains(raw, "\n") {
			for line := range strings.SplitSeq(raw, "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}
				if _, ok := seen[trimmed]; !ok {
					seen[trimmed] = struct{}{}
					secrets = append(secrets, []byte(trimmed))
				}
			}
		}
	}
	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || val == "" {
			continue
		}
		if runnerSetupSecretEnvKey.MatchString(key) {
			addValue(val)
			continue
		}
		for _, loc := range runnerSetupURLCredentials.FindAllStringSubmatchIndex(val, -1) {
			if len(loc) < 4 {
				continue
			}
			userinfo := val[loc[3] : loc[1]-1]
			if _, pass, hasColon := strings.Cut(userinfo, ":"); hasColon {
				addValue(pass)
			} else {
				addValue(userinfo)
			}
		}
	}
	slices.SortFunc(secrets, func(a, b []byte) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return bytes.Compare(a, b)
	})
	return secrets
}

func isRunnerSetupIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func (b *runnerSetupOutput) redactEnvSecrets(line []byte) []byte {
	if len(b.envSecrets) == 0 || len(line) == 0 {
		return line
	}
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) > 0 {
		for _, secret := range b.envSecrets {
			if bytes.Equal(trimmed, secret) {
				if line[len(line)-1] == '\n' {
					return []byte("[redacted]\n")
				}
				return []byte("[redacted]")
			}
		}
	}
	var out []byte
	last := 0
	for i := 0; i < len(line); {
		matchedLen := 0
		for _, secret := range b.envSecrets {
			if len(secret) == 0 || i+len(secret) > len(line) {
				continue
			}
			if !bytes.HasPrefix(line[i:], secret) {
				continue
			}
			if len(secret) < 4 {
				if i > 0 && isRunnerSetupIdentByte(line[i-1]) {
					continue
				}
				if i+len(secret) < len(line) && isRunnerSetupIdentByte(line[i+len(secret)]) {
					continue
				}
			}
			matchedLen = len(secret)
			break
		}
		if matchedLen > 0 {
			out = append(out, line[last:i]...)
			out = append(out, "[redacted]"...)
			i += matchedLen
			last = i
			continue
		}
		i++
	}
	if out == nil {
		return line
	}
	return append(out, line[last:]...)
}

func (b *runnerSetupOutput) processLine(line []byte) {
	line = b.redactEnvSecrets(line)
	if !b.midLine {
		b.lineIndent = leadingIndent(line)
		if !b.inShellTrace && b.atPlainLineStart() && isRunnerSetupShellTraceLine(line) {
			b.inShellTrace = true
			b.shellTraceQuote = 0
			b.shellTraceEscaped = false
		} else if !b.inShellTrace && b.atPlainLineStart() {
			if prefixEnd := runnerSetupPGPassLinePrefixEnd(line); prefixEnd > 0 {
				b.appendRing(line[:prefixEnd])
				if len(line) > 0 && line[len(line)-1] == '\n' {
					b.appendRing([]byte("[redacted]\n"))
					b.lineFlowDepth = 0
					b.midLine = false
				} else {
					b.appendRing([]byte("[redacted]"))
					b.secretBlockSkipLine = true
				}
				return
			}
		}
	}
	rem := line
	if b.inShellTrace {
		rem = b.consumeShellTrace(rem)
	}
	if len(rem) > 0 {
		rem = b.consumeSecrets(rem)
	}
	if b.atPlainLineStart() && !b.inShellTrace && len(rem) > 0 {
		b.appendRing(rem)
	}
	if len(line) > 0 && line[len(line)-1] == '\n' {
		b.lineFlowDepth = 0
		b.midLine = false
	}
}

func (b *runnerSetupOutput) flushOversizedPending() {
	if !b.midLine {
		b.lineIndent = leadingIndent(b.pending)
		if !b.inShellTrace && b.atPlainLineStart() && isRunnerSetupShellTraceLine(b.pending) {
			b.inShellTrace = true
			b.shellTraceQuote = 0
			b.shellTraceEscaped = false
		} else if !b.inShellTrace && b.atPlainLineStart() {
			if prefixEnd := runnerSetupPGPassLinePrefixEnd(b.pending); prefixEnd > 0 {
				b.appendRing(b.pending[:prefixEnd])
				b.appendRing([]byte("[redacted]\n"))
				b.secretBlockSkipLine = true
				b.midLine = true
				b.pending = b.pending[:0]
				return
			}
		}
		b.midLine = true
	}
	rem := b.redactEnvSecrets(b.pending)
	if b.inShellTrace {
		rem = b.consumeShellTrace(rem)
	}
	if len(rem) > 0 {
		rem = b.consumeSecrets(rem)
	}
	if len(rem) <= runnerSetupOutputLimit {
		b.pending = append(b.pending[:0], rem...)
		return
	}
	overlap := max(runnerSetupPEMMarkerOverlap, b.envSecretMaxLen)
	if overlap >= len(rem) {
		overlap = runnerSetupPEMMarkerOverlap
	}
	flush := len(rem) - overlap
	if b.atPlainLineStart() && !b.inShellTrace {
		b.appendRing(rem[:flush])
	}
	b.pending = append(b.pending[:0], rem[flush:]...)
}

func (b *runnerSetupOutput) updateLineFlowDepth(p []byte) {
	if idx := bytes.LastIndexByte(p, '\n'); idx >= 0 {
		b.lineFlowDepth = 0
		p = p[idx+1:]
	}
	for _, c := range p {
		switch c {
		case '{', '[':
			b.lineFlowDepth++
		case '}', ']':
			if b.lineFlowDepth > 0 {
				b.lineFlowDepth--
			}
		}
	}
}

func (b *runnerSetupOutput) appendRing(p []byte) {
	if len(p) == 0 {
		return
	}
	b.updateLineFlowDepth(p)
	if len(p) > runnerSetupOutputLimit {
		b.data = append(b.data[:0], p[len(p)-runnerSetupOutputLimit:]...)
		b.truncated = true
		return
	}
	if overflow := len(b.data) + len(p) - runnerSetupOutputLimit; overflow > 0 {
		copy(b.data, b.data[overflow:])
		b.data = b.data[:len(b.data)-overflow]
		b.truncated = true
	}
	b.data = append(b.data, p...)
}

func (b *runnerSetupOutput) String() string {
	b.mu.Lock()
	snap := runnerSetupOutput{
		data:                   append([]byte(nil), b.data...),
		pending:                append([]byte(nil), b.pending...),
		envSecrets:             b.envSecrets,
		envSecretMaxLen:        b.envSecretMaxLen,
		inPEM:                  b.inPEM,
		secretXMLTag:           b.secretXMLTag,
		inShellTrace:           b.inShellTrace,
		shellTraceQuote:        b.shellTraceQuote,
		shellTraceEscaped:      b.shellTraceEscaped,
		secretQuote:            b.secretQuote,
		secretEscaped:          b.secretEscaped,
		secretTail:             b.secretTail,
		secretStructured:       b.secretStructured,
		secretContainerOpen:    b.secretContainerOpen,
		secretContainerClose:   b.secretContainerClose,
		secretContainerDepth:   b.secretContainerDepth,
		secretContainerQuote:   b.secretContainerQuote,
		secretContainerEscaped: b.secretContainerEscaped,
		secretHeaderRecord:     b.secretHeaderRecord,
		secretTupleState:       b.secretTupleState,
		secretValuePending:     b.secretValuePending,
		secretPlainScalar:      b.secretPlainScalar,
		secretPlainFlow:        b.secretPlainFlow,
		secretBlockActive:      b.secretBlockActive,
		secretBlockSkipLine:    b.secretBlockSkipLine,
		secretBlockIndent:      b.secretBlockIndent,
		lineIndent:             b.lineIndent,
		lineFlowDepth:          b.lineFlowDepth,
		midLine:                b.midLine,
		truncated:              b.truncated,
	}
	b.mu.Unlock()
	if len(snap.pending) > 0 {
		snap.processLine(snap.pending)
		snap.pending = nil
	}
	if len(snap.data) == 0 {
		if snap.truncated {
			return "[output truncated]"
		}
		return ""
	}
	raw := snap.data
	if snap.truncated {
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			raw = raw[idx+1:]
		} else {
			raw = nil
		}
		if len(raw) == 0 {
			return "[output truncated]"
		}
		return "[output truncated]\n" + string(raw)
	}
	return string(raw)
}

func sanitizeRunnerSetupOutput(raw string) string {
	redacted := runnerSetupURLCredentials.ReplaceAllString(raw, "${1}[redacted]@")
	return runnerauth.SanitizeProblem(runnerauth.Problem{ErrorOutput: redacted}).ErrorOutput
}

func extractRunnerSetupHookDiagnostic(sanitized string) string {
	if sanitized == "" {
		return ""
	}
	truncated := false
	if sanitized == "[output truncated]" {
		return "[output truncated]"
	}
	if rest, ok := strings.CutPrefix(sanitized, "[output truncated]\n"); ok {
		truncated = true
		sanitized = rest
	}
	var kept []string
	seen := make(map[string]struct{})
	for rawLine := range strings.SplitSeq(sanitized, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" {
			continue
		}
		diag := extractRunnerSetupHookLine(line)
		if diag == "" {
			continue
		}
		if _, dup := seen[diag]; dup {
			continue
		}
		seen[diag] = struct{}{}
		kept = append(kept, diag)
	}
	if len(kept) == 0 {
		if truncated {
			return "[output truncated]"
		}
		return ""
	}
	const truncPrefix = "[output truncated]\n"
	if !truncated {
		if joined := strings.Join(kept, "\n"); len(joined) <= runnerSetupOutputLimit {
			return joined
		}
	}
	limit := runnerSetupOutputLimit - len(truncPrefix)
	var out []string
	total := 0
	for i := len(kept) - 1; i >= 0; i-- {
		add := len(kept[i])
		if len(out) > 0 {
			add++
		}
		if total+add > limit {
			break
		}
		out = append(out, kept[i])
		total += add
	}
	slices.Reverse(out)
	if len(out) == 0 {
		return "[output truncated]"
	}
	return truncPrefix + strings.Join(out, "\n")
}

func extractRunnerSetupHookLine(line string) string {
	if loc := runnerSetupDiagnosticCode.FindStringIndex(line); loc != nil {
		code := line[loc[0]:loc[1]]
		prefix := ""
		if strings.HasSuffix(strings.TrimSpace(line[:loc[0]]), "Error:") {
			prefix = "Error: "
		}
		rest := line[loc[1]:]
		hasColon := strings.HasPrefix(rest, ":")
		rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
		if fields := strings.Fields(rest); len(fields) > 0 {
			if safePath := runnerSetupSafeRelPath(fields[0]); safePath != "" {
				if hasColon {
					return prefix + code + ": " + safePath
				}
				return prefix + code + " " + safePath
			}
		}
		return prefix + code
	}

	for _, phrase := range []string{"Cannot find module", "Cannot find package"} {
		if idx := strings.Index(line, phrase); idx >= 0 {
			rest := strings.TrimSpace(line[idx+len(phrase):])
			if fields := strings.Fields(rest); len(fields) > 0 {
				if safePath := runnerSetupSafeRelPath(fields[0]); safePath != "" {
					return phrase + " " + safePath
				}
			}
			return phrase
		}
	}

	for _, phrase := range []string{"No such file or directory", "Permission denied"} {
		if idx := strings.Index(line, phrase); idx >= 0 {
			if safePath := runnerSetupColonPrefixPath(line[:idx]); safePath != "" {
				return safePath + ": " + phrase
			}
			return phrase
		}
	}

	if strings.Contains(line, "command not found") {
		return "command not found"
	}
	if idx := strings.Index(line, ": not found"); idx >= 0 {
		if safePath := runnerSetupColonPrefixPath(line[:idx]); safePath != "" {
			return safePath + ": not found"
		}
		return "not found"
	}

	lower := strings.ToLower(line)
	for _, phrase := range []string{
		"Exec format error",
		"No space left on device",
		"Cannot allocate memory",
		"out of memory",
		"Connection refused",
		"Connection timed out",
		"Could not resolve host",
		"Temporary failure in name resolution",
		"TLS handshake timeout",
		"certificate has expired",
		"self-signed certificate",
	} {
		if strings.Contains(lower, strings.ToLower(phrase)) {
			return phrase
		}
	}

	if match := runnerSetupDiagnosticClass.FindStringSubmatch(line); len(match) == 2 {
		return match[1]
	}
	if match := runnerSetupDiagnosticHTTP.FindStringSubmatch(line); len(match) == 2 {
		return "HTTP " + match[1]
	}
	return ""
}

func runnerSetupColonPrefixPath(before string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(before), ":")
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndexByte(trimmed, ':'); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	return runnerSetupSafeRelPath(trimmed)
}

func runnerSetupSafeRelPath(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`+"`"+`,;:)`)
	s = strings.TrimPrefix(s, "./")
	if s == "" || len(s) > 128 {
		return ""
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") || strings.Contains(s, "..") {
		return ""
	}
	if !runnerSetupSafePathChars.MatchString(s) {
		return ""
	}
	if runnerSetupSecretPathFragment.MatchString(s) {
		return ""
	}
	if strings.Contains(s, "/") {
		for seg := range strings.SplitSeq(s, "/") {
			if seg == "" || seg == "." || seg == ".." {
				return ""
			}
		}
		return s
	}
	if runnerSetupSafePathExtension.MatchString(s) || s == "Makefile" {
		return s
	}
	return ""
}

type runnerSetupTailBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (b *runnerSetupTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if n == 0 || b.limit <= 0 {
		return n, nil
	}
	if n >= b.limit {
		b.data = append(b.data[:0], p[n-b.limit:]...)
		return n, nil
	}
	if overflow := len(b.data) + n - b.limit; overflow > 0 {
		copy(b.data, b.data[overflow:])
		b.data = b.data[:len(b.data)-overflow]
	}
	b.data = append(b.data, p...)
	return n, nil
}

func (b *runnerSetupTailBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.data...)
}

func formatRunnerSetupGitTailError(ctx context.Context, env, args []string, err error, raw []byte) error {
	out := newRunnerSetupOutput(env)
	out.append(raw)
	return formatRunnerSetupGitError(ctx, args, err, out.String())
}

func runRunnerSetupGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append([]string{"git", "-C", dir}, args...)
	cmd.WaitDelay = workflowGitWaitDelay
	cmd.Env = runnerSetupGitEnv()
	output := &runnerSetupTailBuffer{limit: runnerSetupGitOutputBufferLimit}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Run(); err != nil {
		return formatRunnerSetupGitTailError(ctx, cmd.Env, args, err, output.Bytes())
	}
	return nil
}

func runRunnerSetupGitCommand(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append([]string{"git"}, args...)
	cmd.WaitDelay = workflowGitWaitDelay
	if len(env) > 0 {
		cmd.Env = env
	} else {
		cmd.Env = runnerSetupGitEnv()
	}
	var stdout bytes.Buffer
	stderr := &runnerSetupTailBuffer{limit: runnerSetupGitOutputBufferLimit}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, formatRunnerSetupGitTailError(ctx, cmd.Env, args, err, stderr.Bytes())
	}
	return stdout.Bytes(), nil
}

func runnerSetupGitEnv(extra ...string) []string {
	base := os.Environ()
	env := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_IMPLICIT_WORK_TREE",
			"GIT_INDEX_FILE",
			"GIT_COMMON_DIR",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_REPLACE_REF_BASE",
			"GIT_GRAFT_FILE",
			"GIT_NAMESPACE",
			"GIT_SUPER_PREFIX",
			"GIT_PREFIX",
			"GIT_SHALLOW_FILE":
			continue
		}
		env = append(env, entry)
	}
	return append(env, extra...)
}

func runnerSetupGitEnvWithIndex(indexPath string) []string {
	return runnerSetupGitEnv("GIT_INDEX_FILE=" + indexPath)
}

func runRunnerSetupGitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append([]string{"git", "-C", dir}, args...)
	cmd.WaitDelay = workflowGitWaitDelay
	cmd.Env = runnerSetupGitEnv()
	var stdout bytes.Buffer
	stderr := &runnerSetupTailBuffer{limit: runnerSetupGitOutputBufferLimit}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, formatRunnerSetupGitTailError(ctx, cmd.Env, args, err, stderr.Bytes())
	}
	return stdout.Bytes(), nil
}

func formatRunnerSetupGitError(ctx context.Context, args []string, err error, rawOutput string) error {
	op := runnerSetupGitOp(args)
	joined := errors.Join(err, ctx.Err())
	detail := classifyRunnerSetupGitFailure(sanitizeRunnerSetupOutput(rawOutput))
	switch {
	case op != "" && detail != "":
		return fmt.Errorf("git %s: %w: %s", op, joined, detail)
	case op != "":
		return fmt.Errorf("git %s: %w", op, joined)
	case detail != "":
		return fmt.Errorf("git: %w: %s", joined, detail)
	default:
		return fmt.Errorf("git: %w", joined)
	}
}

type runnerSetupGitFailurePattern struct {
	label string
	match func(lower string) bool
}

var runnerSetupGitFailurePatterns = []runnerSetupGitFailurePattern{
	{
		label: "external filter failed",
		match: func(lower string) bool {
			return strings.Contains(lower, "external filter") ||
				strings.Contains(lower, "smudge filter") ||
				strings.Contains(lower, "clean filter") ||
				strings.Contains(lower, "filter process")
		},
	},
	{
		label: "authentication failed",
		match: func(lower string) bool {
			return strings.Contains(lower, "authentication failed") ||
				strings.Contains(lower, "could not read username") ||
				strings.Contains(lower, "could not read password") ||
				strings.Contains(lower, "terminal prompts disabled")
		},
	},
	{
		label: "could not read from remote repository",
		match: func(lower string) bool {
			return strings.Contains(lower, "could not read from remote repository")
		},
	},
	{
		label: "remote repository not found",
		match: func(lower string) bool {
			return strings.Contains(lower, "repository not found") ||
				strings.Contains(lower, "does not appear to be a git repository")
		},
	},
	{
		label: "remote transport failed",
		match: func(lower string) bool {
			return strings.Contains(lower, "unable to access") ||
				strings.Contains(lower, "could not resolve host") ||
				strings.Contains(lower, "failed to connect") ||
				strings.Contains(lower, "connection refused") ||
				strings.Contains(lower, "connection timed out") ||
				strings.Contains(lower, "connection reset")
		},
	},
	{
		label: "remote protocol error",
		match: func(lower string) bool {
			return strings.Contains(lower, "protocol error") ||
				strings.Contains(lower, "unexpected disconnect") ||
				strings.Contains(lower, "early eof") ||
				strings.Contains(lower, "the remote end hung up unexpectedly")
		},
	},
	{
		label: "not a git repository",
		match: func(lower string) bool {
			return strings.Contains(lower, "not a git repository")
		},
	},
	{
		label: "dubious repository ownership",
		match: func(lower string) bool {
			return strings.Contains(lower, "dubious ownership")
		},
	},
	{
		label: "invalid revision or ref",
		match: func(lower string) bool {
			return strings.Contains(lower, "not a valid object name") ||
				strings.Contains(lower, "needed a single revision") ||
				strings.Contains(lower, "bad revision") ||
				strings.Contains(lower, "unknown revision") ||
				strings.Contains(lower, "ambiguous argument")
		},
	},
	{
		label: "path not found in revision",
		match: func(lower string) bool {
			return strings.Contains(lower, "does not exist in") ||
				strings.Contains(lower, "exists on disk, but not in") ||
				(strings.Contains(lower, "pathspec") && strings.Contains(lower, "did not match"))
		},
	},
	{
		label: "missing or corrupt git object",
		match: func(lower string) bool {
			return strings.Contains(lower, "bad object") ||
				strings.Contains(lower, "invalid object") ||
				strings.Contains(lower, "missing blob") ||
				strings.Contains(lower, "missing tree") ||
				strings.Contains(lower, "corrupt")
		},
	},
	{
		label: "branch already checked out in another worktree",
		match: func(lower string) bool {
			return strings.Contains(lower, "already checked out") ||
				strings.Contains(lower, "already used by worktree")
		},
	},
	{
		label: "worktree path already registered",
		match: func(lower string) bool {
			return strings.Contains(lower, "already exists") &&
				(strings.Contains(lower, "worktree") || strings.Contains(lower, "already registered"))
		},
	},
	{
		label: "repository lock file exists",
		match: func(lower string) bool {
			return strings.Contains(lower, "index.lock") ||
				strings.Contains(lower, "another git process seems to be running") ||
				(strings.Contains(lower, "unable to create") && strings.Contains(lower, ".lock"))
		},
	},
	{
		label: "permission denied",
		match: func(lower string) bool {
			return strings.Contains(lower, "permission denied")
		},
	},
	{
		label: "no space left on device",
		match: func(lower string) bool {
			return strings.Contains(lower, "no space left on device")
		},
	},
	{
		label: "checkout failed",
		match: func(lower string) bool {
			return strings.Contains(lower, "unable to checkout") ||
				strings.Contains(lower, "could not reset index file") ||
				strings.Contains(lower, "cannot create directory")
		},
	},
	{
		label: "failed to start git subprocess",
		match: func(lower string) bool {
			return strings.Contains(lower, "unable to fork") ||
				strings.Contains(lower, "cannot spawn")
		},
	},
	{
		label: "invalid git config",
		match: func(lower string) bool {
			return strings.Contains(lower, "bad config") ||
				strings.Contains(lower, "unable to read config")
		},
	},
}

func classifyRunnerSetupGitFailure(sanitized string) string {
	if sanitized == "" {
		return ""
	}
	lower := strings.ToLower(sanitized)
	var labels []string
	for _, pattern := range runnerSetupGitFailurePatterns {
		if pattern.match(lower) {
			labels = append(labels, pattern.label)
			if len(labels) == 3 {
				break
			}
		}
	}
	return strings.Join(labels, "; ")
}

func runnerSetupGitOp(args []string) string {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-c", "-C", "--git-dir", "--work-tree", "--namespace", "--config-env":
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-") {
			continue
		}
		return args[i]
	}
	return ""
}

type RunnerSetup struct {
	runnerID string
	store    store.ProjectRunnerSetupStore
	logger   *slog.Logger
	mu       sync.Mutex
	projects map[string]*sync.Mutex
}

func NewRunnerSetup(runnerID string, localStore store.ProjectRunnerSetupStore, logger *slog.Logger) *RunnerSetup {
	if logger == nil {
		logger = slog.Default()
	}
	return &RunnerSetup{runnerID: runnerID, store: localStore, logger: logger, projects: make(map[string]*sync.Mutex)}
}

func (s *RunnerSetup) Prepare(ctx context.Context, cfg globalconfig.Project) (err error) {
	s.mu.Lock()
	lock := s.projects[cfg.ID]
	if lock == nil {
		lock = &sync.Mutex{}
		s.projects[cfg.ID] = lock
	}
	s.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	defer func() {
		if err != nil {
			s.logger.Error("runner project setup failed", "runner_id", s.runnerID, "project_id", cfg.ID, "attribution", "instance", "error", err)
		}
	}()
	workflow, err := LoadWorkflowContext(ctx, cfg)
	if errors.Is(err, workflowconfig.ErrNoProjectDefinition) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load runner project setup: %w", err)
	}
	hooks := workflow.Config.Hooks
	if hooks.RunnerSetup == "" {
		return nil
	}
	if s.runnerID == "" {
		return errors.New("runner project setup requires a runner identity")
	}
	if !filepath.IsLocal(hooks.RunnerSetup) {
		return errors.New("runner project setup requires a repository-relative file path")
	}

	useWorkflowRef := strings.TrimSpace(cfg.WorkflowRef) != ""
	useRevisionCheckout := useWorkflowRef
	repoDir := cfg.Workdir
	var (
		content            []byte
		hashRoot           string
		hashRevision       string
		marker             string
		managedMarkerName  string
		gitCommonDir       string
		sourceCheckoutRoot string
		managedWorktreeDir string
		execDir            string
		cleanup            func()
		preserveCheckout   bool
	)
	if useWorkflowRef {
		hashRevision = workflow.Definition.Revision
		gitCommonDir, err = runnerSetupGitCommonDir(ctx, repoDir)
		if err != nil {
			return fmt.Errorf("resolve runner project repository: %w", err)
		}
		sourceCheckoutRoot = runnerSetupCheckoutRoot(ctx, repoDir)
		content, err = readRunnerSetupFromRevision(ctx, sourceCheckoutRoot, gitCommonDir, workflow.Definition.Revision, hooks.RunnerSetup)
		if err != nil {
			return fmt.Errorf("read runner project setup from workflow ref: %w", err)
		}
	} else {
		sourceDir, err := runnerSetupLocalSourceDir(ctx, cfg, workflow.Config, hooks.RunnerSetup)
		if err != nil {
			return err
		}
		hasGitEntry := runnerSetupFindGitEntryRoot(sourceDir) != ""
		commonDir, commonErr := runnerSetupGitCommonDir(ctx, sourceDir)
		if hasGitEntry || commonErr == nil {
			if commonErr != nil {
				return fmt.Errorf("resolve runner project repository: %w", commonErr)
			}
			headOut, headErr := runRunnerSetupGitOutput(ctx, sourceDir, "rev-parse", "--verify", "HEAD^{commit}")
			if headErr == nil {
				headRev := strings.TrimSpace(string(headOut))
				if headRev == "" {
					return errors.New("resolve runner project revision: empty revision")
				}
				checkoutRoot := runnerSetupCheckoutRoot(ctx, sourceDir)
				revContent, revErr := readRunnerSetupFromRevision(ctx, checkoutRoot, commonDir, headRev, hooks.RunnerSetup)
				if revErr != nil {
					return fmt.Errorf("read runner project setup from revision: %w", revErr)
				}
				useRevisionCheckout = true
				repoDir = sourceDir
				sourceCheckoutRoot = checkoutRoot
				gitCommonDir = commonDir
				hashRevision = headRev
				content = revContent
			} else {
				gitDir, gitDirErr := runnerSetupGitDir(ctx, sourceDir)
				if gitDirErr != nil || gitDir != commonDir || !runnerSetupIsUnbornBranch(ctx, sourceDir) {
					return fmt.Errorf("resolve runner project revision: %w", headErr)
				}
				if s.store != nil {
					marker = runnerSetupMarkerForOwner(gitDir, s.runnerID, cfg.ID)
				}
			}
		}
		if !useRevisionCheckout {
			execDir, content, err = runnerSetupLocalContent(sourceDir, hooks.RunnerSetup)
			if err != nil {
				return err
			}
			hashRoot = filepath.Clean(sourceDir)
		}
	}
	if useRevisionCheckout {
		managedWorktreeDir = runnerSetupManagedWorktreeDir(gitCommonDir, s.runnerID, cfg.ID)
		if s.store != nil {
			managedMarkerName = runnerSetupManagedMarkerName(s.runnerID, cfg.ID)
		}
		hashRoot = filepath.Clean(managedWorktreeDir)
	}

	hash := runnerSetupHash(hooks.Shell, hashRoot, hashRevision, content)
	if s.store != nil {
		previous, err := s.store.ProjectRunnerSetupHash(ctx, s.runnerID, cfg.ID)
		if err != nil {
			return err
		}
		if useRevisionCheckout {
			if previous == hash && runnerSetupManagedCheckoutReady(ctx, managedWorktreeDir, gitCommonDir, hashRevision, hooks.RunnerSetup, managedMarkerName, hash, s.logger) {
				return nil
			}
		} else if previous == hash && runnerSetupMarkerMatches(marker, hash) {
			return nil
		}
		if err := s.store.SetProjectRunnerSetupHash(ctx, s.runnerID, cfg.ID, ""); err != nil {
			return err
		}
	}

	execContent := content
	if useRevisionCheckout {
		execDir, execContent, cleanup, err = prepareRunnerSetupRevisionCheckout(ctx, repoDir, sourceCheckoutRoot, gitCommonDir, managedWorktreeDir, hashRevision, hooks.RunnerSetup, s.logger)
		if err != nil {
			return err
		}
		defer func() {
			if !preserveCheckout {
				cleanup()
			}
		}()
	}

	setupCtx, cancel := context.WithTimeout(ctx, time.Duration(hooks.TimeoutMS)*time.Millisecond)
	defer cancel()
	cmd := commandshell.Command(setupCtx, string(execContent), hooks.Shell)
	procgroup.Configure(setupCtx, cmd)
	cmd.Dir = execDir
	cmd.Env = runnerSetupGitEnv()
	cmd.WaitDelay = time.Second
	output := newRunnerSetupOutput(cmd.Env)
	cmd.Stdout = output
	cmd.Stderr = output
	scriptLabel := runnerSetupSafePathLabel(hooks.RunnerSetup)
	s.logger.Info("running runner project setup", "runner_id", s.runnerID, "project_id", cfg.ID, "script", scriptLabel, "content_hash", hash)
	err = procgroup.Start(cmd)
	if err == nil {
		err = procgroup.Wait(cmd)
	}
	if err != nil {
		if setupCtx.Err() != nil {
			err = setupCtx.Err()
		}
		if detail := extractRunnerSetupHookDiagnostic(sanitizeRunnerSetupOutput(output.String())); detail != "" {
			return fmt.Errorf("runner project setup %s: %w: %s", scriptLabel, err, detail)
		}
		return fmt.Errorf("runner project setup %s: %w", scriptLabel, err)
	}
	if useRevisionCheckout {
		if managedMarkerName != "" {
			if err := writeRunnerSetupManagedMarker(execDir, managedMarkerName, hash); err != nil {
				return fmt.Errorf("record runner project setup in checkout: %w", err)
			}
		}
	} else if marker != "" {
		if err := os.WriteFile(marker, []byte(hash), 0o600); err != nil {
			return fmt.Errorf("record runner project setup in checkout: %w", err)
		}
	}
	if s.store != nil {
		if err := s.store.SetProjectRunnerSetupHash(ctx, s.runnerID, cfg.ID, hash); err != nil {
			return err
		}
	}
	preserveCheckout = true
	s.logger.Info("runner project setup completed", "runner_id", s.runnerID, "project_id", cfg.ID, "content_hash", hash)
	return nil
}

func runnerSetupGitCommonDir(ctx context.Context, dir string) (string, error) {
	output, err := runRunnerSetupGitOutput(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir := strings.TrimSpace(string(output))
	if commonDir == "" {
		return "", errors.New("empty git common directory")
	}
	if resolved, err := filepath.EvalSymlinks(commonDir); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(commonDir), nil
}

func runnerSetupGitDir(ctx context.Context, dir string) (string, error) {
	output, err := runRunnerSetupGitOutput(ctx, dir, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return "", err
	}
	gitDir := strings.TrimSpace(string(output))
	if gitDir == "" {
		return "", errors.New("empty git directory")
	}
	if resolved, err := filepath.EvalSymlinks(gitDir); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(gitDir), nil
}

func runnerSetupGitToplevel(ctx context.Context, dir string) (string, error) {
	output, err := runRunnerSetupGitOutput(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func runnerSetupCheckoutRoot(ctx context.Context, dir string) string {
	topLevel, err := runnerSetupGitToplevel(ctx, dir)
	if err != nil || topLevel == "" {
		return ""
	}
	return filepath.Clean(topLevel)
}

func runnerSetupSafePathLabel(raw string) string {
	s := filepath.ToSlash(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "./")
	if s == "" || len(s) > 128 {
		return "[redacted]"
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") || strings.Contains(s, "..") {
		return "[redacted]"
	}
	if !runnerSetupSafePathChars.MatchString(s) || runnerSetupSecretPathFragment.MatchString(s) {
		return "[redacted]"
	}
	for seg := range strings.SplitSeq(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "[redacted]"
		}
	}
	if sanitizeRunnerSetupOutput(s) != s {
		return "[redacted]"
	}
	return s
}

type runnerSetupTreeEntry struct {
	mode string
	kind string
	oid  string
}

func runnerSetupIsUnbornBranch(ctx context.Context, dir string) bool {
	symOut, err := runRunnerSetupGitOutput(ctx, dir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return false
	}
	ref := strings.TrimSpace(string(symOut))
	if !strings.HasPrefix(ref, "refs/heads/") {
		return false
	}
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = []string{"git", "-C", dir, "rev-parse", "--verify", "--quiet", ref}
	cmd.WaitDelay = workflowGitWaitDelay
	cmd.Env = runnerSetupGitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil || ctx.Err() != nil {
		return false
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		return false
	}
	return len(bytes.TrimSpace(stdout.Bytes())) == 0 && len(bytes.TrimSpace(stderr.Bytes())) == 0
}

func lookupRunnerSetupTreeEntry(ctx context.Context, gitDir, revision, treePath string) (runnerSetupTreeEntry, bool, error) {
	output, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+gitDir, "--literal-pathspecs", "ls-tree", "--full-tree", "-z", revision, "--", treePath)
	if err != nil {
		return runnerSetupTreeEntry{}, false, err
	}
	if len(output) == 0 {
		return runnerSetupTreeEntry{}, false, nil
	}
	record := output
	if idx := bytes.IndexByte(record, 0); idx >= 0 {
		record = record[:idx]
	}
	meta, name, ok := bytes.Cut(record, []byte{'\t'})
	if !ok || string(name) != treePath {
		return runnerSetupTreeEntry{}, false, nil
	}
	fields := strings.Fields(string(meta))
	if len(fields) != 3 {
		return runnerSetupTreeEntry{}, false, fmt.Errorf("unexpected git tree entry for %s", runnerSetupSafePathLabel(treePath))
	}
	return runnerSetupTreeEntry{mode: fields[0], kind: fields[1], oid: fields[2]}, true, nil
}

func readRunnerSetupFromRevision(ctx context.Context, repoDir, gitDir, revision, script string) ([]byte, error) {
	return readRunnerSetupFromGitDir(ctx, repoDir, gitDir, revision, script, script, 0)
}

func readRunnerSetupFromGitDir(ctx context.Context, sourceDir, gitDir, revision, subPath, script string, hops int) ([]byte, error) {
	safeScript := runnerSetupSafePathLabel(script)
	relPath := path.Clean(filepath.ToSlash(subPath))
	if relPath == "" || relPath == "." || strings.HasPrefix(relPath, "/") || relPath == ".." || strings.HasPrefix(relPath, "../") {
		return nil, errors.New("runner project setup must remain inside the repository")
	}

	if entry, ok, err := lookupRunnerSetupTreeEntry(ctx, gitDir, revision, relPath); err != nil {
		return nil, err
	} else if ok && entry.kind == "blob" && entry.mode != "120000" {
		return runRunnerSetupGitCommand(ctx, nil, "--git-dir="+gitDir, "cat-file", "blob", entry.oid)
	}

	resolved := make([]string, 0, 8)
	remaining := strings.Split(relPath, "/")

	for len(remaining) > 0 {
		comp := remaining[0]
		remaining = remaining[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(resolved) == 0 {
				return nil, errors.New("runner project setup must remain inside the repository")
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}

		candidate := strings.Join(append(resolved, comp), "/")
		entry, ok, err := lookupRunnerSetupTreeEntry(ctx, gitDir, revision, candidate)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("runner project setup %s not found in revision %s", safeScript, revision)
		}

		if entry.mode == "120000" {
			hops++
			if hops > runnerSetupMaxSymlinkHops {
				return nil, fmt.Errorf("resolve runner project setup %s: too many symbolic links", safeScript)
			}
			targetBytes, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+gitDir, "cat-file", "blob", entry.oid)
			if err != nil {
				return nil, err
			}
			target := string(targetBytes)
			if target == "" || strings.HasPrefix(target, "/") {
				return nil, errors.New("runner project setup must remain inside the repository")
			}
			if strings.HasSuffix(target, "/") && !hasRemainingPathComponents(remaining) {
				return nil, fmt.Errorf("runner project setup %s must be a file", safeScript)
			}
			targetParts := strings.Split(target, "/")
			next := make([]string, 0, len(targetParts)+len(remaining))
			next = append(next, targetParts...)
			next = append(next, remaining...)
			remaining = next
			continue
		}

		if !hasRemainingPathComponents(remaining) {
			if entry.kind != "blob" {
				return nil, fmt.Errorf("runner project setup %s must be a file", safeScript)
			}
			return runRunnerSetupGitCommand(ctx, nil, "--git-dir="+gitDir, "cat-file", "blob", entry.oid)
		}

		if entry.mode == "160000" && entry.kind == "commit" {
			namesByPath := runnerSetupSubmoduleNamesByPath(ctx, gitDir, revision)
			subGitDir, _ := resolveRunnerSetupSubmoduleGitDir(ctx, sourceDir, gitDir, namesByPath[candidate], candidate, entry.oid)
			if subGitDir == "" {
				return nil, fmt.Errorf("submodule %q commit %s is unavailable in local repository", runnerSetupSafePathLabel(candidate), entry.oid)
			}
			subSourceDir := ""
			if sourceDir != "" {
				if relOS := filepath.FromSlash(candidate); filepath.IsLocal(relOS) {
					subSourceDir = filepath.Join(sourceDir, relOS)
				}
			}
			return readRunnerSetupFromGitDir(ctx, subSourceDir, subGitDir, entry.oid, strings.Join(remaining, "/"), script, hops)
		}

		if entry.kind != "tree" {
			return nil, fmt.Errorf("runner project setup %s has non-directory path component %s", safeScript, runnerSetupSafePathLabel(candidate))
		}
		resolved = append(resolved, comp)
	}

	return nil, fmt.Errorf("runner project setup %s must be a file", safeScript)
}

func hasRemainingPathComponents(parts []string) bool {
	for _, p := range parts {
		if p != "" && p != "." {
			return true
		}
	}
	return false
}

func runnerSetupHash(shell, hashRoot, revision string, content []byte) string {
	digest := sha256.Sum256(append([]byte(shell+"\x00"+hashRoot+"\x00"+revision+"\x00"), content...))
	return hex.EncodeToString(digest[:])
}

func runnerSetupOwnerKey(runnerID, projectID string) string {
	sum := sha256.Sum256([]byte(runnerID + "\x00" + projectID))
	return hex.EncodeToString(sum[:8])
}

func runnerSetupManagedWorktreeDir(gitCommonDir, runnerID, projectID string) string {
	return filepath.Join(gitCommonDir, "detent-runner-setup-"+runnerSetupOwnerKey(runnerID, projectID))
}

func prepareRunnerSetupRevisionCheckout(ctx context.Context, repoDir, sourceCheckoutRoot, gitCommonDir, worktreeDir, revision, script string, logger *slog.Logger) (string, []byte, func(), error) {
	unlock, err := runnerSetupSourceLock(ctx, gitCommonDir)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", nil, nil, fmt.Errorf("lock runner project repository: %w", err)
		}
		return "", nil, nil, fmt.Errorf("lock runner project repository: %s", sanitizeRunnerSetupOutput(err.Error()))
	}
	retiredDir, detachErr := detachRunnerSetupWorktreeLocked(ctx, worktreeDir, gitCommonDir, "", logger)
	var addErr error
	var worktreeAdminDir string
	if detachErr == nil {
		addErr = runRunnerSetupGit(ctx, repoDir, "-c", "core.hooksPath="+os.DevNull, "-c", "core.sparseCheckout=false", "worktree", "add", "--no-checkout", "--detach", worktreeDir, revision)
		if addErr == nil {
			worktreeAdminDir = runnerSetupWorktreeAdminDir(ctx, worktreeDir, gitCommonDir, logger)
		}
	}
	unlock()
	removeRetiredRunnerSetupWorktree(retiredDir, logger)
	if detachErr != nil {
		return "", nil, nil, fmt.Errorf("prepare runner project setup checkout: %w", detachErr)
	}
	if addErr != nil {
		return "", nil, nil, fmt.Errorf("prepare runner project setup checkout: %w", addErr)
	}

	cleanup := func() {
		cleanupManagedRunnerSetupWorktree(ctx, worktreeDir, gitCommonDir, worktreeAdminDir, logger)
	}

	var resetErr error
	if worktreeAdminDir != "" {
		resetEnv := runnerSetupGitEnvWithIndex(filepath.Join(worktreeAdminDir, "index"))
		_, resetErr = runRunnerSetupGitCommand(ctx, resetEnv, "-C", worktreeDir, "--git-dir="+worktreeAdminDir, "--work-tree="+worktreeDir, "-c", "core.hooksPath="+os.DevNull, "-c", "core.sparseCheckout=false", "reset", "--hard", revision)
	} else {
		resetErr = runRunnerSetupGit(ctx, worktreeDir, "-c", "core.hooksPath="+os.DevNull, "-c", "core.sparseCheckout=false", "reset", "--hard", revision)
	}
	if resetErr != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("prepare runner project setup checkout: %w", resetErr)
	}

	ancestors := map[runnerSetupSubmoduleVisitKey]struct{}{
		{gitDir: runnerSetupCanonicalPath(gitCommonDir), oid: revision}: {},
	}
	if err := materializeRunnerSetupSubmodules(ctx, sourceCheckoutRoot, gitCommonDir, worktreeDir, revision, ancestors); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("materialize runner project setup submodules: %w", err)
	}

	resolvedRoot, scriptContent, err := runnerSetupLocalContent(worktreeDir, script)
	if err != nil {
		cleanup()
		return "", nil, nil, err
	}
	return resolvedRoot, scriptContent, cleanup, nil
}

type runnerSetupSubmoduleEntry struct {
	oid     string
	relPath string
}

type runnerSetupSubmoduleVisitKey struct {
	gitDir string
	oid    string
}

func materializeRunnerSetupSubmodules(ctx context.Context, parentSourceDir, parentGitDir, targetRoot, revision string, ancestors map[runnerSetupSubmoduleVisitKey]struct{}) error {
	if parentGitDir == "" || targetRoot == "" || revision == "" {
		return nil
	}
	treeOut, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+parentGitDir, "ls-tree", "-r", "-z", revision)
	if err != nil {
		return err
	}
	var entries []runnerSetupSubmoduleEntry
	for len(treeOut) > 0 {
		var record []byte
		if idx := bytes.IndexByte(treeOut, 0); idx >= 0 {
			record = treeOut[:idx]
			treeOut = treeOut[idx+1:]
		} else {
			record = treeOut
			treeOut = nil
		}
		if !bytes.HasPrefix(record, []byte("160000 commit ")) {
			continue
		}
		meta, rel, ok := bytes.Cut(record, []byte{'\t'})
		if !ok || len(rel) == 0 {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 3 {
			continue
		}
		entries = append(entries, runnerSetupSubmoduleEntry{
			oid:     fields[2],
			relPath: string(rel),
		})
	}
	if len(entries) == 0 {
		return nil
	}

	namesByPath := runnerSetupSubmoduleNamesByPath(ctx, parentGitDir, revision)
	resolvedTargetRoot, err := filepath.EvalSymlinks(targetRoot)
	if err != nil {
		return err
	}
	resolvedTargetRoot = filepath.Clean(resolvedTargetRoot)

	for _, entry := range entries {
		safeRelPath := runnerSetupSafePathLabel(entry.relPath)
		relOS := filepath.FromSlash(entry.relPath)
		if !filepath.IsLocal(relOS) {
			return fmt.Errorf("submodule path %q escapes checkout", safeRelPath)
		}
		subGitDir, initialized := resolveRunnerSetupSubmoduleGitDir(ctx, parentSourceDir, parentGitDir, namesByPath[entry.relPath], entry.relPath, entry.oid)
		if subGitDir == "" {
			if !initialized {
				continue
			}
			return fmt.Errorf("submodule %q commit %s is unavailable in local repository", safeRelPath, entry.oid)
		}
		visitKey := runnerSetupSubmoduleVisitKey{
			gitDir: runnerSetupCanonicalPath(subGitDir),
			oid:    entry.oid,
		}
		if _, seen := ancestors[visitKey]; seen {
			return fmt.Errorf("submodule %q contains a cyclic reference to %s", safeRelPath, entry.oid)
		}
		targetDir := filepath.Join(resolvedTargetRoot, relOS)
		if info, lstatErr := os.Lstat(targetDir); lstatErr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("submodule target %q is not a directory", safeRelPath)
			}
		} else if !errors.Is(lstatErr, os.ErrNotExist) {
			return lstatErr
		} else if err := os.MkdirAll(targetDir, 0o700); err != nil {
			return err
		}
		resolvedTargetDir, err := filepath.EvalSymlinks(targetDir)
		if err != nil {
			return err
		}
		relCheck, err := filepath.Rel(resolvedTargetRoot, filepath.Clean(resolvedTargetDir))
		if err != nil || relCheck == "." || !filepath.IsLocal(relCheck) {
			return fmt.Errorf("submodule target %q escapes checkout", safeRelPath)
		}
		if err := checkoutRunnerSetupSubmoduleCommit(ctx, subGitDir, resolvedTargetDir, entry.oid); err != nil {
			return err
		}
		subSourceDir := ""
		if parentSourceDir != "" {
			subSourceDir = filepath.Join(parentSourceDir, relOS)
		}
		ancestors[visitKey] = struct{}{}
		err = materializeRunnerSetupSubmodules(ctx, subSourceDir, subGitDir, resolvedTargetDir, entry.oid, ancestors)
		delete(ancestors, visitKey)
		if err != nil {
			return err
		}
	}
	return nil
}

func runnerSetupSubmoduleNamesByPath(ctx context.Context, gitDir, revision string) map[string]string {
	out, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+gitDir, "config", "--blob", revision+":.gitmodules", "--null", "--get-regexp", `^submodule\..*\.path$`)
	if err != nil || len(out) == 0 {
		return nil
	}
	names := make(map[string]string)
	for len(out) > 0 {
		var record []byte
		if idx := bytes.IndexByte(out, 0); idx >= 0 {
			record = out[:idx]
			out = out[idx+1:]
		} else {
			record = out
			out = nil
		}
		key, val, ok := bytes.Cut(record, []byte{'\n'})
		if !ok {
			continue
		}
		keyStr := string(key)
		if !strings.HasPrefix(keyStr, "submodule.") || !strings.HasSuffix(keyStr, ".path") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(keyStr, "submodule."), ".path")
		subPath := path.Clean(strings.TrimSpace(string(val)))
		if name != "" && subPath != "" && subPath != "." {
			names[subPath] = name
		}
	}
	return names
}

func resolveRunnerSetupSubmoduleGitDir(ctx context.Context, parentSourceDir, parentGitDir, subName, relPath, oid string) (string, bool) {
	candidates := make([]string, 0, 3)
	initialized := false
	addModuleCandidate := func(name string) {
		if name == "" {
			return
		}
		nameOS := filepath.FromSlash(name)
		if !filepath.IsLocal(nameOS) {
			return
		}
		cand := filepath.Join(parentGitDir, "modules", nameOS)
		for _, existing := range candidates {
			if existing == cand {
				return
			}
		}
		candidates = append(candidates, cand)
	}
	addModuleCandidate(subName)
	addModuleCandidate(relPath)

	if parentSourceDir != "" {
		relOS := filepath.FromSlash(relPath)
		if filepath.IsLocal(relOS) {
			subSourceDir := filepath.Join(parentSourceDir, relOS)
			if runnerSetupEntryExists(filepath.Join(subSourceDir, ".git")) {
				initialized = true
				if out, err := runRunnerSetupGitOutput(ctx, subSourceDir, "rev-parse", "--path-format=absolute", "--git-dir"); err == nil {
					if gitDir := strings.TrimSpace(string(out)); gitDir != "" {
						candidates = append(candidates, filepath.Clean(gitDir))
					}
				}
			}
		}
	}

	for _, cand := range candidates {
		info, err := os.Stat(cand)
		if err != nil || !info.IsDir() {
			continue
		}
		initialized = true
		if _, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+cand, "cat-file", "-e", oid+"^{commit}"); err == nil {
			return cand, true
		}
	}
	return "", initialized
}

func checkoutRunnerSetupSubmoduleCommit(ctx context.Context, subGitDir, targetDir, oid string) error {
	subObjectsOut, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+subGitDir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	subObjectsDir := strings.TrimSpace(string(subObjectsOut))
	if subObjectsDir == "" {
		return fmt.Errorf("resolve submodule object directory for %s", oid)
	}
	subObjectsDir = runnerSetupCanonicalPath(subObjectsDir)

	initArgs := []string{
		"-c", "init.templateDir=",
		"-c", "core.hooksPath=" + os.DevNull,
		"init", "--quiet",
	}
	if formatOut, formatErr := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+subGitDir, "rev-parse", "--show-object-format"); formatErr == nil {
		if objectFormat := strings.TrimSpace(string(formatOut)); objectFormat != "" {
			initArgs = append(initArgs, "--object-format="+objectFormat)
		}
	}
	initArgs = append(initArgs, targetDir)
	if _, err := runRunnerSetupGitCommand(ctx, nil, initArgs...); err != nil {
		return err
	}

	targetGitDir := filepath.Join(targetDir, ".git")
	alternatesPath := filepath.Join(targetGitDir, "objects", "info", "alternates")
	if err := os.MkdirAll(filepath.Dir(alternatesPath), 0o700); err != nil {
		return err
	}
	alternateEntry := filepath.ToSlash(subObjectsDir)
	if strings.HasPrefix(alternateEntry, "#") || strings.HasPrefix(alternateEntry, `"`) || strings.ContainsAny(alternateEntry, "\r\n") {
		alternateEntry = strconv.Quote(alternateEntry)
	}
	if err := os.WriteFile(alternatesPath, []byte(alternateEntry+"\n"), 0o600); err != nil {
		return err
	}

	if shallowOut, shallowErr := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+subGitDir, "rev-parse", "--path-format=absolute", "--git-path", "shallow"); shallowErr == nil {
		if shallowPath := strings.TrimSpace(string(shallowOut)); shallowPath != "" {
			if raw, readErr := os.ReadFile(shallowPath); readErr == nil {
				if writeErr := os.WriteFile(filepath.Join(targetGitDir, "shallow"), raw, 0o600); writeErr != nil {
					return writeErr
				}
			}
		}
	}

	if _, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+targetGitDir, "update-ref", "--no-deref", "HEAD", oid); err != nil {
		return err
	}
	if _, err := runRunnerSetupGitCommand(ctx, nil, "--git-dir="+targetGitDir, "--work-tree="+targetDir, "-c", "core.hooksPath="+os.DevNull, "-c", "core.sparseCheckout=false", "reset", "--hard", oid); err != nil {
		return err
	}
	return nil
}

func cleanupManagedRunnerSetupWorktree(ctx context.Context, worktreeDir, gitCommonDir, worktreeAdminDir string, logger *slog.Logger) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runnerSetupCleanupTimeout)
	defer cancel()
	unlockCleanup, lockErr := runnerSetupSourceLock(cleanupCtx, gitCommonDir)
	if lockErr == nil {
		retiredDir, detachErr := detachRunnerSetupWorktreeLocked(cleanupCtx, worktreeDir, gitCommonDir, worktreeAdminDir, logger)
		unlockCleanup()
		removeRetiredRunnerSetupWorktree(retiredDir, logger)
		if detachErr != nil {
			if logger != nil {
				logger.Warn("detach runner project setup checkout failed", "error", detachErr)
			}
			removeRetiredRunnerSetupWorktree(worktreeDir, logger)
		}
		return
	}
	if logger != nil {
		logger.Warn("lock runner project setup worktree cleanup failed", "error", sanitizeRunnerSetupOutput(lockErr.Error()))
	}
	removeRetiredRunnerSetupWorktree(worktreeDir, logger)
}

func detachRunnerSetupWorktreeLocked(ctx context.Context, worktreeDir, gitCommonDir, worktreeAdminDir string, logger *slog.Logger) (string, error) {
	info, lstatErr := os.Lstat(worktreeDir)
	if lstatErr != nil && !errors.Is(lstatErr, os.ErrNotExist) {
		return "", lstatErr
	}
	exists := lstatErr == nil
	isSymlink := exists && info.Mode()&os.ModeSymlink != 0
	if worktreeAdminDir == "" {
		worktreeAdminDir = runnerSetupFindWorktreeAdminDir(ctx, worktreeDir, gitCommonDir, logger)
	}
	if !exists && worktreeAdminDir == "" {
		return "", nil
	}
	var retiredDir string
	var detachErr error
	if exists {
		if isSymlink {
			if err := os.Remove(worktreeDir); err != nil && !errors.Is(err, os.ErrNotExist) {
				detachErr = err
			}
		} else {
			retiredDir, detachErr = retireRunnerSetupWorktreePath(worktreeDir, logger)
		}
	}
	if worktreeAdminDir != "" {
		if adminErr := os.RemoveAll(worktreeAdminDir); adminErr != nil && logger != nil {
			logger.Warn("remove runner project setup worktree registration failed", "error", adminErr)
		}
	}
	return retiredDir, detachErr
}

func retireRunnerSetupWorktreePath(worktreeDir string, logger *slog.Logger) (string, error) {
	retiredDir, err := os.MkdirTemp(filepath.Dir(worktreeDir), filepath.Base(worktreeDir)+".retiring-*")
	if err != nil {
		return "", err
	}
	if err := os.Rename(worktreeDir, filepath.Join(retiredDir, "worktree")); err != nil {
		if removeErr := os.Remove(retiredDir); removeErr != nil && logger != nil {
			logger.Warn("remove unused runner project setup staging dir failed", "error", removeErr)
		}
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return retiredDir, nil
}

func removeRetiredRunnerSetupWorktree(retiredDir string, logger *slog.Logger) {
	if retiredDir == "" {
		return
	}
	if removeErr := runnerSetupRemoveRetiredTree(retiredDir); removeErr != nil && logger != nil {
		logger.Warn("remove runner project setup checkout failed", "error", removeErr)
	}
}

func runnerSetupCanonicalPath(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(cleaned)); err == nil {
		return filepath.Join(filepath.Clean(parent), filepath.Base(cleaned))
	}
	return cleaned
}

func runnerSetupCanonicalWorktreePath(p string) string {
	cleaned := filepath.Clean(p)
	if parent, err := filepath.EvalSymlinks(filepath.Dir(cleaned)); err == nil {
		return filepath.Join(filepath.Clean(parent), filepath.Base(cleaned))
	}
	return cleaned
}

func runnerSetupAdminMatchesWorktree(root *os.Root, worktreesRoot, entryName, target string) bool {
	raw, err := root.ReadFile(filepath.Join(entryName, "gitdir"))
	if err != nil {
		return false
	}
	gitdir := strings.TrimSpace(string(raw))
	if gitdir == "" {
		return false
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(worktreesRoot, entryName, gitdir)
	}
	return runnerSetupCanonicalWorktreePath(filepath.Dir(gitdir)) == target
}

func runnerSetupFindWorktreeAdminDir(ctx context.Context, worktreeDir, gitCommonDir string, logger *slog.Logger) string {
	if adminDir := runnerSetupWorktreeAdminDir(ctx, worktreeDir, gitCommonDir, logger); adminDir != "" {
		return adminDir
	}
	if gitCommonDir == "" || worktreeDir == "" {
		return ""
	}
	ownerName := filepath.Base(filepath.Clean(worktreeDir))
	if ownerName == "" || ownerName == "." || ownerName == ".." || !filepath.IsLocal(ownerName) {
		return ""
	}
	target := runnerSetupCanonicalWorktreePath(worktreeDir)
	worktreesRoot := runnerSetupCanonicalPath(filepath.Join(gitCommonDir, "worktrees"))
	root, err := os.OpenRoot(worktreesRoot)
	if err != nil {
		return ""
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && logger != nil {
			logger.Warn("close runner project setup worktrees root failed", "error", closeErr)
		}
	}()
	if runnerSetupAdminMatchesWorktree(root, worktreesRoot, ownerName, target) {
		return filepath.Join(worktreesRoot, ownerName)
	}
	return ""
}

func runnerSetupWorktreeAdminDir(ctx context.Context, worktreeDir, gitCommonDir string, logger *slog.Logger) string {
	if gitCommonDir == "" || worktreeDir == "" {
		return ""
	}
	info, err := os.Lstat(worktreeDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return ""
	}
	output, err := runRunnerSetupGitOutput(ctx, worktreeDir, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return ""
	}
	adminDir := strings.TrimSpace(string(output))
	if adminDir == "" {
		return ""
	}
	adminDir = runnerSetupCanonicalPath(adminDir)
	worktreesRoot := runnerSetupCanonicalPath(filepath.Join(gitCommonDir, "worktrees"))
	rel, err := filepath.Rel(worktreesRoot, adminDir)
	if err != nil || rel == "." || rel == ".." || !filepath.IsLocal(rel) || strings.ContainsRune(rel, filepath.Separator) {
		return ""
	}
	root, err := os.OpenRoot(worktreesRoot)
	if err != nil {
		return ""
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && logger != nil {
			logger.Warn("close runner project setup worktrees root failed", "error", closeErr)
		}
	}()
	if !runnerSetupAdminMatchesWorktree(root, worktreesRoot, rel, runnerSetupCanonicalWorktreePath(worktreeDir)) {
		return ""
	}
	return adminDir
}

func runnerSetupLocalSourceDir(ctx context.Context, cfg globalconfig.Project, workflow workflowconfig.Config, script string) (string, error) {
	if configured := strings.TrimSpace(workflow.Workspace.SourceRoot); configured != "" {
		resolved := workflowConfigWithProjectPaths(cfg, workflow).Workspace.SourceRoot
		expanded, err := expandRunnerSetupPath(resolved)
		if err != nil {
			return "", fmt.Errorf("resolve runner project checkout: %w", err)
		}
		return expanded, nil
	}
	workdir := strings.TrimSpace(cfg.Workdir)
	var workflowDir string
	if workflowPath, err := plainWorkflowPath(cfg.Workflow); err == nil {
		workflowDir = filepath.Dir(workflowPath)
		if runnerSetupEntryExists(filepath.Join(workflowDir, ".git")) {
			return workflowDir, nil
		}
		if toplevel, err := runnerSetupGitToplevel(ctx, workflowDir); err == nil && toplevel != "" {
			return toplevel, nil
		}
		if gitRoot := runnerSetupFindGitEntryRoot(workflowDir); gitRoot != "" {
			return gitRoot, nil
		}
	}
	if workdir != "" && runnerSetupEntryExists(filepath.Join(workdir, ".git")) {
		return workdir, nil
	}
	if workflowDir != "" {
		if runnerSetupPathExists(filepath.Join(workflowDir, script)) {
			return workflowDir, nil
		}
		if workdir != "" && runnerSetupPathExists(filepath.Join(workdir, script)) {
			return workdir, nil
		}
		return workflowDir, nil
	}
	return workdir, nil
}

func expandRunnerSetupPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return filepath.Clean(home), nil
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~/")), nil
	}
	return filepath.Clean(path), nil
}

func runnerSetupPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func runnerSetupEntryExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func runnerSetupFindGitEntryRoot(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(absDir); err == nil && resolved != "" {
		absDir = resolved
	}
	cur := filepath.Clean(absDir)
	ceilings := runnerSetupGitCeilingDirs()
	for {
		if runnerSetupEntryExists(filepath.Join(cur, ".git")) {
			return cur
		}
		if runnerSetupMatchesCeilingDir(cur, ceilings) {
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur || runnerSetupMatchesCeilingDir(parent, ceilings) {
			return ""
		}
		cur = parent
	}
}

func runnerSetupGitCeilingDirs() map[string]struct{} {
	raw := os.Getenv("GIT_CEILING_DIRECTORIES")
	if raw == "" {
		return nil
	}
	ceilings := make(map[string]struct{})
	for entry := range strings.SplitSeq(raw, string(filepath.ListSeparator)) {
		if entry == "" || !filepath.IsAbs(entry) {
			continue
		}
		clean := filepath.Clean(entry)
		ceilings[clean] = struct{}{}
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
			ceilings[filepath.Clean(resolved)] = struct{}{}
		}
	}
	return ceilings
}

func runnerSetupMatchesCeilingDir(dir string, ceilings map[string]struct{}) bool {
	if len(ceilings) == 0 {
		return false
	}
	clean := filepath.Clean(dir)
	if _, ok := ceilings[clean]; ok {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		if _, ok := ceilings[filepath.Clean(resolved)]; ok {
			return true
		}
	}
	return false
}

func runnerSetupManagedDirExists(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func validateRunnerSetupPath(dir, script string) (string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolve runner project checkout: %w", err)
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, script))
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && pathErr.Err != nil {
			return "", fmt.Errorf("resolve runner project setup %s: %w", runnerSetupSafePathLabel(script), pathErr.Err)
		}
		return "", fmt.Errorf("resolve runner project setup %s: %w", runnerSetupSafePathLabel(script), err)
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(relative) {
		return "", errors.New("runner project setup must remain inside the repository")
	}
	return root, nil
}

func runnerSetupLocalContent(dir, script string) (string, []byte, error) {
	root, err := validateRunnerSetupPath(dir, script)
	if err != nil {
		return "", nil, err
	}
	content, err := os.ReadFile(filepath.Join(root, script))
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && pathErr.Err != nil {
			return "", nil, fmt.Errorf("read runner project setup %s: %w", runnerSetupSafePathLabel(script), pathErr.Err)
		}
		return "", nil, fmt.Errorf("read runner project setup %s: %w", runnerSetupSafePathLabel(script), err)
	}
	return root, content, nil
}

func runnerSetupManagedMarkerName(runnerID, projectID string) string {
	return ".detent-runner-setup-" + runnerSetupOwnerKey(runnerID, projectID) + ".marker"
}

func writeRunnerSetupManagedMarker(worktreeDir, markerName, hash string) error {
	root, err := os.OpenRoot(worktreeDir)
	if err != nil {
		return err
	}
	writeErr := root.WriteFile(markerName, []byte(hash), 0o600)
	return errors.Join(writeErr, root.Close())
}

func runnerSetupManagedCheckoutReady(ctx context.Context, worktreeDir, gitCommonDir, revision, script, markerName, hash string, logger *slog.Logger) bool {
	if !runnerSetupManagedDirExists(worktreeDir) {
		return false
	}
	if markerName != "" {
		root, err := os.OpenRoot(worktreeDir)
		if err != nil {
			return false
		}
		recorded, readErr := root.ReadFile(markerName)
		closeErr := root.Close()
		if closeErr != nil && logger != nil {
			logger.Warn("close runner project setup checkout failed", "error", closeErr)
		}
		if readErr != nil || string(recorded) != hash {
			return false
		}
	}
	if runnerSetupWorktreeAdminDir(ctx, worktreeDir, gitCommonDir, logger) == "" {
		return false
	}
	head, err := runRunnerSetupGitOutput(ctx, worktreeDir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(string(head)) != revision {
		return false
	}
	_, err = validateRunnerSetupPath(worktreeDir, script)
	return err == nil
}

func runnerSetupMarkerForOwner(gitDir, runnerID, projectID string) string {
	if gitDir == "" {
		return ""
	}
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Join(gitDir, "detent-runner-setup-"+runnerSetupOwnerKey(runnerID, projectID)+".marker")
}

func runnerSetupMarkerMatches(marker string, hash string) bool {
	if marker == "" {
		return true
	}
	recorded, err := os.ReadFile(marker)
	return err == nil && string(recorded) == hash
}
