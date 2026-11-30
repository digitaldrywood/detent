package gate

import (
	"slices"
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

func sameCriterionEntry(a, b CriterionEvidence) bool {
	return strings.EqualFold(strings.TrimSpace(a.Kind), strings.TrimSpace(b.Kind)) &&
		strings.TrimSpace(a.Reference) == strings.TrimSpace(b.Reference) &&
		strings.TrimSpace(a.Behavior) == strings.TrimSpace(b.Behavior) &&
		slices.Equal(a.ReceiptIDs, b.ReceiptIDs) &&
		a.HeadSHA == b.HeadSHA &&
		a.TreeSHA == b.TreeSHA &&
		a.RestatesImplementation == b.RestatesImplementation &&
		strings.EqualFold(strings.TrimSpace(a.UnverifiedClass), strings.TrimSpace(b.UnverifiedClass))
}

type criterionMatch struct {
	entry    CriterionEvidence
	conflict bool
	resolved bool
	verified CriterionEvidence
	restates bool
}

type indexedAttachment struct {
	read      AttachmentRead
	duplicate bool
}

type indexedCommand struct {
	command   CommandResult
	duplicate bool
}

type legacyCommandKey struct {
	command string
	treeSHA string
}

type evidenceReceiptIndex struct {
	attachments map[string]indexedAttachment
	commands    map[string]indexedCommand
	legacy      map[legacyCommandKey]struct{}
	head        string
	tree        string
}

func newEvidenceReceiptIndex(reads []AttachmentRead, commands []CommandResult, head, tree string) evidenceReceiptIndex {
	idx := evidenceReceiptIndex{
		attachments: make(map[string]indexedAttachment, len(reads)),
		commands:    make(map[string]indexedCommand, len(commands)),
		legacy:      make(map[legacyCommandKey]struct{}, len(commands)),
		head:        head,
		tree:        tree,
	}
	for _, read := range reads {
		if existing, exists := idx.attachments[read.ReceiptID]; exists {
			existing.duplicate = true
			idx.attachments[read.ReceiptID] = existing
		} else {
			idx.attachments[read.ReceiptID] = indexedAttachment{read: read}
		}
	}
	for _, command := range commands {
		if existing, exists := idx.commands[command.ReceiptID]; exists {
			existing.duplicate = true
			idx.commands[command.ReceiptID] = existing
		} else {
			idx.commands[command.ReceiptID] = indexedCommand{command: command}
		}
		if command.Command != "" && command.ExitCode == 0 && head != "" && command.HeadSHA == head && command.TreeSHA != "" {
			idx.legacy[legacyCommandKey{command: command.Command, treeSHA: command.TreeSHA}] = struct{}{}
		}
	}
	return idx
}

func (idx evidenceReceiptIndex) resolveEntry(raw CriterionEvidence, versionID string) (CriterionEvidence, bool) {
	entry := raw
	entry.Kind = strings.ToLower(strings.TrimSpace(entry.Kind))
	entry.Reference = strings.TrimSpace(entry.Reference)
	entry.Behavior = strings.TrimSpace(entry.Behavior)
	if entry.Kind != EvidenceNotVerified || entry.RestatesImplementation {
		entry.UnverifiedClass = ""
	}
	restates := entry.RestatesImplementation
	if restates {
		entry.Kind = EvidenceNotVerified
		entry.Behavior = "Test restates the implementation instead of asserting the criterion's behavior"
	}
	if entry.Kind == EvidenceReceipt {
		for _, id := range entry.ReceiptIDs {
			if _, isAttachment := idx.attachments[id]; isAttachment {
				entry.Kind = EvidenceAttachment
				break
			}
		}
	}
	switch entry.Kind {
	case EvidenceAttachment:
		if !entry.matchesAttachmentReadsIndexed(idx) {
			entry.Kind = EvidenceNotVerified
			entry.Behavior = "Observed attachment and matching host read receipt required"
		}
	case EvidenceReceipt:
		if !entry.normalizeReceiptsIndexed(idx) {
			entry.Kind = EvidenceNotVerified
			entry.Behavior = "Missing, failed, or mismatched host command receipt"
		}
	case EvidenceTest:
		if entry.Reference == "" || entry.Behavior == "" {
			entry.Kind = EvidenceNotVerified
			entry.Behavior = "Named test and independent behavioral assertion required"
		}
	case EvidenceNotVerified:
	default:
		entry.Kind = EvidenceNotVerified
		entry.Behavior = "Unsupported evidence kind"
	}
	if entry.Kind == EvidenceNotVerified {
		if versionID != "" && strings.ToLower(strings.TrimSpace(entry.UnverifiedClass)) == CriterionUnsatisfiable {
			entry.UnverifiedClass = CriterionUnsatisfiable
		} else {
			entry.UnverifiedClass = CriterionReworkFixable
		}
		if entry.Reference == "" {
			entry.Reference = "Evidence not supplied"
		}
	} else {
		entry.UnverifiedClass = ""
	}
	return entry, restates
}

func recordCriterionMatch(index map[string]criterionMatch, key string, entry CriterionEvidence) {
	existing, exists := index[key]
	if !exists {
		index[key] = criterionMatch{entry: entry}
		return
	}
	if !existing.conflict && !sameCriterionEntry(existing.entry, entry) {
		existing.conflict = true
		index[key] = existing
	}
}

func NormalizeCriterionEvidence(result *ValidatorResult, criteria []string, tree string) {
	entries := make(map[string]criterionMatch, len(result.CriteriaEvidence))
	normalized := make(map[string]criterionMatch, len(result.CriteriaEvidence))
	for _, entry := range result.CriteriaEvidence {
		key := strings.TrimSpace(entry.Criterion)
		recordCriterionMatch(entries, key, entry)
		if norm := normalizeCriterionKey(key); norm != "" {
			recordCriterionMatch(normalized, norm, entry)
		}
	}
	receiptIndex := newEvidenceReceiptIndex(result.AttachmentReads, result.Commands, result.HeadSHA, tree)
	seenFindings := make(map[Finding]struct{}, len(result.Findings))
	for _, f := range result.Findings {
		seenFindings[f] = struct{}{}
	}
	result.CriteriaEvidence = nil
	result.NotVerified = nil
	for _, criterion := range criteria {
		entry := CriterionEvidence{Criterion: criterion, Kind: EvidenceNotVerified, UnverifiedClass: CriterionReworkFixable, Reference: "Evidence not supplied"}
		var targetIndex map[string]criterionMatch
		var targetKey string
		match, exists := entries[criterion]
		ok := exists && !match.conflict
		if ok {
			targetIndex, targetKey = entries, criterion
		} else if !exists {
			if norm := normalizeCriterionKey(criterion); norm != "" {
				if normMatch, normExists := normalized[norm]; normExists && !normMatch.conflict {
					match, ok = normMatch, true
					targetIndex, targetKey = normalized, norm
				}
			}
		}
		if ok {
			if !match.resolved {
				match.verified, match.restates = receiptIndex.resolveEntry(match.entry, result.VersionID)
				match.resolved = true
				targetIndex[targetKey] = match
			}
			entry = match.verified
			entry.Criterion = criterion
			if match.restates {
				finding := Finding{Severity: "p3", Body: criterion + ": " + entry.Behavior + " (" + entry.Reference + ")"}
				if _, seen := seenFindings[finding]; !seen {
					seenFindings[finding] = struct{}{}
					result.Findings = append(result.Findings, finding)
				}
			}
		}
		if entry.Kind == EvidenceNotVerified {
			result.NotVerified = append(result.NotVerified, criterion)
		}
		result.CriteriaEvidence = append(result.CriteriaEvidence, entry)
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

func (entry *CriterionEvidence) matchesAttachmentReadsIndexed(idx evidenceReceiptIndex) bool {
	if entry.Reference == "" || entry.Behavior == "" || len(entry.ReceiptIDs) == 0 || idx.head == "" {
		return false
	}
	tree := idx.tree
	seen := make(map[string]bool, len(entry.ReceiptIDs))
	var commandIDs []string
	observedAttachment := false
	for _, id := range entry.ReceiptIDs {
		if strings.TrimSpace(id) == "" || seen[id] {
			return false
		}
		seen[id] = true
		rec, found := idx.attachments[id]
		if !found {
			commandIDs = append(commandIDs, id)
			continue
		}
		if rec.duplicate || rec.read.AttachmentID == "" || rec.read.SHA256 == "" || rec.read.HeadSHA != idx.head || rec.read.TreeSHA == "" || tree != "" && rec.read.TreeSHA != tree {
			return false
		}
		tree = rec.read.TreeSHA
		observedAttachment = true
	}
	if !observedAttachment {
		return false
	}
	if len(commandIDs) > 0 {
		commandEntry := *entry
		commandEntry.ReceiptIDs = commandIDs
		subIdx := idx
		subIdx.tree = tree
		if !commandEntry.normalizeReceiptsIndexed(subIdx) {
			return false
		}
	}
	entry.HeadSHA = idx.head
	entry.TreeSHA = tree
	return true
}

func (entry *CriterionEvidence) normalizeReceiptsIndexed(idx evidenceReceiptIndex) bool {
	if entry.Reference == "" || entry.Behavior == "" || idx.head == "" {
		return false
	}
	tree := idx.tree
	if len(entry.ReceiptIDs) == 0 {
		if entry.HeadSHA != idx.head || entry.TreeSHA == "" || tree != "" && entry.TreeSHA != tree {
			return false
		}
		_, ok := idx.legacy[legacyCommandKey{command: entry.Reference, treeSHA: entry.TreeSHA}]
		return ok
	}
	seen := make(map[string]bool, len(entry.ReceiptIDs))
	var selected CommandResult
	for _, id := range entry.ReceiptIDs {
		if strings.TrimSpace(id) == "" || seen[id] {
			return false
		}
		seen[id] = true
		rec, found := idx.commands[id]
		if !found || rec.duplicate || rec.command.Command == "" || rec.command.ExitCode != 0 || rec.command.HeadSHA != idx.head || rec.command.TreeSHA == "" || tree != "" && rec.command.TreeSHA != tree {
			return false
		}
		tree = rec.command.TreeSHA
		selected = rec.command
	}
	entry.HeadSHA = selected.HeadSHA
	entry.TreeSHA = selected.TreeSHA
	return true
}

func ApplyCriterionPolicy(cfg ValidatorConfig, result *ValidatorResult) {
	unsatisfiable := len(result.UnsatisfiableCriteria()) > 0
	if unsatisfiable || cfg.UnverifiedCriteria != UnverifiedCriteriaDisclose && len(result.NotVerified) > 0 {
		if normalizeValidatorVerdict(result.Verdict) != ValidatorVerdictError {
			verdict := normalizeValidatorVerdict(result.Verdict)
			result.Verdict = ValidatorVerdictRework
			if effective := effectiveValidatorConfig(cfg); unsatisfiable && verdict != ValidatorVerdictRework && !validatorHasBlockedSeverity(effective, result.Findings) && result.Score >= effective.MinScore {
				result.Verdict = ValidatorVerdictWait
			}
		}
		disclosure := "Acceptance criteria not verified: " + strings.Join(result.NotVerified, "; ")
		if !strings.Contains(result.Summary, disclosure) {
			result.Summary = strings.TrimSpace(result.Summary + "\n" + disclosure)
		}
	}
}
