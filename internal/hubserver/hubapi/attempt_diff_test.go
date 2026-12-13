package hubapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAttemptDiffBodyAllowanceCoversEscaping(t *testing.T) {
	t.Parallel()
	const sample = 1 << 10
	for _, test := range []struct {
		name string
		char string
	}{
		{name: "less than", char: "<"},
		{name: "greater than", char: ">"},
		{name: "ampersand", char: "&"},
		{name: "escape", char: "\x1b"},
		{name: "quote", char: "\""},
		{name: "newline", char: "\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			encoded, err := json.Marshal(strings.Repeat(test.char, sample))
			if err != nil {
				t.Fatal(err)
			}
			if perByte := (len(encoded) - 2) / sample; perByte > 6 {
				t.Fatalf("%q encodes to %d bytes per byte, above the allowance factor", test.char, perByte)
			}
		})
	}
	if want := int64(6*tracker.MaxDiffBytes + (1 << 20)); hubapi.MaxAttemptDiffRequestBytes != want {
		t.Fatalf("allowance = %d, want %d", hubapi.MaxAttemptDiffRequestBytes, want)
	}
}

func TestLargeBodyRequest(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		method        string
		path          string
		contentLength int64
		want          bool
	}{
		{"publish version small length", http.MethodPost, "/api/v2/organizations/org_1/projects/prj_1/work-items/wi_1/changes/chg_1/versions", 128, true},
		{"publish version unknown length", http.MethodPost, hubapi.NativeBase + "/work-items/:item/changes/:change/versions", -1, true},
		{"landing small length", http.MethodPost, "/api/v2/organizations/org_1/projects/prj_1/work-items/wi_1/changes/chg_1/versions/ver_1/landing", 128, true},
		{"events small length", http.MethodPost, "/api/v2/organizations/org_1/projects/prj_1/work-items/wi_1/events", 512, false},
		{"events large length", http.MethodPost, "/api/v2/organizations/org_1/projects/prj_1/work-items/wi_1/events", cloudassert.MaxBodyBytes + 1, true},
		{"events unknown length", http.MethodPost, "/api/v2/organizations/org_1/projects/prj_1/work-items/wi_1/events", -1, true},
		{"conversation actions small length", http.MethodPost, hubapi.NativeBase + "/conversations/:conversation/actions", 512, false},
		{"conversation actions large length", http.MethodPost, hubapi.NativeBase + "/conversations/:conversation/actions", cloudassert.MaxBodyBytes + 1, true},
		{"get request", http.MethodGet, "/api/v2/organizations/org_1/projects/prj_1/work-items/wi_1/changes/chg_1/versions", -1, false},
		{"ordinary post", http.MethodPost, "/api/v2/organizations/org_1/projects/prj_1/work-items", -1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := hubapi.LargeBodyRequest(test.method, test.path, test.contentLength); got != test.want {
				t.Fatalf("LargeBodyRequest(%q, %q, %d) = %v, want %v", test.method, test.path, test.contentLength, got, test.want)
			}
		})
	}
}

func TestDecodeAPIJSONPreservesConversationActionsAllowance(t *testing.T) {
	t.Parallel()
	type payload struct {
		Body string `json:"body"`
	}
	raw, err := json.Marshal(payload{Body: strings.Repeat("x", cloudassert.MaxBodyBytes+64*1024)})
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(raw)) <= cloudassert.MaxBodyBytes || int64(len(raw)) >= 4*hubapi.CoordinatorWorkflowArgumentBytes {
		t.Fatalf("unexpected test payload size %d", len(raw))
	}
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/organizations/org_1/projects/prj_1/conversations/conv_1/actions", bytes.NewReader(raw))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath(hubapi.NativeBase + "/conversations/:conversation/actions")

	var decoded payload
	if err := hubapi.DecodeAPIJSON(c, &decoded); err != nil {
		t.Fatalf("DecodeAPIJSON rejected conversation action body between 2 MiB and 4*CoordinatorWorkflowArgumentBytes: %v", err)
	}
	if len(decoded.Body) != cloudassert.MaxBodyBytes+64*1024 {
		t.Fatalf("decoded body length = %d, want %d", len(decoded.Body), cloudassert.MaxBodyBytes+64*1024)
	}
}
