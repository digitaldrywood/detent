package healthsignals

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
)

// Seven days follow the project's workload; twenty samples keep sparse history quiet.
// The 1h/6h windows reject brief rate spikes, with p90 allowing usual busy periods.
// Five matching failures and three recoveries indicate repetition; the 0.3 retry
// ratio and 20%/10% conflict floors bound sustained wasted effort. A 3x lane p90
// tolerates slow work, clamped to 2h/12h to avoid both noise and indefinite stalls.
// Five times median spend plus $25 isolates material outliers; quarter-throughput
// detects a large drop against the same weekday hours rather than a quiet shift.
// Without enough history the absolute floors still report clear delivery stalls:
// five same-signature failures in an hour, twelve regardless of baseline, an
// active item silent past the stall minimum, and no landing for six hours.
const (
	BaselineWindow           = 7 * 24 * time.Hour
	healthShortWindow        = time.Hour
	LongWindow               = 6 * time.Hour
	BaselineSamples          = 20
	healthBaselineQuantile   = 0.9
	healthMedianQuantile     = 0.5
	healthRetryCount         = 5
	healthSetupFailureCount  = 3
	healthRetryRatio         = 0.3
	healthRecoveryCount      = 3
	healthRecoveryWindow     = 30 * time.Minute
	healthStallMultiplier    = 3
	healthStallMinimum       = 2 * time.Hour
	healthStallMaximum       = 12 * time.Hour
	healthConflictShort      = 0.2
	healthConflictLong       = 0.1
	healthLandingMinimum     = 5
	healthCostMultiplier     = 5
	healthCostMinimum        = 25
	healthThroughputFraction = 0.25
	healthRetryCeiling       = 12
	healthAbsoluteFloor      = "absolute_floor"
)

type RateAttempt struct {
	ID, EventID, Item, Status, Signature, Recovery, LandingKey, Runner string
	At, Heartbeat, Started                                             time.Time
	Session, Stage, SourceVersion                                      string
	Cost                                                               float64
	Landing, Conflict, Landed, InstanceSetupFailure                    bool
	LandingAt                                                          time.Time
}

type RateStartRefusal struct {
	LeaseID, EvidenceID, Item, Runner, Stage, Signature string
	At                                                  time.Time
}

type ItemCost struct {
	Cost  float64
	Known bool
}

type RateProject struct {
	ID               string
	Attempts         []RateAttempt
	StartRefusals    []RateStartRefusal
	Timelines        []ResidenceTimeline
	Costs            map[string]ItemCost
	BaselineCosts    map[string]ItemCost
	Runners          []Runner
	Candidates       int
	ResidencePartial bool
}

type QueueEvidence = healthstore.QueueEvidence

type BaselineUnavailable struct {
	Project string `json:"project_id"`
	Signal  string `json:"signal"`
	Lane    string `json:"lane,omitempty"`
}

type RateBaseline struct {
	RetryCounts, RetryShort, RetryLong, Recoveries []float64
	ConflictShort, ConflictLong                    []float64
	Lanes                                          map[string][]float64
	Costs                                          []float64
	ThroughputSamples                              int
}

func healthInWindow(at, from, to time.Time) bool {
	return !at.Before(from) && at.Before(to)
}

func healthQuantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	index := q * float64(len(sorted)-1)
	lower := int(index)
	return sorted[lower] + (sorted[min(lower+1, len(sorted)-1)]-sorted[lower])*(index-float64(lower))
}

func healthAttemptBuckets(attempts []RateAttempt, from, to time.Time, width time.Duration) (counts, ratios, recoveries []float64) {
	type bucket struct {
		failures, successes, recovery int
		signatures                    map[string]int
	}
	buckets := map[string]*bucket{}
	for _, a := range attempts {
		if !healthInWindow(a.At, from, to) || a.Status == "running" || a.Status == "cancelled" {
			continue
		}
		key := a.Item + "\x00" + a.At.Truncate(width).Format(time.RFC3339)
		b := buckets[key]
		if b == nil {
			b = &bucket{signatures: map[string]int{}}
			buckets[key] = b
		}
		if a.Recovery != "" {
			b.recovery++
		} else if a.Signature != "" {
			b.failures++
			b.signatures[a.Signature]++
		} else if a.Status == "succeeded" {
			b.successes++
		}
	}
	for _, b := range buckets {
		count := 0
		for _, n := range b.signatures {
			count = max(count, n)
		}
		counts = append(counts, float64(count))
		ratios = append(ratios, float64(b.failures)/float64(max(1, b.successes)))
		recoveries = append(recoveries, float64(b.recovery))
	}
	return counts, ratios, recoveries
}

func healthConflictBuckets(attempts []RateAttempt, from, to time.Time, width time.Duration) []float64 {
	type bucket struct{ total, conflicts int }
	buckets := map[time.Time]bucket{}
	for _, a := range attempts {
		if !a.Landing || !healthInWindow(a.LandingAt, from, to) {
			continue
		}
		key := a.LandingAt.Truncate(width)
		b := buckets[key]
		b.total++
		if a.Conflict {
			b.conflicts++
		}
		buckets[key] = b
	}
	values := []float64{}
	for _, b := range buckets {
		values = append(values, float64(b.conflicts)/float64(b.total))
	}
	return values
}

