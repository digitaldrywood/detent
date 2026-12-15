package cloudentry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/hubclient/api/validationclient"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttachmentStorageProbe(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	store := newSpacesFixture(t, true)
	cfg := f.service.config
	cfg.StateDir = t.TempDir()
	settings := store.Config()
	cfg.Attachments = &settings
	cfg.AttachmentTransport = store.Transport
	if service, err := Open(t.Context(), cfg); err == nil {
		if err := service.Close(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("entry enabled a public bucket")
	}
}

func TestAttachmentArchiveConfigurationRefusalKeepsEntryRunning(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	store := newSpacesFixture(t, false)
	store.DenyArchive = true
	cfg := f.service.config
	cfg.StateDir = t.TempDir()
	settings := store.Config()
	cfg.Attachments = &settings
	cfg.AttachmentTransport = store.Transport
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("entry refused to start when archive configuration was denied: %v", err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAttachmentRoutesIsolation(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	store := newSpacesFixture(t, false)
	storage, err := attachment.NewStorage(t.Context(), store.Config(), store.Transport)
	if err != nil {
		t.Fatal(err)
	}
	f.service.attachments = storage
	alice := newBrowser(t, f.service.Handler())
	alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha")
	_, body := alice.Get("/organizations/org_alpha/app/bootstrap")
	csrf := csrfFrom(t, body)
	project := attachmentProject(t, alice, "org_alpha")
	base := "/organizations/org_alpha/api/v2/projects/" + project + "/attachments"
	content := strings.Repeat("attachment-data\n", 180000)
	upload := attachmentRequest(t, alice, http.MethodPost, base, strings.NewReader(content), map[string]string{"Content-Type": "text/plain", "X-Attachment-Name": "orgs/org_beta/secret.txt", "X-CSRF-Token": csrf, "X-Detent-Organization": "org_beta"})
	if upload.Code != http.StatusCreated {
		t.Fatalf("upload=%d %s", upload.Code, upload.Body.String())
	}
	var record attachment.Metadata
	if err := json.Unmarshal(upload.Body.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.ProjectID != project || record.Name != "secret.txt" || record.Size <= cloudassert.MaxBodyBytes {
		t.Fatalf("metadata=%+v", record)
	}
	beforeMetadata := len(store.Requests())
	metadata := attachmentRequest(t, alice, http.MethodGet, base+"/"+record.ID+"/metadata", nil, nil)
	if metadata.Code != http.StatusOK || metadata.Header().Get("Cache-Control") != "private, no-store" || len(store.Requests()) != beforeMetadata {
		t.Fatalf("metadata read=%d %s touched storage=%v", metadata.Code, metadata.Body.String(), len(store.Requests()) != beforeMetadata)
	}
	var public attachment.Metadata
	if err := json.Unmarshal(metadata.Body.Bytes(), &public); err != nil {
		t.Fatal(err)
	}
	if public.ID != record.ID || public.Name != record.Name || public.AuthorizedPrincipal != "" {
		t.Fatalf("public metadata=%+v", public)
	}
	t.Run("canonical account client routes", func(t *testing.T) {
		canonical := "/api/v2/organizations/org_alpha/projects/" + project + "/attachments"
		upload := attachmentRequest(t, alice, http.MethodPost, canonical, strings.NewReader("canonical attachment"), map[string]string{"Content-Type": "text/plain", "X-Attachment-Name": "canonical.txt", "X-CSRF-Token": csrf})
		if upload.Code != http.StatusCreated {
			t.Fatalf("canonical upload=%d %s", upload.Code, upload.Body.String())
		}
		var created attachment.Metadata
		if err := json.Unmarshal(upload.Body.Bytes(), &created); err != nil || created.ID == "" || created.ProjectID != project {
			t.Fatalf("canonical upload metadata=%+v %v", created, err)
		}
		before := len(store.Requests())
		metadataPath := canonical + "/" + created.ID + "/metadata"
		metadata := attachmentRequest(t, alice, http.MethodGet, metadataPath, nil, nil)
		var public attachment.Metadata
		if metadata.Code != http.StatusOK || json.Unmarshal(metadata.Body.Bytes(), &public) != nil || public.ID != created.ID || public.ProjectID != project || public.AuthorizedPrincipal != "" || metadata.Header().Get("Cache-Control") != "private, no-store" || len(store.Requests()) != before {
			t.Fatalf("canonical metadata=%d %s touched storage=%v", metadata.Code, metadata.Body.String(), len(store.Requests()) != before)
		}
		anonymous := newBrowser(t, f.service.Handler())
		denied := attachmentRequest(t, anonymous, http.MethodGet, metadataPath, nil, nil)
		if denied.Code != http.StatusNotFound || len(store.Requests()) != before {
			t.Fatalf("anonymous canonical metadata=%d touched storage=%v", denied.Code, len(store.Requests()) != before)
		}
	})
	key, err := attachment.Key("org_alpha", record.ID)
	if err != nil {
		t.Fatal(err)
	}
	read := attachmentRequest(t, alice, http.MethodGet, base+"/"+record.ID, nil, nil)
	if read.Code != http.StatusOK || read.Body.String() != content {
		t.Fatalf("read=%d", read.Code)
	}
	for name, want := range map[string]string{"Content-Security-Policy": "default-src 'none'; sandbox", "X-Content-Type-Options": "nosniff", "Cache-Control": "private, max-age=300", "Cross-Origin-Resource-Policy": "same-origin"} {
		if read.Header().Get(name) != want {
			t.Fatalf("%s=%q", name, read.Header().Get(name))
		}
	}
	if !strings.HasPrefix(read.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatal("download rendered inline")
	}
	anonymous := newBrowser(t, f.service.Handler())
	otherProject := createEntryTestProject(t, alice, "Other attachment project", csrf)
	var writeToken string
	var readToken, foreignToken string
	for _, test := range []struct {
		scope, project       string
		wantRead, wantUpload int
	}{
		{"read", project, 200, 404}, {"write", project, 200, 201}, {"write", otherProject, 404, 404},
	} {
		scope := test.scope
		token := createTestAccessKey(t, alice, "project", []keyOrganization{{OrganizationID: "org_alpha", ProjectContext: apikey.ProjectContext{Access: "project", Projects: []string{test.project}}}}, "", scope)
		headers := map[string]string{"Authorization": "Bearer " + token.Token, "Content-Type": "text/plain", "X-Attachment-Name": "token.txt"}
		read := attachmentRequest(t, anonymous, http.MethodGet, base+"/"+record.ID, nil, headers)
		if read.Code != test.wantRead {
			t.Fatalf("%s token read=%d %s", scope, read.Code, read.Body.String())
		}
		before := len(store.Requests())
		upload := attachmentRequest(t, anonymous, http.MethodPost, base, strings.NewReader("token data"), headers)
		if test.wantUpload != http.StatusCreated {
			if upload.Code != test.wantUpload || len(store.Requests()) != before {
				t.Fatalf("read token upload=%d touched storage=%v", upload.Code, len(store.Requests()) != before)
			}
		} else if upload.Code != http.StatusCreated {
			t.Fatalf("write token upload=%d %s", upload.Code, upload.Body.String())
		}
		if test.wantUpload == 201 {
			writeToken = token.Token
		}
		if scope == "read" {
			readToken = token.Token
		}
		if test.project == otherProject {
			foreignToken = token.Token
		}
	}

	for _, test := range []struct {
		name, media string
		content     []byte
		status      int
	}{
		{name: "SVG", media: "image/svg+xml", content: []byte("<svg/>"), status: 400},
		{name: "HTML", media: "text/plain", content: []byte("<html>hi</html>"), status: 400},
		{name: "oversized", media: "text/plain", content: bytes.Repeat([]byte("a"), attachment.MaxBytes+1), status: 413},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := len(store.Requests())
			r := attachmentRequest(t, alice, http.MethodPost, base, bytes.NewReader(test.content), map[string]string{"Content-Type": test.media, "X-Attachment-Name": "file", "X-CSRF-Token": csrf})
			if r.Code != test.status || len(store.Requests()) != before {
				t.Fatalf("upload=%d %s touched storage=%v", r.Code, r.Body.String(), len(store.Requests()) != before)
			}
		})
	}
	alice.Login("/organizations/org_beta/organization", "user_alice:porg_beta")
	betaProject := attachmentProject(t, alice, "org_beta")
	_, betaBody := alice.Get("/organizations/org_beta/app/bootstrap")
	betaCSRF := csrfFrom(t, betaBody)
	_, body = alice.Get("/organizations/org_alpha/app/bootstrap")
	csrf = csrfFrom(t, body)
	for _, test := range []struct {
		name, method, path string
		client             *browser
		headers            map[string]string
		want               int
	}{
		{name: "another org", method: http.MethodGet, path: "/organizations/org_beta/api/v2/projects/" + betaProject + "/attachments/" + record.ID, client: alice, want: 404},
		{name: "another org metadata", method: http.MethodGet, path: "/organizations/org_beta/api/v2/projects/" + betaProject + "/attachments/" + record.ID + "/metadata", client: alice, want: 404},
		{name: "another org bounded content", method: http.MethodGet, path: "/organizations/org_beta/api/v2/projects/" + betaProject + "/attachments/" + record.ID + "?length=1", client: alice, want: 404},
		{name: "another project", method: http.MethodGet, path: "/organizations/org_alpha/api/v2/projects/prj_other/attachments/" + record.ID, client: alice, want: 404},
		{name: "another project metadata", method: http.MethodGet, path: "/organizations/org_alpha/api/v2/projects/prj_other/attachments/" + record.ID + "/metadata", client: alice, want: 404},
		{name: "ungranted bounded content", method: http.MethodGet, path: base + "/" + record.ID + "?length=1", client: anonymous, headers: map[string]string{"Authorization": "Bearer " + foreignToken}, want: 404},
		{name: "another org project", method: http.MethodGet, path: "/organizations/org_alpha/api/v2/projects/" + betaProject + "/attachments/" + record.ID, client: alice, want: 404},
		{name: "another org project metadata", method: http.MethodGet, path: "/organizations/org_alpha/api/v2/projects/" + betaProject + "/attachments/" + record.ID + "/metadata", client: alice, want: 404},
		{name: "anonymous", method: http.MethodGet, path: base + "/" + record.ID, client: anonymous, want: 404},
		{name: "anonymous metadata", method: http.MethodGet, path: base + "/" + record.ID + "/metadata", client: anonymous, want: 404},
		{name: "anonymous bounded content", method: http.MethodGet, path: base + "/" + record.ID + "?length=1", client: anonymous, want: 404},
		{name: "anonymous write", method: http.MethodPost, path: base, client: anonymous, want: 404},
		{name: "evidence without attempt", method: http.MethodPost, path: base, client: alice, headers: map[string]string{"X-CSRF-Token": csrf, "X-Detent-Evidence": "unexpected"}, want: 400},
		{name: "missing attempt evidence", method: http.MethodPost, path: strings.TrimSuffix(base, "/attachments") + "/attempts/attempt_example/evidence", client: alice, headers: map[string]string{"X-CSRF-Token": csrf}, want: 400},
		{name: "malformed attempt evidence", method: http.MethodPost, path: strings.TrimSuffix(base, "/attachments") + "/attempts/attempt_example/evidence", client: alice, headers: map[string]string{"X-CSRF-Token": csrf, "X-Detent-Evidence": "!"}, want: 400},
		{name: "cross org write", method: http.MethodPost, path: base, client: alice, headers: map[string]string{"X-CSRF-Token": betaCSRF}, want: 404},
		{name: "another project write", method: http.MethodPost, path: strings.Replace(base, project, betaProject, 1), client: alice, headers: map[string]string{"X-CSRF-Token": csrf}, want: 404},
		{name: "metadata injection", method: http.MethodPost, path: "/api/v2/organizations/org_alpha/projects/" + project + "/attachment-metadata", client: alice, want: 404},
		{name: "private metadata read", method: http.MethodGet, path: "/api/v2/organizations/org_alpha/projects/" + project + "/attachment-metadata/" + record.ID, client: alice, want: 404},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := len(store.Requests())
			r := attachmentRequest(t, test.client, test.method, test.path, strings.NewReader("hi"), test.headers)
			if r.Code != test.want {
				t.Fatalf("status=%d body=%s", r.Code, r.Body.String())
			}
			if len(store.Requests()) != before {
				t.Fatal("unauthorized request touched storage")
			}
		})
	}
	for _, request := range store.Requests() {
		if strings.Contains(request, "orgs/org_beta/") {
			t.Fatalf("org alpha request touched org beta: %s", request)
		}
	}
	store.Mu.Lock()
	if _, ok := store.Objects[key]; !ok {
		t.Error("authenticated org key missing")
	}
	store.Mu.Unlock()
	var audits int
	if err := f.service.auth.store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM platform.audit WHERE event IN ('attachment_uploaded','attachment_read') AND organization_id='org_alpha'").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 3 {
		t.Fatalf("audit entries=%d", audits)
	}
	exerciseAttachmentClients(t, f, alice, anonymous, project, writeToken)
	exerciseAttachmentMCPOperations(t, f, store, alice, anonymous, project, otherProject, writeToken, readToken, foreignToken, record, content)
	deleted := attachmentRequest(t, alice, http.MethodDelete, base+"/"+record.ID, nil, map[string]string{"X-CSRF-Token": csrf})
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("delete=%d %s", deleted.Code, deleted.Body.String())
	}
	if read := attachmentRequest(t, alice, http.MethodGet, base+"/"+record.ID, nil, nil); read.Code != 404 {
		t.Fatalf("deleted read=%d", read.Code)
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	if _, ok := store.Objects[key]; ok {
		t.Fatal("deleted object remains")
	}
}

