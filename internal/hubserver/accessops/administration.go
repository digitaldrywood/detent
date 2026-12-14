package accessops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) members(ctx context.Context) ([]accessstore.Member, error) {
	result := []accessstore.Member{}
	var after string
	for {
		var page []accessstore.Member
		if err := s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
			var err error
			page, err = r.AccessMembers(ctx, after, 200)
			return err
		}); err != nil {
			return nil, err
		}
		result = append(result, page...)
		if len(page) < 200 {
			return result, nil
		}
		after = page[len(page)-1].UserID
	}
}

func (s *Service) MemberEmails(ctx context.Context) (map[string]string, error) {
	members, err := s.members(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string]string{}
	for _, member := range members {
		if member.Active {
			result[member.UserID] = member.Email
		}
	}
	return result, nil
}

func (s *Service) MemberGrants(ctx context.Context) (map[string][]MemberGrant, error) {
	members, err := s.members(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string][]MemberGrant{}
	for _, member := range members {
		var after tracker.ProjectID
		for {
			var page []accessstore.ProjectGrant
			if err := s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
				var err error
				page, err = r.AccessProjectGrants(ctx, member.UserID, after, 200)
				return err
			}); err != nil {
				return nil, err
			}
			for _, grant := range page {
				result[member.UserID] = append(result[member.UserID], MemberGrant{ProjectID: string(grant.ProjectID), Write: grant.CanWrite, Runner: grant.ManageRunner})
				after = grant.ProjectID
			}
			if len(page) < 200 {
				break
			}
		}
	}
	return result, nil
}

func (s *Service) invitationView(ctx context.Context, r accessstore.Reader, row accessstore.Invitation) (InvitationView, error) {
	view := InvitationView{ID: row.ID, Email: row.Email, Role: row.Role, CreatedAt: hubapi.FormatHubTime(row.CreatedAt), ExpiresAt: hubapi.FormatHubTime(row.ExpiresAt), Grants: []MemberGrant{}}
	var after tracker.ProjectID
	for {
		page, err := r.AccessInvitationGrants(ctx, row.ID, after, 200)
		if err != nil {
			return view, err
		}
		for _, grant := range page {
			view.Grants = append(view.Grants, MemberGrant{ProjectID: string(grant.ProjectID), Write: grant.CanWrite, Runner: grant.ManageRunner})
			after = grant.ProjectID
		}
		if len(page) < 200 {
			return view, nil
		}
	}
}

