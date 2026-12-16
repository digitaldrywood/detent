package gate

import (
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

type CriterionEvidence struct {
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

func criterionWords(s string) map[string]struct{} {
	words := make(map[string]struct{})
	for _, field := range strings.Fields(normalizeCriterionKey(s)) {
		field = strings.Trim(field, ",.?!:;()[]{}\"'")
		if len(field) >= 2 {
			words[field] = struct{}{}
		}
	}
	return words
}

func wordOverlap(a, b map[string]struct{}) int {
	count := 0
	for w := range a {
		if _, ok := b[w]; ok {
			count++
		}
	}
	return count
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

	matched := make([]bool, len(criteria))
	assigned := make([]CriterionEvidence, len(criteria))
	usedEntry := make([]bool, len(resolved))

	exactIndex := make(map[string]int, len(criteria))
	normIndex := make(map[string]int, len(criteria))
	for i, criterion := range criteria {
		exactIndex[criterion] = i
		if norm := normalizeCriterionKey(criterion); norm != "" {
			if _, exists := normIndex[norm]; !exists {
				normIndex[norm] = i
			}
		}
	}

	// Pass 1: exact or normalized key match.
	for i, entry := range resolved {
		if idx, ok := exactIndex[entry.Criterion]; ok && !matched[idx] {
			entry.Criterion = criteria[idx]
			assigned[idx] = entry
			matched[idx] = true
			usedEntry[i] = true
		} else if norm := normalizeCriterionKey(entry.Criterion); norm != "" {
			if idx, ok := normIndex[norm]; ok && !matched[idx] {
				entry.Criterion = criteria[idx]
				assigned[idx] = entry
				matched[idx] = true
				usedEntry[i] = true
			}
		}
	}

	// Pass 2: paraphrase match remaining supplied entries to unmatched criteria.
	criteriaWordSets := make([]map[string]struct{}, len(criteria))
	for i, criterion := range criteria {
		if !matched[i] {
			criteriaWordSets[i] = criterionWords(criterion)
		}
	}
	for i, entry := range resolved {
		if usedEntry[i] {
			continue
		}
		bestIdx := -1
		bestScore := 0
		entryWords := criterionWords(entry.Criterion)
		for j := range criteria {
			if matched[j] {
				continue
			}
			score := wordOverlap(entryWords, criteriaWordSets[j])
			if score > bestScore {
				bestScore = score
				bestIdx = j
			}
		}
		if bestIdx >= 0 {
			entry.Criterion = criteria[bestIdx]
			assigned[bestIdx] = entry
			matched[bestIdx] = true
			usedEntry[i] = true
		}
	}

	result.CriteriaEvidence = make([]CriterionEvidence, 0, len(criteria))
	result.NotVerified = nil
	for i, criterion := range criteria {
		entry := assigned[i]
		if !matched[i] {
			entry = CriterionEvidence{
				Criterion:       criterion,
				Kind:            EvidenceNotVerified,
				UnverifiedClass: CriterionReworkFixable,
				Reference:       "Evidence not supplied",
			}
		}
		if entry.Kind == EvidenceNotVerified {
			result.NotVerified = append(result.NotVerified, criterion)
		}
		result.CriteriaEvidence = append(result.CriteriaEvidence, entry)
	}
	for i, entry := range resolved {
		if !usedEntry[i] && entry.Kind == EvidenceNotVerified && entry.Criterion != "" && !slices.Contains(result.NotVerified, entry.Criterion) {
			result.NotVerified = append(result.NotVerified, entry.Criterion)
			result.CriteriaEvidence = append(result.CriteriaEvidence, entry)
		}
	}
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
			} else if unsatisfiable && verdict != ValidatorVerdictRework && !validatorHasBlockedSeverity(effective, result.Findings) && result.Score >= effective.MinScore {
				result.Verdict = ValidatorVerdictWait
			}
		}
		disclosure := "Acceptance criteria not verified: " + strings.Join(result.NotVerified, "; ")
		if !strings.Contains(result.Summary, disclosure) {
			result.Summary = strings.TrimSpace(result.Summary + "\n" + disclosure)
		}
	}
}
