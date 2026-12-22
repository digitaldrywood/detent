package hubserver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var changeContentCursorPattern = regexp.MustCompile(`"next_cursor":"([A-Za-z0-9_-]+)"`)

type changeObjectFixture struct {
	beforeRead  func(context.Context) error
	writes      int
	reads       int
	writerReads int
	mu          sync.Mutex
	objects     map[string][]byte
}

func (f *changeObjectFixture) call(ctx context.Context, request entryauthority.ContentRequest) ([]byte, error) {
	if !request.Write && f.beforeRead != nil {
		if err := f.beforeRead(ctx); err != nil {
			return nil, err
		}
	}
	if measurement, ok := ctx.Value(changeWriterMeasurementKey{}).(*changeWriterMeasurement); ok && measurement.active {
		measurement.content++
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := request.Reference.Validate(request.Organization); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.objects == nil {
		f.objects = make(map[string][]byte)
	}
	if request.Write {
		f.writes++
		if int64(len(request.Data)) != request.Reference.CompressedSize || artifact.Digest(request.Data) != request.Reference.SHA256 {
			return nil, artifact.ErrIntegrity
		}
		if previous, found := f.objects[request.Reference.Key]; found && !bytes.Equal(previous, request.Data) {
			return nil, artifact.ErrIntegrity
		}
		f.objects[request.Reference.Key] = bytes.Clone(request.Data)
		return nil, nil
	}
	f.reads++
	if claimWriting(ctx) {
		f.writerReads++
		return nil, errors.New("content read while claim writer is held")
	}
	data, found := f.objects[request.Reference.Key]
	if !found {
		return nil, artifact.ErrStorage
	}
	return bytes.Clone(data), nil
}

func (f *changeObjectFixture) StoreDetail(ctx context.Context, organization string, raw []byte) (attachment.ArchiveReference, error) {
	ref, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(raw))
	if err == nil {
		_, err = f.call(ctx, entryauthority.ContentRequest{Organization: organization, Reference: ref, Data: compressed, Write: true})
	}
	return ref, err
}

func (f *changeObjectFixture) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	compressed, err := f.call(ctx, entryauthority.ContentRequest{Organization: organization, Reference: ref})
	if err != nil {
		return nil, err
	}
	if int64(len(compressed)) != ref.CompressedSize || artifact.Digest(compressed) != ref.SHA256 {
		return nil, artifact.ErrIntegrity
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(reader, ref.UncompressedSize+1))
	if err = errors.Join(err, reader.Close()); err != nil {
		return nil, err
	}
	if int64(len(raw)) != ref.UncompressedSize {
		return nil, artifact.ErrIntegrity
	}
	return raw, nil
}

