package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	UnverifiedCriteriaRework       = "rework"
	UnverifiedCriteriaDisclose     = "pass-with-disclosure"
	EvidenceReceipt                = "receipt"
	EvidenceTest                   = "test"
	EvidenceAttachment             = "attachment"
	EvidenceNotVerified            = "not_verified"
	CriterionReworkFixable         = "rework_fixable"
	CriterionUnsatisfiable         = "unsatisfiable"
	CriterionCapabilityUnavailable = "capability_unavailable"
)

type AttachmentRead struct {
	ReceiptID    string `json:"receipt_id"`
	AttachmentID string `json:"attachment_id"`
	SHA256       string `json:"sha256"`
	ContentType  string `json:"content_type,omitempty"`
	ProjectID    string `json:"project_id"`
	WorkItemID   string `json:"work_item_id,omitempty"`
	CommentID    string `json:"comment_id,omitempty"`
	HeadSHA      string `json:"head_sha"`
	TreeSHA      string `json:"tree_sha"`
}

type CriterionReference struct {
	Ref       string
	Criterion string
}

func CriterionReferences(criteria []string) []CriterionReference {
	if len(criteria) == 0 {
		return nil
	}
	encoded, err := json.Marshal(criteria)
	if err != nil {
		panic(fmt.Sprintf("marshal criteria: %v", err))
	}
	sum := sha256.Sum256(encoded)
	rev := hex.EncodeToString(sum[:4])
	refs := make([]CriterionReference, len(criteria))
	for i, criterion := range criteria {
		refs[i] = CriterionReference{
			Ref:       fmt.Sprintf("ac-%s-%d", rev, i+1),
			Criterion: criterion,
		}
	}
	return refs
}

type CriterionEvidence struct {
	CriterionRef           string   `json:"criterion_ref,omitempty"`
	Criterion              string   `json:"criterion"`
	Kind                   string   `json:"kind"`
	UnverifiedClass        string   `json:"unverified_class,omitempty"`
	Reference              string   `json:"reference"`
	ReceiptIDs             []string `json:"receipt_ids,omitempty"`
	HeadSHA                string   `json:"head_sha,omitempty"`
	TreeSHA                string   `json:"tree_sha,omitempty"`
	Behavior               string   `json:"behavior,omitempty"`
	RestatesImplementation bool     `json:"restates_implementation,omitempty"`
}