func BuildRateBaseline(now time.Time, p RateProject) RateBaseline {
	to := now.Add(-LongWindow)
	from := to.Add(-BaselineWindow)
	b := RateBaseline{Lanes: map[string][]float64{}}
	b.RetryCounts, b.RetryShort, _ = healthAttemptBuckets(p.Attempts, from, to, healthShortWindow)
	_, b.RetryLong, _ = healthAttemptBuckets(p.Attempts, from, to, LongWindow)
	_, _, b.Recoveries = healthAttemptBuckets(p.Attempts, from, to, healthRecoveryWindow)
	b.ConflictShort = healthConflictBuckets(p.Attempts, from, to, healthShortWindow)
	b.ConflictLong = healthConflictBuckets(p.Attempts, from, to, LongWindow)
	for _, a := range p.Attempts {
		if a.Landed && healthInWindow(a.LandingAt, now.Add(-BaselineWindow-LongWindow), now.Add(-BaselineWindow)) {
			b.ThroughputSamples++
		}
	}
	if p.ResidencePartial {
		return b
	}
	for _, t := range p.Timelines {
		if t.Issue.Partial || t.Issue.HumanAssigned {
			continue
		}
		for _, span := range t.Spans {
			if span.To.Before(to) && !span.To.Before(from) && span.To.After(span.From) {
				b.Lanes[span.Lane] = append(b.Lanes[span.Lane], span.To.Sub(span.From).Seconds())
			}
		}
		for _, done := range t.Done {
			if healthInWindow(done, from, to) {
				if cost := p.BaselineCosts[t.Issue.ID]; cost.Known {
					b.Costs = append(b.Costs, cost.Cost)
				}
				break
			}
		}
	}
	return b
}

func BaselineGaps(p RateProject, b RateBaseline) []BaselineUnavailable {
	out := []BaselineUnavailable{}
	add := func(signal, lane string, available bool) {
		if !available {
			out = append(out, BaselineUnavailable{p.ID, signal, lane})
		}
	}
	add("retry_storm", "", len(b.RetryCounts) >= BaselineSamples && len(b.RetryLong) >= BaselineSamples)
	add("recovery_loop", "", len(b.Recoveries) >= BaselineSamples)
	for _, lane := range []string{"In Progress", "Rework", "Merging"} {
		add("stalled_active_item", lane, len(b.Lanes[lane]) >= BaselineSamples)
	}
	add("conflict_burn", "", len(b.ConflictShort) >= BaselineSamples && len(b.ConflictLong) >= BaselineSamples)
	add("capacity_starvation", "Todo", len(b.Lanes["Todo"]) >= BaselineSamples)
	add("cost_anomaly", "", len(b.Costs) >= BaselineSamples)
	add("throughput_collapse", "", b.ThroughputSamples >= BaselineSamples)
	return out
}

func EvaluateRates(now time.Time, projects []RateProject) []Finding {
	out := []Finding{}
	capacity := map[string]int{}
	for _, p := range projects {
		b := BuildRateBaseline(now, p)
		out = append(out, healthProductivityFindings(now, p)...)
		out = append(out, healthRetryFindings(now, p, b)...)
		out = append(out, healthRecoveryFindings(now, p, b)...)
		out = append(out, healthStallFindings(now, p, b)...)
		out = append(out, healthCostFindings(p, b)...)
		if f, active := healthConflictFinding(now, p, b); active {
			out = append(out, f)
		}
		for _, f := range healthCapacityFindings(now, p, b) {
			if index, ok := capacity[f.Fingerprint]; ok && index < len(out) {
				existing := &out[index]
				existing.Projects = append(existing.Projects, p.ID)
				if existing.Evidence.Queues == nil {
					existing.Evidence.Queues = map[string]QueueEvidence{}
				}
				if existing.Evidence.Counts == nil {
					existing.Evidence.Counts = map[string]int{}
				}
				existing.Evidence.Queues[p.ID] = f.Evidence.Queues[p.ID]
				existing.Evidence.Counts["queue_depth"] += f.Evidence.Counts["queue_depth"]
			} else {
				capacity[f.Fingerprint] = len(out)
				out = append(out, f)
			}
		}
		if f, active := healthThroughputFinding(now, p, b); active {
			out = append(out, f)
		}
	}
	return append(out, RunnerSetupFindings(now, projects)...)
}

