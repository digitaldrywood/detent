package issueorigin

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strings"
)

const DetentCloudProjectID = "prj_6d4919bebd73446798e6cd807feda10e"

var migrationCollision = regexp.MustCompile(`(?i)(?:goose: duplicate version|duplicate migration version)\s+(\d+)`)
var failedTest = regexp.MustCompile(`(?m)^\s*--- FAIL: (Test\S+) \(`)
var failedPackage = regexp.MustCompile(`(?m)^FAIL\s+(\S+)`)
var sourceDiagnostic = regexp.MustCompile(`(?m)^\s*((?:[^\s:]+/)*[^\s:]+\.go):\d+:\d+:\s+([^\n]+)$`)
var gosecDiagnostic = regexp.MustCompile(`(?m)^\[([^\s:]+\.go):\d+\] - \((G\d{3} \(CWE-\d+\): .+)\)$`)
var scheduledDiagnostic = regexp.MustCompile("Problem: `go-diagnostic:([^`]+)`")
var scheduledTest = regexp.MustCompile("Problem: `go-test:([^`]+)`")

func DefectFingerprint(body string) string {
	keys := defectFingerprints(body)
	if len(keys) == 1 {
		return keys[0]
	}
	return ""
}

func DefectKeys(body string) []string {
	return defectFingerprints(body)
}

func HasDefect(body, fingerprint string) bool {
	_, ok := slices.BinarySearch(defectFingerprints(body), fingerprint)
	return ok
}

func SameDefect(previous, incoming string) bool {
	before, found := Parse(previous)
	after, reported := Parse(incoming)
	if !found || !reported {
		return false
	}
	if before.Fingerprint == after.Fingerprint {
		return true
	}
	if before.Kind != "worker" && after.Kind != "worker" {
		return false
	}
	incomingKeys := defectFingerprints(incoming)
	if _, ok := slices.BinarySearch(incomingKeys, before.Fingerprint); ok {
		return true
	}
	previousKeys := defectFingerprints(previous)
	if _, ok := slices.BinarySearch(previousKeys, after.Fingerprint); ok {
		return true
	}
	for i, j := 0, 0; i < len(incomingKeys) && j < len(previousKeys); {
		switch cmp.Compare(incomingKeys[i], previousKeys[j]) {
		case 0:
			return true
		case -1:
			i++
		default:
			j++
		}
	}
	return false
}

func defectFingerprints(body string) []string {
	body = block.ReplaceAllString(body, "")
	var keys []string
	for _, match := range migrationCollision.FindAllStringSubmatch(body, -1) {
		keys = append(keys, Fingerprint("goose:duplicate-version:"+match[1]))
	}
	for _, match := range scheduledTest.FindAllStringSubmatch(body, -1) {
		keys = append(keys, Fingerprint("go-test:"+match[1]))
	}
	var packages []string
	for _, match := range failedPackage.FindAllStringSubmatch(body, -1) {
		packages = append(packages, match[1])
	}
	slices.Sort(packages)
	packages = slices.Compact(packages)
	if len(packages) == 1 {
		matches := failedTest.FindAllStringSubmatch(body, -1)
		tests := make([]string, 0, len(matches))
		for _, match := range matches {
			tests = append(tests, match[1])
		}
		slices.Sort(tests)
		tests = slices.Compact(tests)
		if len(tests) > 0 {
			hasher := newPrefixHasher("go-test:" + packages[0] + ":")
			for i, test := range tests {
				prefix := test + "/"
				tail := tests[i+1:]
				idx, _ := slices.BinarySearch(tail, prefix)
				if idx < len(tail) && strings.HasPrefix(tail[idx], prefix) {
					continue
				}
				keys = append(keys, hasher.sum(test))
			}
		}
	}
	for _, match := range scheduledDiagnostic.FindAllStringSubmatch(body, -1) {
		if key := diagnosticFingerprint(match[1]); key != "" {
			keys = append(keys, key)
		}
	}
	for _, expression := range []*regexp.Regexp{sourceDiagnostic, gosecDiagnostic} {
		for _, match := range expression.FindAllStringSubmatch(body, -1) {
			if key := diagnosticFingerprint(match[1] + ":0:0:" + strings.TrimSpace(match[2])); key != "" {
				keys = append(keys, key)
			}
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

func diagnosticFingerprint(diagnostic string) string {
	parts := strings.SplitN(diagnostic, ":", 4)
	if len(parts) != 4 {
		return ""
	}
	file := path.Clean(parts[0])
	message := strings.TrimSpace(parts[3])
	if !strings.HasSuffix(file, ".go") || strings.HasPrefix(file, "/") || strings.HasPrefix(file, "../") || strings.ContainsAny(file, `\:`) || message == "" {
		return ""
	}
	return Fingerprint("go-diagnostic:" + file + ":" + message)
}
