package gate

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	UnverifiedCriteriaRework   = "rework"
	UnverifiedCriteriaDisclose = "pass-with-disclosure"
	EvidenceReceipt            = "receipt"
	EvidenceTest               = "test"
	EvidenceAttachment         = "attachment"
	EvidenceNotVerified        = "not_verified"
	CriterionReworkFixable     = "rework_fixable"
	CriterionUnsatisfiable     = "unsatisfiable"
)

type AttachmentRead struct {
	ReceiptID    string `json:"receipt_id"`
	AttachmentID string `json:"attachment_id"`
	SHA256       string `json:"sha256"`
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

func NormalizeCriterionEvidence(result *ValidatorResult, criteria []string, tree string) {
	canonicalByExact := make(map[string]string, len(criteria))
	canonicalByNorm := make(map[string]string, len(criteria))
	for _, criterion := range criteria {
		canonicalByExact[criterion] = criterion
		if norm := normalizeCriterionKey(criterion); norm != "" {
			if _, exists := canonicalByNorm[norm]; !exists {
				canonicalByNorm[norm] = criterion
			}
		}
	}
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

	normalized := make([]CriterionEvidence, 0, len(result.CriteriaEvidence))
	result.NotVerified = nil
	for _, raw := range result.CriteriaEvidence {
		entry := raw
		entry.Criterion = strings.TrimSpace(entry.Criterion)
		if c, ok := canonicalByExact[entry.Criterion]; ok {
			entry.Criterion = c
		} else if norm := normalizeCriterionKey(entry.Criterion); norm != "" {
			if c, ok := canonicalByNorm[norm]; ok {
				entry.Criterion = c
			}
		}
		entry.Kind = strings.ToLower(strings.TrimSpace(entry.Kind))
		entry.Reference = strings.TrimSpace(entry.Reference)
		entry.Behavior = strings.TrimSpace(entry.Behavior)

		if entry.Kind == EvidenceReceipt {
			for _, id := range entry.ReceiptIDs {
				if _, isAttachment := attachments[id]; isAttachment {
					entry.Kind = EvidenceAttachment
					break
				}
			}
		}
		if result.HeadSHA != "" && (entry.Kind == EvidenceAttachment || entry.Kind == EvidenceReceipt) {
			for _, id := range entry.ReceiptIDs {
				if read, ok := attachments[id]; ok && read.HeadSHA == result.HeadSHA && read.TreeSHA != "" && (tree == "" || read.TreeSHA == tree) {
					entry.HeadSHA = result.HeadSHA
					entry.TreeSHA = read.TreeSHA
					break
				}
				if cmd, ok := commands[id]; ok && cmd.HeadSHA == result.HeadSHA && cmd.TreeSHA != "" && (tree == "" || cmd.TreeSHA == tree) {
					entry.HeadSHA = cmd.HeadSHA
					entry.TreeSHA = cmd.TreeSHA
					break
				}
			}
		}

		if entry.Kind == EvidenceNotVerified {
			if result.VersionID != "" && strings.ToLower(strings.TrimSpace(entry.UnverifiedClass)) == CriterionUnsatisfiable {
				entry.UnverifiedClass = CriterionUnsatisfiable
			} else {
				entry.UnverifiedClass = CriterionReworkFixable
			}
			if entry.Criterion != "" {
				result.NotVerified = append(result.NotVerified, entry.Criterion)
			}
		} else {
			entry.UnverifiedClass = ""
		}
		normalized = append(normalized, entry)
	}
	result.CriteriaEvidence = normalized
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

func ApplyCriterionPolicy(cfg ValidatorConfig, result *ValidatorResult) {
	if len(result.UnsatisfiableCriteria()) > 0 {
		if normalizeValidatorVerdict(result.Verdict) != ValidatorVerdictError {
			verdict := normalizeValidatorVerdict(result.Verdict)
			if effective := effectiveValidatorConfig(cfg); verdict != ValidatorVerdictRework && !validatorHasBlockedSeverity(effective, result.Findings) && result.Score >= effective.MinScore {
				result.Verdict = ValidatorVerdictWait
			}
		}
	}
	if len(result.NotVerified) > 0 {
		disclosure := "Acceptance criteria not verified: " + strings.Join(result.NotVerified, "; ")
		if !strings.Contains(result.Summary, disclosure) {
			result.Summary = strings.TrimSpace(result.Summary + "\n" + disclosure)
		}
	}
}
