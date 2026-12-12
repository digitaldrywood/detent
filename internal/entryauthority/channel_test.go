package entryauthority

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/rpc"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/cloudassert"
)

type iconChannelStore struct{ calls chan IconRequest }

func (s iconChannelStore) PutIcon(ctx context.Context, organization, id string, content []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.calls <- IconRequest{Organization: organization, ID: id, Content: append([]byte{}, content...)}
	return nil
}

func (s iconChannelStore) DeleteIcon(ctx context.Context, organization, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.calls <- IconRequest{Organization: organization, ID: id}
	return nil
}

func TestIconAuthorityChannel(t *testing.T) {
	for _, test := range []struct {
		name, organization string
		content            []byte
		valid              bool
		remove             bool
	}{
		{"first", "org_example", []byte("normalized PNG one"), true, false},
		{"second", "org_example", []byte("normalized PNG two"), true, false},
		{"foreign", "org_other", []byte("foreign PNG"), false, false},
		{"oversized", "org_example", make([]byte, 256*1024+1), false, false},
		{"delete first", "org_example", nil, true, true},
		{"delete with content", "org_example", []byte("unexpected content"), false, true},
		{"foreign delete", "org_other", nil, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := Binding{Issuer: "entry", Organization: "org_example", Generation: 2}
			store := iconChannelStore{calls: make(chan IconRequest, 1)}
			parent, err := Start(t.Context(), binding, time.Second, DefaultTenantRequestBudget, nil, Archives{Icons: store})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := parent.Close(); err != nil {
					t.Error(err)
				}
			})
			client := &Client{client: rpc.NewClient(channel{reader: parent.Files[0], writer: parent.Files[1], budget: time.Second}), budget: time.Second, organization: binding.Organization}
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Error(err)
				}
			})
			method := "PutIcon"
			if test.remove {
				method = "DeleteIcon"
			}
			if test.remove && test.valid {
				err = client.DeleteIcon(t.Context(), test.organization, "att_0123456789abcdef0123456789abcdef")
			} else {
				_, err = callAuthority[bool](t.Context(), client, method, IconRequest{Organization: test.organization, ID: "att_0123456789abcdef0123456789abcdef", Content: test.content, Deadline: time.Now().Add(time.Second)})
			}
			if (err == nil) != test.valid {
				t.Fatalf("%s = %v, valid=%v", method, err, test.valid)
			}
			select {
			case got := <-store.calls:
				if !test.valid || !bytes.Equal(got.Content, test.content) || got.Organization != test.organization {
					t.Fatalf("unexpected icon operation %+v", got)
				}
			default:
				if test.valid {
					t.Fatal("icon operation never reached the store")
				}
			}
		})
	}
}

