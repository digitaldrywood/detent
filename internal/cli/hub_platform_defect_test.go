package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestReadHostedPlatformDefectProject(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		content string
		wantOrg tracker.OrganizationID
		wantPrj tracker.ProjectID
		wantErr bool
	}{
		{
			name:    "configured platform defect project",
			content: "platform_defect_project:\n  organization_id: org_example\n  project_id: prj_example\n",
			wantOrg: "org_example",
			wantPrj: "prj_example",
		},
		{
			name:    "absent returns nil",
			content: "organization_id: org_example\n",
		},
		{
			name:    "missing project_id is rejected",
			content: "platform_defect_project:\n  organization_id: org_example\n",
			wantErr: true,
		},
		{
			name:    "missing organization_id is rejected",
			content: "platform_defect_project:\n  project_id: prj_example\n",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "hosted.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, ok, err := readHostedPlatformDefectProject(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("readHostedPlatformDefectProject() = %+v, %v, want error", got, ok)
				}
				return
			}
			if err != nil {
				t.Fatalf("readHostedPlatformDefectProject() error = %v", err)
			}
			if tc.wantOrg == "" {
				if ok {
					t.Fatalf("readHostedPlatformDefectProject() = %+v, true, want false", got)
				}
				return
			}
			if !ok || got.OrganizationID != tc.wantOrg || got.ProjectID != tc.wantPrj {
				t.Fatalf("readHostedPlatformDefectProject() = %+v, %v, want {%s %s}, true", got, ok, tc.wantOrg, tc.wantPrj)
			}
		})
	}
}