func (s *Service) PendingInvitations(ctx context.Context) ([]InvitationView, error) {
	result := []InvitationView{}
	var created []time.Time
	var after string
	for {
		var page []accessstore.Invitation
		err := s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
			var err error
			page, err = r.AccessInvitations(ctx, after, 200)
			if err != nil {
				return err
			}
			for _, row := range page {
				if row.AcceptedUserID != "" || !row.ExpiresAt.After(s.deps.Clock()) {
					continue
				}
				view, err := s.invitationView(ctx, r, row)
				if err != nil {
					return err
				}
				result = append(result, view)
				created = append(created, row.CreatedAt)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(page) < 200 {
			order := make([]int, len(result))
			for i := range order {
				order[i] = i
			}
			slices.SortStableFunc(order, func(a, b int) int {
				if c := created[b].Compare(created[a]); c != 0 {
					return c
				}
				return strings.Compare(result[b].ID, result[a].ID)
			})
			newest := make([]InvitationView, 0, len(result))
			for _, i := range order {
				newest = append(newest, result[i])
			}
			return newest, nil
		}
		after = page[len(page)-1].ID
	}
}

func (s *Service) ChangeGrant(ctx context.Context, credential hubapi.APICredential, user, project string, write, runner, revoke bool) error {
	scope := hubscope.NativeScope{Organization: s.deps.Organization, Credential: credential, RequireHostedAdmin: true}
	if _, _, err := s.deps.HostedMutationIdentity(ctx, credential); err != nil {
		return err
	}
	return s.write(ctx, scope.Organization, func(w tenantstore.Writer) error {
		if err := s.deps.AuthorizeScope(ctx, w, scope, true); err != nil {
			return err
		}
		scope.Project = tracker.ProjectID(project)
		if err := s.deps.AuthorizeScope(ctx, w, scope, write || runner); err != nil {
			return err
		}
		member, err := w.AccessMember(ctx, user)
		if err != nil {
			return err
		}
		if !member.Active {
			return auth.ErrHostedIdentity
		}
		if accessstore.RoleGrantsProjectAccess(member.Role) {
			return &hubapi.NativeError{Code: "role_grants_project_access", Message: "Owners and admins have full access to every project from their organization role; change the role to restrict project access", Status: http.StatusConflict, PublicMessage: true}
		}
		if revoke {
			if err := w.DeleteAccessProjectGrant(ctx, user, scope.Project); err != nil {
				return err
			}
			return w.DeleteAccessTokenGrant(ctx, member.PrincipalID, scope.Project)
		}
		if err := w.SetAccessProjectGrant(ctx, accessstore.ProjectGrant{OrganizationID: scope.Organization, UserID: user, ProjectID: scope.Project, CanWrite: write, ManageRunner: runner}); err != nil {
			return err
		}
		return w.SetAccessTokenGrant(ctx, accessstore.TokenGrant{OrganizationID: scope.Organization, TokenID: member.PrincipalID, ProjectID: scope.Project})
	})
}

func (s *Service) localMember(ctx context.Context, user string) (bool, string, error) {
	var member accessstore.Member
	err := s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error { var err error; member, err = r.AccessMember(ctx, user); return err })
	if memberMissing(err) {
		return false, "", sql.ErrNoRows
	}
	return member.Active, member.Role, err
}

func memberMissing(err error) bool {
	return errors.Is(err, corestore.ErrNotFound) && errors.Is(hubscope.OperatorAuthorizationError(err), operatortool.ErrAccessDenied)
}

