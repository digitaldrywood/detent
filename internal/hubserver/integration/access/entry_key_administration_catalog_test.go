package access_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type entryCatalogInvitationProvider struct {
	*hubfixture.HostedProvider
	resends int
}

func (p *entryCatalogInvitationProvider) ResendInvitation(ctx context.Context, id string) error {
	p.Mu.Lock()
	p.resends++
	p.Mu.Unlock()
	return p.HostedProvider.ResendInvitation(ctx, id)
}

func (p entryCatalogInvitationProvider) InvitationByID(ctx context.Context, id string) (auth.Invitation, error) {
	return p.Invitation(ctx, id)
}

func (p entryCatalogInvitationProvider) AcceptInvitationByID(ctx context.Context, id, user string) error {
	return p.AcceptInvitation(ctx, id, user)
}

func TestPostgresEntryKeyAdministrationCatalog(t *testing.T) {
	t.Parallel()
	providers := map[string]*entryCatalogInvitationProvider{}
	f := openEntryCatalog(t, func(cfg *hubfixture.Config) {
		plans := hostedplans.PilotPlans()
		cfg.Hosted.Plans = &plans
		org := cfg.Hosted.OrganizationID
		providers[org] = &entryCatalogInvitationProvider{HostedProvider: cfg.Hosted.Provider.(*hubfixture.HostedProvider)}
		cfg.Hosted.Provider = providers[org]
		cfg.Hosted.SharedEntry.ResolveKey = entryCatalogKeyResolver(org)
	})
	for _, org := range f.organizations {
		t.Run(org, func(t *testing.T) {
			provider := providers[org]
			ownerID := org + "_owner"
			owner := auth.Membership{ID: ownerID, UserID: ownerID, OrganizationID: "provider_" + org, Status: "active"}
			owner.Role.Slug = "owner"
			provider.Mu.Lock()
			provider.Members[ownerID] = owner
			provider.Mu.Unlock()
			organization := tracker.OrganizationID(org)
			entryCatalogSeedProjectUsage(t, f, organization, ownerID)
			for _, kind := range []string{"personal", "service"} {
				t.Run(kind, func(t *testing.T) {
					memberID := org + "_member_" + kind
					providerMember := auth.Membership{ID: memberID, UserID: memberID, OrganizationID: "provider_" + org, Status: "active"}
					providerMember.Role.Slug = "member"
					provider.Mu.Lock()
					provider.Members[memberID] = providerMember
					invitationID := fmt.Sprintf("invitation_%d", len(provider.Invitations)+1)
					provider.Mu.Unlock()
					if err := f.repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
						now := time.Now().UTC()
						if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: memberID, Name: memberID, Hash: apikey.HashToken(memberID), Fingerprint: memberID, Scope: "operator", Kind: "personal", ProjectAccess: "all", CreatedAt: now, UpdatedAt: now}); err != nil {
							return err
						}
						return w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: organization, UserID: memberID, Email: memberID + "@example.test", MembershipID: memberID, PrincipalID: memberID, Role: "member", Active: true, CreatedAt: now, UpdatedAt: now})
					}); err != nil {
						t.Fatal(err)
					}
					keyClaims := entryCatalogKey{kind, "all"}.claims(org)
					definitions := f.catalog(t, org, keyClaims)
					updatedGrants := []any{}
					if kind == "personal" {
						updatedGrants = append(updatedGrants, map[string]any{"project_id": "project", "write": true})
					}
					for _, test := range []struct {
						name string
						args map[string]any
					}{
						{operatortool.OrganizationSession, map[string]any{}},
						{operatortool.InvitationSend, map[string]any{"email": memberID + "_invite@example.test", "role": "member"}},
						{operatortool.MembershipList, map[string]any{}},
						{operatortool.InvitationEdit, map[string]any{"invitation_id": invitationID, "grants": updatedGrants}},
						{operatortool.InvitationResend, map[string]any{"invitation_id": invitationID}},
						{operatortool.MemberRole, map[string]any{"member_id": memberID, "role": "viewer"}},
						{operatortool.MemberGrant, map[string]any{"member_id": memberID, "project_id": "project", "write": true}},
						{operatortool.InvitationRevoke, map[string]any{"invitation_id": invitationID}},
						{operatortool.MemberRemove, map[string]any{"member_id": memberID}},
					} {
						t.Run(test.name, func(t *testing.T) {
							definition, _ := operatortool.Lookup(test.name)
							if !catalogContains(definitions, test.name) {
								t.Errorf("%s missing from signed catalog", test.name)
							}
							if !definition.Annotations.ReadOnly {
								test.args["request_id"] = memberID + "_" + test.name
							}
							arguments, err := json.Marshal(test.args)
							if err != nil {
								t.Fatal(err)
							}
							if test.name != operatortool.OrganizationSession {
								before := entryCatalogMembershipState(t, f, provider, organization, memberID)
								accesses := []string{"selected", "project", "blocked"}
								if kind == "service" && test.name == operatortool.MembershipList {
									accesses = append(accesses, "read_project")
									readKey := entryCatalogKey{kind, "read_all"}.claims(org)
									read := f.call(t, org, test.name, memberID+"_read_all", arguments, readKey)
									hubfixture.RequireStatus(t, read, http.StatusOK)
									if !strings.Contains(read.Body.String(), memberID+"@example.test") {
										t.Error("unrestricted read-only service key lost membership access")
									}
								}
								for _, access := range accesses {
									t.Run(access, func(t *testing.T) {
										claims := entryCatalogKey{kind, access}.claims(org)
										deniedDefinitions := f.catalog(t, org, claims)
										if catalogContains(deniedDefinitions, test.name) {
											t.Error("organization membership tool advertised to restricted key")
										}
										requireEntryCatalogRefusal(t, f.call(t, org, test.name, memberID+"_"+access, arguments, claims))
									})
								}
								if after := entryCatalogMembershipState(t, f, provider, organization, memberID); !reflect.DeepEqual(before, after) {
									t.Error("restricted tool changed membership or invitation state")
								}
							}
							if !definition.Annotations.ReadOnly && kind == "personal" {
								for _, restrict := range []func(*cloudassert.Claims){func(c *cloudassert.Claims) { c.Key.Permission = apikey.ScopeRead }, func(c *cloudassert.Claims) { c.Role = "viewer" }} {
									deniedClaims := func(c *cloudassert.Claims) { keyClaims(c); restrict(c) }
									deniedDefinitions := f.catalog(t, org, deniedClaims)
									if catalogContains(deniedDefinitions, test.name) {
										t.Fatal("restricted administrator tool advertised")
									}
									hubfixture.RequireStatus(t, f.call(t, org, test.name, memberID+"_all", arguments, deniedClaims), http.StatusForbidden)
								}
							}
							response := f.call(t, org, test.name, memberID+"_all", arguments, keyClaims)
							hubfixture.RequireStatus(t, response, http.StatusOK)
							if definition.Annotations.ReadOnly {
								if !strings.Contains(response.Body.String(), org) {
									t.Error("read lost tenant identity")
								}
								if test.name == operatortool.MembershipList && (!strings.Contains(response.Body.String(), memberID+"@example.test") || !strings.Contains(response.Body.String(), memberID+"_invite@example.test")) {
									t.Error("unrestricted membership read omitted the seeded member or invitation")
								}
								return
							}
							var result struct{ Action chat.Action }
							hubfixture.Decode(t, response, &result)
							if result.Action.Status != chat.ActionSucceeded {
								t.Fatalf("administration failed: %s", response.Body)
							}
						})
					}
					t.Run("project_usage", func(t *testing.T) {
						for _, test := range []struct {
							access, args, scope string
							tokens, projects    int64
						}{
							{"project", `{"project_id":"project"}`, "project", 11, 0},
							{"selected", `{}`, "readable_projects", 11, 0},
							{"blocked", `{}`, "readable_projects", 11, 0},
							{"all", `{"project_id":"project"}`, "project", 11, 2},
							{"all", `{}`, "readable_projects", 48, 2},
						} {
							t.Run(test.access+"/"+test.scope, func(t *testing.T) {
								claims := entryCatalogKey{kind, test.access}.claims(org)
								if !catalogContains(f.catalog(t, org, claims), operatortool.HostedUsage) {
									t.Error("key lost usage in the catalog")
								}
								response := f.call(t, org, operatortool.HostedUsage, memberID+"_"+test.access, json.RawMessage(test.args), claims)
								hubfixture.RequireStatus(t, response, http.StatusOK)
								var result struct {
									Report struct {
										Chat         struct{ Tokens int64 }
										Limits       map[string]struct{ Used int64 }
										MonthlyCosts struct{ Scope string } `json:"monthly_costs"`
									}
								}
								hubfixture.Decode(t, response, &result)
								if result.Report.MonthlyCosts.Scope != test.scope || result.Report.Chat.Tokens != test.tokens {
									t.Errorf("usage scope and tokens = %q and %d, want %q and %d", result.Report.MonthlyCosts.Scope, result.Report.Chat.Tokens, test.scope, test.tokens)
								}
								if test.projects == 0 && len(result.Report.Limits) != 0 {
									t.Error("restricted usage report includes organization limits")
								}
								if got := result.Report.Limits["projects"].Used; got != test.projects {
									t.Errorf("projects used = %d, want %d", got, test.projects)
								}
							})
						}
						claims := entryCatalogKey{kind, "project"}.claims(org)
						requireEntryCatalogRefusal(t, f.call(t, org, operatortool.HostedUsage, memberID+"_project", json.RawMessage(`{"project_id":"other_project"}`), claims))
					})
					state := entryCatalogMembershipState(t, f, provider, organization, memberID)
					if state.member.Active || state.member.Role != "viewer" || state.providerMember.Role.Slug != "viewer" {
						t.Error("member role and removal did not persist")
					}
					if state.providerInvitations[invitationID].State != "revoked" {
						t.Error("invitation revocation did not persist")
					}
				})
			}
		})
	}
}

