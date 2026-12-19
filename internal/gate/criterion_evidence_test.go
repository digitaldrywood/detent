package gate

import (
	"slices"
	"strings"
	"testing"
)

func TestCriterionEvidencePolicyAndReferenceMatching(t *testing.T) {
	t.Parallel()
	head, tree := "head123", "tree123"
	passedCommand := CommandResult{ReceiptID: "rcpt-1", Command: "go test ./...", HeadSHA: head, TreeSHA: tree, ExitCode: 0}
	failedCommand := CommandResult{ReceiptID: "rcpt-fail", Command: "go test ./...", HeadSHA: head, TreeSHA: tree, ExitCode: 1}
	staleHeadCommand := CommandResult{ReceiptID: "rcpt-stale-head", Command: "go test ./...", HeadSHA: "older-head", TreeSHA: tree, ExitCode: 0}
	staleTreeCommand := CommandResult{ReceiptID: "rcpt-stale-tree", Command: "go test ./...", HeadSHA: head, TreeSHA: "older-tree", ExitCode: 0}
	attachmentRead := AttachmentRead{ReceiptID: "att-1", AttachmentID: "asset-1", SHA256: "abc", ContentType: "image/png", HeadSHA: head, TreeSHA: tree}
	textAttachmentRead := AttachmentRead{ReceiptID: "att-text-1", AttachmentID: "asset-text-1", SHA256: "def", ContentType: "text/plain", HeadSHA: head, TreeSHA: tree}

	similarCriteria := []string{"Reject invalid input", "Return valid input"}
	similarRefs := CriterionReferences(similarCriteria)
	updatedOrderCriteria := []string{"Return valid input", "Reject invalid input"}
	updatedTextCriteria := []string{"Reject invalid input", "Return canonical output"}
	removedCriterionRefs := CriterionReferences([]string{"Reject invalid input", "Return valid input", "Log audit event"})

	for _, tc := range []struct {
		name            string
		policy          string
		entries         []CriterionEvidence
		criteria        []string
		score           float64
		findings        []Finding
		extraReads      []AttachmentRead
		wantVerdict     string
		wantNotVerified []string
		wantDecision    bool
		wantAction      Action
		wantRefs        []string
	}{
		{
			name:            "paraphrased criteria without criterion_ref cannot satisfy requirements",
			policy:          UnverifiedCriteriaRework,
			criteria:        similarCriteria,
			entries:         []CriterionEvidence{{Criterion: "Invalid input is rejected cleanly", Kind: EvidenceTest, Reference: "TestReject"}, {Criterion: "Valid input is returned", Kind: EvidenceTest, Reference: "TestReturn"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: similarCriteria,
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:        "two similar criteria in reversed order match exact references without swapping",
			policy:      UnverifiedCriteriaRework,
			criteria:    similarCriteria,
			entries:     []CriterionEvidence{{CriterionRef: similarRefs[1].Ref, Criterion: similarCriteria[1], Kind: EvidenceTest, Reference: "TestReturn"}, {CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestReject"}},
			wantVerdict: ValidatorVerdictPass,
			wantRefs:    []string{"TestReject", "TestReturn"},
		},
		{
			name:        "valid criterion_ref allows paraphrased criterion text without matching another criterion",
			policy:      UnverifiedCriteriaRework,
			criteria:    similarCriteria,
			entries:     []CriterionEvidence{{CriterionRef: similarRefs[1].Ref, Criterion: "Valid input is returned", Kind: EvidenceTest, Reference: "TestReturn"}, {CriterionRef: similarRefs[0].Ref, Criterion: "Invalid input is rejected", Kind: EvidenceTest, Reference: "TestReject"}},
			wantVerdict: ValidatorVerdictPass,
			wantRefs:    []string{"TestReject", "TestReturn"},
		},
		{
			name:            "conflicting criterion_ref and other criterion text is rejected as ambiguous",
			policy:          UnverifiedCriteriaRework,
			criteria:        similarCriteria,
			entries:         []CriterionEvidence{{CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[1], Kind: EvidenceTest, Reference: "TestSwap1"}, {CriterionRef: similarRefs[1].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestSwap2"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: similarCriteria,
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "duplicated criterion_ref does not attach to sibling criterion and requires disambiguation",
			policy:          UnverifiedCriteriaRework,
			criteria:        similarCriteria,
			entries:         []CriterionEvidence{{CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestRejectA"}, {CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestRejectB"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: similarCriteria,
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "duplicated exact criterion text does not fuzzy-attach to sibling criterion",
			policy:          UnverifiedCriteriaRework,
			criteria:        similarCriteria,
			entries:         []CriterionEvidence{{Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestRejectA"}, {Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestRejectB"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: similarCriteria,
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "omitted criterion with overlapping extra entry does not silently attach",
			policy:          UnverifiedCriteriaRework,
			criteria:        similarCriteria,
			entries:         []CriterionEvidence{{CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestReject"}, {Criterion: "Input validation helper works", Kind: EvidenceTest, Reference: "TestHelper"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Return valid input"},
			wantDecision:    true,
			wantAction:      ActionRework,
			wantRefs:        []string{"TestReject", "Evidence not supplied"},
		},
		{
			name:            "updated issue reordered criteria rejects stale criterion_ref from previous revision",
			policy:          UnverifiedCriteriaRework,
			criteria:        updatedOrderCriteria,
			entries:         []CriterionEvidence{{CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestReject"}, {CriterionRef: similarRefs[1].Ref, Criterion: similarCriteria[1], Kind: EvidenceTest, Reference: "TestReturn"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: updatedOrderCriteria,
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "updated issue edited criterion rejects stale criterion_ref from previous revision",
			policy:          UnverifiedCriteriaRework,
			criteria:        updatedTextCriteria,
			entries:         []CriterionEvidence{{CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestReject"}, {CriterionRef: similarRefs[1].Ref, Criterion: similarCriteria[1], Kind: EvidenceTest, Reference: "TestReturn"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Reject invalid input", "Return canonical output", "Return valid input"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "stale extra criterion_ref from removed criterion fails membership validation",
			policy:          UnverifiedCriteriaRework,
			criteria:        similarCriteria,
			entries:         []CriterionEvidence{{CriterionRef: similarRefs[0].Ref, Criterion: similarCriteria[0], Kind: EvidenceTest, Reference: "TestReject"}, {CriterionRef: similarRefs[1].Ref, Criterion: similarCriteria[1], Kind: EvidenceTest, Reference: "TestReturn"}, {CriterionRef: removedCriterionRefs[2].Ref, Criterion: "Log audit event", Kind: EvidenceTest, Reference: "TestAudit"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Log audit event"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:        "normalized criterion text still matches without criterion_ref",
			policy:      UnverifiedCriteriaRework,
			criteria:    similarCriteria,
			entries:     []CriterionEvidence{{Criterion: "- `Return valid input.`", Kind: EvidenceTest, Reference: "TestReturn"}, {Criterion: "1. Reject invalid input;", Kind: EvidenceTest, Reference: "TestReject"}},
			wantVerdict: ValidatorVerdictPass,
			wantRefs:    []string{"TestReject", "TestReturn"},
		},
		{
			name:            "swapped refs on distinct criteria with identical normalized keys stay unverified",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Preserve foo_bar", "Preserve foobar"},
			entries:         []CriterionEvidence{{CriterionRef: CriterionReferences([]string{"Preserve foo_bar", "Preserve foobar"})[0].Ref, Criterion: "Preserve foobar", Kind: EvidenceTest, Reference: "TestFoobar"}, {CriterionRef: CriterionReferences([]string{"Preserve foo_bar", "Preserve foobar"})[1].Ref, Criterion: "Preserve foo_bar", Kind: EvidenceTest, Reference: "TestFooBar"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Preserve foo_bar", "Preserve foobar"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:        "correct refs on distinct criteria with identical normalized keys pass",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Preserve foo_bar", "Preserve foobar"},
			entries:     []CriterionEvidence{{CriterionRef: CriterionReferences([]string{"Preserve foo_bar", "Preserve foobar"})[0].Ref, Criterion: "Preserve foo_bar", Kind: EvidenceTest, Reference: "TestFooBar"}, {CriterionRef: CriterionReferences([]string{"Preserve foo_bar", "Preserve foobar"})[1].Ref, Criterion: "Preserve foobar", Kind: EvidenceTest, Reference: "TestFoobar"}},
			wantVerdict: ValidatorVerdictPass,
			wantRefs:    []string{"TestFooBar", "TestFoobar"},
		},
		{
			name:        "valid criterion_ref with non-conflicting paraphrase still passes",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Preserve foo_bar", "Preserve foobar"},
			entries:     []CriterionEvidence{{CriterionRef: CriterionReferences([]string{"Preserve foo_bar", "Preserve foobar"})[0].Ref, Criterion: "Underscore variant kept", Kind: EvidenceTest, Reference: "TestFooBar"}, {CriterionRef: CriterionReferences([]string{"Preserve foo_bar", "Preserve foobar"})[1].Ref, Criterion: "Plain variant kept", Kind: EvidenceTest, Reference: "TestFoobar"}},
			wantVerdict: ValidatorVerdictPass,
			wantRefs:    []string{"TestFooBar", "TestFoobar"},
		},
		{
			name:            "valid criterion_ref still requires authentic receipt",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{CriterionRef: CriterionReferences([]string{"Focused PostgreSQL test passes"})[0].Ref, Criterion: "Focused PostgreSQL test passes", Kind: EvidenceReceipt, ReceiptIDs: []string{"rcpt-stale-head"}}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "unrelated zero-word-overlap entry cannot satisfy criterion",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Preserve timestamps"},
			entries:         []CriterionEvidence{{Criterion: "Sort colors", Kind: EvidenceTest, Reference: "TestColors"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Preserve timestamps"},
			wantDecision:    true,
		},
		{
			name:            "empty receipt IDs on receipt evidence fails rework policy",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Tests pass"},
			entries:         []CriterionEvidence{{Criterion: "Tests pass", Kind: EvidenceReceipt}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Tests pass"},
			wantDecision:    true,
		},
		{
			name:            "empty receipt IDs on attachment evidence fails rework policy",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Inspect attachment"},
			entries:         []CriterionEvidence{{Criterion: "Inspect attachment", Kind: EvidenceAttachment}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Inspect attachment"},
			wantDecision:    true,
		},
		{
			name:        "missing reference and behavior do not downgrade test or passing receipt",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Reject invalid input", "Return valid input"},
			entries:     []CriterionEvidence{{Criterion: "Reject invalid input", Kind: EvidenceTest}, {Criterion: "Return valid input", Kind: EvidenceReceipt, ReceiptIDs: []string{"rcpt-1"}}},
			wantVerdict: ValidatorVerdictPass,
		},
		{
			name:        "attachment evidence binds head and tree",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Inspect attachment"},
			entries:     []CriterionEvidence{{Criterion: "Inspect attachment", Kind: EvidenceAttachment, ReceiptIDs: []string{"att-1"}}},
			wantVerdict: ValidatorVerdictPass,
		},
		{
			name:            "attachment read receipt alone cannot satisfy execution receipt evidence",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceReceipt, Reference: "pg.log", ReceiptIDs: []string{"att-1"}, Behavior: "Read worker-attached log without host execution"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "attachment read receipt with failed command receipt is rejected for receipt evidence",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceReceipt, Reference: "pg.log + go test", ReceiptIDs: []string{"att-1", "rcpt-fail"}}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "attachment read receipt with stale command receipt is rejected for attachment evidence",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Inspect attachment and passing test"},
			entries:         []CriterionEvidence{{Criterion: "Inspect attachment and passing test", Kind: EvidenceAttachment, Reference: "screen.png + go test", ReceiptIDs: []string{"att-1", "rcpt-stale-head"}}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Inspect attachment and passing test"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "command receipt alone cannot satisfy attachment evidence",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Inspect attachment"},
			entries:         []CriterionEvidence{{Criterion: "Inspect attachment", Kind: EvidenceAttachment, ReceiptIDs: []string{"rcpt-1"}}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Inspect attachment"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:        "combined attachment and passing command receipts are accepted for receipt evidence",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Focused PostgreSQL test passes"},
			entries:     []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceReceipt, ReceiptIDs: []string{"att-1", "rcpt-1"}}},
			wantVerdict: ValidatorVerdictPass,
		},
		{
			name:        "combined attachment and passing command receipts are accepted for attachment evidence",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Inspect attachment and passing test"},
			entries:     []CriterionEvidence{{Criterion: "Inspect attachment and passing test", Kind: EvidenceAttachment, ReceiptIDs: []string{"att-1", "rcpt-1"}}},
			wantVerdict: ValidatorVerdictPass,
		},
		{
			name:            "text attachment read receipt alone cannot satisfy attachment evidence",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceAttachment, Reference: "pg.log", ReceiptIDs: []string{"att-text-1"}, Behavior: "Read worker-attached log without host execution"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:        "text attachment with passing command receipt is accepted for attachment evidence",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Focused PostgreSQL test passes"},
			entries:     []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceAttachment, Reference: "pg.log + go test", ReceiptIDs: []string{"att-text-1", "rcpt-1"}}},
			wantVerdict: ValidatorVerdictPass,
		},
		{
			name:            "legacy attachment read without content type cannot satisfy standalone attachment evidence",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceAttachment, Reference: "pg.log", ReceiptIDs: []string{"att-legacy"}}},
			extraReads:      []AttachmentRead{{ReceiptID: "att-legacy", AttachmentID: "asset-legacy", SHA256: "ghi", HeadSHA: head, TreeSHA: tree}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "failed command receipt cannot verify criterion and triggers rework",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Tests pass"},
			entries:         []CriterionEvidence{{Criterion: "Tests pass", Kind: EvidenceReceipt, ReceiptIDs: []string{"rcpt-fail"}}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Tests pass"},
			wantDecision:    true,
		},
		{
			name:            "mixed passing and failed command receipts cannot verify criterion",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Tests pass"},
			entries:         []CriterionEvidence{{Criterion: "Tests pass", Kind: EvidenceReceipt, ReceiptIDs: []string{"rcpt-1", "rcpt-fail"}}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Tests pass"},
			wantDecision:    true,
		},
		{
			name:            "restated implementation test cannot verify criterion",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Reject invalid input"},
			entries:         []CriterionEvidence{{Criterion: "Reject invalid input", Kind: EvidenceTest, Reference: "TestReject", RestatesImplementation: true}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Reject invalid input"},
			wantDecision:    true,
		},
		{
			name:            "omitted criterion is accounted for and triggers rework",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Reject invalid input", "Return valid input"},
			entries:         []CriterionEvidence{{Criterion: "Reject invalid input", Kind: EvidenceTest}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Return valid input"},
			wantDecision:    true,
		},
		{
			name:            "explicit rework_fixable triggers rework under rework policy",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Reject invalid input"},
			entries:         []CriterionEvidence{{Criterion: "Reject invalid input", Kind: EvidenceNotVerified, UnverifiedClass: CriterionReworkFixable}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Reject invalid input"},
			wantDecision:    true,
		},
		{
			name:            "explicit rework_fixable passes with disclosure under disclose policy",
			policy:          UnverifiedCriteriaDisclose,
			criteria:        []string{"Reject invalid input"},
			entries:         []CriterionEvidence{{Criterion: "Reject invalid input", Kind: EvidenceNotVerified, UnverifiedClass: CriterionReworkFixable}},
			wantVerdict:     ValidatorVerdictPass,
			wantNotVerified: []string{"Reject invalid input"},
		},
		{
			name:            "explicit unsatisfiable escalates to wait",
			policy:          UnverifiedCriteriaDisclose,
			criteria:        []string{"Production client signs in"},
			entries:         []CriterionEvidence{{Criterion: "Production client signs in", Kind: EvidenceNotVerified, UnverifiedClass: CriterionUnsatisfiable, Reference: "Needs production"}},
			wantVerdict:     ValidatorVerdictWait,
			wantNotVerified: []string{"Production client signs in"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "explicit unsatisfiable stays wait at low score",
			policy:          UnverifiedCriteriaDisclose,
			criteria:        []string{"Production client signs in"},
			entries:         []CriterionEvidence{{Criterion: "Production client signs in", Kind: EvidenceNotVerified, UnverifiedClass: CriterionUnsatisfiable, Reference: "Needs production"}},
			score:           0.2,
			wantVerdict:     ValidatorVerdictWait,
			wantNotVerified: []string{"Production client signs in"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:        "complete evidence passes at score 0.79",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Tests pass"},
			entries:     []CriterionEvidence{{Criterion: "Tests pass", Kind: EvidenceReceipt, ReceiptIDs: []string{"rcpt-1"}, Behavior: "Unit suite passed"}},
			score:       0.79,
			wantVerdict: ValidatorVerdictPass,
		},
		{
			name:        "complete evidence passes at score 0.81",
			policy:      UnverifiedCriteriaRework,
			criteria:    []string{"Tests pass"},
			entries:     []CriterionEvidence{{Criterion: "Tests pass", Kind: EvidenceReceipt, ReceiptIDs: []string{"rcpt-1"}, Behavior: "Unit suite passed"}},
			score:       0.81,
			wantVerdict: ValidatorVerdictPass,
		},
		{
			name:         "complete evidence with blocking finding reworks at score 0.99",
			policy:       UnverifiedCriteriaRework,
			criteria:     []string{"Tests pass"},
			entries:      []CriterionEvidence{{Criterion: "Tests pass", Kind: EvidenceReceipt, ReceiptIDs: []string{"rcpt-1"}, Behavior: "Unit suite passed"}},
			findings:     []Finding{{Severity: "p1", Body: "Data race in handler"}},
			score:        0.99,
			wantVerdict:  ValidatorVerdictPass,
			wantDecision: true,
			wantAction:   ActionRework,
		},
		{
			name:            "capability_unavailable stays wait without rework",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceNotVerified, UnverifiedClass: CriterionCapabilityUnavailable, Reference: "Missing read_attachment and detent_run_validation"}},
			score:           0.2,
			wantVerdict:     ValidatorVerdictWait,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionWait,
		},
		{
			name:            "capability_unavailable with rework_fixable forces rework",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes", "Reject invalid input"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceNotVerified, UnverifiedClass: CriterionCapabilityUnavailable, Reference: "Missing read_attachment"}, {Criterion: "Reject invalid input", Kind: EvidenceNotVerified, UnverifiedClass: CriterionReworkFixable, Reference: "Missing test"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes", "Reject invalid input"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "capability_unavailable with rework_fixable under disclose waits without accepting",
			policy:          UnverifiedCriteriaDisclose,
			criteria:        []string{"Focused PostgreSQL test passes", "Reject invalid input"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceNotVerified, UnverifiedClass: CriterionCapabilityUnavailable, Reference: "Missing read_attachment"}, {Criterion: "Reject invalid input", Kind: EvidenceNotVerified, UnverifiedClass: CriterionReworkFixable, Reference: "Missing test"}},
			wantVerdict:     ValidatorVerdictWait,
			wantNotVerified: []string{"Focused PostgreSQL test passes", "Reject invalid input"},
			wantDecision:    true,
			wantAction:      ActionWait,
		},
		{
			name:            "capability_unavailable with blocking finding forces rework",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceNotVerified, UnverifiedClass: CriterionCapabilityUnavailable, Reference: "Missing read_attachment"}},
			findings:        []Finding{{Severity: "p1", Body: "Broken query"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "unbound attachment read without tree is rejected",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceAttachment, Reference: "pg.log", ReceiptIDs: []string{"attachment:att_unbound:sha"}, Behavior: "Log inspected"}},
			extraReads:      []AttachmentRead{{ReceiptID: "attachment:att_unbound:sha", AttachmentID: "att_unbound", SHA256: "sha", ProjectID: "prj_example", HeadSHA: head, TreeSHA: ""}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "stale head command receipt is rejected",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceReceipt, Reference: "go test ./...", ReceiptIDs: []string{"rcpt-stale-head"}, Behavior: "Ran on older head"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "stale tree command receipt is rejected",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceReceipt, Reference: "go test ./...", ReceiptIDs: []string{"rcpt-stale-tree"}, Behavior: "Ran on older tree"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "worker-only fabricated receipt ID is rejected",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceReceipt, Reference: "pg.log", ReceiptIDs: []string{"worker:pg-integration.log"}, Behavior: "Worker claimed pass"}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
		{
			name:            "stale head attachment read is rejected",
			policy:          UnverifiedCriteriaRework,
			criteria:        []string{"Focused PostgreSQL test passes"},
			entries:         []CriterionEvidence{{Criterion: "Focused PostgreSQL test passes", Kind: EvidenceAttachment, Reference: "pg.log", ReceiptIDs: []string{"attachment:att_stale:sha"}, Behavior: "Inspected on older head"}},
			extraReads:      []AttachmentRead{{ReceiptID: "attachment:att_stale:sha", AttachmentID: "att_stale", SHA256: "sha", ProjectID: "prj_example", HeadSHA: "older-head", TreeSHA: tree}},
			wantVerdict:     ValidatorVerdictRework,
			wantNotVerified: []string{"Focused PostgreSQL test passes"},
			wantDecision:    true,
			wantAction:      ActionRework,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := tc.score
			if score == 0 {
				score = 0.95
			}
			reads := append([]AttachmentRead{attachmentRead, textAttachmentRead}, tc.extraReads...)
			result := ValidatorResult{
				Submitted:        true,
				Verdict:          ValidatorVerdictPass,
				Score:            score,
				HeadSHA:          head,
				VersionID:        "ver-1",
				Commands:         []CommandResult{passedCommand, failedCommand, staleHeadCommand, staleTreeCommand},
				AttachmentReads:  reads,
				CriteriaEvidence: tc.entries,
				Findings:         tc.findings,
			}
			NormalizeCriterionEvidence(&result, tc.criteria, tree)
			prePolicy := result
			cfg := ValidatorConfig{Enabled: true, MinScore: 0.8, BlockOn: []string{"p1"}, UnverifiedCriteria: tc.policy}
			ApplyCriterionPolicy(cfg, &result)
			if result.Verdict != tc.wantVerdict {
				t.Fatalf("verdict = %q, want %q (notVerified=%v)", result.Verdict, tc.wantVerdict, result.NotVerified)
			}
			if !slices.Equal(result.NotVerified, tc.wantNotVerified) {
				t.Fatalf("notVerified = %v, want %v", result.NotVerified, tc.wantNotVerified)
			}
			if len(tc.wantNotVerified) > 0 && tc.policy != UnverifiedCriteriaDisclose && !strings.Contains(result.Summary, "Acceptance criteria not verified:") {
				t.Fatalf("summary missing disclosure: %q", result.Summary)
			}
			for _, candidate := range []struct {
				label  string
				result ValidatorResult
			}{
				{label: "post-policy", result: result},
				{label: "pre-policy", result: prePolicy},
			} {
				decision, stopped := EvaluateValidator(cfg, candidate.result)
				if stopped != tc.wantDecision {
					t.Fatalf("EvaluateValidator(%s) stopped = %v (%+v), want %v", candidate.label, stopped, decision, tc.wantDecision)
				}
				if tc.wantAction != "" && decision.Action != tc.wantAction {
					t.Fatalf("EvaluateValidator(%s) action = %q, want %q", candidate.label, decision.Action, tc.wantAction)
				}
			}
			if tc.name == "attachment evidence binds head and tree" {
				if result.CriteriaEvidence[0].Kind != EvidenceAttachment || result.CriteriaEvidence[0].HeadSHA != head || result.CriteriaEvidence[0].TreeSHA != tree {
					t.Fatalf("attachment normalization = %+v", result.CriteriaEvidence[0])
				}
			}
			for i, wantRef := range tc.wantRefs {
				if i >= len(result.CriteriaEvidence) || result.CriteriaEvidence[i].Reference != wantRef {
					t.Fatalf("criteria_evidence[%d] = %+v, want reference %q", i, result.CriteriaEvidence, wantRef)
				}
			}
		})
	}
}

func TestSeverityFromFindingBodyRequiresWordBoundaries(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{body: "HTTP1 handler returns 200", want: ""},
		{body: "STEP1 and GROUP1 passed", want: ""},
		{body: "[P1] nil pointer dereference", want: "p1"},
		{body: "P2: missing error wrap", want: "p2"},
		{body: "severity p0 regression", want: "p0"},
	}
	for _, tc := range cases {
		if got := severityFromFindingBody(tc.body); got != tc.want {
			t.Errorf("severityFromFindingBody(%q) = %q, want %q", tc.body, got, tc.want)
		}
	}
}