func normalizeCriterionKey(s string) string {
	s = strings.TrimSpace(s)
	for len(s) > 0 {
		s = strings.TrimLeftFunc(s, unicode.IsSpace)
		if len(s) >= 2 && (s[0] == '-' || s[0] == '*' || s[0] == '+') && s[1] == ' ' {
			s = s[2:]
			continue
		}
		digits := 0
		for digits < len(s) && digits < 4 && s[digits] >= '0' && s[digits] <= '9' {
			digits++
		}
		if digits > 0 && digits+1 < len(s) && (s[digits] == '.' || s[digits] == ')') {
			r, size := utf8.DecodeRuneInString(s[digits+1:])
			if unicode.IsSpace(r) {
				s = s[digits+1+size:]
				continue
			}
		}
		break
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		switch r {
		case '`', '*', '_':
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(unicode.ToLower(r))
		lastSpace = false
	}
	return strings.TrimRight(strings.TrimSpace(b.String()), ".;:")
}

func NormalizeCriterionEvidence(result *ValidatorResult, criteria []string, tree string) {
	attachments := make(map[string]AttachmentRead, len(result.AttachmentReads))
	for _, read := range result.AttachmentReads {
		if read.ReceiptID != "" {
			attachments[read.ReceiptID] = read
		}
	}
	commands := make(map[string]CommandResult, len(result.Commands))
	for _, cmd := range result.Commands {
		if cmd.ReceiptID != "" {
			commands[cmd.ReceiptID] = cmd
		}
	}

	validAttachment := func(id, expectedTree string) (AttachmentRead, bool) {
		read, ok := attachments[id]
		if !ok || read.AttachmentID == "" || read.SHA256 == "" ||
			read.HeadSHA != result.HeadSHA || read.TreeSHA == "" ||
			(expectedTree != "" && read.TreeSHA != expectedTree) {
			return AttachmentRead{}, false
		}
		return read, true
	}
	validCommand := func(id, expectedTree string) (CommandResult, bool) {
		cmd, ok := commands[id]
		if !ok || cmd.Command == "" || cmd.ExitCode != 0 || cmd.InstanceFailure() ||
			cmd.HeadSHA != result.HeadSHA || cmd.TreeSHA == "" ||
			(expectedTree != "" && cmd.TreeSHA != expectedTree) {
			return CommandResult{}, false
		}
		return cmd, true
	}

	resolveEntry := func(raw CriterionEvidence) CriterionEvidence {
		entry := raw
		entry.CriterionRef = strings.ToLower(strings.TrimSpace(entry.CriterionRef))
		entry.Criterion = strings.TrimSpace(entry.Criterion)
		entry.Kind = strings.ToLower(strings.TrimSpace(entry.Kind))
		entry.Reference = strings.TrimSpace(entry.Reference)
		entry.Behavior = strings.TrimSpace(entry.Behavior)

		if entry.RestatesImplementation {
			entry.Kind = EvidenceNotVerified
			if entry.Behavior == "" {
				entry.Behavior = "Test restates the implementation instead of asserting the criterion's behavior"
			}
		}

		switch entry.Kind {
		case EvidenceAttachment:
			bound := len(entry.ReceiptIDs) > 0 && result.HeadSHA != ""
			observedAttachment := false
			observedVisual := false
			observedCommand := false
			expectedTree := tree
			if bound {
				for _, id := range entry.ReceiptIDs {
					if read, ok := validAttachment(id, expectedTree); ok {
						expectedTree = read.TreeSHA
						observedAttachment = true
						if read.ContentType == "image/png" || read.ContentType == "image/jpeg" {
							observedVisual = true
						}
						continue
					}
					if cmd, ok := validCommand(id, expectedTree); ok {
						expectedTree = cmd.TreeSHA
						observedCommand = true
						continue
					}
					bound = false
					break
				}
			}
			if bound && observedAttachment && (observedVisual || observedCommand) {
				entry.HeadSHA = result.HeadSHA
				entry.TreeSHA = expectedTree
			} else {
				entry.Kind = EvidenceNotVerified
				if entry.Behavior == "" {
					if bound && observedAttachment && !observedVisual && !observedCommand {
						entry.Behavior = "Text attachment read receipt alone does not prove candidate execution; matching host command receipt required"
					} else {
						entry.Behavior = "Observed attachment and matching host read receipt required"
					}
				}
			}
		case EvidenceReceipt:
			bound := len(entry.ReceiptIDs) > 0 && result.HeadSHA != ""
			observedCommand := false
			expectedTree := tree
			if bound {
				for _, id := range entry.ReceiptIDs {
					if cmd, ok := validCommand(id, expectedTree); ok {
						expectedTree = cmd.TreeSHA
						observedCommand = true
						continue
					}
					if read, ok := validAttachment(id, expectedTree); ok {
						expectedTree = read.TreeSHA
						continue
					}
					bound = false
					break
				}
			}
			if bound && observedCommand {
				entry.HeadSHA = result.HeadSHA
				entry.TreeSHA = expectedTree
			} else {
				entry.Kind = EvidenceNotVerified
				if entry.Behavior == "" {
					entry.Behavior = "Missing, failed, or mismatched host command receipt"
				}
			}
		case EvidenceTest, EvidenceNotVerified:
		default:
			entry.Kind = EvidenceNotVerified
			if entry.Behavior == "" {
				entry.Behavior = "Unsupported evidence kind"
			}
		}

		if entry.Kind == EvidenceNotVerified {
			switch strings.ToLower(strings.TrimSpace(entry.UnverifiedClass)) {
			case CriterionUnsatisfiable:
				if result.VersionID != "" {
					entry.UnverifiedClass = CriterionUnsatisfiable
				} else {
					entry.UnverifiedClass = CriterionReworkFixable
				}
			case CriterionCapabilityUnavailable:
				if result.VersionID != "" {
					entry.UnverifiedClass = CriterionCapabilityUnavailable
				} else {
					entry.UnverifiedClass = CriterionReworkFixable
				}
			default:
				entry.UnverifiedClass = CriterionReworkFixable
			}
			if entry.Reference == "" {
				entry.Reference = "Evidence not supplied"
			}
		} else {
			entry.UnverifiedClass = ""
		}
		return entry
	}

	resolved := make([]CriterionEvidence, len(result.CriteriaEvidence))
	for i, raw := range result.CriteriaEvidence {
		resolved[i] = resolveEntry(raw)
	}

	if len(criteria) == 0 {
		result.CriteriaEvidence = resolved
		result.NotVerified = nil
		for _, entry := range resolved {
			if entry.Kind == EvidenceNotVerified && entry.Criterion != "" {
				result.NotVerified = append(result.NotVerified, entry.Criterion)
			}
		}
		return
	}

	refs, matches, conflicted, usedEntry := matchCriterionEvidence(resolved, criteria)

	result.CriteriaEvidence = make([]CriterionEvidence, 0, len(criteria))
	result.NotVerified = nil
	criterionPos := make(map[string]int, len(criteria))
	for i, criterion := range criteria {
		var entry CriterionEvidence
		switch {
		case len(matches[i]) > 1:
			entry = CriterionEvidence{
				CriterionRef:    refs[i].Ref,
				Criterion:       criterion,
				Kind:            EvidenceNotVerified,
				UnverifiedClass: CriterionReworkFixable,
				Reference:       "Duplicate evidence for " + refs[i].Ref,
				Behavior:        "Criterion referenced multiple times; supply each criterion reference once to disambiguate",
			}
		case len(matches[i]) == 1 && !conflicted[i]:
			entry = resolved[matches[i][0]]
			if entry.CriterionRef != "" {
				entry.CriterionRef = refs[i].Ref
			}
			entry.Criterion = criterion
		case conflicted[i]:
			entry = CriterionEvidence{
				CriterionRef:    refs[i].Ref,
				Criterion:       criterion,
				Kind:            EvidenceNotVerified,
				UnverifiedClass: CriterionReworkFixable,
				Reference:       "Ambiguous evidence for " + refs[i].Ref,
				Behavior:        "Criterion reference conflicted with another criterion's text; supply matching criterion_ref and criterion",
			}
		default:
			entry = CriterionEvidence{
				CriterionRef:    refs[i].Ref,
				Criterion:       criterion,
				Kind:            EvidenceNotVerified,
				UnverifiedClass: CriterionReworkFixable,
				Reference:       "Evidence not supplied",
			}
		}
		if entry.Kind == EvidenceNotVerified {
			result.NotVerified = append(result.NotVerified, criterion)
		}
		criterionPos[criterion] = len(result.CriteriaEvidence)
		result.CriteriaEvidence = append(result.CriteriaEvidence, entry)
	}
	for i, entry := range resolved {
		if usedEntry[i] {
			continue
		}
		if entry.CriterionRef != "" {
			if pos, ok := criterionPos[entry.Criterion]; ok && result.CriteriaEvidence[pos].Kind == EvidenceNotVerified {
				if result.CriteriaEvidence[pos].Behavior == "" {
					result.CriteriaEvidence[pos].Behavior = fmt.Sprintf("Supplied criterion_ref %s does not match the current criteria revision", entry.CriterionRef)
				}
				continue
			}
			label := entry.Criterion
			if label == "" {
				label = entry.CriterionRef
			}
			if !slices.Contains(result.NotVerified, label) {
				result.NotVerified = append(result.NotVerified, label)
				result.CriteriaEvidence = append(result.CriteriaEvidence, CriterionEvidence{
					CriterionRef:    entry.CriterionRef,
					Criterion:       label,
					Kind:            EvidenceNotVerified,
					UnverifiedClass: CriterionReworkFixable,
					Reference:       "Unknown or stale criterion reference " + entry.CriterionRef,
					Behavior:        "Supplied criterion_ref does not belong to the reviewed criteria revision",
				})
			}
			continue
		}
		if entry.Kind == EvidenceNotVerified && entry.Criterion != "" && !slices.Contains(result.NotVerified, entry.Criterion) {
			result.NotVerified = append(result.NotVerified, entry.Criterion)
			result.CriteriaEvidence = append(result.CriteriaEvidence, entry)
		}
	}
}

func matchCriterionEvidence(entries []CriterionEvidence, criteria []string) ([]CriterionReference, [][]int, []bool, []bool) {
	refs := CriterionReferences(criteria)
	refIndex := make(map[string]int, len(criteria))
	exactIndex := make(map[string]int, len(criteria))
	exactCount := make(map[string]int, len(criteria))
	normIndex := make(map[string]int, len(criteria))
	normCount := make(map[string]int, len(criteria))
	for i, criterion := range criteria {
		refIndex[refs[i].Ref] = i
		exactCount[criterion]++
		if _, exists := exactIndex[criterion]; !exists {
			exactIndex[criterion] = i
		}
		if norm := normalizeCriterionKey(criterion); norm != "" {
			normCount[norm]++
			if _, exists := normIndex[norm]; !exists {
				normIndex[norm] = i
			}
		}
	}

	matches := make([][]int, len(criteria))
	conflicted := make([]bool, len(criteria))
	usedEntry := make([]bool, len(entries))

	for i, entry := range entries {
		if entry.CriterionRef != "" {
			refIdx, ok := refIndex[entry.CriterionRef]
			if !ok {
				continue
			}
			if entry.Criterion != "" && entry.Criterion != criteria[refIdx] {
				if exactCount[entry.Criterion] > 0 {
					conflicted[refIdx] = true
					usedEntry[i] = true
					continue
				}
				entryNorm := normalizeCriterionKey(entry.Criterion)
				targetNorm := normalizeCriterionKey(criteria[refIdx])
				if entryNorm != "" && entryNorm != targetNorm && normCount[entryNorm] > 0 {
					conflicted[refIdx] = true
					usedEntry[i] = true
					continue
				}
			}
			matches[refIdx] = append(matches[refIdx], i)
			usedEntry[i] = true
			continue
		}

		if idx, ok := exactIndex[entry.Criterion]; ok {
			if exactCount[entry.Criterion] == 1 {
				matches[idx] = append(matches[idx], i)
				usedEntry[i] = true
			}
			continue
		}
		if norm := normalizeCriterionKey(entry.Criterion); norm != "" {
			if idx, ok := normIndex[norm]; ok && normCount[norm] == 1 {
				matches[idx] = append(matches[idx], i)
				usedEntry[i] = true
			}
		}
	}
	return refs, matches, conflicted, usedEntry
}

func CriterionEvidenceFormatIssues(entries []CriterionEvidence, criteria []string) []string {
	if len(criteria) == 0 {
		return nil
	}
	normalized := make([]CriterionEvidence, len(entries))
	for i, entry := range entries {
		entry.CriterionRef = strings.ToLower(strings.TrimSpace(entry.CriterionRef))
		entry.Criterion = strings.TrimSpace(entry.Criterion)
		normalized[i] = entry
	}
	refs, matches, conflicted, usedEntry := matchCriterionEvidence(normalized, criteria)
	var issues []string
	for i, criterion := range criteria {
		switch {
		case len(matches[i]) > 1:
			issues = append(issues, fmt.Sprintf("duplicate criteria_evidence entry for %s (%q); supply each criterion_ref exactly once", refs[i].Ref, criterion))
		case conflicted[i]:
			issues = append(issues, fmt.Sprintf("conflicting criteria_evidence entry for %s (%q); criterion_ref does not match criterion text", refs[i].Ref, criterion))
		case len(matches[i]) == 0:
			issues = append(issues, fmt.Sprintf("missing criteria_evidence entry for %s (%q)", refs[i].Ref, criterion))
		}
	}
	for i, entry := range normalized {
		if !usedEntry[i] && entry.CriterionRef != "" {
			issues = append(issues, fmt.Sprintf("unknown or stale criterion_ref %q (not in current criteria revision)", entry.CriterionRef))
		}
	}
	return issues
}

func (result ValidatorResult) UnsatisfiableCriteria() []string {
	if len(result.NotVerified) == 0 {
		return nil
	}
	notVerified := make(map[string]struct{}, len(result.NotVerified))
	for _, criterion := range result.NotVerified {
		notVerified[criterion] = struct{}{}
	}
	seen := make(map[string]struct{})
	var criteria []string
	for _, entry := range result.CriteriaEvidence {
		if entry.Kind == EvidenceNotVerified && entry.UnverifiedClass == CriterionUnsatisfiable {
			if _, ok := notVerified[entry.Criterion]; ok {
				if _, dup := seen[entry.Criterion]; !dup {
					seen[entry.Criterion] = struct{}{}
					criteria = append(criteria, entry.Criterion)
				}
			}
		}
	}
	return criteria
}

func (result ValidatorResult) CapabilityUnavailableCriteria() []string {
	if len(result.NotVerified) == 0 {
		return nil
	}
	notVerified := make(map[string]struct{}, len(result.NotVerified))
	for _, criterion := range result.NotVerified {
		notVerified[criterion] = struct{}{}
	}
	seen := make(map[string]struct{})
	var criteria []string
	for _, entry := range result.CriteriaEvidence {
		if entry.Kind == EvidenceNotVerified && entry.UnverifiedClass == CriterionCapabilityUnavailable {
			if _, ok := notVerified[entry.Criterion]; ok {
				if _, dup := seen[entry.Criterion]; !dup {
					seen[entry.Criterion] = struct{}{}
					criteria = append(criteria, entry.Criterion)
				}
			}
		}
	}
	return criteria
}

func hasOtherUnverifiedCriteria(notVerified, excluded []string) bool {
	return slices.ContainsFunc(notVerified, func(criterion string) bool {
		return !slices.Contains(excluded, criterion)
	})
}

func ApplyCriterionPolicy(cfg ValidatorConfig, result *ValidatorResult) {
	unsatisfiable := len(result.UnsatisfiableCriteria()) > 0
	capabilityUnavailable := result.CapabilityUnavailableCriteria()
	hasCapabilityUnavailable := len(capabilityUnavailable) > 0
	reworkUnverified := cfg.UnverifiedCriteria != UnverifiedCriteriaDisclose && hasOtherUnverifiedCriteria(result.NotVerified, capabilityUnavailable)
	if unsatisfiable || hasCapabilityUnavailable || cfg.UnverifiedCriteria != UnverifiedCriteriaDisclose && len(result.NotVerified) > 0 {
		if normalizeValidatorVerdict(result.Verdict) != ValidatorVerdictError {
			verdict := normalizeValidatorVerdict(result.Verdict)
			result.Verdict = ValidatorVerdictRework
			effective := effectiveValidatorConfig(cfg)
			if hasCapabilityUnavailable && !unsatisfiable && !reworkUnverified && verdict != ValidatorVerdictRework && !validatorHasBlockedSeverity(effective, result.Findings) {
				result.Verdict = ValidatorVerdictWait
			} else if unsatisfiable && verdict != ValidatorVerdictRework && !validatorHasBlockedSeverity(effective, result.Findings) {
				result.Verdict = ValidatorVerdictWait
			}
		}
		disclosure := "Acceptance criteria not verified: " + strings.Join(result.NotVerified, "; ")
		if !strings.Contains(result.Summary, disclosure) {
			result.Summary = strings.TrimSpace(result.Summary + "\n" + disclosure)
		}
	}
}
