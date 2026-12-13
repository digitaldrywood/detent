package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/cli/doctor"
)

func TestWriteDoctorReportIdiomAlignmentBackwardsCompatibility(t *testing.T) {
	t.Parallel()

	warnCheck := doctorCheck{
		Name:   "Project example idiom_alignment",
		Status: doctorWarn,
		Detail: "[config_idioms] detent.yaml: plan.enabled=true enables legacy in-band plan-phase gating",
		Hint:   "Set plan.enabled: false in detent.yaml and let native implementation and independent review handle planning.",
		IdiomFindings: []doctor.IdiomFinding{
			{
				Category: "config_idioms",
				Source:   "detent.yaml",
				Issue:    "plan.enabled=true enables legacy in-band plan-phase gating",
				Hint:     "Set plan.enabled: false in detent.yaml and let native implementation and independent review handle planning.",
			},
		},
	}

	okCheck := doctorCheck{
		Name:   "Project example idiom_alignment",
		Status: doctorOK,
		Detail: "detent.yaml, WORKFLOW.md, AGENTS.md, and gate configuration align with current Detent idioms.",
	}

	t.Run("non-strict warn passes and emits json idiom_findings", func(t *testing.T) {
		t.Parallel()
		report := doctorReport{Checks: []doctorCheck{warnCheck}}

		var jsonBuf bytes.Buffer
		if err := writeDoctorReport(&jsonBuf, report, OutputFormatJSON); err != nil {
			t.Fatalf("writeDoctorReport JSON: %v", err)
		}
		var decoded struct {
			Checks  []doctorCheck `json:"checks"`
			Summary doctorSummary `json:"summary"`
			Result  string        `json:"result"`
		}
		if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
			t.Fatalf("unmarshal JSON: %v\n%s", err, jsonBuf.String())
		}
		if decoded.Result != "PASS" || decoded.Summary.Warn != 1 || decoded.Summary.Fail != 0 {
			t.Fatalf("unexpected summary/result: %+v %q", decoded.Summary, decoded.Result)
		}
		if len(decoded.Checks) != 1 || len(decoded.Checks[0].IdiomFindings) != 1 {
			t.Fatalf("expected 1 idiom finding in JSON, got %+v", decoded.Checks)
		}
		if decoded.Checks[0].IdiomFindings[0].Category != "config_idioms" {
			t.Fatalf("finding category = %q, want config_idioms", decoded.Checks[0].IdiomFindings[0].Category)
		}

		var prettyBuf bytes.Buffer
		if err := writeDoctorReport(&prettyBuf, report); err != nil {
			t.Fatalf("writeDoctorReport pretty: %v", err)
		}
		out := prettyBuf.String()
		if !strings.Contains(out, "WARN") || !strings.Contains(out, "Project example idiom_alignment") || !strings.Contains(out, "Hint:") || !strings.Contains(out, "Result: PASS") {
			t.Fatalf("unexpected pretty output:\n%s", out)
		}
	})

	t.Run("ok check omits idiom_findings from json", func(t *testing.T) {
		t.Parallel()
		report := doctorReport{Checks: []doctorCheck{okCheck}}

		var jsonBuf bytes.Buffer
		if err := writeDoctorReport(&jsonBuf, report, OutputFormatJSON); err != nil {
			t.Fatalf("writeDoctorReport JSON: %v", err)
		}
		if strings.Contains(jsonBuf.String(), "idiom_findings") {
			t.Fatalf("expected idiom_findings to be omitted when empty:\n%s", jsonBuf.String())
		}
	})

	t.Run("strict mode fails on idiom warning", func(t *testing.T) {
		t.Parallel()
		report := doctorReport{Checks: []doctorCheck{warnCheck}, strict: true}
		if !report.hasExitFailure() || report.result() != "FAIL" {
			t.Fatalf("expected strict mode to fail on WARN, got result=%q", report.result())
		}
	})
}