func healthRetryFindings(now time.Time, p RateProject, b RateBaseline) []Finding {
	baseline := len(b.RetryCounts) >= BaselineSamples && len(b.RetryLong) >= BaselineSamples
	byItem := map[string][]RateAttempt{}
	for _, a := range p.Attempts {
		if healthInWindow(a.At, now.Add(-LongWindow), now) {
			byItem[a.Item] = append(byItem[a.Item], a)
		}
	}
	out := []Finding{}
	for item, attempts := range byItem {
		failures, successes := [2]int{}, [2]int{}
		signatures := map[string]int{}
		evidence := Evidence{Values: map[string]float64{}}
		for _, a := range attempts {
			if a.Recovery != "" {
				continue
			}
			if a.Signature != "" {
				failures[1]++
				evidence.AttemptIDs = append(evidence.AttemptIDs, a.ID)
				evidence.Values["wasted_cost_usd"] += a.Cost
				evidence.Signatures = append(evidence.Signatures, a.Signature)
				if healthInWindow(a.At, now.Add(-healthShortWindow), now) {
					failures[0]++
					signatures[a.Signature]++
				}
			} else if a.Status == "succeeded" {
				successes[1]++
				if healthInWindow(a.At, now.Add(-healthShortWindow), now) {
					successes[0]++
				}
			}
		}
		repeated, relative := 0, false
		for _, n := range signatures {
			if baseline && float64(n) > healthQuantile(b.RetryCounts, healthBaselineQuantile) {
				repeated, relative = max(repeated, n), relative || n >= healthRetryCount
			} else if !baseline || n >= healthRetryCeiling {
				repeated = max(repeated, n)
			}
		}
		short, long := float64(failures[0])/float64(max(1, successes[0])), float64(failures[1])/float64(max(1, successes[1]))
		if baseline && successes[0] > 0 && successes[1] > 0 && short > max(healthRetryRatio, healthQuantile(b.RetryShort, healthBaselineQuantile)) && long > max(healthRetryRatio, healthQuantile(b.RetryLong, healthBaselineQuantile)) {
			repeated, relative = max(repeated, failures[0]), relative || failures[0] >= healthRetryCount
		}
		if repeated < healthRetryCount {
			continue
		}
		if !relative {
			evidence.Reason = healthAbsoluteFloor
		}
		slices.Sort(evidence.Signatures)
		evidence.Signatures = slices.Compact(evidence.Signatures)
		evidence.Values["retry_ratio_1h"], evidence.Values["retry_ratio_6h"] = short, long
		evidence.Counts = map[string]int{"failures_1h": failures[0], "failures_6h": failures[1]}
		out = append(out, NewFinding("retry_storm", "instance", "work_item", item, "Repeated failed attempts are wasting work on this item.", "The runner operator inspects the repeated failure signatures and attempts.", []string{p.ID}, evidence))
	}
	if len(out) == 0 {
		var failures6h, failures24h, failed6h, cancelled6h, failed24h, cancelled24h, successes6h, successes24h int
		evidence6h := Evidence{Reason: healthAbsoluteFloor, Values: map[string]float64{}}
		evidence24h := Evidence{Reason: healthAbsoluteFloor, Values: map[string]float64{}}
		for _, a := range p.Attempts {
			if a.Status == "running" {
				continue
			}
			in24h := healthInWindow(a.At, now.Add(-HistoryWindow), now) || a.Landed && healthInWindow(a.LandingAt, now.Add(-HistoryWindow), now)
			if !in24h {
				continue
			}
			in6h := healthInWindow(a.At, now.Add(-LongWindow), now) || a.Landed && healthInWindow(a.LandingAt, now.Add(-LongWindow), now)
			if a.Status == "succeeded" || a.Landed {
				successes24h++
				if in6h {
					successes6h++
				}
				continue
			}
			isFailed := a.Status == "failed" || (a.Status != "cancelled" && a.Signature != "")
			isCancelled := a.Status == "cancelled"
			if !isFailed && !isCancelled {
				continue
			}
			failures24h++
			if isFailed {
				failed24h++
			} else {
				cancelled24h++
			}
			if len(evidence24h.AttemptIDs) < EvidenceLimit && a.ID != "" {
				evidence24h.AttemptIDs = append(evidence24h.AttemptIDs, a.ID)
			}
			evidence24h.Values["wasted_cost_usd"] += a.Cost
			if a.Signature != "" {
				evidence24h.Signatures = append(evidence24h.Signatures, a.Signature)
			}
			if in6h {
				failures6h++
				if isFailed {
					failed6h++
				} else {
					cancelled6h++
				}
				if len(evidence6h.AttemptIDs) < EvidenceLimit && a.ID != "" {
					evidence6h.AttemptIDs = append(evidence6h.AttemptIDs, a.ID)
				}
				evidence6h.Values["wasted_cost_usd"] += a.Cost
				if a.Signature != "" {
					evidence6h.Signatures = append(evidence6h.Signatures, a.Signature)
				}
			}
		}
		minFailures6h := healthRetryCount
		if baseline {
			minFailures6h = healthRetryCeiling
		}
		switch {
		case successes6h == 0 && failures6h >= minFailures6h:
			slices.Sort(evidence6h.Signatures)
			evidence6h.Signatures = slices.Compact(evidence6h.Signatures)
			evidence6h.Counts = map[string]int{"failures_6h": failures6h, "failed_6h": failed6h, "cancelled_6h": cancelled6h, "successes_6h": 0}
			out = append(out, NewFinding("retry_storm", "instance", "project", p.ID, fmt.Sprintf("%d attempts failed or were cancelled over six hours with no successful attempts.", failures6h), "The runner operator inspects recent failed and cancelled attempts to restore delivery.", []string{p.ID}, evidence6h))
		case successes24h == 0 && failures24h >= healthRetryCeiling:
			slices.Sort(evidence24h.Signatures)
			evidence24h.Signatures = slices.Compact(evidence24h.Signatures)
			evidence24h.Counts = map[string]int{"failures_24h": failures24h, "failed_24h": failed24h, "cancelled_24h": cancelled24h, "successes_24h": 0}
			out = append(out, NewFinding("retry_storm", "instance", "project", p.ID, fmt.Sprintf("%d attempts failed or were cancelled over twenty-four hours with no successful attempts.", failures24h), "The runner operator inspects recent failed and cancelled attempts to restore delivery.", []string{p.ID}, evidence24h))
		}
	}
	return out
}

