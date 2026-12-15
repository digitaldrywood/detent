package requestmetrics

import (
	"context"
	"fmt"
	"math/bits"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/metricsstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Key struct {
	Minute int64
	Route  string
	Kind   string
	Caller string
	Status int
}

type Latency struct {
	HTTP      Usage     `json:"-"`
	Count     int64     `json:"count"`
	Sum       float64   `json:"sum_ms"`
	P50       float64   `json:"p50_ms"`
	P95       float64   `json:"p95_ms"`
	Max       float64   `json:"max_ms"`
	Histogram [64]int64 `json:"-"`
}

func (l *Latency) Observe(elapsed time.Duration) {
	us := elapsed.Microseconds()
	if elapsed%time.Microsecond > 0 {
		us++
	}
	us = max(int64(1), us)
	i := min(bits.Len64(uint64(us-1)), len(l.Histogram)-1)
	l.Histogram[i]++
	l.Count++
	ms := float64(elapsed) / float64(time.Millisecond)
	l.Sum += ms
	l.Max = max(l.Max, ms)
}

func (l *Latency) Merge(other Latency) {
	l.HTTP.Merge(other.HTTP)
	l.Count += other.Count
	l.Sum += other.Sum
	l.Max = max(l.Max, other.Max)
	for i, count := range other.Histogram {
		l.Histogram[i] += count
	}
}

type Top struct {
	Kind   string `json:"caller_kind,omitempty"`
	Caller string `json:"caller_id,omitempty"`
	Route  string `json:"route,omitempty"`
	Latency
}

type Report struct {
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Callers []Top     `json:"top_callers"`
	Routes  []Top     `json:"top_routes"`
}

type RunnerWindow struct {
	Minute       int64
	Count        int
	ReceiptCount int
	Budget       int
	Routes       map[string]int
	Projects     []string
	ExcessAt     time.Time
	ExcessCount  int
	ExcessBudget int
	ExcessRoutes []string
}

type runnerWindowScope struct {
	organization tracker.OrganizationID
	generation   int64
}

type RunnerWindows struct {
	mu              sync.Mutex
	byScope         map[runnerWindowScope]map[string]*RunnerWindow
	lastSweepMinute int64
}

func NewRunnerWindows() *RunnerWindows {
	return &RunnerWindows{byScope: make(map[runnerWindowScope]map[string]*RunnerWindow)}
}

func (r *RunnerWindows) sweepExpiredLocked(minute int64) {
	if r.lastSweepMinute == 0 {
		r.lastSweepMinute = minute
		return
	}
	if minute <= r.lastSweepMinute {
		return
	}
	r.lastSweepMinute = minute
	checked := 0
	for scope, runners := range r.byScope {
		for id, w := range runners {
			if minute > w.Minute+120 {
				delete(runners, id)
			}
		}
		if len(runners) == 0 {
			delete(r.byScope, scope)
		}
		checked++
		if checked >= 64 {
			return
		}
	}
}

func (r *RunnerWindows) Admit(org tracker.OrganizationID, generation int64, now time.Time, runner, route string, capacity int, projects []string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	minute := now.Unix() / 60 * 60
	r.sweepExpiredLocked(minute)
	scope := runnerWindowScope{organization: org, generation: generation}
	runners := r.byScope[scope]
	if runners == nil {
		runners = make(map[string]*RunnerWindow)
		r.byScope[scope] = runners
	}
	w := runners[runner]
	if w == nil {
		w = &RunnerWindow{}
		runners[runner] = w
	}
	if w.Minute != minute {
		w.Minute = minute
		w.Count = 0
		w.ReceiptCount = 0
		w.Routes = make(map[string]int)
	}
	w.Budget = 240 + 180*min(10000, max(0, capacity))
	w.Projects = slices.Clone(projects)
	w.Routes[route]++
	count, budget := &w.Count, w.Budget
	if strings.Contains(route, "/go-test-receipts") {
		count, budget = &w.ReceiptCount, 10*w.Budget
	}
	*count++
	if *count <= budget {
		return 0
	}
	w.ExcessAt = now
	w.ExcessCount = *count
	w.ExcessBudget = budget
	top := make([]string, 0, len(w.Routes))
	for route := range w.Routes {
		top = append(top, route)
	}
	slices.SortFunc(top, func(a, b string) int {
		if w.Routes[a] != w.Routes[b] {
			return w.Routes[b] - w.Routes[a]
		}
		return strings.Compare(a, b)
	})
	w.ExcessRoutes = slices.Clone(top[:min(5, len(top))])
	return int(minute + 60 - now.Unix())
}

func (r *RunnerWindows) Findings(org tracker.OrganizationID, generation int64, now time.Time) []healthsignals.Finding {
	r.mu.Lock()
	defer r.mu.Unlock()
	scope := runnerWindowScope{organization: org, generation: generation}
	runners := r.byScope[scope]
	findings := []healthsignals.Finding{}
	for id, w := range runners {
		if now.Sub(w.ExcessAt) <= 2*time.Minute {
			findings = append(findings, healthsignals.NewFinding("runner_request_budget", "instance", "runner", id, fmt.Sprintf("Runner exceeded its request budget (%d/%d per minute). Top routes: %s", w.ExcessCount, w.ExcessBudget, strings.Join(w.ExcessRoutes, ", ")), "The runner operator checks polling and read volume on the named routes.", w.Projects, healthsignals.Evidence{Counts: map[string]int{"requests": w.ExcessCount, "budget": w.ExcessBudget}, Signatures: w.ExcessRoutes}))
		}
		if now.Unix()/60*60 > w.Minute+120 {
			delete(runners, id)
		}
	}
	if len(runners) == 0 {
		delete(r.byScope, scope)
	}
	return findings
}

type Service struct {
	usage          *BillingOwner
	BillingPending *hostedRequestBillingBatch
	Repository     metricsstore.Repository
	Organization   tracker.OrganizationID
	generation     int64
	LargeBodies    LargeBodyAdmission
	mu             sync.Mutex
	flushMu        sync.Mutex
	pending        map[Key]Latency
	runnerWindows  *RunnerWindows
	routesOnce     sync.Once
	routes         map[string]bool
}

func (m *Service) Record(now time.Time, route, kind, caller string, status int, elapsed time.Duration) {
	if now.IsZero() {
		return
	}
	key := Key{now.Unix() / 60 * 60, route, kind, caller, status / 100}
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.pending[key]
	l.Observe(elapsed)
	m.pending[key] = l
}

func (m *Service) PendingCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, value := range m.pending {
		if value.Count > 0 || value.HTTP.Requests > 0 {
			count++
		}
	}
	return count
}

