package reports

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/usagereport"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestReportsCompletionPopulation(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	at := func(hour int) time.Time { return base.Add(time.Duration(hour) * time.Hour) }
	states := map[string]tracker.NativeState{"Done": {Terminal: true}, "Todo": {Dispatchable: true}}
	events := []AnalyticsResidenceEvent{}
	for _, step := range []struct {
		hour     int
		from, to string
	}{{10, "Backlog", "Todo"}, {15, "Todo", "In Progress"}, {18, "In Progress", "Blocked"}, {22, "Blocked", "Merging"}, {25, "Merging", "Done"}} {
		events = append(events, AnalyticsResidenceEvent{At: at(step.hour), Kind: "workflow.transitioned", Data: tracker.CollaborationData{FromState: step.from, ToState: step.to}})
	}
	last := events[len(events)-1]
	events[len(events)-1] = AnalyticsResidenceEvent{At: at(23), Kind: "scheduler.decision"}
	events = append(events, last)
	timeline := BuildAnalyticsResidenceTimeline(AnalyticsResidenceIssue{Id: "done", Created: base, Initial: "Backlog", Events: events}, states, at(48))
	timings := residencePipelineTimings(timeline, []NativeAnalyticsAttempt{{WorkItemID: "done", Landing: &tracker.NativeLandingReceipt{Landed: true, ObservedAt: at(24)}}})
	if len(timings) != 2 || !timings[0].Valid() || timings[0].Stage != "merging_queue" || timings[0].StartedAt != at(22) || timings[0].FinishedAt != at(23) || timings[1].Stage != "merging_to_landed" || timings[1].FinishedAt != at(24) {
		t.Fatalf("workflow timestamps not derivable: %+v", timings)
	}
	reclosed := append(append([]AnalyticsResidenceEvent{}, events...),
		AnalyticsResidenceEvent{At: at(30), Kind: "workflow.transitioned", Data: tracker.CollaborationData{FromState: "Done", ToState: "Rework"}},
		AnalyticsResidenceEvent{At: at(34), Kind: "workflow.transitioned", Data: tracker.CollaborationData{FromState: "Rework", ToState: "Done"}})
	for _, tt := range []struct {
		name                  string
		issue                 AnalyticsResidenceTimeline
		to                    int
		partial               bool
		count                 int
		system, lead, working float64
	}{
		{"whole history despite window starting after Todo", timeline, 48, false, 1, 11 * 3600, 25 * 3600, 3 * 3600},
		{"re-closed issue measured at its final close", BuildAnalyticsResidenceTimeline(AnalyticsResidenceIssue{Id: "done", Created: base, Initial: "Backlog", Events: reclosed}, states, at(48)), 48, false, 1, 15 * 3600, 34 * 3600, 3 * 3600},
		{"close outside the read has no timing", timeline, 24, true, 0, 0, 0, 0},
		{"incomplete history omits timing", func() AnalyticsResidenceTimeline { item := timeline; item.Issue.Partial = true; return item }(), 48, true, 0, 0, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := reportsCompletions([]AnalyticsResidenceTimeline{tt.issue}, states, at(tt.to))
			if got.System.Count != tt.count || got.System.P50Seconds != tt.system || got.Lead.P50Seconds != tt.lead || got.Working.P50Seconds != tt.working || got.Partial != tt.partial {
				t.Fatalf("completion=%+v", got)
			}
		})
	}
	t.Run("incremental residence preserves queue boundaries and partial history", func(t *testing.T) {
		transition := func(hour int, from, to string) AnalyticsResidenceEvent {
			return AnalyticsResidenceEvent{At: at(hour), Kind: "workflow.transitioned", Data: tracker.CollaborationData{FromState: from, ToState: to}}
		}
		claim := func(hour int) AnalyticsResidenceEvent {
			return AnalyticsResidenceEvent{At: at(hour), Kind: "scheduler.decision"}
		}
		todo := analyticsResidenceSpan{Lane: "Todo", From: base, To: at(2), QueueTo: at(2)}
		rework := analyticsResidenceSpan{Lane: "Rework", From: at(2), To: at(5), QueueTo: at(3)}
		for _, check := range []struct {
			name    string
			events  []AnalyticsResidenceEvent
			spans   []analyticsResidenceSpan
			partial bool
		}{
			{name: "first rework claim ends queue time", events: []AnalyticsResidenceEvent{transition(2, "Todo", "Rework"), claim(3), claim(4), transition(5, "Rework", "Done")}, spans: []analyticsResidenceSpan{todo, rework}},
			{name: "out of order history invalidates completion", events: []AnalyticsResidenceEvent{transition(2, "Todo", "Rework"), claim(3), claim(1), transition(5, "Rework", "Done")}, spans: []analyticsResidenceSpan{todo, rework}, partial: true},
			{name: "missing destination invalidates completion", events: []AnalyticsResidenceEvent{transition(2, "Todo", "Rework"), claim(3), transition(4, "Rework", ""), transition(5, "Rework", "Done")}, spans: []analyticsResidenceSpan{todo, rework}, partial: true},
			{name: "mismatched source does not invent residence", events: []AnalyticsResidenceEvent{transition(2, "Todo", "Rework"), claim(3), transition(5, "In Progress", "Done")}, spans: []analyticsResidenceSpan{todo}, partial: true},
		} {
			t.Run(check.name, func(t *testing.T) {
				fold := newAnalyticsResidenceFold(AnalyticsResidenceIssue{Id: "streamed", Created: base, Initial: "Todo"}, states, at(8))
				var spans []analyticsResidenceSpan
				done, reworked := 0, 0
				for _, event := range check.events {
					delta := fold.Append(event)
					if delta.HasSpan {
						spans = append(spans, delta.Span)
					}
					if delta.Done {
						done++
					}
					if delta.Rework {
						reworked++
					}
				}
				if !reflect.DeepEqual(spans, check.spans) || fold.Issue.Partial != check.partial || fold.State != "Done" || fold.Entered != at(5) || fold.Started == nil || *fold.Started != base || done != 1 || reworked != 1 {
					t.Fatalf("incremental residence spans=%+v partial=%t state=%q entered=%v started=%v done=%d reworked=%d", spans, fold.Issue.Partial, fold.State, fold.Entered, fold.Started, done, reworked)
				}
				final, ok := fold.Finish()
				if ok == check.partial {
					t.Fatalf("partial=%t final residence available=%t", check.partial, ok)
				}
				if ok && final != (analyticsResidenceSpan{Lane: "Done", From: at(5), To: at(8), QueueTo: at(8)}) {
					t.Fatalf("final residence=%+v", final)
				}
			})
		}
	})

}