// RunnerSetupFindings reports a runner whose workspace setup keeps
// failing before the provider starts, counting its failures across every
// project it serves. These failures are attributed to the instance and held by
// the instance cooldown, so they need no baseline: any runner repeating them is
// unhealthy until its operator repairs the host.
type setupEntry struct {
	project   string
	attemptID string
	eventID   string
	item      string
	runner    string
	stage     string
	signature string
	at        time.Time
}

type projectSignatureKey struct {
	project string
	key     string
}

func setupFailureStage(stage string) string {
	switch stage {
	case "pre_provider", "workspace_preparation", "review", "review_publication",
		"admission", "dispatch", "provider_start", "work_attempt_start", "start_transition", "workspace":
		return stage
	case "":
		return "pre_provider"
	default:
		return healthFailureStage(stage)
	}
}

func setupFailureKey(e setupEntry) string {
	if e.signature != "" {
		return e.signature
	}
	if e.stage != "" {
		return e.stage
	}
	return "runner_setup"
}

func sortSetupEntries(entries []setupEntry) {
	slices.SortFunc(entries, func(a, b setupEntry) int {
		if order := a.at.Compare(b.at); order != 0 {
			return order
		}
		if order := cmp.Compare(a.attemptID, b.attemptID); order != 0 {
			return order
		}
		return cmp.Compare(a.eventID, b.eventID)
	})
}

func isSetupRecoveryAttempt(a RateAttempt) bool {
	if a.InstanceSetupFailure {
		return false
	}
	return a.Status == "succeeded" || a.Landed || a.SourceVersion != ""
}

func qualifyingSetupEntries(entries []setupEntry, lastRecovery time.Time) []setupEntry {
	groups := map[string][]setupEntry{}
	keys := []string{}
	for _, entry := range entries {
		if !lastRecovery.IsZero() && !entry.at.After(lastRecovery) {
			continue
		}
		key := setupFailureKey(entry)
		if _, seen := groups[key]; !seen {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], entry)
	}
	qualifying := []setupEntry{}
	for _, key := range keys {
		if len(groups[key]) >= healthSetupFailureCount {
			qualifying = append(qualifying, groups[key]...)
		}
	}
	sortSetupEntries(qualifying)
	return qualifying
}

func buildSetupFailureEvidence(entries []setupEntry, extraCounts map[string]int) Evidence {
	evidence := Evidence{Counts: map[string]int{"failures_1h": len(entries)}}
	for k, v := range extraCounts {
		evidence.Counts[k] = v
	}
	workItems := []string{}
	for _, entry := range entries {
		if entry.attemptID != "" {
			evidence.AttemptIDs = append(evidence.AttemptIDs, entry.attemptID)
		}
		if entry.eventID != "" {
			evidence.EventIDs = append(evidence.EventIDs, entry.eventID)
		}
		if entry.item != "" {
			workItems = append(workItems, entry.item)
		}
		if entry.signature != "" {
			evidence.Signatures = append(evidence.Signatures, entry.signature)
		}
	}
	slices.Sort(workItems)
	workItems = slices.Compact(workItems)
	if len(workItems) > 0 {
		evidence.WorkItemIDs = workItems
		evidence.Counts["affected_items"] = len(workItems)
	}
	slices.Sort(evidence.Signatures)
	evidence.Signatures = slices.Compact(evidence.Signatures)
	if len(entries) > 0 {
		firstAt := entries[0].at
		latest := entries[len(entries)-1]
		stage := setupFailureStage(latest.stage)
		evidence.Reason = stage
		evidence.Productivity = &ProductivityEvidence{
			WindowFrom:         firstAt,
			WindowTo:           latest.at,
			LatestFailureStage: stage,
		}
	}
	return evidence
}

