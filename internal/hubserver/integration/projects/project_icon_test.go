package projects_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"strconv"
	"strings"
	"testing"

	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/projecticon"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type memoryProjectIcons struct {
	objects map[string][]byte
}

func (m *memoryProjectIcons) PutIcon(_ context.Context, organization, id string, content []byte) error {
	m.objects[organization+"/"+id] = append([]byte{}, content...)
	return nil
}

func (m *memoryProjectIcons) DeleteIcon(ctx context.Context, organization, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(m.objects, organization+"/"+id)
	return nil
}

func readProjectIntegration(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, project tracker.ProjectID) hubserver.ProjectIntegration {
	t.Helper()
	response := h.Request(t, http.MethodGet, hubfixture.ProjectBase(organization, project)+"/integration", h.AdminToken(), nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var integration hubserver.ProjectIntegration
	hubfixture.Decode(t, response, &integration)
	return integration
}

func readProjectIconAttachment(ctx context.Context, h *hubfixture.Hub, organization tracker.OrganizationID, project tracker.ProjectID, id string) (attachmentstore.Record, error) {
	var record attachmentstore.Record
	err := h.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		record, err = r.Attachment(ctx, project, id)
		return err
	})
	return record, err
}

func TestProjectIconLifecycle(t *testing.T) {
	t.Parallel()
	store := &memoryProjectIcons{objects: map[string][]byte{}}
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{Icons: store})
	other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "other project")
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, image.NewNRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	var previousImage string
	revision := 1
	for index, icon := range []projecticon.Icon{
		{Kind: "lucide", Name: "rocket", Color: "emerald"}, {Kind: "lucide", Name: "cpu", Color: "red"}, {Kind: "automatic"},
		{Kind: "emoji", Emoji: "🚀"}, {Kind: "emoji", Emoji: "👨‍👩‍👧‍👦"}, {Kind: "automatic"},
		{Kind: "image"}, {Kind: "image"}, {Kind: "automatic"},
	} {
		t.Run(fmt.Sprintf("%d %s", index, icon.Kind), func(t *testing.T) {
			body := map[string]any{"icon": icon, "expected_revision": strconv.Itoa(revision), "idempotency_key": fmt.Sprintf("icon-%d", index)}
			if icon.Kind == "image" {
				body["content_base64"] = buffer.Bytes()
			}
			response := f.Hub.Request(t, http.MethodPut, f.Base+"/icon", f.Hub.AdminToken(), body)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var saved hubserver.ProjectIntegration
			hubfixture.Decode(t, response, &saved)
			revision++
			if int(saved.Revision) != revision {
				t.Fatalf("revision=%d want %d", saved.Revision, revision)
			}
			if icon.Kind == "automatic" {
				if saved.Icon != nil {
					t.Fatalf("reset = %+v", saved.Icon)
				}
			} else if saved.Icon == nil || saved.Icon.Kind != icon.Kind || saved.Icon.Name != icon.Name || saved.Icon.Color != icon.Color || saved.Icon.Emoji != icon.Emoji {
				t.Fatalf("saved icon = %+v", saved.Icon)
			}
			if previousImage != "" {
				stored, err := readProjectIconAttachment(t.Context(), f.Hub, f.Project.OrganizationID, f.Project.ID, previousImage)
				if err != nil || stored.Metadata.DeletedAt == nil {
					t.Fatalf("replacement did not tombstone old object: %v", err)
				}
			}
			previousImage = ""
			if saved.Icon != nil && saved.Icon.Kind == "image" {
				previousImage = saved.Icon.ImageKey
				content := store.objects[string(f.Project.OrganizationID)+"/"+previousImage]
				config, err := png.DecodeConfig(bytes.NewReader(content))
				if err != nil || config.Width != 128 || config.Height != 128 || saved.Icon.ImageSHA256 == "" || saved.Icon.URL == "" {
					t.Fatalf("stored icon=%+v, %+v, %v", saved.Icon, config, err)
				}
				stored, err := readProjectIconAttachment(t.Context(), f.Hub, f.Project.OrganizationID, f.Project.ID, previousImage)
				retention := stored.Retention
				if err != nil || retention != "organization" {
					t.Fatalf("committed icon retention=%q, %v", retention, err)
				}
			}
			replay := f.Hub.Request(t, http.MethodPut, f.Base+"/icon", f.Hub.AdminToken(), body)
			hubfixture.RequireStatus(t, replay, http.StatusOK)
			if !bytes.Equal(response.Body.Bytes(), replay.Body.Bytes()) {
				t.Fatal("replay differs")
			}
			second := readProjectIntegration(t, f.Hub, other.Project.OrganizationID, other.Project.ID)
			if second.Icon != nil || second.Revision != 1 {
				t.Fatalf("other project=%+v", second)
			}
		})
	}
}

func TestProjectIconMCP(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "icon tool")
	path := hubfixture.MCPPath(f.Project.OrganizationID)
	response := f.Hub.WorkCall(t, path, f.Hub.AdminToken(), "set_project_icon", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "set_project_icon", "arguments": map[string]any{"organization_id": f.Project.OrganizationID, "project_id": f.Project.ID, "icon": projecticon.Icon{Kind: "emoji", Emoji: "🚀"}, "expected_revision": "1", "request_id": "tool-icon"}, "_meta": json.RawMessage(hubfixture.MCPProtocolMeta)}})
	if response.Code != http.StatusOK {
		t.Fatalf("MCP = %s", response.Body.String())
	}
	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	hubfixture.Decode(t, response, &envelope)
	if envelope.Result.IsError {
		t.Fatal(response.Body.String())
	}
	saved := readProjectIntegration(t, f.Hub, f.Project.OrganizationID, f.Project.ID)
	if saved.Icon == nil || saved.Icon.Emoji != "🚀" || saved.Revision != 2 {
		t.Fatalf("MCP icon = %+v", saved)
	}
}