func TestChangeContentObjects(t *testing.T) {
	t.Parallel()
	objects := &changeObjectFixture{}
	now := time.Now().UTC().Truncate(time.Microsecond)
	cfg := Config{Content: objects.call, RunDetails: objects, Clock: func() time.Time { return now }}
	f := newChangeFixture(t, newPostgresNativeService(t, cfg))
	admin := hostedPostgresAdmin(t, f.service)
	scope := analyticsTestScope(t, f.nativeFixture)
	ctx := f.service.ContentContext(t.Context())
	input := changeTestInput()
	bundle := changeTestSource(t, &input, bytes.Repeat([]byte("retained source\n"), 20000))
	input.Validation = &gate.CommandResult{Attribution: "unknown", Command: "make check-land", HeadSHA: input.HeadSHA, TreeSHA: strings.Repeat("d", 40), DurationNS: 123, Output: strings.Repeat("validation output\n", 3000)}
	settings := cloudContentSettingsRequest{Mutation: tracker.Mutation{IdempotencyKey: "require-visual"}, ContentChange: projectsettings.ContentChange{RequireVisualAttachments: true}}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, f.base+"/content-settings", testHubAdminToken, settings), http.StatusOK)
	var initialRegistered int
	if err := admin.QueryRowContext(t.Context(), "SELECT count(*) FROM archive_objects WHERE organization_id=$1", f.project.OrganizationID).Scan(&initialRegistered); err != nil {
		t.Fatal(err)
	}
	objects.mu.Lock()
	initialWrites := objects.writes
	objects.mu.Unlock()
	for _, test := range []struct {
		name   string
		edit   func(*tracker.PublishChangeVersion)
		status int
	}{
		{"visual source refusal", func(request *tracker.PublishChangeVersion) {
			request.Artifacts = []tracker.ChangeArtifact{{Kind: "artifact", URI: "https://example.test/screen.png", SHA256: artifact.Digest([]byte("image")), Availability: "available"}}
		}, http.StatusUnprocessableEntity},
		{"stale version", func(request *tracker.PublishChangeVersion) {
			request.ExpectedVersionID = hubapi.NewID("version")
		}, http.StatusConflict},
		{"unknown configuration", func(request *tracker.PublishChangeVersion) {
			request.PolicyID = artifact.Digest([]byte("unknown configuration"))
		}, http.StatusUnprocessableEntity},
		{"invalid validation artifact", func(request *tracker.PublishChangeVersion) {
			validation := *request.Validation
			validation.EvidenceArtifact = &artifact.Reference{}
			request.Validation = &validation
		}, http.StatusUnprocessableEntity},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: test.name}, ChangeVersionInput: input, SourceBundle: bundle}
			test.edit(&request)
			refused := performHubAPIRequest(t, f.service, http.MethodPost, f.path+"/versions", f.token, request)
			requireNativeStatus(t, refused, test.status)
			if test.name == "unknown configuration" {
				var body struct {
					Code    string `json:"code"`
					Details struct {
						Rejection struct {
							Category string `json:"category"`
							Field    string `json:"field"`
						} `json:"rejection"`
					} `json:"details"`
				}
				if err := json.Unmarshal(refused.Body.Bytes(), &body); err != nil || body.Code != "invalid_request" || body.Details.Rejection.Category != "version_validation" || body.Details.Rejection.Field != "policy_id" {
					t.Fatalf("unreported configuration refusal=%s error=%v", refused.Body.String(), err)
				}
			}
			var registered int
			if err := admin.QueryRowContext(t.Context(), "SELECT count(*) FROM archive_objects WHERE organization_id=$1", f.project.OrganizationID).Scan(&registered); err != nil {
				t.Fatal(err)
			}
			objects.mu.Lock()
			writes := objects.writes
			objects.mu.Unlock()
			if registered != initialRegistered || writes != initialWrites {
				t.Fatalf("refusal published archives: registered=%d writes=%d", registered-initialRegistered, writes-initialWrites)
			}
		})
	}

	var usedBefore, recountedBefore int64
	if err := f.service.config.TenantRepository.ReadTenant(ctx, f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		if usedBefore, err = r.CollaborationBytes(ctx); err != nil {
			return err
		}
		return admin.QueryRowContext(ctx, `SELECT COALESCE(sum(collaboration_bytes),0) FROM archive_objects WHERE organization_id=$1`, f.project.OrganizationID).Scan(&recountedBefore)
	}); err != nil {
		t.Fatal(err)
	}
	versions := make([]tracker.ChangeVersion, 3)
	expected := ""
	for i := range versions {
		request := tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("objects-%d", i)}, ChangeVersionInput: input, SourceBundle: bundle, ExpectedVersionID: expected}
		response := performHubAPIRequest(t, f.service, http.MethodPost, f.path+"/versions", f.token, request)
		requireNativeStatus(t, response, http.StatusOK)
		var published tracker.ChangeVersion
		decodeHubResponse(t, response, &published)
		versions[i] = tracker.ChangeVersion{ChangeVersionInput: input, ID: published.ID, ChangeID: f.change.ID, Number: int64(f.change.Revision) + int64(i), Policy: hubTestPolicy(), ReviewPolicy: f.rules, Actor: scope.Actor(), CreatedAt: now}
		for position, spec := range f.rules.RequiredChecks {
			versions[i].Checks = append(versions[i].Checks, tracker.ChangeCheckExpectation{ChangeCheckSpec: spec, CheckRunID: published.Checks[position].CheckRunID})
		}
		if !reflect.DeepEqual(published, versions[i]) {
			t.Fatal("publication differs from the independently prepared version record")
		}
		expected = versions[i].ID
	}
	output := strings.Repeat("full command output\n", 11000)[:200<<10]
	reviews := make([]tracker.ChangeReview, 2)
	for i := range reviews {
		reviews[i] = tracker.ChangeReview{ID: hubapi.NewID("review"), VersionID: versions[2].ID, Decision: "commented", Body: "Findings remain inline", CreatedAt: f.service.config.Clock(), Validator: &gate.ValidatorResult{VersionID: versions[2].ID, Repository: input.Repository, BaseSHA: input.BaseSHA, HeadSHA: input.HeadSHA, Verdict: "wait", NotVerified: []string{"Unresolved evidence question"}, Commands: []gate.CommandResult{{Command: "make check-land", Output: output, HeadSHA: input.HeadSHA, TreeSHA: input.BaseSHA, ExitCode: 1, DurationNS: 123}}}}
		if _, err := prepareChangeContent(ctx, string(f.project.OrganizationID), []byte(output)); err != nil {
			t.Fatal(err)
		}
		row, err := eventstore.NewContent(objects).PrepareEvidence(ctx, eventstore.Evidence{OrganizationID: f.project.OrganizationID, ChangeID: f.change.ID, Kind: "review"}, historyTestJSON(t, reviews[i]))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.config.TenantRepository.WriteTenant(ctx, f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.AppendEvidence(ctx, row)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	detail := f.detail(t)
	if !reflect.DeepEqual(detail.Versions, versions) || !reflect.DeepEqual(detail.Reviews, reviews) {
		t.Fatal("Change API differs from independently prepared version and review records")
	}
	var sources, policies int
	if err := admin.QueryRowContext(ctx, `SELECT count(*),count(DISTINCT policy_revision_id) FROM change_versions WHERE organization_id=$1 AND change_id=$2 AND source_object_key<>''`, f.project.OrganizationID, f.change.ID).Scan(&sources, &policies); err != nil || sources != 3 || policies != 1 {
		t.Fatalf("retained sources=%d policies=%d want=3/1 error=%v", sources, policies, err)
	}
	var sourceKeys int
	if err := admin.QueryRowContext(ctx, `SELECT count(DISTINCT source_object_key) FROM change_versions WHERE organization_id=$1 AND change_id=$2`, f.project.OrganizationID, f.change.ID).Scan(&sourceKeys); err != nil || sourceKeys != 1 {
		t.Fatalf("identical source bundles registered=%d want=1 error=%v", sourceKeys, err)
	}
	for _, table := range []string{"change_requests", "change_versions", "change_evidence"} {
		var maximum int
		if err := admin.QueryRowContext(ctx, "SELECT COALESCE(max(pg_column_size(r)),0) FROM "+table+" r WHERE organization_id=$1", f.project.OrganizationID).Scan(&maximum); err != nil {
			t.Fatal(err)
		}
		if maximum == 0 || maximum > 2048 {
			t.Fatalf("%s row uses %d bytes", table, maximum)
		}
	}
	shared, err := prepareChangeContent(ctx, string(f.project.OrganizationID), []byte(output))
	if err != nil {
		t.Fatal(err)
	}
	objects.mu.Lock()
	beforeShared := len(objects.objects)
	objects.mu.Unlock()
	repeated, err := prepareChangeContent(f.service.ContentContext(t.Context()), string(f.project.OrganizationID), []byte(output))
	if err != nil || repeated != shared {
		t.Fatalf("shared command output reference changed: before=%+v after=%+v error=%v", shared, repeated, err)
	}
	objects.mu.Lock()
	afterShared := len(objects.objects)
	objects.mu.Unlock()
	if afterShared != beforeShared {
		t.Fatalf("shared command output duplicated objects: before=%d after=%d", beforeShared, afterShared)
	}
	if err := f.service.config.TenantRepository.ReadTenant(ctx, f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		used, err := r.CollaborationBytes(ctx)
		if err != nil {
			return err
		}
		var recounted int64
		if err := admin.QueryRowContext(ctx, `SELECT COALESCE(sum(collaboration_bytes),0) FROM archive_objects WHERE organization_id=$1`, f.project.OrganizationID).Scan(&recounted); err != nil {
			return err
		}
		if used-usedBefore != recounted-recountedBefore || recounted == recountedBefore {
			t.Fatalf("collaboration bytes counter=%d recount=%d before=%d/%d", used, recounted, usedBefore, recountedBefore)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fixture, historical, importedVersions := historyRepairSource(t, f, versions[0], len(versions))
	historical.change = detail.Change
	historical.change.ID = importedVersions[0].ChangeID
	historical.change.CurrentVersion = importedVersions[len(importedVersions)-1].ID
	fixture.Records["change_requests"] = nil
	fixture.Add("change_requests", map[string]any{"id": historical.change.ID, "organization_id": historical.project.OrganizationID, "project_id": historical.project.ID, "work_item_id": historical.issue.WorkItemID, "record_json": string(historyTestJSON(t, historical.change))})
	fixture.Records["change_versions"] = nil
	mapping := []string{}
	for i := range importedVersions {
		id := importedVersions[i].ID
		importedVersions[i] = versions[i]
		importedVersions[i].ID, importedVersions[i].ChangeID = id, historical.change.ID
		fixture.Add("change_versions", map[string]any{"id": id, "change_id": historical.change.ID, "number": importedVersions[i].Number, "policy_revision_id": importedVersions[i].PolicyID, "record_json": string(historyTestJSON(t, importedVersions[i]))})
		mapping = append(mapping, id, versions[i].ID)
	}
	mapping = append(mapping, historical.change.ID, f.change.ID)
	for i, original := range reviews {
		review := original
		review.VersionID = importedVersions[2].ID
		validator := *review.Validator
		validator.VersionID = review.VersionID
		review.Validator = &validator
		fixture.Add("change_evidence", map[string]any{"sequence": i + 1, "change_id": historical.change.ID, "version_id": review.VersionID, "kind": "review", "record_json": string(historyTestJSON(t, review))})
	}
	source := historyRepairImportSource(t, historical, fixture)
	for range 2 {
		historyRepairImport(t, historical, source, 1)
		want, got := historyTestJSON(t, detail), historyTestJSON(t, historical.detail(t))
		if !bytes.Equal(want, []byte(strings.NewReplacer(mapping...).Replace(string(got)))) {
			t.Fatal("verified historical conversion changed Change API")
		}
	}
	operatorCtx := changeOperatorContext(t, f.service, f.token, string(f.project.OrganizationID))
	historicalOperatorCtx := changeOperatorContext(t, historical.service, historical.token, string(historical.project.OrganizationID))
	for _, args := range []operatortool.ChangeArguments{
		{ProjectID: string(f.project.ID), ItemID: string(f.issue.WorkItemID), ChangeID: f.change.ID, VersionID: versions[0].ID},
		{ProjectID: string(f.project.ID), ItemID: string(f.issue.WorkItemID), ChangeID: f.change.ID, Section: "reviews"},
	} {
		tool := operatortool.GetChange
		historicalArgs := args
		historicalArgs.ChangeID = historical.change.ID
		if args.VersionID != "" {
			tool = operatortool.GetChangeVersion
			historicalArgs.VersionID = importedVersions[0].ID
		}
		actual, err := (hubOperatorExecutor{f.service}).Execute(operatorCtx, changeToolCall(tool, args))
		if err != nil {
			t.Fatal(err)
		}
		want, err := (hubOperatorExecutor{historical.service}).Execute(historicalOperatorCtx, changeToolCall(tool, historicalArgs))
		if err != nil {
			t.Fatal(err)
		}
		replacer := strings.NewReplacer(mapping...)
		openCursors := func(raw []byte) []byte {
			return changeContentCursorPattern.ReplaceAllFunc(raw, func(match []byte) []byte {
				decoded, err := base64.RawURLEncoding.DecodeString(string(changeContentCursorPattern.FindSubmatch(match)[1]))
				if err != nil {
					t.Fatalf("%s returned an unreadable continuation: %v", tool, err)
				}
				return []byte(`"next_cursor":` + strconv.Quote(replacer.Replace(string(decoded))))
			})
		}
		current, mapped := openCursors(actual.Content), openCursors([]byte(replacer.Replace(string(want.Content))))
		if !bytes.Equal(current, mapped) {
			at := 0
			for at < len(current) && at < len(mapped) && current[at] == mapped[at] {
				at++
			}
			t.Fatalf("%s differs between current and independently imported historical records at byte %d: current=%q historical=%q", tool, at, current[max(0, at-120):min(len(current), at+120)], mapped[max(0, at-120):min(len(mapped), at+120)])
		}
	}

	response := performHubAPIRequest(t, f.service, http.MethodGet, f.path+"/versions/"+versions[0].ID+"/source", f.token, nil)
	requireNativeStatus(t, response, http.StatusOK)
	if !bytes.Equal(response.Body.Bytes(), bundle) {
		t.Fatal("retained source bytes changed")
	}
	f.service = reopenCoordinatorService(t, f.service, func(cfg *Config) { cfg.Hosted.OrganizationID = "org_startup" })
	response = performHubAPIRequest(t, f.service, http.MethodGet, f.path+"/versions/"+versions[0].ID+"/source", f.token, nil)
	requireNativeStatus(t, response, http.StatusOK)
	if !bytes.Equal(response.Body.Bytes(), bundle) {
		t.Fatal("source was not durable across restart")
	}
	ctx = f.service.ContentContext(t.Context())
	for _, org := range []tracker.OrganizationID{"org_alpha", "org_beta"} {
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: string(org), Slug: strings.ReplaceAll(string(org), "_", "-"), CreatedAt: now})
		}); err != nil {
			t.Fatal(err)
		}
	}
	alpha, err := prepareChangeContent(ctx, "org_alpha", []byte(output))
	if err != nil {
		t.Fatal(err)
	}
	beta, err := prepareChangeContent(ctx, "org_beta", []byte(output))
	if err != nil {
		t.Fatal(err)
	}
	if alpha.Key == beta.Key || alpha.SHA256 != beta.SHA256 {
		t.Fatal("org object namespaces are not isolated")
	}
	if _, err := hubcontent.ReadChangeContent(ctx, "org_beta", alpha); err == nil {
		t.Fatal("foreign organization read accepted")
	}
	for _, check := range []struct {
		org string
		ref attachment.ArchiveReference
	}{{"org_alpha", alpha}, {"org_beta", beta}} {
		data, err := hubcontent.ReadChangeContent(ctx, check.org, check.ref)
		if err != nil || string(data) != output {
			t.Fatalf("org content unavailable: %v", err)
		}
	}
	t.Run("unconfigured storage", func(t *testing.T) {
		f.service.config.Content, f.service.config.RunDetails = nil, nil
		t.Cleanup(func() { f.service.config.Content, f.service.config.RunDetails = objects.call, objects })
		for _, path := range []string{f.path, f.path + "/versions/" + versions[0].ID + "/source"} {
			response := performHubAPIRequest(t, f.service, http.MethodGet, path, f.token, nil)
			requireNativeStatus(t, response, http.StatusServiceUnavailable)
			var failure hubapi.APIErrorResponse
			decodeHubResponse(t, response, &failure)
			if failure.Code != "storage_unreachable" {
				t.Fatalf("converted content read without storage = %+v", failure)
			}
		}
	})
}

