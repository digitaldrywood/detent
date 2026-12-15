package reports

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

const (
	ExportContentType  = "text/html; charset=utf-8"
	ExportFilename     = "operations-report.html"
	ExportCSPHeader    = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	MaxExportHTMLBytes = 128 << 10
)

var ErrExportTooLarge = errors.New("operations report export exceeds maximum HTML size")

type ExportMetric struct {
	Label string
	Value string
}

type ExportSkipReason struct {
	Reason string
	Count  int
}

type ExportProject struct {
	ProjectID     string
	Metrics       []ExportMetric
	BlockedNights []operatortool.AnalyticsBlockedNight
	SkipReasons   []ExportSkipReason
	Partial       bool
	Unavailable   []string
}

type ExportDocument struct {
	OrganizationID string
	Subject        string
	Scope          string
	Window         operatortool.AnalyticsWindow
	GeneratedAt    time.Time
	SummaryMetrics []ExportMetric
	Projects       []ExportProject
	Partial        bool
	Unavailable    []string
}

type ExportResult struct {
	OrganizationID string                       `json:"organization_id"`
	Scope          string                       `json:"scope"`
	Window         operatortool.AnalyticsWindow `json:"window"`
	GeneratedAt    time.Time                    `json:"generated_at"`
	ContentType    string                       `json:"content_type"`
	Filename       string                       `json:"filename"`
	Partial        bool                         `json:"partial"`
	Unavailable    []string                     `json:"unavailable"`
	HTML           string                       `json:"html"`
}

type exportTemplateData struct {
	Title             string
	Subject           string
	ScopeLabel        string
	WindowFrom        string
	WindowTo          string
	GeneratedAt       string
	Partial           bool
	UnavailableText   string
	SummaryMetrics    []ExportMetric
	Projects          []exportTemplateProject
	TruncatedProjects int
}

type exportTemplateProject struct {
	ProjectID       string
	Metrics         []ExportMetric
	BlockedNights   []operatortool.AnalyticsBlockedNight
	SkipReasons     []ExportSkipReason
	Partial         bool
	UnavailableText string
}

