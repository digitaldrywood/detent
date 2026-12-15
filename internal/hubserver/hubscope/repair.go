package hubscope

import (
	"github.com/digitaldrywood/detent/internal/gate"
)

const (
	ScheduledImportTrustChanged               = "Scheduled CI import authorization changed before creation or Todo is not dispatchable"
	ScheduledImportBasisVerifiedCI            = "verified_ci"
	ScheduledImportBasisTrustedSourceOverride = "trusted_source_override"
)

func (v *NativeScheduledRepair) Trusted() bool {
	return v != nil && v.ImportReason == "" && v.PolicyID != ""
}

func (v *NativeScheduledRepair) TrustedLinkedImport() bool {
	return v.Trusted() && v.ImportURL != ""
}

func (v *NativeScheduledRepair) TrustedSourceOverride() bool {
	return v.Trusted() && v.AdmissionBasis == ScheduledImportBasisTrustedSourceOverride
}

func (v *NativeScheduledRepair) EffectiveRepository() string {
	if v == nil {
		return ""
	}
	if v.Repository != "" {
		return v.Repository
	}
	return v.Evidence.Repository
}

func (v *NativeScheduledRepair) DowngradeTrust() {
	v.PolicyID = ""
	v.AdmissionBasis = ""
	if v.ImportURL != "" {
		v.ImportReason = ScheduledImportTrustChanged
	}
}

type NativeScheduledRepair struct {
	PolicyID         string                 `json:"-"`
	AdmissionBasis   string                 `json:"-"`
	Repository       string                 `json:"-"`
	SourceAuthor     string                 `json:"-"`
	SourceLabel      string                 `json:"-"`
	SourceExternalID string                 `json:"-"`
	LabelUpdate      bool                   `json:"-"`
	Restrictive      bool                   `json:"-"`
	Evidence         gate.ScheduledEvidence `json:"-"`
	ImportURL        string                 `json:"-"`
	ImportBody       string                 `json:"-"`
	ImportReason     string                 `json:"-"`
}