func TestChangeContentWithoutLegacyDatabase(t *testing.T) {
	t.Parallel()
	t.Run("immutable content without legacy database", func(t *testing.T) {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Errorf("immutable content requires legacy database: %v", recovered)
			}
		}()
		contentService := &Service{config: Config{RunDetails: &memoryRunDetails{}}}
		payload := []byte("retained source metadata")
		ref, err := contentService.RunDetailStore().StoreDetail(t.Context(), "org_first", payload)
		if err != nil {
			t.Fatal(err)
		}
		got, err := hubcontent.ReadChangeContent(contentService.ContentContext(t.Context()), "org_first", ref)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("immutable content = %q, %v", got, err)
		}
	})
	t.Run("typed payload key scope and preparation", func(t *testing.T) {
		repository, admin := projectRecordPostgresWithAdmin(t, 3)
		objects := &memoryRunDetails{}
		organizations := []tracker.OrganizationID{"org_first", "org_second"}
		runs := make(map[tracker.OrganizationID]tracker.NativeRunData)
		payloads := make(map[tracker.OrganizationID][]byte)
		references := make(map[tracker.OrganizationID]attachment.ArchiveReference)
		historyReferences := make(map[tracker.OrganizationID]attachment.ArchiveReference)
		unregistered := make(map[tracker.OrganizationID]attachment.ArchiveReference)
		for _, org := range organizations {
			run := tracker.NativeRunData{RunID: "run_" + string(org), AttemptID: "attempt_" + string(org), LeaseID: "lease_example", FencingToken: 1, Sequence: 1, Outcome: "succeeded", CompletionBody: string(org)}
			raw, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := objects.StoreDetail(t.Context(), string(org), raw)
			if err != nil {
				t.Fatal(err)
			}
			history, err := json.Marshal(tracker.CollaborationData{Run: &run})
			if err != nil {
				t.Fatal(err)
			}
			historyRef, err := objects.StoreDetail(t.Context(), string(org), history)
			if err != nil {
				t.Fatal(err)
			}
			missing, err := objects.StoreDetail(t.Context(), string(org), []byte("unregistered content"))
			if err != nil {
				t.Fatal(err)
			}
			runs[org], payloads[org], references[org], historyReferences[org], unregistered[org] = run, raw, ref, historyRef, missing
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: string(org), CreatedAt: time.Now()}); err != nil {
					return err
				}
				for _, ref := range []attachment.ArchiveReference{ref, historyRef} {
					if _, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: org, ID: hubapi.NewID("archive"), Reference: ref, CreatedAt: time.Now()}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		objects.beforeRead = func(ctx context.Context) error {
			var active bool
			if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND backend_type='client backend' AND xact_start IS NOT NULL)`).Scan(&active); err != nil {
				return err
			}
			if active {
				return errors.New("payload object read overlaps a database transaction")
			}
			return nil
		}
		for index, org := range organizations {
			t.Run(string(org), func(t *testing.T) {
				service := &Service{config: Config{TenantRepository: repository, Hosted: &hostedplans.HostedConfig{OrganizationID: string(org)}, RunDetails: objects}}
				newContext := func() (context.Context, *hubcontent.ChangeContent) {
					ctx := service.ContentContext(t.Context())
					owner := ctx.Value(hubcontent.ChangeContentKey{}).(*hubcontent.ChangeContent)
					return ctx, owner
				}
				ctx, owner := newContext()
				ref, raw := references[org], payloads[org]
				got, err := hubcontent.ReadStoredPayload(ctx, ref.Key)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("typed payload read=%q error=%v", got, err)
				}
				got[0] ^= 1
				contentWriting(ctx, true)
				got, err = hubcontent.ReadStoredPayload(ctx, ref.Key)
				contentWriting(ctx, false)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("cached write-phase read changed bytes: error=%v", err)
				}
				foreign := organizations[1-index]
				owner.Mu.Lock()
				owner.Organization = string(foreign)
				err = owner.RememberPayload(references[foreign], payloads[foreign])
				owner.Mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{references[foreign].Key, ref.Key + "/extra", strings.Replace(ref.Key, "/blobs/", "/other/", 1)} {
					if _, err := hubcontent.ReadStoredPayload(ctx, key); !errors.Is(err, artifact.ErrIntegrity) {
						t.Fatalf("invalid or foreign key accepted: %v", err)
					}
				}
				var run tracker.NativeRunData
				if err := hubrecords.DecodeRunDetail(ctx, nil, ref.Key, &run); err != nil || !reflect.DeepEqual(run, runs[org]) {
					t.Fatalf("typed run decode=%+v error=%v", run, err)
				}
				var history tracker.CollaborationData
				if err := decodeRunHistory(ctx, nil, historyReferences[org].Key, &history); err != nil || history.Run == nil || !reflect.DeepEqual(*history.Run, runs[org]) {
					t.Fatalf("typed history decode=%+v error=%v", history.Run, err)
				}
				if err := decodeRunHistory(ctx, nil, "event:obsolete", &history); err == nil {
					t.Fatal("obsolete SQLite event token was accepted")
				}
				fresh, _ := newContext()
				isolated := hubcontent.IsolateContentContext(fresh)
				got, err = hubcontent.ReadStoredPayload(isolated, ref.Key)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("isolated context lost typed reference capability: %v", err)
				}
				ctx, _ = newContext()
				if _, err := hubcontent.ReadStoredPayload(ctx, unregistered[org].Key); !errors.Is(err, corestore.ErrNotFound) || !errors.Is(err, artifact.ErrIntegrity) {
					t.Fatalf("unregistered payload classification: %v", err)
				}
				ctx, _ = newContext()
				objects.mu.Lock()
				delete(objects.data, ref.Key)
				objects.mu.Unlock()
				_, missingErr := hubcontent.ReadStoredPayload(ctx, ref.Key)
				objects.mu.Lock()
				objects.data[ref.Key] = bytes.Clone(raw)
				objects.mu.Unlock()
				if !errors.Is(missingErr, artifact.ErrMissing) || !errors.Is(missingErr, artifact.ErrStorage) {
					t.Fatalf("missing payload became success or lost classification: %v", missingErr)
				}
				ctx, _ = newContext()
				objects.mu.Lock()
				objects.data[ref.Key] = bytes.Clone(raw[:len(raw)-1])
				objects.mu.Unlock()
				_, corruptErr := hubcontent.ReadStoredPayload(ctx, ref.Key)
				objects.mu.Lock()
				objects.data[ref.Key] = bytes.Clone(raw)
				objects.mu.Unlock()
				if !errors.Is(corruptErr, artifact.ErrIntegrity) {
					t.Fatalf("truncated payload was accepted: %v", corruptErr)
				}
				ctx, owner = newContext()
				contentWriting(ctx, true)
				_, err = hubcontent.ReadStoredPayload(ctx, ref.Key)
				var hydration *hubcontent.ClaimHydration
				if !errors.As(err, &hydration) {
					t.Fatalf("uncached write-phase read bypassed preparation: %v", err)
				}
				contentWriting(ctx, false)
				if err := hydration.Run(ctx, nil); err != nil {
					t.Fatal(err)
				}
				got, err = hubcontent.ReadStoredPayload(ctx, ref.Key)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("prepared payload was not reused: error=%v", err)
				}
				owner.Mu.Lock()
				invalid := owner.References[ref.Key]
				invalid.UncompressedSize = 0
				owner.References[ref.Key] = invalid
				owner.Mu.Unlock()
				if _, err := hubcontent.ReadStoredPayload(ctx, ref.Key); !errors.Is(err, artifact.ErrIntegrity) {
					t.Fatalf("invalid cached reference was accepted: %v", err)
				}
				local := &Service{config: Config{TenantRepository: repository, RunDetails: objects}, localOrganization: string(org)}
				got, err = hubcontent.ReadStoredPayload(local.ContentContext(t.Context()), ref.Key)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("canonical local tenant payload read: %v", err)
				}
				transportContext, _ := newContext()
				encoded, compressed, err := attachment.PrepareArchive(string(org), 1, bytes.NewReader(raw))
				if err != nil || encoded != ref {
					t.Fatalf("conversation transport fixture reference differs: %v", err)
				}
				probing, calls := false, 0
				transport := conversationArchiveStore{Call: func(ctx context.Context, request entryauthority.ContentRequest) ([]byte, error) {
					calls++
					if request.Organization != string(org) || request.Reference != ref || request.Write {
						return nil, artifact.ErrIntegrity
					}
					if !probing {
						probing = true
						value, err := hubcontent.ReadStoredPayload(ctx, ref.Key)
						probing = false
						if err != nil || !bytes.Equal(value, raw) {
							return nil, errors.Join(artifact.ErrIntegrity, err)
						}
					}
					return bytes.Clone(compressed), nil
				}}
				got, err = transport.ReadContent(transportContext, string(org), ref)
				if err != nil || !bytes.Equal(got, raw) || calls == 0 {
					t.Fatalf("conversation context lost typed reference capability: %v", err)
				}
				beforeCalls := calls
				if _, err := transport.ReadContent(transportContext, string(foreign), references[foreign]); !errors.Is(err, artifact.ErrIntegrity) || calls != beforeCalls {
					t.Fatalf("conversation context retargeted a bound tenant: %v", err)
				}
				unscoped := &Service{config: Config{TenantRepository: repository, RunDetails: objects}}
				if _, err := hubcontent.ReadStoredPayload(unscoped.ContentContext(t.Context()), ref.Key); !errors.Is(err, hubcontent.ErrContentStorageUnconfigured) {
					t.Fatalf("key selected an unbound tenant: %v", err)
				}
			})
		}
	})

	t.Run("operator mutation retains typed payload capability", func(t *testing.T) {
		objects := &memoryRunDetails{}
		service := newPostgresNativeService(t, Config{RunDetails: objects})
		f := newChangeFixture(t, service)
		item := f.create(t, "Operator payload read")
		if err := service.stopGitHubWebhookMaintenance(); err != nil {
			t.Fatal(err)
		}
		raw := []byte("operator retained payload")
		ref, err := objects.StoreDetail(t.Context(), string(f.project.OrganizationID), raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: f.project.OrganizationID, ID: hubapi.NewID("archive"), Reference: ref, CreatedAt: service.config.Clock()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		probing, probes := false, 0
		objects.beforeRead = func(ctx context.Context) error {
			if probing {
				return nil
			}
			probing = true
			defer func() { probing = false }()
			got, err := hubcontent.ReadStoredPayload(ctx, ref.Key)
			if err != nil {
				return err
			}
			if !bytes.Equal(got, raw) {
				return artifact.ErrIntegrity
			}
			probes++
			return nil
		}
		defer func() { objects.beforeRead = nil }()
		ctx := changeOperatorContext(t, service, f.token, string(f.project.OrganizationID))
		credential, _, err := service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
		if err != nil {
			t.Fatal(err)
		}
		app := hubChangeApplication{service: service, scope: hubscope.NativeScope{Organization: f.project.OrganizationID, Credential: credential}}
		result, err := app.MutateChange(ctx, operatortool.CreateChange, operatortool.ChangeArguments{ProjectID: string(f.project.ID), ItemID: string(item.WorkItemID), RequestID: "typed-content-capability", Title: "Operator content"})
		if err != nil || result.ChangeID == "" || probes == 0 {
			t.Fatalf("operator mutation lost its typed content capability: change=%q probes=%d error=%v", result.ChangeID, probes, err)
		}
		var change tracker.ChangeRequest
		if err := json.Unmarshal(result.Receipt, &change); err != nil || change.ID != result.ChangeID || change.Title != "Operator content" {
			t.Fatalf("operator mutation receipt changed: %+v error=%v", change, err)
		}
	})

	t.Run("historical source and full review continuation", func(t *testing.T) {
		ctx := t.Context()
		f := newChangeFixture(t, nil)
		org := f.project.OrganizationID
		input := changeTestInput()
		bundle := changeTestSource(t, &input)
		response := performHubAPIRequest(t, f.service, http.MethodPost, f.path+"/versions", f.token, tracker.PublishChangeVersion{
			Mutation: tracker.Mutation{IdempotencyKey: "historical"}, ChangeVersionInput: input, SourceBundle: bundle,
		})
		requireNativeStatus(t, response, http.StatusOK)
		var historical tracker.ChangeVersion
		decodeHubResponse(t, response, &historical)
		current := f.publish(t, "current", historical.ID)
		if current.ID == historical.ID {
			t.Fatal("source fixture did not advance the current version")
		}
		response = performHubAPIRequest(t, f.service, http.MethodGet, f.path+"/versions/"+historical.ID+"/source", f.token, nil)
		requireNativeStatus(t, response, http.StatusOK)
		if !bytes.Equal(response.Body.Bytes(), bundle) {
			t.Fatal("retained historical source bytes changed")
		}

		review := tracker.ChangeReview{ID: hubapi.NewID("review"), VersionID: historical.ID, Decision: "commented",
			Actor: tracker.Actor{Kind: "human", PrincipalID: "reviewer"}, CreatedAt: f.service.config.Clock().UTC().Truncate(time.Microsecond),
			Validator: &gate.ValidatorResult{VersionID: historical.ID, Repository: historical.Repository, BaseSHA: historical.BaseSHA,
				HeadSHA: historical.HeadSHA, Verdict: "wait", NotVerified: []string{"Unresolved evidence question"},
				Commands: []gate.CommandResult{{Command: "make check-land", Output: strings.Repeat("full command output\n", 11000)[:200<<10],
					HeadSHA: historical.HeadSHA, TreeSHA: historical.BaseSHA, ExitCode: 1, DurationNS: 123}}},
		}
		raw, err := json.Marshal(review)
		if err != nil {
			t.Fatal(err)
		}
		content := eventstore.NewContent(f.service.RunDetailStore())
		row, err := content.PrepareEvidence(ctx, eventstore.Evidence{OrganizationID: org, ChangeID: f.change.ID, Kind: "review"}, raw)
		if err != nil {
			t.Fatal(err)
		}
		var record eventstore.Evidence
		if err := f.service.config.TenantRepository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			var err error
			record, err = w.AppendEvidence(ctx, row)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		path := f.base + "/work-items/" + string(f.issue.WorkItemID) + "?view=recovery&limit=1"
		var recovered []byte
		var cursor string
		for len(recovered) < len(raw) {
			request := path
			if cursor != "" {
				request += "&cursor=" + url.QueryEscape(cursor)
			}
			response := performHubAPIRequest(t, f.service, http.MethodGet, request, f.token, nil)
			requireNativeStatus(t, response, http.StatusOK)
			var recovery tracker.NativeRecovery
			decodeHubResponse(t, response, &recovery)
			page := recovery.Continuation
			if page == nil || page.Section != "reviews" || page.VersionID != historical.ID || page.RecordID != strconv.FormatInt(record.Sequence, 10) ||
				page.Offset != int64(len(recovered)) || page.TotalBytes != int64(len(raw)) || len(page.Data) == 0 || len(page.Data) > 64<<10 || page.NextCursor == "" {
				t.Fatalf("wrong retained review fragment at %d", len(recovered))
			}
			recovered = append(recovered, page.Data...)
			cursor = page.NextCursor
		}
		var result tracker.ChangeReview
		if err := json.Unmarshal(recovered, &result); err != nil {
			t.Fatal(err)
		}
		if result.ID != review.ID || result.VersionID != historical.ID || !reflect.DeepEqual(result.Validator, review.Validator) {
			t.Fatal("recovery lost full review output or exact version")
		}
	})
}

func TestPublishChangeVersionBindsUnattachedOutcomeAttachment(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	service := newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }})
	f := newChangeFixture(t, service)
	org := f.project.OrganizationID
	workerOne := f.worker(t, "outcome-attachment-worker-1")
	workerTwo := f.worker(t, "outcome-attachment-worker-2")

	createUnattached := func(id, name string) attachment.Metadata {
		t.Helper()
		var meta attachment.Metadata
		if err := service.config.TenantRepository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			uploader, err := w.CredentialByHash(t.Context(), apikey.HashToken(f.token))
			if err != nil {
				return err
			}
			meta = attachment.Metadata{
				ID: id, ProjectID: string(f.project.ID), Uploader: uploader.ID,
				Name: name, ContentType: "text/plain", Size: 128,
				SHA256: artifact.Digest([]byte(name)), CreatedAt: now,
			}
			return w.CreateAttachment(t.Context(), attachmentstore.Record{
				OrganizationID: org, Kind: "attachment", Retention: "expiring", Metadata: meta,
			})
		}); err != nil {
			t.Fatal(err)
		}
		return meta
	}

	attOne := createUnattached("att_a123456789abcdef0123456789abcdef", "evidence-one.txt")
	attTwo := createUnattached("att_b123456789abcdef0123456789abcdef", "evidence-two.txt")

	type publishStep struct {
		key        string
		outcome    string
		wantStatus int
	}
	publishWithOutcome := func(worker string, itemID tracker.NativeWorkItemID, changePath, session string, steps ...publishStep) {
		t.Helper()
		lease := claimNativeAttempt(t, f.nativeFixture, worker, "machine-"+session, session, itemID, hubTestPolicy().ID)
		defer func() {
			performHubAPIRequest(t, service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "cleanup"})
		}()
		start := nativeStartedEvent(lease)
		start.Data.Identity.Role, start.Data.MachineID = "code", lease.MachineID
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, f.base+"/work-items/"+string(itemID)+"/events", worker, start), http.StatusOK)
		input := changeTestInput()
		input.RunID, input.AttemptID = start.Data.RunID, start.Data.AttemptID
		bundle := changeTestSource(t, &input)
		diff := tracker.AttemptDiffRequest{
			Producer:   tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: start.Data.AttemptID, LeaseID: lease.ID, FencingToken: lease.FencingToken},
			Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 1},
			BaseSHA:    input.BaseSHA, HeadSHA: input.HeadSHA,
		}
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, f.base+"/attempts/"+start.Data.AttemptID+"/diff", worker, diff), http.StatusAccepted)
		for _, step := range steps {
			stepInput := input
			stepInput.Outcome = step.outcome
			resp := performHubAPIRequest(t, service, http.MethodPost, changePath+"/versions", worker, tracker.PublishChangeVersion{
				Mutation:           tracker.Mutation{IdempotencyKey: step.key, LeaseID: lease.ID, FencingToken: lease.FencingToken},
				ChangeVersionInput: stepInput, SourceBundle: bundle,
			})
			requireNativeStatus(t, resp, step.wantStatus)
		}
	}

	publishWithOutcome(workerOne, f.issue.WorkItemID, f.path, "sess-1", publishStep{
		key: "publish-item-1", outcome: "Evidence " + attOne.Markdown(string(org)), wantStatus: http.StatusOK,
	})

	var stored attachmentstore.Record
	if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		stored, err = r.Attachment(t.Context(), f.project.ID, attOne.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored.Metadata.WorkItemID != string(f.issue.WorkItemID) || stored.Retention != "work_item" {
		t.Fatalf("bound attachment = work_item_id:%q retention:%q, want %q / work_item", stored.Metadata.WorkItemID, stored.Retention, f.issue.WorkItemID)
	}

	secondIssue := f.create(t, "second-item")
	secondPath := f.base + "/work-items/" + string(secondIssue.WorkItemID) + "/changes"
	secondChangeResp := performHubAPIRequest(t, service, http.MethodPost, secondPath, f.token, tracker.CreateChange{
		Mutation: tracker.Mutation{IdempotencyKey: "second-change"},
		Title:    "Second change", Body: "Second change body",
	})
	requireNativeStatus(t, secondChangeResp, http.StatusOK)
	var secondChange tracker.ChangeRequest
	decodeHubResponse(t, secondChangeResp, &secondChange)
	secondPath = secondPath + "/" + secondChange.ID

	publishWithOutcome(workerTwo, secondIssue.WorkItemID, secondPath, "sess-2",
		publishStep{key: "publish-item-2-stolen", outcome: "Stolen " + attOne.Markdown(string(org)), wantStatus: http.StatusUnprocessableEntity},
		publishStep{key: "publish-item-2-own", outcome: "Own " + attTwo.Markdown(string(org)), wantStatus: http.StatusOK},
	)

	if err := service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		stored, err = r.Attachment(t.Context(), f.project.ID, attTwo.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored.Metadata.WorkItemID != string(secondIssue.WorkItemID) || stored.Retention != "work_item" {
		t.Fatalf("second bound attachment = work_item_id:%q retention:%q, want %q / work_item", stored.Metadata.WorkItemID, stored.Retention, secondIssue.WorkItemID)
	}
}