func TestArchiveAuthorityChannel(t *testing.T) {
	for _, scenario := range []string{"read", "signed read", "foreign organization", "expired deadline", "oversized section"} {
		t.Run(scenario, func(t *testing.T) {
			binding := Binding{Issuer: "entry", Organization: "org_example", Generation: 2}
			ref, data, err := attachment.PrepareArchive(binding.Organization, 1, strings.NewReader(`{"schema_version":1}`))
			if err != nil {
				t.Fatal(err)
			}
			var reads atomic.Int32
			parent, err := Start(t.Context(), binding, time.Second, DefaultTenantRequestBudget, nil, Archives{Contents: &authorityContents{content: map[string][]byte{}}, Reader: func(_ context.Context, got attachment.ArchiveReference, presign bool) (ArchiveResponse, error) {
				reads.Add(1)
				if got != ref {
					t.Error("archive reference changed in transit")
				}
				response := ArchiveResponse{Data: data}
				if presign {
					response.Access = &attachment.ArchiveRead{ArchiveReference: ref, URL: "https://objects.example.test/section", ExpiresAt: time.Now().Add(attachment.ArchiveReadLifetime)}
				}
				return response, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := parent.Close(); err != nil {
					t.Error(err)
				}
			})
			client := &Client{client: rpc.NewClient(channel{reader: parent.Files[0], writer: parent.Files[1], budget: time.Second}), budget: time.Second, organization: binding.Organization}
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Error(err)
				}
			})
			request := ref
			ctx := t.Context()
			if scenario == "foreign organization" {
				request, _, err = attachment.PrepareArchive("org_other", 1, strings.NewReader(`{"schema_version":1}`))
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "oversized section" {
				request.UncompressedSize = attachment.MaxSectionBytes + 1
			}
			if scenario == "expired deadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			response, err := client.ReadArchive(ctx, request, scenario == "signed read")
			if scenario == "foreign organization" || scenario == "expired deadline" || scenario == "oversized section" {
				if err == nil || reads.Load() != 0 {
					t.Fatalf("rejected read reached storage: reads=%d error=%v", reads.Load(), err)
				}
				return
			}
			if err != nil || string(response.Data) != string(data) || reads.Load() != 1 || (response.Access != nil) != (scenario == "signed read") {
				t.Fatalf("archive RPC failed: reads=%d error=%v", reads.Load(), err)
			}
			content := []byte("conversation content")
			contentRef, err := client.PublishContent(ctx, binding.Organization, content)
			if err != nil {
				t.Fatal(err)
			}
			read, err := client.ReadContent(ctx, binding.Organization, contentRef)
			if err != nil || !bytes.Equal(read, content) {
				t.Fatalf("combined archive channel lost conversation content: %v", err)
			}
		})
	}
}