func entryCatalogSeedProjectUsage(t *testing.T, f entryCatalogFixture, organization tracker.OrganizationID, ownerID string) {
	t.Helper()
	at := time.Now().UTC().Add(-time.Minute)
	for _, project := range []struct {
		id     tracker.ProjectID
		tokens int64
	}{
		{"project", 11},
		{"other_project", 37},
	} {
		if err := f.repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			ctx := t.Context()
			if _, err := w.CreateProjectRecord(ctx, projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: project.id, Name: string(project.id), Profile: "native"}, States: hubfixture.States()}); err != nil {
				return err
			}
			if err := w.CreateAccessProjectGrant(ctx, accessstore.ProjectGrant{OrganizationID: organization, UserID: ownerID, ProjectID: project.id, CanWrite: true}); err != nil {
				return err
			}
			record, err := w.CreateConversation(ctx, conversationstore.Conversation{
				OrganizationID: organization, ProjectID: project.id, OwnerPrincipalID: ownerID,
				CreationKey: "create_" + string(project.id), CreationHash: "hash_" + string(project.id),
				Title: "Example", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive,
				CreatedAt: at, UpdatedAt: at,
			})
			if err != nil {
				return err
			}
			_, err = w.RecordConversationUsage(ctx, billingstore.ConversationUsage{
				OrganizationID: organization, ProjectID: project.id, ConversationID: record.ID,
				TurnID: "turn_" + string(project.id), Provider: "example", Model: "example-model",
				OccurredAt: at, Input: project.tokens, Outcome: "delivered",
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

type entryMembershipState struct {
	member              accessstore.Member
	grants              []accessstore.ProjectGrant
	invitations         []accessstore.Invitation
	invitationGrants    []accessstore.InvitationGrant
	providerMember      auth.Membership
	providerInvitations map[string]auth.Invitation
	resends             int
}

func entryCatalogMembershipState(t *testing.T, f entryCatalogFixture, provider *entryCatalogInvitationProvider, organization tracker.OrganizationID, memberID string) entryMembershipState {
	t.Helper()
	var state entryMembershipState
	if err := f.repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		if state.member, err = r.AccessMember(t.Context(), memberID); err != nil {
			return err
		}
		if state.grants, err = r.AccessProjectGrants(t.Context(), memberID, "", 10); err != nil {
			return err
		}
		if state.invitations, err = r.AccessInvitations(t.Context(), "", 10); err != nil {
			return err
		}
		for _, invitation := range state.invitations {
			grants, err := r.AccessInvitationGrants(t.Context(), invitation.ID, "", 10)
			if err != nil {
				return err
			}
			state.invitationGrants = append(state.invitationGrants, grants...)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	provider.Mu.Lock()
	defer provider.Mu.Unlock()
	state.providerMember = provider.Members[memberID]
	state.providerInvitations = maps.Clone(provider.Invitations)
	state.resends = provider.resends
	return state
}

func catalogContains(definitions []operatortool.Definition, name string) bool {
	return slices.ContainsFunc(definitions, func(d operatortool.Definition) bool { return d.Name == name })
}
