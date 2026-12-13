package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestNewServerConfiguresHTTPTimeouts(t *testing.T) {
	t.Parallel()

	server, err := NewServer(Config{Mode: ModeOnboarding}, Dependencies{})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	httpServer := server.echo.Server
	if httpServer.ReadHeaderTimeout <= 0 {
		t.Fatalf("ReadHeaderTimeout = %v, want positive duration", httpServer.ReadHeaderTimeout)
	}
	if httpServer.IdleTimeout <= 0 {
		t.Fatalf("IdleTimeout = %v, want positive duration", httpServer.IdleTimeout)
	}
}

func TestServerRegistersOnlyPublicOpenAPIRoute(t *testing.T) {
	t.Parallel()

	server, err := NewServer(Config{Mode: ModeOnboarding}, Dependencies{})
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	var apiRoutes []string
	for _, route := range server.echo.Routes() {
		if strings.HasPrefix(route.Path, "/api/v1/") {
			apiRoutes = append(apiRoutes, route.Method+" "+route.Path)
		}
	}
	if !slices.Equal(apiRoutes, []string{http.MethodGet + " " + openAPIPath}) {
		t.Fatalf("API routes = %v, want only public OpenAPI route", apiRoutes)
	}
}