func TestAttachmentOrphanSweepAndDeprovision(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	if err := f.service.closeAllocator(); err != nil {
		t.Fatal(err)
	}
	store := newSpacesFixture(t, false)
	storage, err := attachment.NewStorage(t.Context(), store.Config(), store.Transport)
	if err != nil {
		t.Fatal(err)
	}
	walks := &lockProbeStorage{Storage: storage, locks: &f.service.attachmentLocks, organization: "org_alpha", refresh: map[string]func(){}}
	f.service.attachments = walks
	old := time.Now().Add(-attachment.OrphanTTL - time.Hour)
	ids := []string{"att_00000000000000000000000000000001", "att_00000000000000000000000000000002", "att_00000000000000000000000000000003"}
	keys := []string{}
	for i, org := range []string{"org_alpha", "org_alpha", "org_beta"} {
		key, err := attachment.Key(org, ids[i])
		if err != nil {
			t.Fatal(err)
		}
		stamp := old
		if i != 0 {
			stamp = time.Now()
		}
		store.Mu.Lock()
		store.Objects[key] = spacesObject{Content: []byte("orphan"), Created: stamp}
		store.Mu.Unlock()
		keys = append(keys, key)
	}
	reused, err := attachment.Key("org_alpha", "att_00000000000000000000000000000004")
	if err != nil {
		t.Fatal(err)
	}
	store.Mu.Lock()
	store.Objects[reused] = spacesObject{Content: []byte("reused"), Created: old}
	store.Mu.Unlock()
	walks.refresh[reused] = func() {
		store.Mu.Lock()
		store.Objects[reused] = spacesObject{Content: []byte("reused"), Created: time.Now()}
		store.Mu.Unlock()
	}
	organization, err := f.service.readyOrganization(t.Context(), "org_alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.sweepOrganizationAttachments(t.Context(), organization); err != nil {
		t.Fatal(err)
	}
	store.Mu.Lock()
	_, reusedExists := store.Objects[reused]
	store.Mu.Unlock()
	if !reusedExists {
		t.Fatal("sweep deleted an object refreshed after it was listed")
	}
	store.Mu.Lock()
	_, oldExists := store.Objects[keys[0]]
	_, newExists := store.Objects[keys[1]]
	_, betaExists := store.Objects[keys[2]]
	store.Mu.Unlock()
	if oldExists || !newExists || !betaExists {
		t.Fatalf("old=%v new=%v other org=%v", oldExists, newExists, betaExists)
	}
	if walks.visits == 0 || walks.blocked != 0 {
		t.Fatalf("organization readers blocked during %d of %d sweep visits", walks.blocked, walks.visits)
	}
	f.service.attachments = storage
	f.service.config.Allocation = &AllocationConfig{Launcher: &silentLauncher{running: map[string]bool{}}}
	if _, err := f.service.registry.store.db.ExecContext(t.Context(), "UPDATE platform.organizations SET state='deleting' WHERE id='org_alpha'"); err != nil {
		t.Fatal(err)
	}
	if err := f.service.finishDeletion(t.Context(), "org_alpha"); err != nil {
		t.Fatal(err)
	}
	store.Mu.Lock()
	defer store.Mu.Unlock()
	if _, ok := store.Objects[keys[1]]; ok {
		t.Fatal("deprovisioning retained tenant objects")
	}
	if _, ok := store.Objects[keys[2]]; !ok {
		t.Fatal("deprovisioning deleted another tenant")
	}
}

