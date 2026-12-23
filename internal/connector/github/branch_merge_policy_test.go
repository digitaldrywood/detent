package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestRepositoryBranchMergePolicy(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name            string
		rules           string
		protection      string
		wantQueue       bool
		wantStrict      bool
		wantLimit       int
		status          int
		wantError       bool
		wantUnavailable bool
		wantChecks      []string
	}{
		{name: "queue", rules: `[{"type":"merge_queue","parameters":{"max_entries_to_build":5}}]`, wantQueue: true, wantLimit: 5},
		{name: "classic strict", rules: `[]`, protection: `{"strict":true}`, wantStrict: true},
		{name: "ruleset strict", rules: `[{"type":"required_status_checks","parameters":{"strict_required_status_checks_policy":true}}]`, wantStrict: true},
		{name: "unprotected", rules: `[]`},
		{name: "ruleset and classic contexts", rules: `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Full CI"}]}}]`, protection: `{"contexts":["Full CI","Lint"],"checks":[{"context":"Build"}]}`, wantChecks: []string{"Full CI", "Lint", "Build"}},
		{name: "plan unavailable", status: 403, rules: `{"message":"Upgrade to GitHub Pro or make this repository public to enable this feature."}`, wantUnavailable: true},
		{name: "unavailable rules", status: 500, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("method = %s", r.Method)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/repos/example/repo":
					fmt.Fprint(w, `{"default_branch":"release/stable"}`)
				case "/repos/example/repo/rules/branches/release/stable":
					if tt.status != 0 {
						w.WriteHeader(tt.status)
						fmt.Fprint(w, tt.rules)
						return
					}
					fmt.Fprint(w, tt.rules)
				case "/repos/example/repo/branches/release/stable/protection/required_status_checks":
					if tt.protection == "" {
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprint(w, `{"message":"Not Found"}`)
						return
					}
					fmt.Fprint(w, tt.protection)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			c, err := NewConnector(Config{Endpoint: server.URL + "/graphql", APIKey: "token"})
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.RepositoryStrictMergePolicy(t.Context(), "example/repo")
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v", err)
			}
			if tt.wantError {
				return
			}
			if !slices.Equal(got.RequiredStatusChecks, tt.wantChecks) {
				t.Fatalf("checks = %v, want %v", got.RequiredStatusChecks, tt.wantChecks)
			}
			if got.Branch != "release/stable" || got.MergeQueue != tt.wantQueue || got.Strict != tt.wantStrict || got.AdmissionLimit != tt.wantLimit || got.RulesUnavailableOnPlan != tt.wantUnavailable {
				t.Fatalf("policy = %+v", got)
			}
		})
	}
}
