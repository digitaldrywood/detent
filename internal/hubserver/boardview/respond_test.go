package boardview

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestRespondCompressesWhenTheClientAcceptsGzip(t *testing.T) {
	t.Parallel()
	large := map[string]string{"title": strings.Repeat("example card ", 200)}
	small := map[string]string{"title": "example"}
	for _, test := range []struct {
		name   string
		accept string
		value  any
		gzip   bool
		status int
	}{
		{"browser encodings", "gzip, deflate, br, zstd", large, true, 0},
		{"gzip with quality", "br;q=1.0, gzip;q=0.5", large, true, 0},
		{"gzip refused", "gzip;q=0, br", large, false, 0},
		{"no encoding", "", large, false, 0},
		{"other encoding only", "br", large, false, 0},
		{"small body", "gzip", small, true, 0},
		{"identity refused", "gzip, identity;q=0", small, true, 0},
		{"wildcard", "*;q=1, identity;q=0", large, true, 0},
		{"wildcard with gzip refused", "*, gzip;q=0", large, false, 0},
		{"every coding refused", "gzip;q=0, identity;q=0", large, false, http.StatusNotAcceptable},
		{"identity refused without gzip", "identity;q=0", large, false, http.StatusNotAcceptable},
		{"wildcard refused", "*;q=0", large, false, http.StatusNotAcceptable},
		{"wildcard refused with gzip named", "*;q=0, gzip", large, true, 0},
		{"wildcard refused with identity named", "*;q=0, identity", large, false, 0},
		{"malformed gzip quality ignored", "gzip;q=invalid", large, false, 0},
		{"malformed quality does not override prior gzip", "gzip;q=0.8, gzip;q=nope", large, true, 0},
		{"later gzip overrides earlier refusal", "gzip;q=0, gzip;q=0.5", large, true, 0},
		{"later refusal overrides earlier gzip", "gzip;q=0.5, gzip;q=0", large, false, 0},
		{"case-insensitive coding and q parameter", "GZIP;Q=0.5", large, true, 0},
		{"refusals in separate headers", "gzip;q=0|identity;q=0", large, false, http.StatusNotAcceptable},
		{"gzip in a second header", "br|gzip", large, true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			request := httptest.NewRequest(http.MethodGet, "/work-board", nil)
			for _, value := range strings.Split(test.accept, "|") {
				if value != "" {
					request.Header.Add("Accept-Encoding", value)
				}
			}
			recorder := httptest.NewRecorder()
			if err := Respond(recorder, request, http.StatusOK, test.value); err != nil {
				t.Fatal(err)
			}
			if test.status != 0 {
				if recorder.Code != test.status || recorder.Body.Len() != 0 || recorder.Header().Get("Vary") != "Accept-Encoding" {
					t.Fatalf("status %d with %d body bytes headers %v, want %d and no body with Vary: Accept-Encoding", recorder.Code, recorder.Body.Len(), recorder.Header(), test.status)
				}
				return
			}
			if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "application/json" || recorder.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("status %d headers %v", recorder.Code, recorder.Header())
			}
			if got := recorder.Header().Get("Content-Length"); got != strconv.Itoa(recorder.Body.Len()) {
				t.Fatalf("Content-Length = %s, body has %d bytes", got, recorder.Body.Len())
			}
			body := recorder.Body.Bytes()
			if compressed := recorder.Header().Get("Content-Encoding") == "gzip"; compressed != test.gzip {
				t.Fatalf("Content-Encoding = %q, want gzip %v", recorder.Header().Get("Content-Encoding"), test.gzip)
			}
			if test.gzip {
				reader, err := gzip.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				if body, err = io.ReadAll(reader); err != nil {
					t.Fatal(err)
				}
			}
			want, err := json.Marshal(test.value)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(bytes.TrimSuffix(body, []byte("\n")), want) {
				t.Fatalf("decoded body differs from the JSON encoding of the value")
			}
		})
	}
}

func TestAcceptedCodingsAllocsConstant(t *testing.T) {
	buildHeader := func(n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString("Bogus-")
			b.WriteString(strconv.Itoa(i))
			b.WriteString(", ")
		}
		b.WriteString("gzip")
		return b.String()
	}

	smallHeader := buildHeader(10)
	largeHeader := buildHeader(10_000)

	var smallGzip, smallIdentity bool
	smallAllocs := testing.AllocsPerRun(20, func() {
		smallGzip, smallIdentity = acceptedCodings(smallHeader)
	})
	var largeGzip, largeIdentity bool
	largeAllocs := testing.AllocsPerRun(20, func() {
		largeGzip, largeIdentity = acceptedCodings(largeHeader)
	})

	if !smallGzip || !smallIdentity {
		t.Fatalf("small header: got gzip=%v identity=%v, want true, true", smallGzip, smallIdentity)
	}
	if !largeGzip || !largeIdentity {
		t.Fatalf("large header: got gzip=%v identity=%v, want true, true", largeGzip, largeIdentity)
	}
	if largeAllocs != smallAllocs {
		t.Fatalf("allocs grew with token count: 10 tokens = %.1f allocs, 10000 tokens = %.1f allocs", smallAllocs, largeAllocs)
	}
}

type countingMarshaler struct {
	calls int
}

func (m *countingMarshaler) MarshalJSON() ([]byte, error) {
	m.calls++
	return []byte(`{"ok":true}`), nil
}

func TestRespondSkipsEncodingWhenUnacceptable(t *testing.T) {
	t.Parallel()
	for _, accept := range []string{"identity;q=0", "*;q=0", "gzip;q=0, identity;q=0"} {
		t.Run(accept, func(t *testing.T) {
			t.Parallel()
			request := httptest.NewRequest(http.MethodGet, "/work-board", nil)
			request.Header.Set("Accept-Encoding", accept)
			recorder := httptest.NewRecorder()
			value := &countingMarshaler{}
			if err := Respond(recorder, request, http.StatusOK, value); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusNotAcceptable || recorder.Body.Len() != 0 || recorder.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("status=%d body=%d headers=%v", recorder.Code, recorder.Body.Len(), recorder.Header())
			}
			if value.calls != 0 {
				t.Fatalf("MarshalJSON calls = %d, want 0", value.calls)
			}
		})
	}
}
