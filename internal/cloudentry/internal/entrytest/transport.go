package entrytest

import (
	"net"
	"net/http"
	"net/http/httptest"
)

type HandlerTransport struct {
	Handler http.Handler
}

func (h HandlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if h.Handler == nil {
		return nil, net.ErrClosed
	}
	recorder := httptest.NewRecorder()
	server := httptest.NewRequestWithContext(request.Context(), request.Method, request.URL.RequestURI(), request.Body)
	server.Header = request.Header.Clone()
	h.Handler.ServeHTTP(recorder, server)
	return recorder.Result(), nil
}