func TestReportsStageAndSpendAttribution(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	attempts := []NativeAnalyticsAttempt{
		{AttemptID: "a", WorkItemID: "one", Status: "succeeded", Identity: agentidentity.Configured("codex", "codex", "", "code", "model-a", "openai", "high", "", at), Phases: []tracker.NativePhase{{Name: "implement", StartedAt: at, FinishedAt: at.Add(time.Minute)}}},
		{AttemptID: "b", WorkItemID: "one", Status: "failed", Identity: agentidentity.Configured("codex", "codex", "", "code", "model-b", "openai", "medium", "", at), Phases: []tracker.NativePhase{{Name: "implement", StartedAt: at, FinishedAt: at.Add(3 * time.Minute)}}},
		{AttemptID: "c", WorkItemID: "two", Status: "running", Identity: agentidentity.Configured("codex", "codex", "", "code", "model-a", "openai", "high", "", at)},
	}
	stages, spend := reportsAttemptTotals(attempts, map[string][]usagereport.Row{"a": {{Input: 100, CachedInput: 80, Output: 20, Cost: 2}}, "b": {{Input: 20, Output: 10, Cost: 1}}})
	if len(stages) != 2 || stages[0].Sessions != 2 || stages[0].Issues != 2 || stages[0].Succeeded != 1 || stages[0].Duration.Count != 1 || stages[0].Duration.P90Seconds != 60 || stages[0].Tokens != 120 || stages[0].Cached != 80 || stages[0].Cost != 2 || stages[0].UsageObserved != 1 || stages[1].Duration.P50Seconds != 180 {
		t.Fatalf("stages=%+v", stages)
	}
	if !reflect.DeepEqual(spend, []reportdata.Spend{{WorkItemID: "one", Cost: 3}}) {
		t.Fatalf("spend=%+v", spend)
	}
}

