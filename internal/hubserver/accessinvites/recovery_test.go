package accessinvites_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresPendingInvitationRecoveryOutages(t *testing.T) {
	f := newAcceptanceFixture(t)
	for org, service := range f.services {
		repository := service.config.AccessRepository
		subject, id := "invitee_"+org, "pending_"+org
		email := subject + "@example.test"
		if err := repository.WriteTenant(t.Context(), tracker.OrganizationID(org), corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessInvitation(t.Context(), accessstore.Invitation{OrganizationID: tracker.OrganizationID(org), ID: id, Email: email, Role: "member", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)})
		}); err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			name, stage    string
			providerErr    error
			first, recheck string
			want           int
		}{
			{name: "lookup outage", stage: "invitations", want: http.StatusServiceUnavailable},
			{name: "provider outage", providerErr: errors.New("private-outage-sentinel"), want: http.StatusServiceUnavailable},
			{name: "no provider invitation", providerErr: auth.ErrHostedIdentity, want: http.StatusForbidden},
			{name: "provider recheck pending", first: "accepted", recheck: "pending", want: http.StatusForbidden},
			{name: "provider recheck accepted", first: "accepted", recheck: "accepted", want: http.StatusOK},
		} {
			t.Run(org+"/"+test.name, func(t *testing.T) {
				service.config.AccessRepository = entryAuthFaultRepository{Repository: repository, stage: test.stage, err: errors.New("private-outage-sentinel")}
				defer func() { service.config.AccessRepository = repository }()
				provider := &invitationOutageProvider{entryAuthProvider: &entryAuthProvider{browserHostedProvider: &browserHostedProvider{}}, lookupErr: test.providerErr}
				if test.first != "" {
					member := auth.Membership{ID: "membership_" + subject, UserID: subject, OrganizationID: "provider_" + org, Status: "active"}
					member.Role.Slug = "member"
					invitation := auth.Invitation{ID: id, Email: email, OrganizationID: member.OrganizationID, State: test.first, AcceptedUserID: subject, ExpiresAt: time.Now().Add(time.Hour)}
					provider.firstLookup = new(invitation)
					invitation.State = test.recheck
					if test.recheck == "pending" {
						invitation.AcceptedUserID = ""
					}
					provider.invitations = map[string]auth.Invitation{id: invitation}
					provider.members = map[string]auth.Membership{member.ID: member}
					provider.inviteRoles = map[string]string{id: member.Role.Slug}
					provider.commit = true
				}
				service.config.Hosted.Provider = provider
				response := f.request(t, org, "/organizations/"+org+"/app/bootstrap", "", func(c *cloudassert.Claims) {
					sharedRouteBrowserClaims(c)
					c.Method = http.MethodGet
					c.Subject, c.Email = subject, email
				})
				if provider.accepts != 0 {
					t.Fatalf("credential recovery sent %d provider acceptance writes", provider.accepts)
				}
				requireEntryAuthResponse(t, response.Code, response.Body.String(), test.want)
			})
		}
	}
}