func isCapacityContentionStartRefusal(signature string) bool {
	switch strings.ToLower(strings.TrimSpace(signature)) {
	case "global_slot_unavailable", "global_capacity_full":
		return true
	default:
		return false
	}
}

func projectSetupEntries(p RateProject, windowFrom, now time.Time) ([]setupEntry, time.Time) {
	var recovery time.Time
	var entries []setupEntry
	for _, a := range p.Attempts {
		if !healthInWindow(a.At, windowFrom, now) {
			continue
		}
		if isSetupRecoveryAttempt(a) {
			if a.At.After(recovery) {
				recovery = a.At
			}
			continue
		}
		if a.InstanceSetupFailure && a.Runner != "" {
			entries = append(entries, setupEntry{
				project:   p.ID,
				attemptID: a.ID,
				eventID:   a.EventID,
				item:      a.Item,
				runner:    a.Runner,
				stage:     a.Stage,
				signature: a.Signature,
				at:        a.At,
			})
		}
	}
	for _, r := range p.StartRefusals {
		if r.Runner == "" || !healthInWindow(r.At, windowFrom, now) || isCapacityContentionStartRefusal(r.Signature) {
			continue
		}
		entries = append(entries, setupEntry{
			project:   p.ID,
			eventID:   r.EvidenceID,
			item:      r.Item,
			runner:    r.Runner,
			stage:     r.Stage,
			signature: r.Signature,
			at:        r.At,
		})
	}
	return entries, recovery
}

func RunnerSetupFindings(now time.Time, projects []RateProject) []Finding {
	windowFrom := now.Add(-healthShortWindow)
	out := []Finding{}
	projectClaimed := map[projectSignatureKey]bool{}

	for _, p := range projects {
		projectEntries, projectRecovery := projectSetupEntries(p, windowFrom, now)
		qualifying := qualifyingSetupEntries(projectEntries, projectRecovery)
		if len(qualifying) < healthSetupFailureCount {
			continue
		}
		groups := map[string][]setupEntry{}
		keys := []string{}
		for _, entry := range qualifying {
			key := setupFailureKey(entry)
			if _, seen := groups[key]; !seen {
				keys = append(keys, key)
			}
			groups[key] = append(groups[key], entry)
		}
		crossMachine := []setupEntry{}
		affectedRunners := map[string]bool{}
		for _, key := range keys {
			group := groups[key]
			groupRunners := map[string]bool{}
			for _, entry := range group {
				groupRunners[entry.runner] = true
			}
			if len(groupRunners) >= 2 {
				projectClaimed[projectSignatureKey{project: p.ID, key: key}] = true
				crossMachine = append(crossMachine, group...)
				for r := range groupRunners {
					affectedRunners[r] = true
				}
			}
		}
		if len(crossMachine) < healthSetupFailureCount {
			continue
		}
		sortSetupEntries(crossMachine)
		evidence := buildSetupFailureEvidence(crossMachine, map[string]int{"affected_runners": len(affectedRunners)})
		out = append(out, NewFinding("runner_setup_failures", "instance", "project", p.ID, "Workspace setup keeps failing across runners before the provider starts.", "The runner operator checks the workspace hook output and repository credentials across affected runners.", []string{p.ID}, evidence))
	}

	byRunner := map[string][]setupEntry{}
	runnerRecovery := map[string]time.Time{}
	runners := []string{}
	addRunnerEntry := func(entry setupEntry) {
		if projectClaimed[projectSignatureKey{project: entry.project, key: setupFailureKey(entry)}] {
			return
		}
		if _, seen := byRunner[entry.runner]; !seen {
			runners = append(runners, entry.runner)
		}
		byRunner[entry.runner] = append(byRunner[entry.runner], entry)
	}
	for _, p := range projects {
		for _, a := range p.Attempts {
			if a.Runner == "" || !healthInWindow(a.At, windowFrom, now) {
				continue
			}
			if isSetupRecoveryAttempt(a) {
				if a.At.After(runnerRecovery[a.Runner]) {
					runnerRecovery[a.Runner] = a.At
				}
				continue
			}
			if !a.InstanceSetupFailure {
				continue
			}
			addRunnerEntry(setupEntry{
				project:   p.ID,
				attemptID: a.ID,
				eventID:   a.EventID,
				item:      a.Item,
				runner:    a.Runner,
				stage:     a.Stage,
				signature: a.Signature,
				at:        a.At,
			})
		}
		for _, r := range p.StartRefusals {
			if r.Runner == "" || !healthInWindow(r.At, windowFrom, now) || isCapacityContentionStartRefusal(r.Signature) {
				continue
			}
			addRunnerEntry(setupEntry{
				project:   p.ID,
				eventID:   r.EvidenceID,
				item:      r.Item,
				runner:    r.Runner,
				stage:     r.Stage,
				signature: r.Signature,
				at:        r.At,
			})
		}
	}
	slices.Sort(runners)
	for _, runner := range runners {
		qualifying := qualifyingSetupEntries(byRunner[runner], runnerRecovery[runner])
		if len(qualifying) < healthSetupFailureCount {
			continue
		}
		served := []string{}
		for _, entry := range qualifying {
			if !slices.Contains(served, entry.project) {
				served = append(served, entry.project)
			}
		}
		slices.Sort(served)
		evidence := buildSetupFailureEvidence(qualifying, nil)
		out = append(out, NewFinding("runner_setup_failures", "instance", "runner", runner, "Workspace setup on this runner keeps failing before the provider starts.", "The runner operator checks the workspace hook output and the runner's repository credential.", served, evidence))
	}
	return out
}

