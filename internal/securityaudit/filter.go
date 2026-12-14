package securityaudit

import (
	"path"
	"strconv"
	"strings"
)

func FilterAuditableDiff(patch string) string {
	if patch == "" {
		return ""
	}
	starts := gitDiffSectionStarts(patch)
	if len(starts) == 0 {
		return patch
	}
	var out strings.Builder
	for i, start := range starts {
		end := len(patch)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		section := patch[start:end]
		header := section
		if nl := strings.IndexByte(section, '\n'); nl >= 0 {
			header = section[:nl]
		}
		oldPath, newPath, ok := parseGitDiffHeaderPaths(strings.TrimSuffix(header, "\r"))
		if !ok || !IsNonSecuritySurfacePath(oldPath) || !IsNonSecuritySurfacePath(newPath) {
			out.WriteString(section)
		}
	}
	return out.String()
}

func IsNonSecuritySurfacePath(filePath string) bool {
	cleaned := path.Clean(strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/"), "./"))
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return false
	}
	parts := strings.Split(cleaned, "/")
	for _, dir := range parts[:len(parts)-1] {
		switch dir {
		case "test", "tests", "__tests__", "testdata":
			return true
		}
	}
	base := parts[len(parts)-1]
	switch base {
	case "package-lock.json", "pnpm-lock.yaml", "yarn.lock", "go.sum", "Cargo.lock":
		return true
	}
	if strings.HasPrefix(base, "LICENSE") {
		return true
	}
	if strings.Contains(base, ".generated.") {
		return true
	}
	lower := strings.ToLower(base)
	for _, suffix := range []string{
		"_test.go",
		".test.ts",
		".test.tsx",
		".test.js",
		".test.jsx",
		".spec.ts",
		".spec.tsx",
		".spec.js",
		".spec.jsx",
		"_templ.go",
		".pb.go",
		".sql.go",
		".gen.go",
		".snap",
		".md",
		".txt",
	} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func gitDiffSectionStarts(patch string) []int {
	const prefix = "diff --git "
	var starts []int
	for pos := 0; pos < len(patch); {
		if strings.HasPrefix(patch[pos:], prefix) {
			starts = append(starts, pos)
		}
		nl := strings.IndexByte(patch[pos:], '\n')
		if nl < 0 {
			break
		}
		pos += nl + 1
	}
	return starts
}

func parseGitDiffHeaderPaths(header string) (string, string, bool) {
	rest, ok := strings.CutPrefix(header, "diff --git ")
	if !ok || rest == "" {
		return "", "", false
	}
	if len(rest) >= 5 && (len(rest)-1)%2 == 0 {
		mid := len(rest) / 2
		if rest[mid] == ' ' {
			left, right := rest[:mid], rest[mid+1:]
			if a, okA := stripDiffPathPrefix(left, "a/"); okA {
				if b, okB := stripDiffPathPrefix(right, "b/"); okB && a == b {
					return a, b, true
				}
			}
		}
	}
	if strings.HasPrefix(rest, `"`) {
		first, rem, ok := parseQuotedDiffToken(rest)
		if !ok || !strings.HasPrefix(rem, " ") {
			return "", "", false
		}
		rem = strings.TrimPrefix(rem, " ")
		second, tail, ok := parseDiffToken(rem)
		if !ok || tail != "" {
			return "", "", false
		}
		a, okA := strings.CutPrefix(first, "a/")
		b, okB := strings.CutPrefix(second, "b/")
		if !okA || !okB {
			return "", "", false
		}
		return a, b, true
	}
	if idx := strings.LastIndex(rest, " b/"); idx > 0 {
		left, right := rest[:idx], rest[idx+1:]
		a, okA := stripDiffPathPrefix(left, "a/")
		b, okB := stripDiffPathPrefix(right, "b/")
		if okA && okB {
			return a, b, true
		}
	}
	if idx := strings.Index(rest, ` "b/`); idx > 0 {
		left, right := rest[:idx], rest[idx+1:]
		a, okA := stripDiffPathPrefix(left, "a/")
		second, tail, okB := parseQuotedDiffToken(right)
		b, hasB := strings.CutPrefix(second, "b/")
		if okA && okB && hasB && tail == "" {
			return a, b, true
		}
	}
	return "", "", false
}

func stripDiffPathPrefix(token, prefix string) (string, bool) {
	if strings.HasPrefix(token, `"`) {
		unquoted, err := strconv.Unquote(token)
		if err != nil {
			return "", false
		}
		return strings.CutPrefix(unquoted, prefix)
	}
	return strings.CutPrefix(token, prefix)
}

func parseDiffToken(s string) (string, string, bool) {
	if strings.HasPrefix(s, `"`) {
		return parseQuotedDiffToken(s)
	}
	if idx := strings.IndexByte(s, ' '); idx >= 0 {
		return s[:idx], s[idx:], true
	}
	return s, "", s != ""
}

func parseQuotedDiffToken(s string) (string, string, bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", "", false
	}
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			unquoted, err := strconv.Unquote(s[:i+1])
			if err != nil {
				return "", "", false
			}
			return unquoted, s[i+1:], true
		}
	}
	return "", "", false
}
