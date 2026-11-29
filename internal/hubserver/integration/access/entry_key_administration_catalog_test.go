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
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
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
			if err := f.repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: "project", Name: "Example", Profile: "native"}, States: hubfixture.States()}); err != nil {
					return err
				}
				return w.CreateAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: organization, UserID: org + "_owner", ProjectID: "project", CanWrite: true})
			}); err != nil {
				t.Fatal(err)
			}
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
						claims := entryCatalogKey{kind, "project"}.claims(org)
						if !catalogContains(f.catalog(t, org, claims), operatortool.HostedUsage) {
							t.Error("restricted key lost project usage in the catalog")
						}
						allowed := f.call(t, org, operatortool.HostedUsage, memberID+"_project", json.RawMessage(`{"project_id":"project"}`), claims)
						hubfixture.RequireStatus(t, allowed, http.StatusOK)
						if !strings.Contains(allowed.Body.String(), `"scope":"project"`) {
							t.Error("usage response omitted project scope")
						}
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