var operationsExportTemplate = template.Must(template.New("operations_export").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
body{margin:0;font-family:system-ui,-apple-system,sans-serif;font-size:14px;line-height:1.5;color:#1f2937;background:#f9fafb}
main{display:flex;flex-direction:column;gap:20px;padding:20px;max-width:960px;margin:0 auto}
h1{font-size:20px;margin:0 0 4px}h2{font-size:15px;margin:0}h3{font-size:14px;margin:0}h4{font-size:13px;margin:12px 0 4px}
section{display:flex;flex-direction:column;gap:8px}
article{border:1px solid #e5e7eb;border-radius:6px;padding:12px;background:#fff}
dl{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px;padding:12px 0;margin:0}
@media(min-width:768px){dl{grid-template-columns:repeat(4,minmax(0,1fr))}}
dt{font-size:12px;color:#6b7280}dd{margin:0}
p{margin:0}.text-xs{font-size:12px}.text-sec{color:#6b7280}
</style>
</head>
<body>
<main>
<header>
<h1>Operations</h1>
<p class="text-xs text-sec">{{.Subject}} · {{.ScopeLabel}} · Window {{.WindowFrom}} to {{.WindowTo}} · Generated {{.GeneratedAt}} · Exported by Detent</p>
</header>
<section id="operations-stats" aria-labelledby="operations-stats-title">
<h2 id="operations-stats-title">Stats</h2>
<p class="text-xs text-sec">Blocked nights use UTC calendar dates. Missing measurements are shown as unavailable.</p>
{{- if or .Partial .UnavailableText (gt .TruncatedProjects 0)}}
<article id="operations-availability">
<h3>Report availability</h3>
{{- if .Partial}}
<p class="text-xs text-sec">Some sections in this report are partial.</p>
{{- end}}
{{- if .UnavailableText}}
<p class="text-xs text-sec">Unavailable sections: {{.UnavailableText}}</p>
{{- end}}
{{- if gt .TruncatedProjects 0}}
<p class="text-xs text-sec">Omitted {{.TruncatedProjects}} additional project(s) to stay within the standalone export size limit.</p>
{{- end}}
</article>
{{- end}}
{{- if .SummaryMetrics}}
<article data-operations-window="summary">
<h3>Summary</h3>
<dl>
{{- range .SummaryMetrics}}
<div><dt>{{.Label}}</dt><dd>{{.Value}}</dd></div>
{{- end}}
</dl>
</article>
{{- end}}
{{- if not .Projects}}
<p class="text-xs text-sec">No projects in this report window.</p>
{{- end}}
{{- range .Projects}}
<article data-operations-project="{{.ProjectID}}">
<h3>{{.ProjectID}}</h3>
<dl>
{{- range .Metrics}}
<div><dt>{{.Label}}</dt><dd>{{.Value}}</dd></div>
{{- end}}
</dl>
<h4>Distinct issues in Blocked per night (UTC)</h4>
{{- if not .BlockedNights}}
<p class="text-xs text-sec">No Blocked entries in this window.</p>
{{- end}}
{{- range .BlockedNights}}
<p>{{.Date}}: {{.Issues}}</p>
{{- end}}
{{- if .SkipReasons}}
<h4>Top skip reasons</h4>
{{- range .SkipReasons}}
<p class="text-xs text-sec">{{.Reason}}: {{.Count}}</p>
{{- end}}
{{- end}}
{{- if or .Partial .UnavailableText}}
<p class="text-xs text-sec">{{if .Partial}}Partial data{{if .UnavailableText}} · {{end}}{{end}}{{if .UnavailableText}}Unavailable: {{.UnavailableText}}{{end}}</p>
{{- end}}
</article>
{{- end}}
</section>
</main>
</body>
</html>
`))

func RenderOperationsExportHTML(doc ExportDocument) (string, bool, []string, error) {
	partial := doc.Partial
	unavailable := dedupeStrings(doc.Unavailable)
	for _, project := range doc.Projects {
		if project.Partial {
			partial = true
		}
	}

	projects := doc.Projects
	truncated := 0
	for {
		htmlText, err := renderExportDocument(doc, projects, partial, unavailable, truncated)
		if err != nil {
			return "", false, nil, err
		}
		if len(htmlText) <= MaxExportHTMLBytes {
			return htmlText, partial, unavailable, nil
		}
		if len(projects) == 0 {
			return "", false, nil, ErrExportTooLarge
		}
		nextLen := len(projects) / 2
		if nextLen == len(projects) {
			nextLen = len(projects) - 1
		}
		truncated = len(doc.Projects) - nextLen
		projects = doc.Projects[:nextLen]
		partial = true
		if !slices.Contains(unavailable, "truncated_projects") {
			unavailable = append(unavailable, "truncated_projects")
		}
	}
}

func renderExportDocument(doc ExportDocument, projects []ExportProject, partial bool, unavailable []string, truncated int) (string, error) {
	subject := strings.TrimSpace(doc.Subject)
	if subject == "" {
		subject = strings.TrimSpace(doc.OrganizationID)
	}
	if subject == "" {
		subject = "Detent"
	}
	scopeLabel := "Project scope"
	if doc.Scope == "organization" {
		scopeLabel = "Organization scope"
	}
	tplProjects := make([]exportTemplateProject, 0, len(projects))
	for _, p := range projects {
		tplProjects = append(tplProjects, exportTemplateProject{
			ProjectID:       p.ProjectID,
			Metrics:         p.Metrics,
			BlockedNights:   p.BlockedNights,
			SkipReasons:     p.SkipReasons,
			Partial:         p.Partial,
			UnavailableText: strings.Join(dedupeStrings(p.Unavailable), ", "),
		})
	}
	data := exportTemplateData{
		Title:             subject + " · Operations",
		Subject:           subject,
		ScopeLabel:        scopeLabel,
		WindowFrom:        doc.Window.From.UTC().Format(time.RFC3339),
		WindowTo:          doc.Window.To.UTC().Format(time.RFC3339),
		GeneratedAt:       doc.GeneratedAt.UTC().Format(time.RFC3339),
		Partial:           partial,
		UnavailableText:   strings.Join(unavailable, ", "),
		SummaryMetrics:    doc.SummaryMetrics,
		Projects:          tplProjects,
		TruncatedProjects: truncated,
	}
	var buf bytes.Buffer
	if err := operationsExportTemplate.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render operations export html: %w", err)
	}
	return buf.String(), nil
}

func ExportFromHostedReport(orgID string, projects []string, report HostedReportsReport, w operatortool.AnalyticsWindow, generatedAt time.Time) ExportDocument {
	subject := orgID
	if len(projects) == 1 {
		subject = projects[0]
	}
	projectLabel := strings.Join(projects, ", ")
	if projectLabel == "" {
		projectLabel = subject
	}
	firstTry := "Unavailable"
	if report.FirstTry != nil {
		firstTry = fmt.Sprintf("%.1f%%", *report.FirstTry)
	}
	leadP50 := "Unavailable"
	if report.Completion.Lead.Count > 0 {
		leadP50 = fmt.Sprintf("%.0fs", report.Completion.Lead.P50Seconds)
	}
	failedIssuesValue := strconv.Itoa(report.FailedIssues)
	if report.Analytics.Source == "postgres_typed_hourly_rollups" || slices.Contains(report.Unavailable, "attempt_outcomes_unavailable") {
		failedIssuesValue = "Unavailable"
	}
	tokensValue := strconv.FormatInt(report.Tokens, 10)
	costValue := fmt.Sprintf("$%.2f", report.Cost)
	if slices.Contains(report.Unavailable, "recorded_usage") || slices.Contains(report.Analytics.Unavailable, "recorded_usage") {
		tokensValue = "Unavailable"
		costValue = "Unavailable"
	}
	metrics := []ExportMetric{
		{Label: "Completed", Value: strconv.Itoa(report.Completion.Done)},
		{Label: "Cancelled", Value: strconv.Itoa(report.Cancelled)},
		{Label: "Failed issues", Value: failedIssuesValue},
		{Label: "First-try rate", Value: firstTry},
		{Label: "Cycle p50", Value: leadP50},
		{Label: "Tokens", Value: tokensValue},
		{Label: "Cost (USD)", Value: costValue},
	}
	skips := make([]ExportSkipReason, 0, len(report.Analytics.SkipReasons))
	for _, s := range report.Analytics.SkipReasons {
		skips = append(skips, ExportSkipReason{Reason: s.Reason, Count: s.Count})
	}
	unavailable := dedupeStrings(append(slices.Clone(report.Unavailable), report.Analytics.Unavailable...))
	partial := report.Completion.Partial || report.Analytics.Partial
	return ExportDocument{
		OrganizationID: orgID,
		Subject:        subject,
		Scope:          "project",
		Window:         w,
		GeneratedAt:    generatedAt.UTC(),
		Projects: []ExportProject{{
			ProjectID:     projectLabel,
			Metrics:       metrics,
			BlockedNights: slices.Clone(report.BlockedNights),
			SkipReasons:   skips,
			Partial:       partial,
			Unavailable:   unavailable,
		}},
		Partial:     partial,
		Unavailable: unavailable,
	}
}

func ExportFromAnalyticsProjects(orgID string, w operatortool.AnalyticsWindow, projects []reportdata.NativeAnalyticsProject, hasMore bool, generatedAt time.Time) ExportDocument {
	subject := orgID
	if len(projects) == 1 {
		subject = projects[0].ProjectID
	}
	doc := ExportDocument{
		OrganizationID: orgID,
		Subject:        subject,
		Scope:          "project",
		Window:         w,
		GeneratedAt:    generatedAt.UTC(),
		Projects:       make([]ExportProject, 0, len(projects)),
		Partial:        hasMore,
	}
	if hasMore {
		doc.Unavailable = append(doc.Unavailable, "additional_project_pages")
	}
	for _, p := range projects {
		var totalTokens int64
		var totalCost float64
		for _, b := range p.Digest {
			totalTokens += b.Tokens
			totalCost += b.Cost
		}
		leadP50 := "Unavailable"
		if p.LaneResidence.LeadTotal.Count > 0 {
			leadP50 = fmt.Sprintf("%.0fs", p.LaneResidence.LeadTotal.P50Seconds)
		}
		tokensPerShipped := "Unavailable"
		if p.CostPerOutcome.TokensPerShipped != nil {
			tokensPerShipped = fmt.Sprintf("%.0f", *p.CostPerOutcome.TokensPerShipped)
		}
		costPerShipped := "Unavailable"
		if p.CostPerOutcome.CostPerShipped != nil {
			costPerShipped = fmt.Sprintf("$%.2f", *p.CostPerOutcome.CostPerShipped)
		}
		tokensValue := strconv.FormatInt(totalTokens, 10)
		costValue := fmt.Sprintf("$%.2f", totalCost)
		if p.UsageRowsObserved == 0 || slices.Contains(p.Unavailable, "recorded_usage") {
			tokensValue = "Unavailable"
			costValue = "Unavailable"
		}
		metrics := []ExportMetric{
			{Label: "Shipped", Value: strconv.Itoa(p.CostPerOutcome.Shipped)},
			{Label: "Attempts observed", Value: strconv.Itoa(p.AttemptsObserved)},
			{Label: "Cycle p50", Value: leadP50},
			{Label: "Tokens", Value: tokensValue},
			{Label: "Tokens per shipped", Value: tokensPerShipped},
			{Label: "Cost (USD)", Value: costValue},
			{Label: "Cost per shipped", Value: costPerShipped},
		}
		skips := make([]ExportSkipReason, 0, len(p.SkipReasons))
		for _, s := range p.SkipReasons {
			skips = append(skips, ExportSkipReason{Reason: s.Reason, Count: s.Count})
		}
		partial := p.Partial || p.CostPerOutcome.Clipped || p.LaneResidence.Partial || p.Quality.Partial
		if partial {
			doc.Partial = true
		}
		doc.Projects = append(doc.Projects, ExportProject{
			ProjectID:     p.ProjectID,
			Metrics:       metrics,
			BlockedNights: slices.Clone(p.BlockedNights),
			SkipReasons:   skips,
			Partial:       partial,
			Unavailable:   dedupeStrings(p.Unavailable),
		})
	}
	return doc
}

func FormatIntPtr(v *int) string {
	if v == nil {
		return "Unavailable"
	}
	return strconv.Itoa(*v)
}

func FormatSecondsPtr(v *float64) string {
	if v == nil {
		return "Unavailable"
	}
	return fmt.Sprintf("%.0fs", *v)
}

func FormatPercentPtr(v *float64) string {
	if v == nil {
		return "Unavailable"
	}
	return fmt.Sprintf("%.1f%%", *v)
}

func FormatUSDPtr(v *float64) string {
	if v == nil {
		return "Unavailable"
	}
	return fmt.Sprintf("$%.2f", *v)
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || slices.Contains(out, trimmed) {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}