func TestCurrentAuthorityChannel(t *testing.T) {
	t.Parallel()
	binding := Binding{Issuer: "entry", Organization: "org_example", Generation: 2}
	for _, scenario := range []string{"detail round trip", "detail owner unavailable", "concurrent lookups", "wrong allocation", "expired deadline", "shutdown pending lookup", "stalled reader", "archive content", "content read and write", "foreign content"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			if scenario == "stalled reader" {
				serverRead, clientWrite, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = serverRead.Close() })
				clientRead, serverWrite, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = serverWrite.Close() })
				client := &Client{client: rpc.NewClient(channel{reader: clientRead, writer: clientWrite, budget: 2 * time.Second}), budget: 4 * time.Second}
				t.Cleanup(func() { _ = client.Close() })
				payload := strings.Repeat("x", 1<<20)
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				canceledResult := make(chan error, 1)
				go func() {
					_, err := callAuthority[cloudassert.Claims](ctx, client, "Resolve", payload)
					canceledResult <- err
				}()
				if err := serverRead.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				if _, err := serverRead.Read(make([]byte, 1)); err != nil {
					t.Fatalf("request never entered stalled pipe: %v", err)
				}
				deadlineResult := make(chan error, 1)
				go func() {
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
					defer cancel()
					_, err := callAuthority[cloudassert.Claims](ctx, client, "Resolve", payload)
					deadlineResult <- err
				}()
				cancel()
				for _, pending := range []struct {
					result <-chan error
					want   error
				}{
					{canceledResult, context.Canceled},
					{deadlineResult, context.DeadlineExceeded},
				} {
					select {
					case err := <-pending.result:
						if !errors.Is(err, pending.want) {
							t.Fatalf("blocked send returned %v, want %v", err, pending.want)
						}
					case <-time.After(time.Second):
						t.Fatal("blocked send escaped caller deadline")
					}
				}
				_, err = callAuthority[cloudassert.Claims](t.Context(), client, "Resolve", "after write failure")
				if err == nil || errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("write failure did not close channel: %v", err)
				}
				return
			}
			entered := make(chan struct{}, 1)
			details := &channelDetailStore{fail: scenario == "detail owner unavailable"}
			parent, err := Start(t.Context(), binding, time.Second, DefaultTenantRequestBudget, func(ctx context.Context, origin Origin) (cloudassert.Claims, error) {
				if scenario == "shutdown pending lookup" {
					entered <- struct{}{}
					<-ctx.Done()
					return cloudassert.Claims{}, ctx.Err()
				}
				if err := ctx.Err(); err != nil {
					return cloudassert.Claims{}, err
				}
				return cloudassert.Claims{Subject: origin.Subject, Audience: binding.Organization}, nil
			}, Archives{Details: details, Contents: &authorityContents{content: map[string][]byte{}}, Content: func(ctx context.Context, request ContentRequest) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if request.Write {
					return request.Data, nil
				}
				return []byte("stored object"), nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			var closeOnce sync.Once
			closeParent := func() {
				closeOnce.Do(func() {
					if err := parent.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			t.Cleanup(closeParent)
			client := &Client{client: rpc.NewClient(channel{reader: parent.Files[0], writer: parent.Files[1], budget: time.Second}), budget: time.Second, organization: binding.Organization}
			t.Cleanup(func() { _ = client.Close() })
			selected := binding
			if scenario == "wrong allocation" {
				selected.Organization = "org_other"
			}
			handshake, err := callAuthority[Handshake](t.Context(), client, "Handshake", selected)
			if scenario == "wrong allocation" {
				if err == nil {
					t.Fatal("foreign allocation handshake accepted")
				}
				return
			}
			if err != nil || handshake.Binding != binding {
				t.Fatalf("handshake: %+v %v", handshake, err)
			}

			if scenario == "archive content" {
				content := []byte(strings.Repeat("immutable conversation detail ", 100))
				ref, err := client.PublishContent(t.Context(), binding.Organization, content)
				if err != nil {
					t.Fatal(err)
				}
				read, err := client.ReadContent(t.Context(), binding.Organization, ref)
				if err != nil || !bytes.Equal(read, content) {
					t.Fatalf("archive round trip: %v", err)
				}
				if _, err := client.PublishContent(t.Context(), "org_other", content); err == nil {
					t.Fatal("foreign upload accepted")
				}
				if _, err := client.ReadContent(t.Context(), "org_other", ref); err == nil {
					t.Fatal("foreign read accepted")
				}
				foreign, _, err := attachment.PrepareArchive("org_other", 1, bytes.NewReader(content))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := client.ReadContent(t.Context(), binding.Organization, foreign); err == nil {
					t.Fatal("foreign reference accepted")
				}
				return
			}
			if scenario == "detail round trip" || scenario == "detail owner unavailable" {
				content := []byte("run checkpoint and validation output")
				ref, err := client.StoreDetail(t.Context(), binding.Organization, content)
				if scenario == "detail owner unavailable" {
					if err == nil || strings.Contains(err.Error(), "fixture-secret") {
						t.Fatalf("unsafe upload failure: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				read, err := client.ReadDetail(t.Context(), binding.Organization, ref)
				if err != nil || !bytes.Equal(read, content) {
					t.Fatalf("detail round trip: %v", err)
				}
				if _, err := callAuthority[[]byte](t.Context(), client, "ReadDetail", DetailRequest{Organization: "org_foreign", Reference: ref, Deadline: time.Now().Add(time.Second)}); err == nil {
					t.Fatal("parent accepted foreign organization detail")
				}
				if _, err := callAuthority[attachment.ArchiveReference](t.Context(), client, "StoreDetail", DetailRequest{Organization: "org_foreign", Data: content, Deadline: time.Now().Add(time.Second)}); err == nil {
					t.Fatal("parent accepted foreign upload")
				}
				return
			}
			origin := Origin{Issuer: binding.Issuer, Generation: binding.Generation, Subject: "original"}
			if scenario == "content read and write" || scenario == "foreign content" {
				ref, data, err := attachment.PrepareArchive(binding.Organization, 1, strings.NewReader("durable content"))
				if err != nil {
					t.Fatal(err)
				}
				request := ContentRequest{Organization: binding.Organization, Reference: ref, Write: true, Data: data}
				if scenario == "foreign content" {
					request.Organization = "org_other"
				}
				result, err := client.Content(t.Context(), request)
				if scenario == "foreign content" {
					if err == nil {
						t.Fatal("foreign content accepted")
					}
					return
				}
				if err != nil || string(result) != string(data) {
					t.Fatalf("content write: %v", err)
				}
				request.Write = false
				request.Data = nil
				result, err = client.Content(t.Context(), request)
				if err != nil || string(result) != "stored object" {
					t.Fatalf("content read: %v", err)
				}
				return
			}

			if scenario == "expired deadline" {
				claims, err := callAuthority[cloudassert.Claims](t.Context(), client, "Resolve", Request{Origin: origin, Deadline: time.Now().Add(-time.Second)})
				if err == nil || claims.Subject != "" {
					t.Fatalf("expired lookup returned authority: %+v %v", claims, err)
				}
				return
			}
			if scenario == "shutdown pending lookup" {
				result := make(chan error, 1)
				go func() { _, err := client.Resolve(t.Context(), origin); result <- err }()
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("lookup never entered current owner")
				}
				closeParent()
				if err := <-result; err == nil {
					t.Fatal("closed child channel returned authority")
				}
				return
			}
			var group sync.WaitGroup
			for _, subject := range []string{"first", "second", "third"} {
				group.Go(func() {
					request := origin
					request.Subject = subject
					claims, err := client.Resolve(t.Context(), request)
					if err != nil || claims.Subject != subject || claims.Audience != binding.Organization {
						t.Errorf("mixed concurrent authority: %+v %v", claims, err)
					}
				})
			}
			group.Wait()
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := client.Resolve(cancelled, origin); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled lookup: %v", err)
			}
			if claims, err := client.Resolve(t.Context(), origin); err != nil || claims.Subject != origin.Subject {
				t.Fatalf("one cancellation closed shared channel: %+v %v", claims, err)
			}
		})
	}
}

func TestResolveCallerDeadline(t *testing.T) {
	const transportBudget = 3 * time.Second
	const parentBudget = 30 * time.Second
	binding := Binding{Issuer: "entry", Organization: "org_example", Generation: 2}
	origin := Origin{Issuer: binding.Issuer, Generation: binding.Generation, Subject: "example"}
	for _, tc := range []struct {
		name                            string
		caller, work, deadline, elapsed time.Duration
		cancel                          bool
		wantErr                         error
	}{
		{name: "lookup outlasts transport budget", caller: parentBudget, work: 4 * time.Second, deadline: parentBudget, elapsed: 4 * time.Second},
		{name: "caller cancels running resolver", caller: parentBudget, work: 4 * time.Second, deadline: parentBudget, elapsed: time.Second, cancel: true, wantErr: context.Canceled},
		{name: "parent limits lookup", caller: time.Minute, work: time.Minute, deadline: parentBudget, elapsed: parentBudget, wantErr: context.DeadlineExceeded},
		{name: "shorter caller deadline", caller: 2 * time.Second, work: 4 * time.Second, deadline: 2 * time.Second, elapsed: 2 * time.Second, wantErr: context.DeadlineExceeded},
		{name: "fallback without caller deadline", work: 4 * time.Second, deadline: transportBudget, elapsed: transportBudget, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				ctx := t.Context()
				if tc.caller > 0 {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, tc.caller)
					defer stop()
				}
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				type observation struct {
					deadline, finished time.Time
					err                error
				}
				resolved := make(chan observation, 1)
				resolve := func(ctx context.Context, got Origin) (cloudassert.Claims, error) {
					if got != origin {
						t.Error("resolver received a different origin")
					}
					deadline, _ := ctx.Deadline()
					if tc.cancel {
						timer := time.AfterFunc(time.Second, cancel)
						defer timer.Stop()
					}
					timer := time.NewTimer(tc.work)
					defer timer.Stop()
					select {
					case <-ctx.Done():
					case <-timer.C:
					}
					err := ctx.Err()
					resolved <- observation{deadline: deadline, finished: time.Now(), err: err}
					return cloudassert.Claims{Subject: got.Subject}, err
				}
				server := rpc.NewServer()
				if err := server.RegisterName("Authority", newAuthorityServer(t.Context(), binding, transportBudget, DefaultTenantRequestBudget, resolve, nil)); err != nil {
					t.Fatal(err)
				}
				serverConn, clientConn := net.Pipe()
				serverDone := make(chan struct{})
				go func() {
					defer close(serverDone)
					serveAuthority(t.Context(), server, serverConn, parentBudget)
				}()
				client := &Client{client: rpc.NewClient(clientConn), budget: transportBudget, organization: binding.Organization}
				defer func() {
					if err := client.Close(); err != nil {
						t.Error(err)
					}
					<-serverDone
				}()

				claims, err := client.Resolve(ctx, origin)
				if !errors.Is(err, tc.wantErr) || (claims.Subject == origin.Subject) != (tc.wantErr == nil) {
					t.Errorf("Resolve returned subject %q and error %v, want error %v", claims.Subject, err, tc.wantErr)
				}
				if elapsed := time.Since(started); elapsed != tc.elapsed {
					t.Errorf("client returned at %v, want %v", elapsed, tc.elapsed)
				}
				synctest.Wait()
				select {
				case got := <-resolved:
					if !got.deadline.Equal(started.Add(tc.deadline)) || !got.finished.Equal(started.Add(tc.elapsed)) || !errors.Is(got.err, tc.wantErr) {
						t.Errorf("resolver deadline %v, finished at %v with %v, want %v, %v and %v", got.deadline.Sub(started), got.finished.Sub(started), got.err, tc.deadline, tc.elapsed, tc.wantErr)
					}
				default:
					t.Error("active resolver did not stop")
				}
			})
		})
	}
}