func (s *Service) changeRole(ctx context.Context, credential hubapi.APICredential, membership auth.Membership, role string) (MemberView, error) {
	if s.deps.Repository == nil || credential.Hosted == nil {
		return MemberView{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	scope := hubscope.NativeScope{Organization: s.deps.Organization, Credential: credential, RequireHostedAdmin: true}
	currentMember := func(ctx context.Context, r tenantstore.Reader) (accessstore.Member, bool, error) {
		if err := s.deps.AuthorizeScope(ctx, r, scope, true); err != nil {
			return accessstore.Member{}, false, err
		}
		target, err := r.AccessMember(ctx, membership.UserID)
		local := !memberMissing(err)
		if err != nil && local {
			return target, false, err
		}
		if local && (!target.Active || target.MembershipID != membership.ID) {
			return target, false, auth.ErrHostedIdentity
		}
		if role == "owner" || target.Role == "owner" || membership.Role.Slug == "owner" {
			actor, err := r.AccessMember(ctx, credential.Hosted.Subject)
			if err != nil {
				return target, false, hubscope.OperatorAuthorizationError(err)
			}
			if !actor.Active || hubapi.LesserHostedRole(actor.Role, credential.HostedRole) != "owner" {
				return target, false, auth.ErrHostedIdentity
			}
		}
		return target, local, nil
	}
	if err := s.read(ctx, scope.Organization, func(r tenantstore.Reader) error {
		_, _, err := currentMember(ctx, r)
		return err
	}); err != nil {
		return MemberView{}, err
	}
	if err := s.deps.Hosted.Provider.SetMembershipRole(ctx, membership.ID, role); err != nil {
		return MemberView{}, errors.Join(mutation.ErrUncertain, err)
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.deps.BusyTimeout)
	defer cancel()
	if err := s.write(persist, scope.Organization, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(persist); err != nil {
			return err
		}
		target, local, err := currentMember(persist, w)
		if err != nil || !local {
			return err
		}
		if accessstore.Demoted(target.Role, role) {
			if err := w.ClearAccessRoleGrants(persist, target.UserID); err != nil {
				return err
			}
		}
		target.Role, target.UpdatedAt = role, s.deps.Clock()
		return w.UpdateAccessMember(persist, target)
	}); err != nil {
		return MemberView{}, errors.Join(mutation.ErrUncertain, err)
	}
	view, err := s.deps.HostedMemberResponse(persist, membership)
	if err != nil {
		return view, errors.Join(mutation.ErrUncertain, err)
	}
	return view, nil
}

func (s *Service) MemberResponse(ctx context.Context, membership auth.Membership) (MemberView, error) {
	var member accessstore.Member
	err := s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
		var err error
		member, err = r.AccessMember(ctx, membership.UserID)
		return err
	})
	emails := map[string]string{}
	switch {
	case memberMissing(err):
	case err != nil:
		return MemberView{}, err
	case !member.Active || member.MembershipID != membership.ID:
		return MemberView{}, auth.ErrHostedIdentity
	default:
		membership.Role.Slug = hubapi.LesserHostedRole(membership.Role.Slug, member.Role)
		emails[member.UserID] = member.Email
	}
	view, err := s.deps.HostedMemberIdentity(ctx, membership, emails)
	if err != nil {
		return view, err
	}
	var after tracker.ProjectID
	for {
		var page []accessstore.ProjectGrant
		if err := s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
			var err error
			page, err = r.AccessProjectGrants(ctx, membership.UserID, after, 200)
			return err
		}); err != nil {
			return view, err
		}
		for _, grant := range page {
			view.Grants = append(view.Grants, MemberGrant{ProjectID: string(grant.ProjectID), Write: grant.CanWrite, Runner: grant.ManageRunner})
		}
		if len(page) < 200 {
			return view, nil
		}
		after = page[len(page)-1].ProjectID
	}
}

func memberRank(role string) int {
	switch role {
	case "owner":
		return 0
	case "admin":
		return 1
	default:
		return 2
	}
}

func sortMembers(members []MemberView) {
	sort.Slice(members, func(i, j int) bool {
		left, right := members[i], members[j]
		if rank, other := memberRank(left.Role), memberRank(right.Role); rank != other {
			return rank < other
		}
		if left.Email != right.Email {
			return left.Email < right.Email
		}
		return left.ID < right.ID
	})
}

func (s *Service) HostedMembers(ctx context.Context, credential hubapi.APICredential) (MembersResponse, error) {
	manage := credential.HostedRole == "owner" || credential.HostedRole == "admin"
	memberships, err := s.deps.Hosted.Provider.Memberships(ctx, "", credential.Hosted.OrganizationID)
	if err != nil {
		return MembersResponse{}, err
	}
	emails, err := s.MemberEmails(ctx)
	if err != nil {
		return MembersResponse{}, err
	}
	grants, err := s.MemberGrants(ctx)
	if err != nil {
		return MembersResponse{}, err
	}
	response := MembersResponse{Roles: auth.OrganizationRoles(), Members: []MemberView{}, Invitations: []InvitationView{}}
	for _, member := range memberships {
		if member.OrganizationID != credential.Hosted.OrganizationID || member.Status != "active" {
			continue
		}
		active, role, err := s.localMember(ctx, member.UserID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return response, err
		}
		if err == nil && !active {
			continue
		}
		if err == nil {
			member.Role.Slug = hubapi.LesserHostedRole(member.Role.Slug, role)
		}
		response.MemberCount++
		if !manage && member.UserID != credential.Hosted.Subject {
			continue
		}
		view, err := s.deps.HostedMemberIdentity(ctx, member, emails)
		if err != nil {
			return response, err
		}
		if list, ok := grants[member.UserID]; ok {
			view.Grants = list
		}
		response.Members = append(response.Members, view)
	}
	sortMembers(response.Members)
	if manage {
		response.Invitations, err = s.PendingInvitations(ctx)
	}
	return response, err
}

