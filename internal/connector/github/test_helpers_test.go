package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type graphqlTestServer struct {
	*httptest.Server
	t                  *testing.T
	mu                 sync.Mutex
	unsupportedNative  bool
	candidateHydration bool
	responses          []graphqlTestResponse
	seen               []map[string]any
	requestSeen        chan struct{}
}

type graphqlTestResponse struct {
	status  int
	method  string
	path    string
	accept  string
	headers map[string]string
	body    string
	release <-chan struct{}
}

func newGraphQLTestServer(t *testing.T, responses []graphqlTestResponse) *graphqlTestServer {
	t.Helper()

	server := &graphqlTestServer{
		t:           t,
		responses:   responses,
		requestSeen: make(chan struct{}, len(responses)+1),
	}
	server.unsupportedNative = true
	for _, response := range responses {
		if strings.Contains(response.path, "/dependencies/blocked_by") {
			server.unsupportedNative = false
		}
	}
	server.Server = httptest.NewServer(http.HandlerFunc(server.serveHTTP))
	t.Cleanup(server.Close)
	return server
}

func newGitHubTestConnector(t *testing.T, server *graphqlTestServer, cfg Config) *Connector {
	t.Helper()

	cfg.Endpoint = server.URL
	cfg.APIKey = "token"
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = server.Client()
	}
	cfg.GHToken = func(context.Context, string) (string, error) {
		t.Fatal("gh token fallback should not run")
		return "", nil
	}
	c, err := NewConnector(cfg)
	if err != nil {
		t.Fatalf("NewConnector() error = %v", err)
	}
	c.client.restBackoffs = newRESTBackoffRegistry()
	return c
}

func (s *graphqlTestServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	payload := map[string]any{
		"method": r.Method,
		"path":   r.URL.RequestURI(),
	}
	if ifNoneMatch := r.Header.Get("If-None-Match"); ifNoneMatch != "" {
		payload["if_none_match"] = ifNoneMatch
	}
	if r.Method == http.MethodPost && r.URL.Path == "/" {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			s.t.Fatalf("Decode() error = %v", err)
		}
		payload["method"] = r.Method
		payload["path"] = r.URL.RequestURI()
	} else {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			s.t.Fatalf("ReadAll() error = %v", err)
		}
		if len(raw) > 0 {
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				s.t.Fatalf("Unmarshal() error = %v", err)
			}
			payload["body"] = body
		}
	}

	s.mu.Lock()
	if query, _ := payload["query"].(string); strings.Contains(query, "DetentGitHubCandidateHydration") && !s.candidateHydration {
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errors":[{"message":"candidate hydration unsupported by legacy fixture"}]}`))
		return
	}
	if s.unsupportedNative && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/dependencies/blocked_by") {
		payload["implicit_native_probe"] = true
		s.seen = append(s.seen, payload)
		s.mu.Unlock()
		http.Error(w, `{"message":"native dependencies unsupported by fixture"}`, http.StatusNotFound)
		return
	}
	s.seen = append(s.seen, payload)
	select {
	case s.requestSeen <- struct{}{}:
	default:
	}
	if len(s.responses) == 0 {
		s.mu.Unlock()
		s.t.Fatalf("unexpected GraphQL request: %v", payload)
	}
	response := s.responses[0]
	s.responses = s.responses[1:]
	s.mu.Unlock()
	if response.method != "" && response.method != r.Method {
		s.t.Fatalf("method = %s, want %s", r.Method, response.method)
	}
	if response.path != "" && response.path != r.URL.RequestURI() {
		s.t.Fatalf("path = %s, want %s", r.URL.RequestURI(), response.path)
	}
	if response.accept != "" && response.accept != r.Header.Get("Accept") {
		s.t.Fatalf("accept = %s, want %s", r.Header.Get("Accept"), response.accept)
	}

	if response.release != nil {
		<-response.release
	}

	status := response.status
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	for key, value := range response.headers {
		w.Header().Set(key, value)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(response.body))
}

func (s *graphqlTestServer) requests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]map[string]any, 0, len(s.seen))
	for _, request := range s.seen {
		if request["implicit_native_probe"] != true {
			out = append(out, request)
		}
	}
	return out
}