type authorityContents struct{ content map[string][]byte }

func (s *authorityContents) PublishContent(ctx context.Context, org string, content []byte) (attachment.ArchiveReference, error) {
	if err := ctx.Err(); err != nil {
		return attachment.ArchiveReference{}, err
	}
	ref, _, err := attachment.PrepareArchive(org, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	s.content[ref.Key] = bytes.Clone(content)
	return ref, nil
}
func (s *authorityContents) ReadContent(ctx context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return bytes.Clone(s.content[ref.Key]), nil
}

type channelDetailStore struct {
	data      []byte
	reference attachment.ArchiveReference
	fail      bool
}

func (s *channelDetailStore) StoreDetail(_ context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	if s.fail {
		return attachment.ArchiveReference{}, errors.New("fixture-secret upload failure")
	}
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return ref, err
	}
	s.data, s.reference = bytes.Clone(data), ref
	return ref, nil
}

func (s *channelDetailStore) ReadDetail(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil || ref != s.reference {
		return nil, attachment.ErrInvalid
	}
	return bytes.Clone(s.data), nil
}

func TestResolvePreservesErrorClass(t *testing.T) {
	for _, cause := range []error{cloudassert.ErrInvalid, context.DeadlineExceeded, context.Canceled, errors.New("database unavailable")} {
		t.Run(cause.Error(), func(t *testing.T) {
			binding := Binding{Issuer: "entry", Organization: "org_example", Generation: 1}
			parent, err := Start(t.Context(), binding, time.Second, DefaultTenantRequestBudget, func(context.Context, Origin) (cloudassert.Claims, error) { return cloudassert.Claims{}, cause })
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := parent.Close(); err != nil {
					t.Error(err)
				}
			}()
			client := &Client{client: rpc.NewClient(channel{reader: parent.Files[0], writer: parent.Files[1], budget: time.Second}), budget: time.Second}
			defer func() {
				if err := client.Close(); err != nil {
					t.Error(err)
				}
			}()
			claims, err := client.Resolve(t.Context(), Origin{Issuer: binding.Issuer, Generation: binding.Generation})
			if claims.Subject != "" || err == nil {
				t.Fatalf("unexpected authority: %+v %v", claims, err)
			}
			if errors.Is(cause, cloudassert.ErrInvalid) != errors.Is(err, cloudassert.ErrInvalid) {
				t.Fatalf("denial class lost: %v", err)
			}
			if cause.Error() == "database unavailable" && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("outage class lost: %v", err)
			}
			if (errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled)) && !errors.Is(err, cause) {
				t.Fatalf("context class lost: %v", err)
			}
		})
	}
}

