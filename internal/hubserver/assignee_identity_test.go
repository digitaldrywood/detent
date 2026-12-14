package hubserver

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubMemberIdentityProvider struct {
	auth.HostedProvider
	users map[string]auth.HostedUser
	err   error
}

func (p stubMemberIdentityProvider) User(_ context.Context, id string) (auth.HostedUser, error) {
	if p.err != nil {
		return auth.HostedUser{}, p.err
	}
	user, ok := p.users[id]
	if !ok {
		return auth.HostedUser{}, auth.ErrHostedIdentity
	}
	return user, nil
}

func TestHostedMemberIdentityPopulatesNameAndAvatar(t *testing.T) {
	t.Parallel()
	member := auth.Membership{ID: "om_1", UserID: "user_1", Status: "active"}
	member.Role.Slug = "owner"
	cases := []struct {
		name     string
		emails   map[string]string
		provider stubMemberIdentityProvider
		want     hostedMemberView
		wantErr  bool
	}{
		{
			name:   "signed in member receives name and profile picture",
			emails: map[string]string{"user_1": "owner@example.test"},
			provider: stubMemberIdentityProvider{
				users: map[string]auth.HostedUser{
					"user_1": {ID: "user_1", Email: "owner@example.test", Name: "Example Owner", ProfilePictureURL: "https://example.test/avatar.png"},
				},
			},
			want: hostedMemberView{ID: "om_1", UserID: "user_1", Email: "owner@example.test", Name: "Example Owner", ProfilePictureURL: "https://example.test/avatar.png", Role: "owner", Status: "active"},
		},
		{
			name:     "signed in member tolerates provider lookup error",
			emails:   map[string]string{"user_1": "owner@example.test"},
			provider: stubMemberIdentityProvider{err: errors.New("unavailable")},
			want:     hostedMemberView{ID: "om_1", UserID: "user_1", Email: "owner@example.test", Role: "owner", Status: "active"},
		},
		{
			name:   "never signed in member resolves email name and avatar",
			emails: map[string]string{},
			provider: stubMemberIdentityProvider{
				users: map[string]auth.HostedUser{
					"user_1": {ID: "user_1", Email: "invited@example.test", Name: "Invited User", ProfilePictureURL: "https://example.test/invited.png"},
				},
			},
			want: hostedMemberView{ID: "om_1", UserID: "user_1", Email: "invited@example.test", Name: "Invited User", ProfilePictureURL: "https://example.test/invited.png", NeverSignedIn: true, Role: "owner", Status: "active"},
		},
		{
			name:     "never signed in member fails when lookup fails",
			emails:   map[string]string{},
			provider: stubMemberIdentityProvider{err: errors.New("unavailable")},
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{config: Config{Hosted: &hostedplans.HostedConfig{Provider: tc.provider}}}
			got, err := svc.hostedMemberIdentity(t.Context(), member, tc.emails)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("hostedMemberIdentity() error = nil, want non-nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("hostedMemberIdentity() error = %v", err)
			}
			if got.Email != tc.want.Email || got.Name != tc.want.Name || got.ProfilePictureURL != tc.want.ProfilePictureURL || got.NeverSignedIn != tc.want.NeverSignedIn {
				t.Fatalf("hostedMemberIdentity() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

type stubAccessMemberRepo struct {
	tenantstore.Repository
	members map[string]accessstore.Member
}

type stubAccessMemberReader struct {
	tenantstore.Reader
	members map[string]accessstore.Member
}

func (r stubAccessMemberRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(stubAccessMemberReader{members: r.members})
}

func (r stubAccessMemberReader) AccessMember(_ context.Context, userID string) (accessstore.Member, error) {
	member, ok := r.members[userID]
	if !ok {
		return accessstore.Member{}, corestore.ErrNotFound
	}
	return member, nil
}

func TestNormalizeMemberAssignees(t *testing.T) {
	t.Parallel()
	repo := stubAccessMemberRepo{
		members: map[string]accessstore.Member{
			"user_active":   {UserID: "user_active", Email: "owner@example.test", Active: true},
			"user_inactive": {UserID: "user_inactive", Email: "inactive@example.test", Active: false},
		},
	}
	svc := &Service{config: Config{AccessRepository: repo}}
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "active user id resolves to email", in: []string{"user_active"}, want: []string{"owner@example.test"}},
		{name: "inactive user id stays unchanged", in: []string{"user_inactive"}, want: []string{"user_inactive"}},
		{name: "email and unknown stay unchanged", in: []string{"other@example.test", "octocat"}, want: []string{"other@example.test", "octocat"}},
		{name: "mixed list resolves only active user id", in: []string{"user_active", "octocat"}, want: []string{"owner@example.test", "octocat"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := svc.normalizeMemberAssignees(t.Context(), "org_example", tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("normalizeMemberAssignees(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
