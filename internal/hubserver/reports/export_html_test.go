package reports

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

type domNode struct {
	Tag      string
	Attrs    map[string]string
	Text     string
	Children []domNode
}

func parseStructuralDOM(t *testing.T, raw string) domNode {
	t.Helper()
	root, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse HTML: %v", err)
	}
	var convert func(*html.Node) (domNode, bool)
	convert = func(n *html.Node) (domNode, bool) {
		switch n.Type {
		case html.DocumentNode:
			out := domNode{Tag: "#document"}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if child, ok := convert(c); ok {
					out.Children = append(out.Children, child)
				}
			}
			return out, true
		case html.ElementNode:
			out := domNode{Tag: n.Data}
			if len(n.Attr) > 0 {
				out.Attrs = make(map[string]string, len(n.Attr))
				for _, a := range n.Attr {
					out.Attrs[a.Key] = a.Val
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if child, ok := convert(c); ok {
					out.Children = append(out.Children, child)
				}
			}
			return out, true
		case html.TextNode:
			text := strings.Join(strings.Fields(n.Data), " ")
			if text == "" {
				return domNode{}, false
			}
			return domNode{Tag: "#text", Text: text}, true
		default:
			return domNode{}, false
		}
	}
	tree, _ := convert(root)
	return tree
}