type deadlineObservingStore struct {
	gotDeadline time.Time
}

func (s *deadlineObservingStore) StoreDetail(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	s.gotDeadline, _ = ctx.Deadline()
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	return ref, err
}

func (s *deadlineObservingStore) ReadDetail(context.Context, string, attachment.ArchiveReference) ([]byte, error) {
	return nil, errors.New("unused")
}

func (s *deadlineObservingStore) PublishContent(ctx context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	s.gotDeadline, _ = ctx.Deadline()
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	return ref, err
}

func (s *deadlineObservingStore) ReadContent(context.Context, string, attachment.ArchiveReference) ([]byte, error) {
	return nil, errors.New("unused")
}

func TestStorageWritesHonorRequestBudget(t *testing.T) {
	const shortBudget = 50 * time.Millisecond
	const longRequestBudget = 5 * time.Second
	for _, kind := range []string{"StoreDetail", "PublishContent"} {
		for _, tc := range []struct {
			name         string
			callerWindow time.Duration
			wantClamped  bool
		}{
			{name: "caller deadline within request budget", callerWindow: 2 * time.Second},
			{name: "caller deadline exceeds request budget", callerWindow: longRequestBudget + 5*time.Second, wantClamped: true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				binding := Binding{Issuer: "entry", Organization: "org_example", Generation: 1}
				store := &deadlineObservingStore{}
				parent, err := Start(t.Context(), binding, shortBudget, longRequestBudget, nil, Archives{Details: store, Contents: store})
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := parent.Close(); err != nil {
						t.Error(err)
					}
				}()
				client := &Client{organization: binding.Organization, client: rpc.NewClient(channel{reader: parent.Files[0], writer: parent.Files[1], budget: shortBudget}), budget: shortBudget}
				defer func() {
					if err := client.Close(); err != nil {
						t.Error(err)
					}
				}()
				started := time.Now()
				callerDeadline := started.Add(tc.callerWindow)
				ctx, cancel := context.WithDeadline(t.Context(), callerDeadline)
				defer cancel()
				if kind == "StoreDetail" {
					_, err = client.StoreDetail(ctx, binding.Organization, []byte("validator payload"))
				} else {
					_, err = client.PublishContent(ctx, binding.Organization, []byte("archive payload"))
				}
				if err != nil {
					t.Fatalf("%s: %v", kind, err)
				}
				if tc.wantClamped {
					if !store.gotDeadline.Before(callerDeadline) {
						t.Fatalf("%s did not clamp deadline exceeding requestBudget: got %v, caller %v", kind, store.gotDeadline, callerDeadline)
					}
					if store.gotDeadline.Before(started.Add(longRequestBudget - time.Second)) {
						t.Fatalf("%s clamped deadline too aggressively: got %v (started %v, requestBudget %v)", kind, store.gotDeadline, started, longRequestBudget)
					}
					return
				}
				if !store.gotDeadline.Equal(callerDeadline) {
					t.Fatalf("%s deadline = %v, want exact caller deadline %v", kind, store.gotDeadline, callerDeadline)
				}
			})
		}
	}
}
