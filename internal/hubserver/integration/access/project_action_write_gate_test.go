package access_test

import (
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
)

func TestProjectActionWriteGateRefusesAViewerAndAReadOnlyGrant(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		role   string
		grant  string
		runner bool
		read   int
		write  int
	}{
		{name: "a member with write and runner grant may author", role: "member", grant: "write", runner: true, read: http.StatusOK, write: http.StatusCreated},
		{name: "a member with write only may read and never author", role: "member", grant: "write", runner: false, read: http.StatusOK, write: http.StatusForbidden},
		{name: "a viewer may read and never write", role: "viewer", grant: "write", runner: true, read: http.StatusOK, write: http.StatusForbidden},
		{name: "a read-only grant may read and never write", role: "member", grant: "read", runner: true, read: http.StatusOK, write: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewHostedSecurity(t)
			user := f.User(t, test.role, test.role, test.role+"@example.test", test.grant, "")
			if test.runner {
				f.Grant(t, user, f.Project, test.grant == "write", true)
			}
			hubfixture.RequireStatus(t, f.Request(t, user, http.MethodGet, f.Base+"/actions", nil), test.read)
			hubfixture.RequireStatus(t, f.Request(t, user, http.MethodPost, f.Base+"/actions", map[string]any{
				"idempotency_key": "author-one", "name": "Run tests", "command": "go test ./...",
			}), test.write)
		})
	}
}