type attachmentTenantTransport struct {
	base      http.RoundTripper
	intercept func(*http.Request) (*http.Response, error)
}

func (t attachmentTenantTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/attachment-metadata") {
		return t.intercept(request)
	}
	return t.base.RoundTrip(request)
}

func TestAttachmentMetadataSettlement(t *testing.T) {

	t.Parallel()
	for _, test := range []struct {
		name        string
		quota       bool
		keyed       bool
		concurrent  bool
		storageLoss bool
		status      int
	}{{name: "lost committed response", status: http.StatusCreated}, {name: "quota race", quota: true, status: http.StatusTooManyRequests}, {name: "keyed lost committed response", keyed: true, status: http.StatusCreated}, {name: "concurrent keyed uploads", keyed: true, concurrent: true, status: http.StatusCreated}, {name: "stored object response loss", keyed: true, storageLoss: true, status: http.StatusCreated}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			store := newSpacesFixture(t, false)
			storage, err := attachment.NewStorage(t.Context(), store.Config(), store.Transport)
			if err != nil {
				t.Fatal(err)
			}
			store.FailPutResponse = test.storageLoss
			f.service.attachments = storage
			baseTransport := f.service.config.Transport
			f.service.config.Transport = func(org Organization) (http.RoundTripper, error) {
				base, err := baseTransport(org)
				if err != nil {
					return nil, err
				}
				return attachmentTenantTransport{base: base, intercept: func(request *http.Request) (*http.Response, error) {
					if test.quota {
						recorder := httptest.NewRecorder()
						recorder.Header().Set("Content-Type", "application/json")
						recorder.WriteHeader(429)
						if _, err := recorder.WriteString(`{"code":"allowance_exhausted","message":"quota race"}`); err != nil {
							t.Fatal(err)
						}
						return recorder.Result(), nil
					}
					response, err := base.RoundTrip(request)
					if err != nil {
						return nil, err
					}
					if err := response.Body.Close(); err != nil {
						return nil, err
					}
					return nil, errors.New("response lost after metadata commit")
				}}, nil
			}
			alice := newBrowser(t, f.service.Handler())
			alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha")
			_, body := alice.Get("/organizations/org_alpha/app/bootstrap")
			csrf := csrfFrom(t, body)
			project := attachmentProject(t, alice, "org_alpha")
			path := "/organizations/org_alpha/api/v2/projects/" + project + "/attachments"
			headers := map[string]string{"Content-Type": "text/plain", "X-Attachment-Name": "file.txt", "X-CSRF-Token": csrf}
			if test.keyed {
				headers["Idempotency-Key"] = "settlement"
			}
			var concurrent <-chan *httptest.ResponseRecorder
			if test.concurrent {
				responses := make(chan *httptest.ResponseRecorder, 1)
				concurrent = responses
				go func() {
					responses <- attachmentRequest(t, alice, http.MethodPost, path, strings.NewReader("settlement data"), headers)
				}()
			}
			response := attachmentRequest(t, alice, http.MethodPost, path, strings.NewReader("settlement data"), headers)
			if concurrent != nil {
				other := <-concurrent
				if other.Code != http.StatusCreated || other.Body.String() != response.Body.String() {
					t.Fatalf("concurrent upload=%d %s original=%s", other.Code, other.Body.String(), response.Body.String())
				}
			}
			if test.keyed {
				replay := attachmentRequest(t, alice, http.MethodPost, path, strings.NewReader("settlement data"), headers)
				if replay.Code != http.StatusCreated || replay.Body.String() != response.Body.String() {
					t.Fatalf("replay=%d %s original=%s", replay.Code, replay.Body.String(), response.Body.String())
				}
			}
			if response.Code != test.status {
				t.Fatalf("settlement=%d %s", response.Code, response.Body.String())
			}
			store.Mu.Lock()
			count := len(store.Objects)
			store.Mu.Unlock()
			if test.quota {
				if count != 0 {
					t.Fatal("quota race retained uploaded object")
				}
				return
			}
			if count != 1 {
				t.Fatal("response loss deleted committed attachment")
			}
			var record attachment.Metadata
			if err := json.Unmarshal(response.Body.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			read := attachmentRequest(t, alice, http.MethodGet, path+"/"+record.ID, nil, nil)
			if read.Code != 200 || read.Body.String() != "settlement data" {
				t.Fatalf("settled read=%d %s", read.Code, read.Body.String())
			}
		})
	}
}