func TestReportsRunnerTotals(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	minutes := func(n int) []tracker.NativePhase {
		return []tracker.NativePhase{{Name: "implement", StartedAt: at, FinishedAt: at.Add(time.Duration(n) * time.Minute)}}
	}
	attempts := []NativeAnalyticsAttempt{
		{AttemptID: "a", WorkItemID: "one", Status: "succeeded", Phases: minutes(2)},
		{AttemptID: "b", WorkItemID: "one", Status: "failed", Phases: minutes(4)},
		{AttemptID: "c", WorkItemID: "two", Status: "succeeded", Phases: minutes(1)},
		{AttemptID: "d", WorkItemID: "two", Status: "succeeded"},
		{AttemptID: "e", WorkItemID: "two", Status: "running"},
	}
	usage := map[string][]usagereport.Row{
		"a": {{RunnerID: "run_studio", RunnerName: "studio", Cost: 1}, {RunnerID: "run_studio", RunnerName: "studio", Cost: 2}},
		"b": {{RunnerID: "run_studio", RunnerName: "studio", Cost: 1}},
		"c": {{RunnerID: "run_sprite", RunnerName: "sprite", Cost: 5}},
		"d": {{Cost: 9}},
	}
	got := reportsRunnerTotals(attempts, usage)
	want := []reportsRunner{
		{RunnerID: "run_sprite", Name: "sprite", Sessions: 1, Succeeded: 1, Duration: reportdata.SampledDuration([]float64{60}), Cost: 5},
		{RunnerID: "run_studio", Name: "studio", Sessions: 2, Succeeded: 1, Duration: reportdata.SampledDuration([]float64{120, 240}), Cost: 4},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("runners=%+v want %+v", got, want)
	}
}

func TestReportsOpenWork(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	at := func(hour int) time.Time { return base.Add(time.Duration(hour) * time.Hour) }
	states := map[string]tracker.NativeState{"Done": {Terminal: true}, "Todo": {Dispatchable: true}, "Rework": {Dispatchable: true}, "Backlog": {}}
	move := func(hour int, from, to string) AnalyticsResidenceEvent {
		return AnalyticsResidenceEvent{At: at(hour), Kind: "workflow.transitioned", Data: tracker.CollaborationData{FromState: from, ToState: to}}
	}
	w := operatortool.AnalyticsWindow{From: at(100), To: at(200), Bucket: time.Hour}
	issues := []AnalyticsResidenceIssue{
		{Id: "backlog", Created: at(0), Initial: "Backlog"},
		{Id: "todo", Created: at(10), Initial: "Todo"},
		{Id: "held", Created: at(150), Initial: "Todo", Events: []AnalyticsResidenceEvent{move(160, "Todo", "Blocked")}},
		{Id: "working", Created: at(190), Initial: "Todo", Events: []AnalyticsResidenceEvent{move(195, "Todo", "In Progress")}},
		{Id: "done", Created: at(20), Initial: "Todo", Events: []AnalyticsResidenceEvent{move(110, "Todo", "Done")}},
		{Id: "late", Created: at(60), Initial: "Todo", Events: []AnalyticsResidenceEvent{move(90, "Todo", "Rework"), move(120, "Rework", "Done")}},
	}
	timelines := make([]AnalyticsResidenceTimeline, 0, len(issues))
	for _, issue := range issues {
		timelines = append(timelines, BuildAnalyticsResidenceTimeline(issue, states, w.To))
	}
	var in reportsInputs
	reportsTimelineResidence(&in, timelines, issues, states, w, false)
	got := reportsOpenWorkFor(in, nil, w)
	ids := []string{}
	for _, item := range got.Items {
		ids = append(ids, item.WorkItemID)
	}
	if got.Count != 2 || got.Held != 1 || got.Stuck != 2 || !slices.Equal(ids, []string{"todo", "held", "working"}) {
		t.Fatalf("open work=%+v ids=%v", got, ids)
	}
	if got.PreviousStuck == nil || *got.PreviousStuck != 2 {
		t.Fatalf("previous stuck=%v, want todo and done open over 24h at the prior window end", got.PreviousStuck)
	}
	if *got.Items[0].SinceTodoHours != 190 {
		t.Fatalf("since todo=%v", *got.Items[0].SinceTodoHours)
	}
	prior := operatortool.AnalyticsWindow{From: at(0), To: w.From}
	if lanes := in.lanes(prior.From, prior.To); lanes["Todo"] != (90+80+30)*3600 || lanes["Backlog"] != 0 || lanes["Rework"] != 10*3600 {
		t.Fatalf("prior lane seconds=%v", lanes)
	}
	in.clipped = true
	if clipped := reportsOpenWorkFor(in, nil, w); clipped.PreviousStuck != nil {
		t.Fatalf("clipped history reported a prior count")
	}
}