func (s *Service) InviteMember(ctx context.Context, credential hubapi.APICredential, email, role, key string, grants []MemberGrant) (InvitationView, error) {
	if credential.Hosted == nil || credential.HostedRole != "owner" && credential.HostedRole != "admin" || !auth.ValidOrganizationRole(role) || role == "owner" && credential.HostedRole != "owner" {
		return InvitationView{}, operatortool.ErrAccessDenied
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || len(email) > 254 || !strings.Contains(email, "@") || s.deps.Hosted.SharedEntry == nil && hostedplans.EmailListed(s.deps.Hosted.StaffEmails, email) {
		return InvitationView{}, operatortool.ErrInvalidArguments
	}
	grants = append([]MemberGrant{}, grants...)
	sort.Slice(grants, func(i, j int) bool { return grants[i].ProjectID < grants[j].ProjectID })
	if err := s.ValidateHostedInvitationGrants(ctx, credential, email, grants); err != nil {
		return InvitationView{}, err
	}
	command := HostedCommand{Actor: credential.ID, Operation: "POST /api/v2/organizations/" + s.deps.Hosted.OrganizationID + "/members/invitations", Key: key, Input: struct {
		Email, Role string
		Grants      []MemberGrant `json:",omitempty"`
	}{email, role, grants}}
	claimed, raw, err := s.deps.ClaimHostedOperation(ctx, command)
	if err != nil {
		return InvitationView{}, err
	}
	if !claimed {
		var view InvitationView
		err := json.Unmarshal(raw, &view)
		return view, err
	}
	_, err = s.deps.ReserveInvitationSeat(ctx, credential, email)
	if err != nil {
		s.deps.AbandonHostedOperation(ctx, command)
		return InvitationView{}, err
	}
	view, err := s.SendReservedInvitation(ctx, credential, email, role, grants)
	if err != nil {
		return InvitationView{}, err
	}
	if _, err := s.deps.CompleteHostedOperation(ctx, command, view); err != nil {
		return InvitationView{}, err
	}
	return view, nil
}

func (s *Service) RemoveMember(ctx context.Context, credential hubapi.APICredential, id string) error {
	member, err := s.deps.HostedManagedMember(ctx, credential, id, true)
	if err != nil {
		return err
	}
	scope := hubscope.NativeScope{Organization: s.deps.Organization, Credential: credential, RequireHostedAdmin: true}
	audit, _, err := s.prepareAudit(ctx, credential.Hosted, "action", "DELETE "+s.deps.OrganizationBase+"/members/:member", "", http.StatusNoContent)
	if err != nil {
		return err
	}
	if err := s.write(ctx, scope.Organization, func(w tenantstore.Writer) error {
		if err := s.deps.AuthorizeScope(ctx, w, scope, true); err != nil {
			return err
		}
		if err := w.RevokeAccessMember(ctx, member.UserID, s.deps.Clock()); err != nil {
			return err
		}
		if audit != nil {
			_, err := w.RecordAccessAudit(ctx, *audit)
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	return s.deps.Hosted.Provider.RevokeMembership(ctx, member.ID)
}

func (s *Service) ChangeHostedRole(ctx context.Context, credential hubapi.APICredential, id, role string) (MemberView, error) {
	if !auth.ValidOrganizationRole(role) || role == "owner" && credential.HostedRole != "owner" {
		return MemberView{}, operatortool.ErrAccessDenied
	}
	member, err := s.deps.HostedManagedMember(ctx, credential, id, role != "owner")
	if err != nil {
		return MemberView{}, err
	}
	return s.changeRole(ctx, credential, member, role)
}

func (s *Service) ChangeHostedGrant(ctx context.Context, credential hubapi.APICredential, id, project string, write, runner, revoke bool) (MemberView, error) {
	member, err := s.deps.HostedMemberByID(ctx, credential, id)
	if err != nil {
		if classified := hubscope.OperatorAuthorizationError(err); !errors.Is(classified, operatortool.ErrAccessDenied) {
			return MemberView{}, classified
		}
		return MemberView{}, hubapi.NativeNotFound()
	}
	if !hostedplans.SafeID(member.UserID) || !hostedplans.SafeID(project) {
		return MemberView{}, hubapi.NativePublicInvalid("Select a member and project")
	}
	if err := s.deps.HostedGrant(ctx, credential, member.UserID, project, write, runner, revoke); err != nil {
		return MemberView{}, err
	}
	return s.deps.HostedMemberResponse(ctx, member)
}

func (s *Service) ResendInvitation(ctx context.Context, credential hubapi.APICredential, id string) error {
	view, err := s.PendingInvitation(ctx, credential, id)
	if err != nil {
		return err
	}
	if err := s.ValidateHostedInvitationGrants(ctx, credential, view.Email, view.Grants); err != nil {
		return err
	}
	if err := auth.ResendInvitationID(ctx, s.deps.Hosted.Provider, id); err != nil {
		return errors.Join(operatortool.ErrProviderUnavailable, err)
	}
	return nil
}

func (s *Service) SendReservedInvitation(ctx context.Context, credential hubapi.APICredential, email, role string, grants []MemberGrant) (InvitationView, error) {
	grants = append([]MemberGrant{}, grants...)
	if err := s.ValidateHostedInvitationGrants(ctx, credential, email, grants); err != nil {
		return InvitationView{}, err
	}
	return s.CreateInvitation(ctx, credential, email, role, grants)
}

func (s *Service) validateHostedGrants(ctx context.Context, credential hubapi.APICredential, grants []MemberGrant) error {
	return s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
		if credential.Hosted == nil || credential.HostedRole != "owner" && credential.HostedRole != "admin" {
			return &hubapi.NativeError{Code: "forbidden", Message: "You cannot manage project grants", Status: 403, PublicMessage: true}
		}
		if err := s.deps.AuthorizeScope(ctx, r, hubscope.NativeScope{Organization: s.deps.Organization, Credential: credential, RequireHostedAdmin: true}, true); err != nil {
			return err
		}
		tenant, err := r.AccessTenant(ctx)
		if err != nil {
			return hubscope.OperatorAuthorizationError(err)
		}
		if credential.Hosted == nil || tenant.ProviderID != credential.Hosted.OrganizationID {
			return operatortool.ErrAccessDenied
		}
		seen := map[string]bool{}
		for _, grant := range grants {
			if !hostedplans.SafeID(grant.ProjectID) || seen[grant.ProjectID] {
				return hubapi.NativePublicInvalid("Select each project only once")
			}
			seen[grant.ProjectID] = true
			if err := s.validateInvitationGrant(ctx, r, credential, tracker.ProjectID(grant.ProjectID), grant.Write, grant.Runner); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) ValidateHostedInvitationGrants(ctx context.Context, credential hubapi.APICredential, email string, grants []MemberGrant) error {
	return s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
		return s.validateInvitationGrants(ctx, r, credential, email, grants)
	})
}

func (s *Service) ValidateHostedInvitationEdit(ctx context.Context, credential hubapi.APICredential, view InvitationView, grants []MemberGrant) error {
	previous := make([]MemberGrant, 0, len(view.Grants))
	for _, grant := range view.Grants {
		previous = append(previous, MemberGrant{ProjectID: grant.ProjectID})
	}
	if err := s.validateHostedGrants(ctx, credential, previous); err != nil {
		return err
	}
	return s.ValidateHostedInvitationGrants(ctx, credential, view.Email, grants)
}
