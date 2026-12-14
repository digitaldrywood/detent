package operatortool

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestWithOrganizationSelectorRegistryParity(t *testing.T) {
	accountScoped := map[string]bool{
		OrganizationList: true,
		ConnectionInfo:   true,
		OAuthGrantList:   true,
		OAuthGrantRevoke: true,
	}

	for _, definition := range Registry() {
		selected, err := WithOrganizationSelector(definition)
		if err != nil {
			t.Fatalf("WithOrganizationSelector(%s): %v", definition.Name, err)
		}
		var schema struct {
			Properties           map[string]json.RawMessage `json:"properties"`
			Required             []string                   `json:"required"`
			AdditionalProperties *bool                      `json:"additionalProperties"`
		}
		if err := json.Unmarshal(selected.InputSchema, &schema); err != nil {
			t.Fatalf("unmarshal schema for %s: %v", definition.Name, err)
		}
		if accountScoped[definition.Name] {
			if _, ok := schema.Properties["organization_id"]; ok {
				t.Errorf("%s unexpectedly gained organization_id property", definition.Name)
			}
			if slices.Contains(schema.Required, "organization_id") {
				t.Errorf("%s unexpectedly required organization_id", definition.Name)
			}
			continue
		}
		rawOrgProp, ok := schema.Properties["organization_id"]
		if !ok {
			t.Errorf("%s missing organization_id property", definition.Name)
		} else {
			var orgProp struct {
				Type      string `json:"type"`
				MinLength int    `json:"minLength"`
			}
			if err := json.Unmarshal(rawOrgProp, &orgProp); err != nil {
				t.Errorf("%s unmarshal organization_id property: %v", definition.Name, err)
			} else if orgProp.Type != "string" || orgProp.MinLength != 1 {
				t.Errorf("%s organization_id property = %+v, want string with minLength 1", definition.Name, orgProp)
			}
		}
		count := 0
		for _, field := range schema.Required {
			if field == "organization_id" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s required organization_id count = %d, want 1 (required=%v)", definition.Name, count, schema.Required)
		}
		if definition.Name == OrganizationSession {
			if !strings.Contains(selected.Description, "does not persist") || !strings.Contains(selected.Description, "requires organization_id") {
				t.Errorf("organization_session description = %q, want stateless per-call organization_id guidance", selected.Description)
			}
		}
	}
}