func healthRecoveryFindings(now time.Time, p RateProject, b RateBaseline) []Finding {
	if len(b.Recoveries) < BaselineSamples {
		return nil
	}
	groups := map[string][]RateAttempt{}
	for _, a := range p.Attempts {
		if a.Recovery != "" && healthInWindow(a.At, now.Add(-healthRecoveryWindow), now) {
			groups[a.Item+"\x00"+a.Recovery] = append(groups[a.Item+"\x00"+a.Recovery], a)
		}
	}
	out := []Finding{}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		attempts := groups[key]
		if len(attempts) < healthRecoveryCount || float64(len(attempts)) <= healthQuantile(b.Recoveries, healthBaselineQuantile) {
			continue
		}
		evidence := Evidence{Reason: attempts[0].Recovery, Counts: map[string]int{"recoveries_30m": len(attempts)}}
		for _, a := range attempts {
			evidence.AttemptIDs = append(evidence.AttemptIDs, a.ID)
		}
		out = append(out, NewFinding("recovery_loop", "instance", "work_item", attempts[0].Item, "The same checkpoint recovery reason is recurring.", "The runner operator inspects the retained checkpoint and recovery reason.", []string{p.ID}, evidence))
	}
	return out
}

func healthStallFindings(now time.Time, p RateProject, b RateBaseline) []Finding {
	if p.ResidencePartial {
		return nil
	}
	out := []Finding{}
	for _, t := range p.Timelines {
		if t.Issue.Partial || t.Issue.HumanAssigned || !slices.Contains([]string{"In Progress", "Rework", "Merging"}, t.State) {
			continue
		}
		last := t.Entered
		attempt := ""
		for _, a := range p.Attempts {
			if a.Item == t.Issue.ID && !a.Heartbeat.After(now) && a.Heartbeat.After(last) {
				last, attempt = a.Heartbeat, a.ID
			}
		}
		threshold, reason := healthStallMinimum.Seconds(), healthAbsoluteFloor
		if len(b.Lanes[t.State]) >= BaselineSamples {
			threshold, reason = min(healthStallMaximum.Seconds(), max(healthStallMinimum.Seconds(), healthStallMultiplier*healthQuantile(b.Lanes[t.State], healthBaselineQuantile))), ""
		}
		if last.IsZero() || now.Sub(last).Seconds() <= threshold {
			continue
		}
		evidence := Evidence{Reason: reason, Values: map[string]float64{"heartbeat_gap_seconds": now.Sub(last).Seconds(), "threshold_seconds": threshold}}
		if attempt != "" {
			evidence.AttemptIDs = []string{attempt}
		}
		out = append(out, NewFinding("stalled_active_item", "flow", "work_item", t.Issue.ID, fmt.Sprintf("The active item has no recent attempt heartbeat in %s.", t.State), "The project operator inspects the active attempt and lane residence.", []string{p.ID}, evidence))
	}
	return out
}

func healthConflictFinding(now time.Time, p RateProject, b RateBaseline) (Finding, bool) {
	total, conflicts := [2]int{}, [2]int{}
	evidence := Evidence{Values: map[string]float64{}}
	for _, a := range p.Attempts {
		if !a.Landing || !healthInWindow(a.LandingAt, now.Add(-LongWindow), now) {
			continue
		}
		total[1]++
		if a.Conflict {
			conflicts[1]++
			evidence.AttemptIDs = append(evidence.AttemptIDs, a.ID)
		}
		if healthInWindow(a.LandingAt, now.Add(-healthShortWindow), now) {
			total[0]++
			if a.Conflict {
				conflicts[0]++
			}
		}
	}
	short, long := float64(conflicts[0])/float64(max(1, total[0])), float64(conflicts[1])/float64(max(1, total[1]))
	evidence.Values["conflict_ratio_1h"], evidence.Values["conflict_ratio_6h"] = short, long
	evidence.Counts = map[string]int{"landings_1h": total[0], "landings_6h": total[1], "conflicts_1h": conflicts[0], "conflicts_6h": conflicts[1]}
	f := NewFinding("conflict_burn", "flow", "project", p.ID, "Landing conflicts exceed the project's usual rate in both windows.", "The project operator inspects conflicting changes and landing bases.", []string{p.ID}, evidence)
	f.Severity = "watch"
	return f, len(b.ConflictShort) >= BaselineSamples && len(b.ConflictLong) >= BaselineSamples && total[0] >= healthLandingMinimum && total[1] >= healthLandingMinimum && short > max(healthConflictShort, healthQuantile(b.ConflictShort, healthBaselineQuantile)) && long > max(healthConflictLong, healthQuantile(b.ConflictLong, healthBaselineQuantile))
}