func TestReportsWindowStart(t *testing.T) {
	t.Parallel()
	to := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	midnight := time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name  string
		to    time.Time
		hours int
		want  time.Time
	}{
		{"hours stay rolling", to, 24, to.Add(-24 * time.Hour)},
		{"days end with today so far", to, 168, time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC)},
		{"thirty days", to, 720, time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)},
		{"window ending at midnight", midnight, 168, time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := reportsWindowStart(tt.to, tt.hours); !got.Equal(tt.want) {
				t.Fatalf("start=%s want %s", got, tt.want)
			}
		})
	}
}

func TestReportsSeriesBuckets(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	at := func(hour int) time.Time { return base.Add(time.Duration(hour) * time.Hour) }
	day := func(n, hour int) int { return n*24 + hour }
	states := map[string]tracker.NativeState{"Done": {Terminal: true}, "Todo": {Dispatchable: true}}
	transition := func(hour int, from, to string) AnalyticsResidenceEvent {
		return AnalyticsResidenceEvent{At: at(hour), Kind: "workflow.transitioned", Data: tracker.CollaborationData{FromState: from, ToState: to}}
	}
	end := at(day(14, 10))
	shippedIssue := BuildAnalyticsResidenceTimeline(AnalyticsResidenceIssue{Id: "shipped", Created: at(day(7, 1)), Initial: "Backlog", Events: []AnalyticsResidenceEvent{
		transition(day(7, 12), "Backlog", "Todo"), transition(day(7, 14), "Todo", "In Progress"), transition(day(8, 1), "In Progress", "Done"),
		transition(day(9, 2), "Done", "Todo"), transition(day(10, 3), "Todo", "Done"),
	}}, states, end)
	priorIssue := BuildAnalyticsResidenceTimeline(AnalyticsResidenceIssue{Id: "prior", Created: at(1), Initial: "Todo", Events: []AnalyticsResidenceEvent{
		transition(day(1, 5), "Todo", "Done"),
	}}, states, end)
	open := BuildAnalyticsResidenceTimeline(AnalyticsResidenceIssue{Id: "open", Created: at(day(7, 0)), Initial: "Todo"}, states, end)
	timelines := []AnalyticsResidenceTimeline{shippedIssue, priorIssue, open}
	identity := agentidentity.Configured("codex", "codex", "", "code", "model-a", "openai", "high", "", base)
	attempts := []NativeAnalyticsAttempt{
		{AttemptID: "a", WorkItemID: "shipped", Status: "succeeded", Identity: identity},
		{AttemptID: "b", WorkItemID: "open", Status: "failed", ObservedAt: at(day(8, 3)), Identity: identity},
	}
	usage := map[string][]usagereport.Row{"a": {{Period: at(day(7, 12)), Cost: 2}}, "b": {{Period: at(day(8, 3)), Cost: 1.5}}, "": {{Period: at(day(14, 5)), Cost: 0.5}}}
	w := operatortool.AnalyticsWindow{From: at(day(7, 10)), To: end, Bucket: time.Hour}
	in := reportsInputs{
		Done:      []reportsDone{{id: "shipped", at: at(day(10, 3))}},
		priorDone: []reportsDone{{id: "prior", at: at(day(1, 5))}},
		timing: func(ids []string, to time.Time) (reportsCompletion, error) {
			var picked []AnalyticsResidenceTimeline
			for _, timeline := range timelines {
				if slices.Contains(ids, timeline.Issue.Id) {
					picked = append(picked, timeline)
				}
			}
			return reportsCompletions(picked, states, to), nil
		},
	}
	reportsTimelineResidence(&in, timelines, nil, states, w, false)
	series, err := reportsSeries(in, attempts, usage, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 8 || !series[0].From.Equal(w.From) || !series[0].To.Equal(at(day(8, 0))) || !series[7].From.Equal(at(day(14, 0))) || !series[7].To.Equal(end) {
		t.Fatalf("buckets=%d first=%s..%s last=%s..%s, want UTC days clipped to the window", len(series), series[0].From, series[0].To, series[len(series)-1].From, series[len(series)-1].To)
	}
	var done int
	var total float64
	for _, bucket := range series {
		done += bucket.Done
		total += bucket.NotShippedCost
		for _, cost := range bucket.StageCost {
			total += cost
		}
	}
	if done != 1 || total != 4 {
		t.Fatalf("done=%d spend=%v, want each issue once and every usage row", done, total)
	}
	for _, tt := range []struct {
		name                  string
		bucket                int
		done, priorDone       int
		code, other, notShip  float64
		cycleCount            int
		inProgress, todoHours float64
	}{
		{"partial first day", 0, 0, 0, 2, 0, 0, 0, 10, 16},
		{"first Done is not counted", 1, 0, 1, 0, 0, 1.5, 0, 1, 24},
		{"reopened", 2, 0, 0, 0, 0, 0, 0, 0, 46},
		{"last Done counts", 3, 1, 0, 0, 0, 0, 1, 0, 27},
		{"today so far", 7, 0, 0, 0, 0.5, 0, 0, 0, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := series[tt.bucket]
			if got.Done != tt.done || got.PriorDone != tt.priorDone || got.StageCost["code"] != tt.code || got.StageCost[reportsOtherStage] != tt.other || got.NotShippedCost != tt.notShip || got.Cycle.Count != tt.cycleCount {
				t.Fatalf("bucket=%+v", got)
			}
			if got.LaneSeconds["In Progress"] != tt.inProgress*3600 || got.LaneSeconds["Todo"] != tt.todoHours*3600 {
				t.Fatalf("lanes=%+v", got.LaneSeconds)
			}
		})
	}
	returns := []qualityReturn{
		{Item: "open", At: at(day(7, 13)), Class: classifyReworkReason("Merging", "conflict on landing")},
		{Item: "shipped", At: at(day(8, 2)), Class: classifyReworkReason("Merging", "conflict on landing")},
		{Item: "open", At: at(day(8, 4)), Class: classifyReworkReason("Merging", "base protected")},
	}
	failures := []NativeFailure{
		{WorkItem: "open", At: at(day(8, 3)), Example: "hub request timed out"},
		{WorkItem: "open", At: at(day(8, 5)), Example: "landing gate failed"},
		{WorkItem: "open", At: at(day(6, 0)), Example: "hub request timed out"},
	}
	reportsSeriesClasses(series, returns, failures, w)
	if got := series[1].ReworkClasses; !reflect.DeepEqual(got, map[string]int{"Conflict on landing": 1, "Landing refused: protected base": 1}) {
		t.Fatalf("rework classes=%v", got)
	}
	if got := series[1]; got.Failed != 2 || got.FailedInfrastructure != 1 || got.FailedIssue != 1 || series[0].Failed != 0 {
		t.Fatalf("failures=%+v first=%+v", got, series[0])
	}
	rework := reportReworkClasses(returns, nil, nil)
	failureTotals := ReportFailureClasses(failures)
	reportClassDetails(rework, failureTotals, returns, failures)
	conflict := rework[0]
	if conflict.Class != "Conflict on landing" || !reflect.DeepEqual(conflict.WorkItems, []string{"open", "shipped"}) || !conflict.FirstSeen.Equal(at(day(7, 13))) || !conflict.LastSeen.Equal(at(day(8, 2))) {
		t.Fatalf("rework detail=%+v", conflict)
	}
	timeout := failureTotals[0]
	if timeout.Class != "Hub request timed out" || !reflect.DeepEqual(timeout.WorkItems, []string{"open"}) || !timeout.FirstSeen.Equal(at(day(6, 0))) {
		t.Fatalf("failure detail=%+v", timeout)
	}
	spend := []reportdata.Spend{{WorkItemID: "shipped", Cost: 2}, {WorkItemID: "open", Cost: 1.5}}
	reportsSpendOutcomes(spend, attempts, in)
	if !reflect.DeepEqual(spend, []reportdata.Spend{{WorkItemID: "shipped", Cost: 2, Attempts: 1, Shipped: true, State: "Done"}, {WorkItemID: "open", Cost: 1.5, Attempts: 1, State: "Todo"}}) {
		t.Fatalf("spend=%+v", spend)
	}
}