func exerciseAttachmentClients(t *testing.T, f entryFixture, browser, anonymous *browser, project, token string) {
	t.Helper()
	var pixels bytes.Buffer
	if err := png.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	client, err := hubclient.New(hubclient.Config{URL: testPublicURL + "/organizations/org_alpha", TokenSource: func() string { return token }, HTTPClient: &http.Client{Transport: handlerTransport{handler: f.service.Handler()}}})
	if err != nil {
		t.Fatal(err)
	}
	native, err := client.Native("org_alpha", tracker.ProjectID(project))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"API", "MCP", "worker"} {
		t.Run(mode, func(t *testing.T) {
			issue, err := native.CreateIssue(t.Context(), tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "attachment-issue-" + mode}, Title: map[string]string{"API": "Screenshot rendering", "MCP": "Protocol transfer", "worker": "Worker publication"}[mode], State: "Backlog"})
			if err != nil {
				t.Fatal(err)
			}
			var uploaded attachment.Metadata
			switch mode {
			case "worker":
				err = validationclient.New(native).PublishValidationEvidence(t.Context(), issue.WorkItemID, tracker.Mutation{IdempotencyKey: "worker-evidence"}, []runner.ValidationEvidence{{Name: "test.png", ContentType: "image/png", Content: pixels.Bytes()}})
			case "API":
				uploaded, err = native.UploadAttachment(t.Context(), bytes.NewReader(pixels.Bytes()), "test.png", "image/png")
			default:
				path := "/organizations/org_alpha/mcp"
				headers := map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + token, "Mcp-Protocol-Version": "2025-11-25"}
				initialized := attachmentRequest(t, anonymous, http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"attachment-test","version":"1"}}}`), headers)
				if initialized.Code != 200 {
					t.Fatalf("initialize=%d %s", initialized.Code, initialized.Body.String())
				}
				headers["Mcp-Session-Id"] = initialized.Header().Get("Mcp-Session-Id")
				attachmentRequest(t, anonymous, http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), headers)
				arguments := map[string]string{"request_id": "upload-" + mode, "project_id": project, "name": "test.png", "content_type": "image/png", "content_base64": base64.StdEncoding.EncodeToString(pixels.Bytes())}
				call, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "upload_attachment", "arguments": arguments}})
				if err != nil {
					t.Fatal(err)
				}
				response := attachmentRequest(t, anonymous, http.MethodPost, path, bytes.NewReader(call), headers)
				var result struct {
					Result struct {
						IsError    bool                `json:"isError"`
						Attachment attachment.Metadata `json:"structuredContent"`
					} `json:"result"`
				}
				if json.Unmarshal(response.Body.Bytes(), &result) != nil || response.Code != 200 || result.Result.IsError {
					t.Fatalf("MCP upload=%d %s", response.Code, response.Body.String())
				}
				uploaded = result.Result.Attachment
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode != "worker" {
				if uploaded.Reference != uploaded.Markdown("org_alpha") || uploaded.Validate() != nil {
					t.Fatalf("metadata=%+v", uploaded)
				}
				_, err = native.CreateComment(t.Context(), issue.WorkItemID, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "attachment-comment-" + mode}, Body: uploaded.Reference})
				if err != nil {
					t.Fatal(err)
				}
			}
			comments, err := native.Comments(t.Context(), issue.WorkItemID, "")
			if err != nil || len(comments.Items) != 1 {
				t.Fatalf("comments=%+v %v", comments, err)
			}
			refs := attachment.References(comments.Items[0].Body, "org_alpha", project)
			var ref attachment.Reference
			for _, part := range refs {
				if part.ID != "" {
					ref = part
				}
			}
			if ref.ID == "" || !ref.Image {
				t.Fatalf("no inline image: %s", comments.Items[0].Body)
			}
			read := attachmentRequest(t, browser, http.MethodGet, ref.URL, nil, nil)
			if read.Code != 200 {
				t.Fatalf("PNG read=%d %s", read.Code, read.Body.String())
			}
			if _, err := png.Decode(bytes.NewReader(read.Body.Bytes())); err != nil {
				t.Fatal(err)
			}
			binding, err := json.Marshal(map[string]string{"work_item_id": string(issue.WorkItemID)})
			if err != nil {
				t.Fatal(err)
			}
			rebind := attachmentRequest(t, anonymous, http.MethodPost, ref.URL+"/reference", bytes.NewReader(binding), map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + token})
			if rebind.Code != http.StatusNoContent {
				t.Fatalf("additional attachment reference=%d %s", rebind.Code, rebind.Body.String())
			}
		})
	}
}

type lockProbeStorage struct {
	attachment.Storage
	locks        *attachmentLocks
	organization string
	refresh      map[string]func()
	visits       int
	blocked      int
}

type deleteLockProbeStorage struct {
	attachment.ArchiveStorage
	locks            *attachmentLocks
	organization     string
	deletes          int
	deleteWriteLocks int
}

func (s *deleteLockProbeStorage) Delete(ctx context.Context, key string) error {
	s.deletes++
	s.locks.mu.Lock()
	entry := s.locks.entries[attachmentLockKey(s.organization, attachmentNamespaceBlobs)]
	s.locks.mu.Unlock()
	if entry != nil {
		if entry.TryRLock() {
			entry.RUnlock()
		} else {
			s.deleteWriteLocks++
		}
	}
	return s.ArchiveStorage.Delete(ctx, key)
}

func TestTenantContentDeleteLocking(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	if err := f.service.closeAllocator(); err != nil {
		t.Fatal(err)
	}
	store := newSpacesFixture(t, false)
	storage, err := attachment.NewStorage(t.Context(), store.Config(), store.Transport)
	if err != nil {
		t.Fatal(err)
	}
	probe := &deleteLockProbeStorage{ArchiveStorage: storage.(attachment.ArchiveStorage), locks: &f.service.attachmentLocks, organization: "org_alpha"}
	f.service.attachments = probe
	org, err := f.service.readyOrganization(t.Context(), "org_alpha")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("tenant content delete payload")
	ref, compressed, err := attachment.PrepareArchive(org.ID, 1, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.tenantContent(t.Context(), org, entryauthority.ContentRequest{Organization: org.ID, Reference: ref, Data: compressed, Write: true}); err != nil {
		t.Fatalf("write tenant content: %v", err)
	}
	if _, err := f.service.tenantContent(t.Context(), org, entryauthority.ContentRequest{Organization: org.ID, Reference: ref, Write: true, Delete: true}); !errors.Is(err, attachment.ErrInvalid) {
		t.Fatalf("write+delete error = %v; want ErrInvalid", err)
	}
	stale := org
	stale.Generation++
	if _, err := f.service.tenantContent(t.Context(), stale, entryauthority.ContentRequest{Organization: org.ID, Reference: ref, Delete: true}); !errors.Is(err, attachment.ErrInvalid) {
		t.Fatalf("stale generation delete error = %v; want ErrInvalid", err)
	}
	if _, err := f.service.tenantContent(t.Context(), org, entryauthority.ContentRequest{Organization: org.ID, Reference: ref, Delete: true}); err != nil {
		t.Fatalf("delete tenant content: %v", err)
	}
	if probe.deletes != 1 || probe.deleteWriteLocks != 1 {
		t.Fatalf("delete lock observations = (deletes=%d, writeLocks=%d); want (1, 1)", probe.deletes, probe.deleteWriteLocks)
	}
	if _, err := f.service.tenantContent(t.Context(), org, entryauthority.ContentRequest{Organization: org.ID, Reference: ref}); err == nil {
		t.Fatal("deleted tenant content remained readable")
	}
}

func (s *lockProbeStorage) probeVisit(visit func(attachment.Object) error) func(attachment.Object) error {
	return func(object attachment.Object) error {
		s.visits++
		s.locks.mu.Lock()
		for _, ns := range attachmentNamespaces {
			if entry := s.locks.entries[attachmentLockKey(s.organization, ns)]; entry != nil {
				if entry.TryRLock() {
					entry.RUnlock()
				} else {
					s.blocked++
				}
			}
		}
		s.locks.mu.Unlock()
		if refresh := s.refresh[object.Key]; refresh != nil {
			refresh()
		}
		return visit(object)
	}
}

func (s *lockProbeStorage) Walk(ctx context.Context, prefix string, visit func(attachment.Object) error) error {
	return s.Storage.Walk(ctx, prefix, s.probeVisit(visit))
}

func (s *lockProbeStorage) WalkAfter(ctx context.Context, prefix, startAfter string, maxKeys int, visit func(attachment.Object) error) error {
	if cursor, ok := s.Storage.(attachment.CursorStorage); ok {
		return cursor.WalkAfter(ctx, prefix, startAfter, maxKeys, s.probeVisit(visit))
	}
	return s.Storage.Walk(ctx, prefix, s.probeVisit(visit))
}

func TestAttachmentLocksNamespaceIsolationPreventsReentrantDeadlock(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		writer func(*attachmentLocks, string) func()
	}{
		{
			name: "attachments namespace sweep writer does not deadlock upload calling StoreDetail",
			writer: func(l *attachmentLocks, org string) func() {
				return l.lockNamespace(org, attachmentNamespaceAttachments, true)
			},
		},
		{
			name: "org-wide writer does not deadlock upload calling StoreDetail",
			writer: func(l *attachmentLocks, org string) func() {
				return l.lock(org, true)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var locks attachmentLocks
			org := "org_example"

			releaseUpload := locks.lockNamespace(org, attachmentNamespaceAttachments, false)
			uploadReleased := false

			writerAcquired := make(chan struct{})
			writerDone := make(chan struct{})
			t.Cleanup(func() {
				if !uploadReleased {
					releaseUpload()
				}
				<-writerDone
			})
			go func() {
				defer close(writerDone)
				unlockWriter := tc.writer(&locks, org)
				close(writerAcquired)
				unlockWriter()
			}()

			testenv.WaitUntil(t, t.Context(), func() error {
				locks.mu.Lock()
				entry := locks.entries[attachmentLockKey(org, attachmentNamespaceAttachments)]
				locks.mu.Unlock()
				if entry == nil {
					return errors.New("lock entry not yet created")
				}
				if entry.TryRLock() {
					entry.RUnlock()
					return errors.New("writer not yet queued")
				}
				return nil
			})

			select {
			case <-writerAcquired:
				t.Fatal("writer acquired lock while upload reader held attachments namespace")
			default:
			}

			blobDone := make(chan struct{})
			t.Cleanup(func() {
				if !uploadReleased {
					uploadReleased = true
					releaseUpload()
				}
				<-blobDone
			})
			go func() {
				defer close(blobDone)
				releaseBlob := locks.lockNamespace(org, attachmentNamespaceBlobs, false)
				releaseBlob()
			}()
			waitCtx := testenv.WaitContext(t, t.Context())
			select {
			case <-blobDone:
			case <-waitCtx.Done():
				t.Fatal("StoreDetail blobs namespace lock deadlocked behind queued attachments writer")
			}

			uploadReleased = true
			releaseUpload()
			<-writerDone
		})
	}
	t.Run("archive deletion receipt locks blobs namespace against concurrent blob publication", func(t *testing.T) {
		var locks attachmentLocks
		org := "org_example"
		ns := attachmentDeletionNamespace(attachment.AttachmentDeletionReceipt{
			Archive: &attachment.ArchiveDeletionTarget{Key: "orgs/org_example/blobs/sha256/aa/bb"},
		})
		if ns != attachmentNamespaceBlobs {
			t.Fatalf("archive deletion namespace = %q, want %q", ns, attachmentNamespaceBlobs)
		}
		if got := attachmentDeletionNamespace(attachment.AttachmentDeletionReceipt{ID: "att_1"}); got != attachmentNamespaceAttachments {
			t.Fatalf("attachment deletion namespace = %q, want %q", got, attachmentNamespaceAttachments)
		}
		releaseDelete := locks.lockNamespace(org, ns, true)
		deleteReleased := false
		pubAcquired := make(chan struct{})
		pubDone := make(chan struct{})
		t.Cleanup(func() {
			if !deleteReleased {
				releaseDelete()
			}
			<-pubDone
		})
		go func() {
			defer close(pubDone)
			releasePub := locks.lockNamespace(org, attachmentNamespaceBlobs, false)
			close(pubAcquired)
			releasePub()
		}()
		testenv.WaitUntil(t, t.Context(), func() error {
			locks.mu.Lock()
			entry := locks.entries[attachmentLockKey(org, attachmentNamespaceBlobs)]
			users := 0
			if entry != nil {
				users = entry.users
			}
			locks.mu.Unlock()
			if users < 2 {
				return errors.New("publisher not yet waiting on blobs namespace lock")
			}
			return nil
		})
		select {
		case <-pubAcquired:
			t.Fatal("blob publication acquired lock while archive deletion held blobs write lock")
		default:
		}
		uploadDone := make(chan struct{})
		t.Cleanup(func() {
			if !deleteReleased {
				deleteReleased = true
				releaseDelete()
			}
			<-uploadDone
		})
		go func() {
			defer close(uploadDone)
			releaseUpload := locks.lockNamespace(org, attachmentNamespaceAttachments, false)
			releaseUpload()
		}()
		waitCtx := testenv.WaitContext(t, t.Context())
		select {
		case <-uploadDone:
		case <-waitCtx.Done():
			t.Fatal("attachments upload lock blocked behind archive deletion blobs write lock")
		}
		deleteReleased = true
		releaseDelete()
		<-pubDone
	})
}
