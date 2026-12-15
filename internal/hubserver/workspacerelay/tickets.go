package workspacerelay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

// Relay tickets.
//
// Browsers cannot set headers on a WebSocket upgrade, so the hosted JSON API's CSRF rule
// cannot be met on the socket itself. The ticket moves the check to a request
// that can carry it: an ordinary POST with the CSRF header and a checked
// Origin mints a single-use secret, bound to one workspace and to the session
// that minted it, and the socket presents that instead. A stolen ticket is
// worth 30 seconds, one connection, and only to a caller who can also present
// the same session.
//
// Only the digest is stored, for the same reason an API token's is: a database
// read must not yield a usable credential.

// TicketResponse is what a mint answers with.
type TicketResponse struct {
	Ticket    string `json:"ticket"`
	ExpiresIn int    `json:"expires_in"`
}

// relayTicketDigest is the stored form of a ticket.
func relayTicketDigest(ticket string) string {
	sum := sha256.Sum256([]byte("detent-workspace-relay-ticket:" + ticket))
	return hex.EncodeToString(sum[:])
}

// newRelayTicket returns a fresh ticket secret.
func newRelayTicket() (string, error) {
	buf := make([]byte, workspacesession.TicketBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate relay ticket: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Principal is who is on the person side of a relay. It is resolved from
// a hosted session on a hosted hub and from an operator token elsewhere, so the
// relay has one notion of "the person" whichever way the hub is deployed.
type Principal struct {
	Credential hubapi.APICredential
	// SessionID binds a ticket and a resumed stream. For a hosted session it
	// is the provider's session id; for a token principal it is the token,
	// which is the closest thing that credential has to a session.
	SessionID     string
	Subject       string
	PrincipalID   string
	SupportReason string
}

// relayPrincipalFor resolves the person behind a request. A hosted session is
// preferred; a bearer token is accepted so a single-tenant hub and the tests
// can use the relay without inventing a cookie.
func (w *HTTP) relayPrincipalFor(c echo.Context) (Principal, error) {
	return w.ResolvePrincipal(c.Request().Context(), c)
}

// Principal is relayPrincipalFor on a caller's own context. The periodic
// re-check runs on the connection's context rather than the original request's,
// so it needs to say which one it means: a re-check that outlived the
// connection it was checking would be checking nothing.
func (w *HTTP) ResolvePrincipal(ctx context.Context, c echo.Context) (Principal, error) {
	if w.Hosted() && c.Request().Header.Get(echo.HeaderAuthorization) == "" {
		// hostedSession authenticates on the request's own context, which is
		// the wrong one for a re-check that runs on a timer long after the
		// upgrade: the cookie read and the authentication are therefore done
		// here, on the caller's context.
		cookie, err := c.Cookie(w.CookieName)
		if err != nil {
			return Principal{}, auth.ErrInvalidSession
		}
		session, err := w.Authenticate(ctx, cookie.Value)
		if err != nil {
			return Principal{}, auth.ErrInvalidSession
		}
		credential, _, err := w.HostedSessionCredential(ctx, session, apikey.HashToken(cookie.Value))
		if err != nil {
			return Principal{}, err
		}
		principal := Principal{
			Credential: credential, Subject: credential.Hosted.Subject,
			SessionID: credential.Hosted.SessionID, PrincipalID: credential.ID,
		}
		if credential.Hosted.SupportActor != "" {
			// A support actor's row carries the reason, because a surface
			// never widens an audience silently.
			principal.SupportReason = credential.Hosted.SupportReason
			principal.Subject = credential.Hosted.SupportActor
		}
		return principal, nil
	}
	credential, ok := c.Get("hub_api_credential").(hubapi.APICredential)
	if !ok {
		return Principal{}, hubapi.NativeNotFound()
	}
	principal := Principal{
		Credential: credential, Subject: credential.Name,
		SessionID: credential.ID, PrincipalID: credential.ID,
	}
	if credential.Hosted != nil && credential.Hosted.Subject != "" {
		principal.Subject = credential.Hosted.Subject
		if credential.Hosted.SupportActor != "" {
			principal.SupportReason = credential.Hosted.SupportReason
			principal.Subject = credential.Hosted.SupportActor
		}
	}
	return principal, nil
}

// requireRelayOrigin refuses a cross-origin mint or upgrade. A browser sends
// Origin on both, and the hub's public URL is the only one that may open a
// relay: without this the ticket's CSRF protection would be complete and its
// redemption would not be.
func (w *HTTP) requireRelayOrigin(c echo.Context) error {
	origin := strings.TrimSpace(c.Request().Header.Get("Origin"))
	if origin == "" {
		// A non-browser client sends no Origin. It also cannot be made to
		// send one by a hostile page, which is the attack Origin defends
		// against, so an absent header is not itself a failure.
		return nil
	}
	if !w.Hosted() || strings.TrimSpace(w.PublicURL()) == "" {
		return nil
	}
	allowed, err := url.Parse(w.PublicURL())
	if err != nil {
		return fmt.Errorf("parse hub public url: %w", err)
	}
	presented, err := url.Parse(origin)
	if err != nil || presented.Scheme != allowed.Scheme || presented.Host != allowed.Host {
		return &hubapi.NativeError{Code: "forbidden", Message: "The relay refuses this origin", Status: http.StatusForbidden, PublicMessage: true}
	}
	return nil
}

// relayTicketRequest reports whether a request mints a relay ticket. Minting
// is a POST only because it must carry the CSRF header; it grants nothing
// beyond the project read the relay upgrade checks, so it needs read rather
// than write. The writes a relay can carry -- a git commit or push and a
// terminal -- are refused per frame against the person's grant.
func RelayTicketRequest(c echo.Context) bool {
	return c.Request().Method == http.MethodPost && c.Path() == hubapi.NativeBase+"/workspaces/:workspace/relay-tickets"
}

// mintWorkspaceRelayTicket implements POST .../workspaces/:workspace/relay-tickets.
func (w *HTTP) MintWorkspaceRelayTicket(c echo.Context) error {
	if err := w.requireRelayOrigin(c); err != nil {
		return w.NativeAPIError(c, err)
	}
	principal, err := w.relayPrincipalFor(c)
	if err != nil {
		return w.NativeAPIError(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	ctx := c.Request().Context()
	ticket, err := newRelayTicket()
	if err != nil {
		return w.NativeAPIError(c, err)
	}
	err = w.AccessWrite(ctx, scope.Organization, func(writer tenantstore.Writer) error {
		current := scope
		current.Credential = principal.Credential
		record, err := w.ReadRelayWorkspaceForActor(ctx, writer, current, c.Param("workspace"))
		if err != nil {
			return err
		}
		if workspacesession.Terminal(record.State) {
			return hubapi.NativeStaleExecution("The workspace has ended")
		}
		owner, ok := writer.(postgres.RelayActionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		now := w.now()
		_, err = owner.CreateRelayTicket(ctx, postgres.CreateRelayTicketInput{OrganizationID: scope.Organization, ProjectID: scope.Project, Digest: relayTicketDigest(ticket), WorkspaceID: record.ID, SessionID: principal.SessionID, PrincipalID: principal.PrincipalID, Subject: principal.Subject, SupportReason: principal.SupportReason, CreatedAt: now, ExpiresAt: now.Add(workspacesession.TicketLifetime)})
		return err
	})
	if err != nil {
		return w.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusCreated, TicketResponse{
		Ticket: ticket, ExpiresIn: int(workspacesession.TicketLifetime / time.Second),
	})
}

// sweepRelayTickets drops spent and expired tickets. A ticket is worth 30
// seconds, so the table is only ever a handful of rows; the sweep is here so
// that stays true on a hub nobody restarts.
func (w *HTTP) SweepRelayTickets(ctx context.Context, now time.Time) error {
	_, err := w.SweepRelayTicketsBudget(ctx, now, hubmaintenance.ItemLimit)
	return err
}

func (w *HTTP) SweepRelayTicketsBudget(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	pageLimit := min(limit, hubmaintenance.ItemLimit)
	organization := tracker.OrganizationID(w.AppOrganizationID())
	after := w.TicketCursor()
	var page []postgres.RelayTicket
	err := w.Repository().ReadTenant(ctx, organization, corestore.Background, func(reader tenantstore.Reader) error {
		owner, ok := reader.(postgres.RelayActionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		page, err = owner.RelayTicketPage(ctx, after, pageLimit)
		return err
	})
	if err != nil {
		return 0, err
	}
	if len(page) == 0 {
		w.SetTicketCursor("")
		return 0, nil
	}
	cutoff := now.Add(-workspacesession.TicketLifetime)
	deleted := 0
	for _, ticket := range page {
		if !ticket.ExpiresAt.After(now) || ticket.RedeemedAt != nil && !ticket.RedeemedAt.After(cutoff) {
			if err := w.Repository().WriteTenant(ctx, organization, corestore.Background, func(writer tenantstore.Writer) error {
				owner, ok := writer.(postgres.RelayActionWriter)
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				return owner.DeleteExpiredRelayTicket(ctx, ticket.Digest, now, cutoff)
			}); err != nil {
				return deleted, err
			}
			deleted++
		}
		w.SetTicketCursor(ticket.Digest)
	}
	return deleted, nil
}