func TestReportsPipelineTiming(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	window := operatortool.AnalyticsWindow{From: at, To: at.Add(time.Hour), Bucket: time.Hour}
	for _, tt := range []struct {
		name              string
		events            []gate.PipelineTiming
		count             int
		seconds, p50, p90 float64
		reused            int
		partial           bool
		missingIdentity   bool
	}{
		{name: "executed totals and quantiles", events: []gate.PipelineTiming{{ReceiptID: "first", Stage: "finalization", Execution: "executed", StartedAt: at, FinishedAt: at.Add(10 * time.Second)}, {ReceiptID: "second", Stage: "finalization", Execution: "executed", StartedAt: at, FinishedAt: at.Add(30 * time.Second)}}, count: 2, seconds: 40, p50: 20, p90: 28},
		{name: "duplicate receipts counted once", events: []gate.PipelineTiming{{ReceiptID: "same", Stage: "barrier", Execution: "executed", StartedAt: at, FinishedAt: at.Add(10 * time.Second)}, {ReceiptID: "same", Stage: "barrier", Execution: "executed", StartedAt: at, FinishedAt: at.Add(10 * time.Second)}}, count: 1, seconds: 10, p50: 10, p90: 10},
		{name: "reuse has no executed duration", events: []gate.PipelineTiming{{ReceiptID: "reuse", Stage: "landing_validation", Execution: "reused", ReusedReceiptID: "source", StartedAt: at, FinishedAt: at}}, count: 0, reused: 1},
		{name: "interval clipped to window", events: []gate.PipelineTiming{{ReceiptID: "clip", Stage: "rebase", Outcome: "clean", StartedAt: at.Add(-10 * time.Second), FinishedAt: at.Add(10 * time.Second)}}, count: 1, seconds: 10, p50: 10, p90: 10},
		{name: "exclusive window end", events: []gate.PipelineTiming{{ReceiptID: "later", Stage: "repair", Execution: "executed", StartedAt: window.To, FinishedAt: window.To.Add(time.Second)}}},
		{name: "dirty checkout still contributes elapsed timing", events: []gate.PipelineTiming{{ReceiptID: "dirty", Stage: "worker_check_land", Execution: "executed", StartedAt: at, FinishedAt: at.Add(10 * time.Second)}}, count: 1, seconds: 10, p50: 10, p90: 10, partial: true, missingIdentity: true},
		{name: "historical receipt missing timestamps", events: []gate.PipelineTiming{{ReceiptID: "old", Stage: "finalization", Execution: "executed"}}, partial: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.missingIdentity {
				for i := range tt.events {
					tt.events[i].HeadSHA, tt.events[i].TreeSHA = strings.Repeat("a", 40), strings.Repeat("b", 40)
				}
			}
			got := SummarizePipelineTimings(tt.events, window)
			if got.Partial != tt.partial {
				t.Fatalf("partial=%v", got.Partial)
			}
			if tt.count+tt.reused == 0 {
				if len(got.Stages) != 0 {
					t.Fatalf("stages=%+v", got.Stages)
				}
				return
			}
			if len(got.Stages) != 1 {
				t.Fatalf("stages=%+v", got.Stages)
			}
			stage := got.Stages[0]
			if stage.Duration.Count != tt.count || stage.Duration.Seconds != tt.seconds || stage.Duration.P50Seconds != tt.p50 || stage.Duration.P90Seconds != tt.p90 || stage.Reused != tt.reused {
				t.Fatalf("stage=%+v", stage)
			}
		})
	}
}