func (m *Service) Flush(ctx context.Context, now time.Time) error {
	_, err := m.FlushBudget(ctx, now, metricsstore.MergeLimit+5)
	return err
}

func (m *Service) FlushBudget(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	remaining := limit
	processed := 0
	flushedBilling, err := m.flushBillingCount(ctx, now)
	if err != nil {
		return processed, err
	}
	processed += flushedBilling
	remaining = max(0, remaining-flushedBilling)
	if remaining <= 0 {
		return processed, nil
	}
	m.mu.Lock()
	pending, owner := m.pending, m.usage
	if len(pending) > 0 {
		m.pending = make(map[Key]Latency)
	}
	m.mu.Unlock()
	if len(pending) == 0 && owner == nil {
		return processed, nil
	}
	latencies := make(map[Key]Latency, len(pending))
	for key, value := range pending {
		if value.Count > 0 {
			latencies[key] = value
		}
	}
	if len(latencies) > 0 {
		var flushedLatencies int
		flushedLatencies, err = m.writeBudget(ctx, now, latencies, remaining)
		if err == nil && m.Repository == nil {
			clear(latencies)
		}
		processed += flushedLatencies
		remaining = max(0, remaining-flushedLatencies)
	}
	usagePending := make(map[Key]Latency, len(pending))
	for key, value := range pending {
		if value.HTTP.Requests > 0 {
			usagePending[key] = Latency{HTTP: value.HTTP}
		}
	}
	if err == nil {
		if owner != nil {
			if remaining > 0 {
				var flushedUsage int
				flushedUsage, err = m.writeUsageBudget(ctx, owner, now, usagePending, remaining)
				processed += flushedUsage
			}
		} else {
			clear(usagePending)
		}
	}
	for key := range pending {
		remainingLatency := latencies[key]
		remainingLatency.HTTP = usagePending[key].HTTP
		pending[key] = remainingLatency
	}
	if len(pending) > 0 {
		m.mu.Lock()
		for key, value := range pending {
			if value.Count == 0 && value.HTTP.Requests == 0 {
				continue
			}
			current := m.pending[key]
			current.Merge(value)
			m.pending[key] = current
		}
		m.mu.Unlock()
	}
	return processed, err
}

func (m *Service) writeBudget(ctx context.Context, now time.Time, pending map[Key]Latency, limit int) (int, error) {
	if m.Repository == nil {
		return 0, nil
	}
	return m.writeRepositoryBudget(ctx, now, pending, limit)
}

func (m *Service) Report(ctx context.Context, now time.Time) (Report, error) {

	return m.repositoryReport(ctx, now)
}

func RunnerExempt(method, route string) bool {
	return method == "POST" && (route == hubauth.NativeBase+"/claims" || strings.Contains(route, "/leases/") || strings.HasSuffix(route, "/heartbeat") || route == "/api/v2/organizations/:organization/runners"+"/:runner/renew")
}

type RunnerBudgetContext struct{}

func (m *Service) Admit(now time.Time, runner, route string, capacity int, projects []string) int {
	return m.runnerWindows.Admit(m.Organization, m.generation, now, runner, route, capacity, projects)
}

func (m *Service) Findings(now time.Time) []healthsignals.Finding {
	return m.runnerWindows.Findings(m.Organization, m.generation, now)
}

func Caller(credential hubauth.Credential) (string, string) {
	if credential.Runner.RunnerID != "" {
		return "runner", credential.Runner.RunnerID
	}
	if credential.SessionHash != "" && credential.Hosted != nil {
		return "browser", credential.Hosted.Subject
	}
	if credential.HostedKeyScope != "" {
		return "mcp", credential.ID
	}
	if credential.ID != "" {
		return "ci", credential.ID
	}
	return "anonymous", ""
}

const unmatchedMetricRoute = "<unmatched>"

var metricMethods = map[string]bool{http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true, http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true, http.MethodConnect: true, http.MethodTrace: true}

func Route(routes map[string]bool, method, path string) string {
	if !metricMethods[method] {
		method = "OTHER"
	}
	if !routes[method+" "+path] {
		path = unmatchedMetricRoute
	}
	return method + " " + path
}

func (m *Service) KnownRoutes(e *echo.Echo) map[string]bool {
	m.routesOnce.Do(func() {
		m.routes = make(map[string]bool)
		for _, route := range e.Routes() {
			m.routes[route.Method+" "+route.Path] = true
		}
	})
	return m.routes
}