func TestProjectIconMCPImage(t *testing.T) {
	t.Parallel()
	store := &memoryProjectIcons{objects: map[string][]byte{}}
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{Icons: store})
	img := image.NewNRGBA(image.Rect(0, 0, 128, 128))
	state := uint32(1234567)
	for i := range img.Pix {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		img.Pix[i] = byte(state)
	}
	var content bytes.Buffer
	if err := png.Encode(&content, img); err != nil {
		t.Fatal(err)
	}
	metadata := []byte("private-location-sentinel")
	input := append(append([]byte{}, content.Bytes()...), metadata...)
	args := operatortool.SetProjectIconArguments{OrganizationID: string(f.Project.OrganizationID), ProjectID: string(f.Project.ID), Icon: projecticon.Icon{Kind: "image"}, Content: input, ExpectedRevision: 1, RequestID: "mcp-image"}
	response := f.Hub.WorkCall(t, hubfixture.MCPPath(f.Project.OrganizationID), f.Hub.AdminToken(), "set_project_icon", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "set_project_icon", "arguments": args, "_meta": json.RawMessage(hubfixture.MCPProtocolMeta)}})
	var envelope struct {
		Result struct {
			Data    json.RawMessage `json:"structuredContent"`
			IsError bool            `json:"isError"`
		} `json:"result"`
	}
	hubfixture.Decode(t, response, &envelope)
	if envelope.Result.IsError || len(envelope.Result.Data) == 0 {
		t.Fatal(response.Body.String())
	}
	var action chatpkg.Action
	if err := json.Unmarshal(envelope.Result.Data, &action); err != nil {
		t.Fatal(err)
	}
	if len(action.Arguments) <= operatortool.MaxArgumentBytes {
		t.Fatal("fixture did not exercise the image argument budget")
	}
	var stored operatortool.ProjectRequest[operatortool.SetProjectIconInput]
	if err := json.Unmarshal(action.Arguments, &stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored.Input.Content, metadata) || len(store.objects) != 1 {
		t.Fatal("original metadata retained or image was not stored")
	}
}

func TestHostedProjectIcon(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, account, revision string
		status                  int
	}{
		{"owner", "owner", "", http.StatusOK},
		{"member", "owner", "", http.StatusForbidden},
		{"viewer", "viewer", "", http.StatusForbidden},
		{"stale", "owner", "999", http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := hubfixture.NewHostedSecurity(t)
			owner := h.User(t, "owner", "owner", "owner@example.test", "write", "")
			viewer := h.User(t, "viewer", "viewer", "viewer@example.test", "read", "")
			users := map[string]hubfixture.HostedUser{"owner": owner, "viewer": viewer}
			readHostedIntegration := func() hubserver.ProjectIntegration {
				t.Helper()
				resp := h.Request(t, owner, http.MethodGet, h.Base+"/integration", nil)
				hubfixture.RequireStatus(t, resp, http.StatusOK)
				var integration hubserver.ProjectIntegration
				hubfixture.Decode(t, resp, &integration)
				return integration
			}
			before := readHostedIntegration()
			if test.name == "member" {
				if err := h.Provider.SetMembershipRole(t.Context(), "membership_"+owner.Identity.Subject, "member"); err != nil {
					t.Fatal(err)
				}
				if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
					member, err := w.AccessMember(t.Context(), owner.Identity.Subject)
					if err != nil {
						return err
					}
					member.Role, member.UpdatedAt = "member", h.Now().UTC()
					return errors.Join(
						w.UpdateAccessMember(t.Context(), member),
						w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: h.Primary, UserID: member.UserID, ProjectID: h.Project, CanWrite: true}),
						w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: h.Primary, TokenID: member.PrincipalID, ProjectID: h.Project}),
					)
				}); err != nil {
					t.Fatal(err)
				}
			}
			revision := fmt.Sprint(before.Revision)
			if test.revision != "" {
				revision = test.revision
			}
			body := map[string]any{
				"icon":              projecticon.Icon{Kind: "emoji", Emoji: "🚀"},
				"expected_revision": revision,
				"idempotency_key":   "hosted-icon",
			}
			response := h.Request(t, users[test.account], http.MethodPut, h.Base+"/icon", body)
			hubfixture.RequireStatus(t, response, test.status)
			if test.status == http.StatusOK {
				bootstrap := h.Request(t, owner, http.MethodGet, "/app/bootstrap", nil)
				hubfixture.RequireStatus(t, bootstrap, http.StatusOK)
				var payload struct {
					Projects []struct {
						ID   string            `json:"id"`
						Icon *projecticon.Icon `json:"project_icon"`
					} `json:"projects"`
				}
				hubfixture.Decode(t, bootstrap, &payload)
				found := false
				for _, p := range payload.Projects {
					if p.ID == string(h.Project) && p.Icon != nil && p.Icon.Emoji == "🚀" {
						found = true
					}
				}
				if !found {
					t.Fatalf("saved icon missing from bootstrap: %+v", payload.Projects)
				}
				if !strings.Contains(response.Body.String(), `"project_icon":{"kind":"emoji"`) {
					t.Fatal(response.Body.String())
				}
			} else {
				after := readHostedIntegration()
				if after.Icon != nil || after.Revision != before.Revision {
					t.Fatalf("refusal changed project: %+v", after)
				}
			}
		})
	}
}