func healthCapacityFindings(now time.Time, p RateProject, b RateBaseline) []Finding {
	if len(b.Lanes["Todo"]) < BaselineSamples || p.ResidencePartial || p.Candidates == 0 {
		return nil
	}
	waits := [2][]float64{}
	depth := 0
	for _, t := range p.Timelines {
		if t.Issue.Partial || t.Issue.HumanAssigned {
			continue
		}
		if t.State == "Todo" {
			depth++
		}
		for _, span := range t.Spans {
			if span.Lane != "Todo" {
				continue
			}
			for i, width := range []time.Duration{healthShortWindow, LongWindow} {
				if span.To.After(now.Add(-width)) && !span.From.After(now) {
					waits[i] = append(waits[i], hubapi.MinTime(span.To, now).Sub(span.From).Seconds())
				}
			}
		}
	}
	short, long, p90 := healthQuantile(waits[0], healthMedianQuantile), healthQuantile(waits[1], healthMedianQuantile), healthQuantile(b.Lanes["Todo"], healthBaselineQuantile)
	if short <= p90 || long <= p90 {
		return nil
	}
	out := []Finding{}
	for _, r := range p.Runners {
		if r.FreeSlots != 0 || r.Leases == 0 || now.Sub(r.Heartbeat) >= InstanceWindow {
			continue
		}
		f := NewFinding("capacity_starvation", "capacity", "runner", r.ID, "Todo wait exceeds the project's usual duration while the runner is full.", "The runner operator reviews slot occupancy and queued work.", []string{p.ID}, Evidence{Counts: map[string]int{"queue_depth": depth, "leases": r.Leases}, Queues: map[string]QueueEvidence{p.ID: {QueueDepth: depth, ShortP50: short, LongP50: long, BaselineP90: p90}}})
		f.Severity = "watch"
		out = append(out, f)
	}
	return out
}

func healthCostFindings(p RateProject, b RateBaseline) []Finding {
	out := []Finding{}
	if len(b.Costs) < BaselineSamples {
		return out
	}
	median := healthQuantile(b.Costs, healthMedianQuantile)
	for _, t := range p.Timelines {
		cost := p.Costs[t.Issue.ID]
		if !cost.Known || cost.Cost <= healthCostMinimum || cost.Cost <= healthCostMultiplier*median {
			continue
		}
		f := NewFinding("cost_anomaly", "cost", "work_item", t.Issue.ID, "This item's spend exceeds five times the usual Done-item cost.", "The project operator reviews this item's usage and repeated attempts.", []string{p.ID}, Evidence{Values: map[string]float64{"cost_usd": cost.Cost, "baseline_median_cost_usd": median}})
		f.Severity = "watch"
		out = append(out, f)
	}
	return out
}

func healthThroughputFinding(now time.Time, p RateProject, b RateBaseline) (Finding, bool) {
	short, long, priorShort, priorLong := 0, 0, 0, 0
	for _, a := range p.Attempts {
		if !a.Landed {
			continue
		}
		if healthInWindow(a.LandingAt, now.Add(-LongWindow), now) {
			long++
		}
		if healthInWindow(a.LandingAt, now.Add(-healthShortWindow), now) {
			short++
		}
		if healthInWindow(a.LandingAt, now.Add(-BaselineWindow-LongWindow), now.Add(-BaselineWindow)) {
			priorLong++
		}
		if healthInWindow(a.LandingAt, now.Add(-BaselineWindow-healthShortWindow), now.Add(-BaselineWindow)) {
			priorShort++
		}
	}
	if b.ThroughputSamples < BaselineSamples {
		waiting := 0
		for _, t := range p.Timelines {
			if !t.Issue.Partial && !t.Issue.HumanAssigned && slices.Contains([]string{"Todo", "In Progress", "Rework", "Merging"}, t.State) && !t.Entered.IsZero() && !t.Entered.After(now.Add(-LongWindow)) {
				waiting++
			}
		}
		f := NewFinding("throughput_collapse", "flow", "project", p.ID, fmt.Sprintf("Delivery stalled. Nothing has landed in six hours while %d items have waited in Todo or active lanes for at least that long.", waiting), "The project operator inspects why ready and active work is not landing.", []string{p.ID}, Evidence{Reason: healthAbsoluteFloor, Counts: map[string]int{"landings_6h": long, "waiting_6h": waiting, "ready_work": p.Candidates}})
		return f, p.Candidates > 0 && long == 0 && waiting > 0
	}
	f := NewFinding("throughput_collapse", "flow", "project", p.ID, "Landings fell below a quarter of the same weekday-hour windows last week.", "The project operator inspects ready work and landing progress.", []string{p.ID}, Evidence{Counts: map[string]int{"landings_1h": short, "landings_6h": long, "last_week_1h": priorShort, "last_week_6h": priorLong, "ready_work": p.Candidates}})
	f.Severity = "watch"
	return f, p.Candidates > 0 && priorShort > 0 && float64(short) < healthThroughputFraction*float64(priorShort) && float64(long) < healthThroughputFraction*float64(priorLong)
}