func assertNoExternalRequests(t *testing.T, raw string) {
	t.Helper()
	root, err := html.Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse HTML: %v", err)
	}
	forbiddenTags := map[string]bool{
		"script": true,
		"link":   true,
		"img":    true,
		"iframe": true,
		"object": true,
		"embed":  true,
		"source": true,
		"audio":  true,
		"video":  true,
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if forbiddenTags[n.Data] {
				t.Fatalf("unexpected forbidden tag <%s> in standalone HTML export", n.Data)
			}
			for _, a := range n.Attr {
				key := strings.ToLower(a.Key)
				val := strings.ToLower(strings.TrimSpace(a.Val))
				if key == "src" || key == "href" || key == "srcset" || strings.HasPrefix(key, "on") {
					t.Fatalf("unexpected attribute %s=%q on <%s>", a.Key, a.Val, n.Data)
				}
				if n.Data == "meta" && key == "http-equiv" && val == "refresh" {
					t.Fatalf("standalone HTML export must not include meta refresh")
				}
			}
			if n.Data == "style" && n.FirstChild != nil {
				css := strings.ToLower(n.FirstChild.Data)
				if strings.Contains(css, "url(") || strings.Contains(css, "@import") || strings.Contains(css, "http://") || strings.Contains(css, "https://") {
					t.Fatalf("inline style must not reference external resources: %s", css)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
}

func TestRenderOperationsExportHTMLGoldenFixture(t *testing.T) {
	t.Parallel()
	doc := ExportDocument{
		OrganizationID: "example-org",
		Subject:        "example-org",
		Scope:          "organization",
		Window: operatortool.AnalyticsWindow{
			From:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			To:     time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
			Bucket: 24 * time.Hour,
		},
		GeneratedAt: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
		SummaryMetrics: []ExportMetric{
			{Label: "Completed", Value: "7"},
			{Label: "Filed", Value: "9"},
			{Label: "Cycle p50", Value: "1800s"},
			{Label: "Completion cost", Value: "Unavailable"},
		},
		Projects: []ExportProject{{
			ProjectID: "example-org/example-project",
			Metrics: []ExportMetric{
				{Label: "Completed", Value: "7"},
				{Label: "Filed", Value: "9"},
			},
			BlockedNights: []operatortool.AnalyticsBlockedNight{
				{Date: "2026-12-01", Issues: 2},
				{Date: "2026-12-02", Issues: 3},
			},
			SkipReasons: []ExportSkipReason{
				{Reason: "waiting_dependency", Count: 4},
			},
			Partial:     true,
			Unavailable: []string{"receipt_efficiency_quantiles"},
		}},
		Unavailable: []string{"completion_cost"},
	}

	got, partial, unavailable, err := RenderOperationsExportHTML(doc)
	if err != nil {
		t.Fatalf("RenderOperationsExportHTML: %v", err)
	}
	if !partial {
		t.Fatalf("partial = false, want true because project is partial")
	}
	if !reflect.DeepEqual(unavailable, []string{"completion_cost"}) {
		t.Fatalf("unavailable = %v, want [completion_cost]", unavailable)
	}

	assertNoExternalRequests(t, got)

	goldenPath := filepath.Join("testdata", "operations_export.golden.html")
	goldenBytes, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	gotDOM := parseStructuralDOM(t, got)
	wantDOM := parseStructuralDOM(t, string(goldenBytes))
	if !reflect.DeepEqual(gotDOM, wantDOM) {
		t.Fatalf("rendered HTML structure differs from golden fixture %s\ngot:\n%s\nwant:\n%s", goldenPath, got, string(goldenBytes))
	}
}

func TestRenderOperationsExportHTMLXSSEscaping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload string
	}{
		{name: "script tag", payload: `<script>alert("xss")</script>`},
		{name: "attribute breakout", payload: `"><img src=x onerror=alert(1)>`},
		{name: "style breakout", payload: `</style><script>alert(2)</script>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := ExportDocument{
				OrganizationID: tc.payload,
				Subject:        tc.payload,
				Scope:          "project",
				Window: operatortool.AnalyticsWindow{
					From:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
					To:     time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
					Bucket: time.Hour,
				},
				GeneratedAt: time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC),
				Projects: []ExportProject{{
					ProjectID: tc.payload,
					Metrics:   []ExportMetric{{Label: tc.payload, Value: tc.payload}},
					BlockedNights: []operatortool.AnalyticsBlockedNight{
						{Date: tc.payload, Issues: 1},
					},
					SkipReasons: []ExportSkipReason{{Reason: tc.payload, Count: 2}},
					Unavailable: []string{tc.payload},
				}},
				Unavailable: []string{tc.payload},
			}
			got, _, _, err := RenderOperationsExportHTML(doc)
			if err != nil {
				t.Fatalf("RenderOperationsExportHTML: %v", err)
			}
			assertNoExternalRequests(t, got)
			if strings.Contains(got, "<script>") || strings.Contains(got, "<img ") {
				t.Fatalf("unescaped HTML payload leaked into output: %s", got)
			}
		})
	}
}

func TestRenderOperationsExportHTMLRespectsByteBudget(t *testing.T) {
	t.Parallel()
	projects := make([]ExportProject, 0, 1200)
	for i := range 1200 {
		projects = append(projects, ExportProject{
			ProjectID: fmt.Sprintf("example-org/project-%04d", i),
			Metrics: []ExportMetric{
				{Label: "Completed", Value: "10"},
				{Label: "Filed", Value: "12"},
				{Label: "Cancelled", Value: "1"},
				{Label: "Cycle p50", Value: "900s"},
			},
			BlockedNights: []operatortool.AnalyticsBlockedNight{
				{Date: "2026-12-01", Issues: 1},
				{Date: "2026-12-02", Issues: 2},
			},
		})
	}
	doc := ExportDocument{
		OrganizationID: "example-org",
		Subject:        "example-org",
		Scope:          "organization",
		Window: operatortool.AnalyticsWindow{
			From:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			To:     time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
			Bucket: 24 * time.Hour,
		},
		GeneratedAt: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
		Projects:    projects,
	}
	got, partial, unavailable, err := RenderOperationsExportHTML(doc)
	if err != nil {
		t.Fatalf("RenderOperationsExportHTML: %v", err)
	}
	if len(got) > MaxExportHTMLBytes {
		t.Fatalf("HTML size = %d bytes, exceeds MaxExportHTMLBytes %d", len(got), MaxExportHTMLBytes)
	}
	if !partial {
		t.Fatalf("partial = false, want true when projects are truncated")
	}
	if !strings.Contains(strings.Join(unavailable, ","), "truncated_projects") {
		t.Fatalf("unavailable = %v, want truncated_projects", unavailable)
	}
	assertNoExternalRequests(t, got)
}

func TestRenderOperationsExportHTMLRejectsOversizedNonProjectHeader(t *testing.T) {
	t.Parallel()
	doc := ExportDocument{
		OrganizationID: "example-org",
		Subject:        strings.Repeat("x", MaxExportHTMLBytes),
		Scope:          "organization",
		Window: operatortool.AnalyticsWindow{
			From:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			To:     time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
			Bucket: 24 * time.Hour,
		},
		GeneratedAt: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
	}
	if _, _, _, err := RenderOperationsExportHTML(doc); !errors.Is(err, ErrExportTooLarge) {
		t.Fatalf("err = %v, want ErrExportTooLarge", err)
	}
}

func TestExportUsageUnavailableRendersUnavailable(t *testing.T) {
	t.Parallel()
	w := operatortool.AnalyticsWindow{
		From:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		To:     time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		Bucket: time.Hour,
	}
	now := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)

	hostedDoc := ExportFromHostedReport("example-org", []string{"example-project"}, HostedReportsReport{
		Unavailable: []string{"recorded_usage"},
	}, w, now)
	if hostedDoc.Projects[0].Metrics[5].Value != "Unavailable" || hostedDoc.Projects[0].Metrics[6].Value != "Unavailable" {
		t.Fatalf("hosted usage metrics = %+v, want Unavailable for Tokens and Cost", hostedDoc.Projects[0].Metrics)
	}

	analyticsDoc := ExportFromAnalyticsProjects("example-org", w, []reportdata.NativeAnalyticsProject{{
		ProjectID:         "example-project",
		UsageRowsObserved: 0,
	}}, false, now)
	if analyticsDoc.Projects[0].Metrics[3].Value != "Unavailable" || analyticsDoc.Projects[0].Metrics[5].Value != "Unavailable" {
		t.Fatalf("analytics usage metrics = %+v, want Unavailable for Tokens and Cost", analyticsDoc.Projects[0].Metrics)
	}
}