const healthQuantilePageSize = 64

type healthQuantileChunk struct {
	values [healthQuantilePageSize]float64
	count  int
	next   *healthQuantileChunk
}

type healthQuantileRun struct {
	first, last *healthQuantileChunk
	next        *healthQuantileRun
}

type healthQuantileCursor struct {
	chunk *healthQuantileChunk
	index int
}

func (cursor *healthQuantileCursor) take() float64 {
	value := cursor.chunk.values[cursor.index]
	cursor.index++
	if cursor.index == cursor.chunk.count {
		cursor.chunk, cursor.index = cursor.chunk.next, 0
	}
	return value
}

type healthQuantileRank struct {
	low, high           int
	fraction            float64
	lowValue, highValue float64
}

type healthQuantileFold struct {
	first, last             *healthQuantileRun
	left, right             healthQuantileCursor
	output                  *healthQuantileRun
	scan                    healthQuantileCursor
	runs, count, rank       int
	median, p90             healthQuantileRank
	started, scanning, done bool
}

func (fold *healthQuantileFold) add(samples []float64) error {
	if fold.started || len(samples) > healthQuantilePageSize {
		return corestore.ErrInvalidPage
	}
	if len(samples) == 0 {
		return nil
	}
	values := slices.Clone(samples)
	slices.Sort(values)
	chunk := &healthQuantileChunk{count: len(values)}
	copy(chunk.values[:], values)
	fold.push(&healthQuantileRun{first: chunk, last: chunk})
	fold.count += len(values)
	return nil
}

func (fold *healthQuantileFold) push(run *healthQuantileRun) {
	if fold.last == nil {
		fold.first = run
	} else {
		fold.last.next = run
	}
	fold.last = run
	fold.runs++
}

func (fold *healthQuantileFold) pop() *healthQuantileRun {
	run := fold.first
	fold.first = run.next
	run.next = nil
	if fold.first == nil {
		fold.last = nil
	}
	fold.runs--
	return run
}

func (fold *healthQuantileFold) advance(budget int) (int, bool) {
	if fold.done || budget <= 0 {
		return 0, fold.done
	}
	if !fold.started {
		fold.started = true
		if fold.count == 0 {
			fold.done = true
			return 0, true
		}
		for _, target := range []struct {
			rank *healthQuantileRank
			q    float64
		}{{&fold.median, healthMedianQuantile}, {&fold.p90, healthBaselineQuantile}} {
			index := target.q * float64(fold.count-1)
			target.rank.low = int(index)
			target.rank.high = min(target.rank.low+1, fold.count-1)
			target.rank.fraction = index - float64(target.rank.low)
		}
	}
	used := 0
	for used < budget {
		if fold.scanning {
			value := fold.scan.take()
			for _, rank := range []*healthQuantileRank{&fold.median, &fold.p90} {
				if fold.rank == rank.low {
					rank.lowValue = value
				}
				if fold.rank == rank.high {
					rank.highValue = value
				}
			}
			fold.rank++
			used++
			if fold.rank > fold.p90.high {
				fold.done = true
				return used, true
			}
			continue
		}
		if fold.output == nil {
			if fold.runs == 1 {
				fold.scan = healthQuantileCursor{chunk: fold.first.first}
				fold.scanning = true
				continue
			}
			fold.left = healthQuantileCursor{chunk: fold.pop().first}
			fold.right = healthQuantileCursor{chunk: fold.pop().first}
			fold.output = &healthQuantileRun{}
		}
		if fold.left.chunk == nil && fold.right.chunk == nil {
			fold.push(fold.output)
			fold.output = nil
			continue
		}
		var value float64
		if fold.right.chunk == nil || fold.left.chunk != nil && cmp.Compare(fold.left.chunk.values[fold.left.index], fold.right.chunk.values[fold.right.index]) <= 0 {
			value = fold.left.take()
		} else {
			value = fold.right.take()
		}
		if fold.output.last == nil || fold.output.last.count == healthQuantilePageSize {
			chunk := &healthQuantileChunk{}
			if fold.output.last == nil {
				fold.output.first = chunk
			} else {
				fold.output.last.next = chunk
			}
			fold.output.last = chunk
		}
		fold.output.last.values[fold.output.last.count] = value
		fold.output.last.count++
		used++
	}
	return used, false
}

func (fold *healthQuantileFold) values() (float64, float64, bool) {
	if !fold.done {
		return 0, 0, false
	}
	value := func(rank healthQuantileRank) float64 {
		return rank.lowValue + (rank.highValue-rank.lowValue)*rank.fraction
	}
	return value(fold.median), value(fold.p90), true
}
