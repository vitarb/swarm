package server

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

type alertAck struct {
	AckedAt          time.Time `json:"acked_at"`
	EvidenceAttempts int       `json:"evidence_attempts"`
}

func (e *Engine) restoreAlertAcks() error {
	raw, err := e.st.AlertAcks()
	if err != nil {
		return fmt.Errorf("server: restore alert acks: %w", err)
	}
	for id, b := range raw {
		var ack alertAck
		if err := json.Unmarshal(b, &ack); err != nil {
			e.log.Error("ignoring corrupt alert ack", "alert", id, "err", err)
			continue
		}
		e.alertAcks[id] = ack
	}
	return nil
}

// AckAlerts persists acknowledgements for specific finding IDs or all
// currently active high-severity alerts. If a finding later accrues additional
// evidence attempts, it automatically re-surfaces as unacked.
func (e *Engine) AckAlerts(ids []string, all bool) (api.AckAlertsResponse, error) {
	ins := e.Insights(defaultInsightsDays)
	byID := make(map[string]api.InsightFinding, len(ins.Findings))
	for _, f := range ins.Findings {
		byID[f.ID] = f
	}
	var targets []api.InsightFinding
	if all {
		for _, f := range ins.Alerts {
			targets = append(targets, f)
		}
	} else {
		for _, id := range ids {
			if id == "" {
				continue
			}
			f, ok := byID[id]
			if !ok {
				return api.AckAlertsResponse{}, fmt.Errorf("%w: unknown alert %q", model.ErrUnknown, id)
			}
			targets = append(targets, f)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	acked := make([]string, 0, len(targets))
	seen := map[string]bool{}
	for _, f := range targets {
		if seen[f.ID] {
			continue
		}
		seen[f.ID] = true
		rec := alertAck{AckedAt: now, EvidenceAttempts: f.EvidenceAttempts}
		raw, err := json.Marshal(&rec)
		if err != nil {
			return api.AckAlertsResponse{}, fmt.Errorf("server: marshal alert ack: %w", err)
		}
		if err := e.st.SaveAlertAck(f.ID, raw); err != nil {
			return api.AckAlertsResponse{}, fmt.Errorf("%w: save alert ack: %v", errStore, err)
		}
		e.alertAcks[f.ID] = rec
		acked = append(acked, f.ID)
	}
	return api.AckAlertsResponse{Acked: acked}, nil
}

// restorePlacements folds persisted _placements records for runs still loaded
// in the engine and discards orphaned entries from pruned/deleted runs.
func (e *Engine) restorePlacements() error {
	raw, err := e.st.Placements()
	if err != nil {
		return fmt.Errorf("server: restore placements: %w", err)
	}
	for id, b := range raw {
		var rec api.PlacementRecord
		if err := json.Unmarshal(b, &rec); err != nil {
			e.log.Error("ignoring corrupt placement record", "attempt", id, "err", err)
			continue
		}
		if e.runs[rec.Run] == nil {
			// Run was deleted or skipped; keep store clean for deleted runs only.
			if !e.skipped[rec.Run] {
				_ = e.st.DeletePlacement(id)
			}
			continue
		}
		e.placements[model.AttemptID(id)] = &rec
	}
	return nil
}

// recordCommittedPlacements persists decision-time placement evidence once per
// committed AttemptPlaced event. Never called on speculative reconciles or
// failed store appends.
func (e *Engine) recordCommittedPlacements(events []model.Event, recs map[model.AttemptID]*api.PlacementRecord) {
	now := e.now()
	for _, ev := range events {
		ap, ok := ev.Body.(*model.AttemptPlaced)
		if !ok {
			continue
		}
		rec := recs[ap.Attempt]
		if rec == nil {
			continue
		}
		copyRec := *rec
		copyRec.Time = now
		copyRec.PolicyRev = e.policy.Rev
		copyRec.SchedulerMode = e.policy.Scheduler.Mode
		raw, err := json.Marshal(&copyRec)
		if err != nil {
			e.log.Error("marshal placement record", "attempt", ap.Attempt, "err", err)
			continue
		}
		if err := e.st.SavePlacement(string(ap.Attempt), raw); err != nil {
			e.log.Error("persist placement record", "attempt", ap.Attempt, "err", err)
			continue
		}
		e.placements[ap.Attempt] = &copyRec
	}
}

// PlacementRecord returns a copy of the stored placement evidence for an
// attempt, if any.
func (e *Engine) PlacementRecord(id model.AttemptID) (*api.PlacementRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rec := e.placements[id]
	if rec == nil {
		return nil, false
	}
	cp := *rec
	cp.Alternatives = slices.Clone(rec.Alternatives)
	return &cp, true
}

const (
	defaultInsightsDays  = 7
	maxInsightsAlerts    = 3
	maxEvidenceCitations = 6
	staleAsOfDays        = 60
	staleGateWarnAge     = 30 * time.Minute
	staleGateHighAge     = 2 * time.Hour
)

var speedTierOrder = []string{"slow", "medium", "fast", "very_fast"}

// speedTierBounds separates slow (<40), medium ([40,100)), fast ([100,220)), very_fast (>=220).
var speedTierBounds = []float64{40, 100, 220}

func speedTierIndex(tier string) int {
	for i, name := range speedTierOrder {
		if name == tier {
			return i
		}
	}
	return -1
}

// Insights computes evidence-backed cross-session diagnostics over the
// requested day window (clamped to RetentionHours) plus at most 3 high-severity
// operational alerts.
func (e *Engine) Insights(days int) api.InsightsResponse {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.now()
	if days <= 0 {
		days = defaultInsightsDays
	}
	winDur := time.Duration(days) * 24 * time.Hour
	retHours := int(e.cfg.Retention / time.Hour)
	if e.cfg.Retention > 0 && winDur > e.cfg.Retention {
		winDur = e.cfg.Retention
		days = max(1, int(math.Ceil(winDur.Hours()/24.0)))
	}
	windowStart := now.Add(-winDur)

	resp := api.InsightsResponse{
		Days:           days,
		WindowStart:    windowStart,
		WindowEnd:      now,
		RetentionHours: retHours,
		PolicyRev:      e.policy.Rev,
		ReplayCoverage: api.ReplayCoverage{
			StoredRuns:  len(e.runs) + len(e.skipped),
			LoadedRuns:  len(e.runs),
			SkippedRuns: len(e.skipped),
		},
		Findings: []api.InsightFinding{},
	}

	// Collect observations inside [windowStart, now] in deterministic order.
	var winObs []*attemptObs
	for _, o := range e.obs.order {
		if !o.finishedAt.IsZero() && o.finishedAt.Before(windowStart) {
			continue
		}
		winObs = append(winObs, o)
	}

	var findings []api.InsightFinding
	findings = append(findings, e.detectSpeedTierCalibration(winObs, now)...)
	findings = append(findings, e.detectPinningOpportunities(winObs, now)...)
	findings = append(findings, e.detectTimeouts(winObs, now)...)
	findings = append(findings, e.detectThroughputDrift(winObs, windowStart, now)...)
	findings = append(findings, e.detectRetryAndErrorHotspots(winObs, now)...)
	findings = append(findings, e.detectBoardUnreadExposure(winObs)...)
	findings = append(findings, e.detectBoardStaleExposure(winObs)...)
	findings = append(findings, e.detectConfigAndRunHygiene(now)...)

	slices.SortFunc(findings, compareFindings)
	for i := range findings {
		if ack, ok := e.alertAcks[findings[i].ID]; ok && findings[i].EvidenceAttempts <= ack.EvidenceAttempts {
			findings[i].Acked = true
		}
	}
	resp.Findings = findings

	// Surface at most 3 unacked high-severity alerts; completely empty when healthy.
	for _, f := range findings {
		if f.Severity != "high" || f.Acked {
			continue
		}
		resp.Alerts = append(resp.Alerts, f)
		if len(resp.Alerts) >= maxInsightsAlerts {
			break
		}
	}
	return resp
}

func severityRank(s string) int {
	switch s {
	case "high":
		return 0
	case "warn":
		return 1
	default:
		return 2
	}
}

func followUpAlertRank(status string) int {
	switch status {
	case "new", "persisting":
		return 0
	case "insufficient_followup":
		return 1
	default:
		return 2
	}
}

func compareFindings(a, b api.InsightFinding) int {
	return cmp.Or(
		cmp.Compare(severityRank(a.Severity), severityRank(b.Severity)),
		cmp.Compare(followUpAlertRank(a.FollowUpStatus), followUpAlertRank(b.FollowUpStatus)),
		-cmp.Compare(a.EvidenceAttempts, b.EvidenceAttempts),
		cmp.Compare(a.Category, b.Category),
		cmp.Compare(a.ID, b.ID),
	)
}

// computeFollowUp classifies cross-session trajectory across comparable runs:
//   - "persisting": triggered in an earlier run and still triggered in a later run.
//   - "improved": triggered in an earlier run, followed by >=1 later comparable
//     run with no recurrence.
//   - "new": first triggered within the last 24h (or single latest run) with no
//     prior trigger before it.
//   - "insufficient_followup": triggered >24h ago with no later comparable run.
func computeFollowUp(allRuns []runOutcome, now time.Time) string {
	if len(allRuns) == 0 {
		return "insufficient_followup"
	}
	slices.SortFunc(allRuns, func(a, b runOutcome) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.run, b.run))
	})
	firstTrig := -1
	lastTrig := -1
	trigCount := 0
	for i, r := range allRuns {
		if r.triggered {
			if firstTrig < 0 {
				firstTrig = i
			}
			lastTrig = i
			trigCount++
		}
	}
	if firstTrig < 0 {
		return "insufficient_followup"
	}
	// Were there any comparable runs strictly after the last trigger?
	cleanAfter := 0
	for i := lastTrig + 1; i < len(allRuns); i++ {
		if !allRuns[i].triggered {
			cleanAfter++
		}
	}
	if cleanAfter > 0 {
		return "improved"
	}
	if trigCount >= 2 {
		return "persisting"
	}
	// Single triggering run, no clean comparable runs after it.
	if now.Sub(allRuns[firstTrig].at) <= 24*time.Hour {
		return "new"
	}
	return "insufficient_followup"
}

type runOutcome struct {
	run       model.RunID
	at        time.Time
	triggered bool
}

func obsStart(o *attemptObs) time.Time {
	if !o.startedAt.IsZero() {
		return o.startedAt
	}
	if !o.placedAt.IsZero() {
		return o.placedAt
	}
	if o.wallS > 0 && !o.finishedAt.IsZero() {
		return o.finishedAt.Add(-time.Duration(o.wallS * float64(time.Second)))
	}
	return o.finishedAt
}

func obsPlaced(o *attemptObs) time.Time {
	if !o.placedAt.IsZero() {
		return o.placedAt
	}
	return obsStart(o)
}

func intervalsOverlap(aStart, aEnd, bStart, bEnd time.Time) bool {
	if aStart.IsZero() || aEnd.IsZero() || bStart.IsZero() || bEnd.IsZero() {
		return false
	}
	return aStart.Before(bEnd) && bStart.Before(aEnd)
}

// concurrencyBucket classifies whether an attempt executed solo or concurrently
// with another attempt on the same (node, model).
func concurrencyBucket(o *attemptObs, all []*attemptObs) string {
	if o.harness != "pi" || o.node == "" || o.model == "" {
		return "any"
	}
	s1, e1 := obsStart(o), o.finishedAt
	for _, other := range all {
		if other.key == o.key || other.node != o.node || other.model != o.model {
			continue
		}
		if intervalsOverlap(s1, e1, obsStart(other), other.finishedAt) {
			return "concurrent"
		}
	}
	return "solo"
}

// ---- Detector 1: speed_tier_calibration -----------------------------------

func (e *Engine) detectSpeedTierCalibration(winObs []*attemptObs, now time.Time) []api.InsightFinding {
	type calKey struct {
		nodeKey       string
		harness       string
		model         string
		effort        string
		concurrency   string
		workloadClass string
	}
	type sample struct {
		obs  *attemptObs
		rate float64
	}
	groups := map[calKey][]sample{}
	totalByKey := map[calKey]int{}
	for _, o := range winObs {
		if o.scratch || o.canary || o.isManager || o.outcome != model.OutcomeDone {
			continue
		}
		nk := string(o.node)
		if o.harness != "pi" {
			nk = "cloud"
		}
		k := calKey{
			nodeKey:       nk,
			harness:       o.harness,
			model:         o.model,
			effort:        o.effort,
			concurrency:   concurrencyBucket(o, winObs),
			workloadClass: o.workloadClass,
		}
		totalByKey[k]++
		rate, ok := o.effectiveOutputTokS()
		if !ok {
			continue
		}
		groups[k] = append(groups[k], sample{obs: o, rate: rate})
	}

	keys := slices.Collect(maps.Keys(groups))
	slices.SortFunc(keys, func(a, b calKey) int {
		return cmp.Or(
			cmp.Compare(a.nodeKey, b.nodeKey),
			cmp.Compare(a.harness, b.harness),
			cmp.Compare(a.model, b.model),
			cmp.Compare(a.effort, b.effort),
			cmp.Compare(a.concurrency, b.concurrency),
			cmp.Compare(a.workloadClass, b.workloadClass),
		)
	})

	var out []api.InsightFinding
	for _, k := range keys {
		items := groups[k]
		if len(items) < 5 {
			continue
		}
		// Resolve effective configured speed_tier and its active config source.
		configuredTier, cfgSource := e.effectiveSpeedTier(k.nodeKey, k.harness, k.model)
		curIdx := speedTierIndex(configuredTier)
		if curIdx < 0 {
			continue
		}

		// Per-run rates for cross-run agreement and follow-up trajectory.
		runRates := map[model.RunID][]float64{}
		runLatest := map[model.RunID]time.Time{}
		rates := make([]float64, 0, len(items))
		for _, it := range items {
			rates = append(rates, it.rate)
			runRates[it.obs.key.run] = append(runRates[it.obs.key.run], it.rate)
			if it.obs.finishedAt.After(runLatest[it.obs.key.run]) {
				runLatest[it.obs.key.run] = it.obs.finishedAt
			}
		}
		if len(runRates) < 2 {
			continue
		}

		slices.Sort(rates)
		q25 := percentileFloat(rates, 0.25)
		med := percentileFloat(rates, 0.50)
		q75 := percentileFloat(rates, 0.75)

		// Check directional 20% hysteresis + IQR non-straddling.
		targetIdx := curIdx
		direction := ""
		var boundary float64
		var hystThresh float64

		// Promotion check: step up while median >= bound*1.20 AND q25 >= bound.
		if curIdx < len(speedTierOrder)-1 {
			upBound := speedTierBounds[curIdx]
			if med >= upBound*1.20 && q25 >= upBound {
				direction = "promote"
				boundary = upBound
				hystThresh = upBound * 1.20
				targetIdx = curIdx + 1
				for targetIdx < len(speedTierOrder)-1 {
					nextBound := speedTierBounds[targetIdx]
					if med >= nextBound*1.20 && q25 >= nextBound {
						targetIdx++
					} else {
						break
					}
				}
			}
		}
		// Demotion check: step down while median <= bound*0.80 AND q75 <= bound.
		if direction == "" && curIdx > 0 {
			loBound := speedTierBounds[curIdx-1]
			if med <= loBound*0.80 && q75 <= loBound {
				direction = "demote"
				boundary = loBound
				hystThresh = loBound * 0.80
				targetIdx = curIdx - 1
				for targetIdx > 0 {
					nextBound := speedTierBounds[targetIdx-1]
					if med <= nextBound*0.80 && q75 <= nextBound {
						targetIdx--
					} else {
						break
					}
				}
			}
		}
		if direction == "" || targetIdx == curIdx {
			continue
		}

		// Cross-run agreement: require >=2 distinct runs on the shifted side and
		// zero runs disagreeing across the boundary.
		agreeRuns := 0
		opposingRuns := 0
		var outcomes []runOutcome
		for rid, rr := range runRates {
			slices.Sort(rr)
			rmed := percentileFloat(rr, 0.50)
			var trig bool
			if direction == "promote" {
				if rmed >= hystThresh {
					agreeRuns++
					trig = true
				} else if rmed < boundary {
					opposingRuns++
				}
			} else {
				if rmed <= hystThresh {
					agreeRuns++
					trig = true
				} else if rmed > boundary {
					opposingRuns++
				}
			}
			outcomes = append(outcomes, runOutcome{run: rid, at: runLatest[rid], triggered: trig})
		}
		if agreeRuns < 2 || opposingRuns > 0 {
			continue
		}

		targetTier := speedTierOrder[targetIdx]
		sev := "info"
		if direction == "demote" {
			sev = "warn"
		}
		var rec string
		if cfgSource == "node" {
			rec = fmt.Sprintf("Advisory: update speed_tier from %q to %q in [node.model.%q] on node %s (applies on node re-registration/restart).",
				configuredTier, targetTier, k.model, k.nodeKey)
		} else {
			rec = fmt.Sprintf("Advisory: update speed_tier from %q to %q in [server.models.\"%s:%s\"] and run `swarm config reload`.",
				configuredTier, targetTier, k.harness, k.model)
		}

		var evs []api.InsightEvidence
		for _, it := range items {
			if len(evs) >= maxEvidenceCitations {
				break
			}
			evs = append(evs, api.InsightEvidence{
				Run:     it.obs.key.run,
				Attempt: it.obs.key.attempt,
				Node:    string(it.obs.node),
				Model:   it.obs.model,
				Detail:  fmt.Sprintf("%.1f eff out tok/s", it.rate),
			})
		}

		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("speed_tier_calibration:%s:%s:%s:%s:%s:%s", k.nodeKey, k.harness, k.model, k.effort, k.concurrency, k.workloadClass),
			Category:         "speed_tier_calibration",
			Severity:         sev,
			Summary:          fmt.Sprintf("%s %s:%s (%s, %s, %s) observed %.1f eff out tok/s (IQR %.1f–%.1f), suggesting speed_tier %q → %q", k.nodeKey, k.harness, k.model, k.workloadClass, k.effort, k.concurrency, med, q25, q75, configuredTier, targetTier),
			Evidence:         evs,
			EvidenceRuns:     len(runRates),
			EvidenceAttempts: len(items),
			SampleCoverage:   fmt.Sprintf("%d/%d warm leaf completions with complete tool timing across %d runs", len(items), totalByKey[k], len(runRates)),
			Caveat:           "Advisory only; effective output tok/s excludes setup and tool spans. Verify concurrency/hardware load before changing static config.",
			Recommendation:   rec,
			ConfigSource:     cfgSource,
			FollowUpStatus:   computeFollowUp(outcomes, now),
		})
	}
	return out
}

func (e *Engine) effectiveSpeedTier(nodeKey, harness, modelName string) (tier, source string) {
	if nodeKey != "cloud" {
		if ns := e.nodes[model.NodeID(nodeKey)]; ns != nil {
			if t := ns.Info.ModelSpeedTiers[modelName]; t != "" {
				return t, "node"
			}
		}
	}
	if prof, ok := e.policy.Models[harness+":"+modelName]; ok && prof.SpeedTier != "" {
		return prof.SpeedTier, "server"
	}
	return "", ""
}

// ---- Detector 2: pinning_opportunity --------------------------------------

func (e *Engine) detectPinningOpportunities(winObs []*attemptObs, now time.Time) []api.InsightFinding {
	// Index nodes known to support each (harness, model) from live registrations
	// and historical observations, plus per-node observed median wall time.
	type hmKey struct{ harness, model string }
	type nhmKey struct {
		node    model.NodeID
		harness string
		model   string
	}
	nodesForHM := map[hmKey]map[model.NodeID]bool{}
	wallsByNHM := map[nhmKey][]float64{}
	addKnown := func(n model.NodeID, h, m string) {
		if n == "" || h == "" || m == "" {
			return
		}
		k := hmKey{h, m}
		if nodesForHM[k] == nil {
			nodesForHM[k] = map[model.NodeID]bool{}
		}
		nodesForHM[k][n] = true
	}
	for _, ns := range e.nodes {
		for h, hs := range ns.Info.Harnesses {
			if !hs.Installed {
				continue
			}
			for _, m := range hs.Models {
				if !strings.HasSuffix(m, "/*") {
					addKnown(ns.ID, h, m)
				}
			}
		}
	}
	for _, o := range e.obs.order {
		if o.scratch || o.canary || o.node == "" {
			continue
		}
		addKnown(o.node, o.harness, o.model)
		if o.outcome == model.OutcomeDone && o.wallS > 0 {
			k := nhmKey{o.node, o.harness, o.model}
			wallsByNHM[k] = append(wallsByNHM[k], o.wallS)
		}
	}
	medianWall := func(n model.NodeID, h, m string) (float64, bool) {
		ws := wallsByNHM[nhmKey{n, h, m}]
		if len(ws) == 0 {
			return 0, false
		}
		cp := slices.Clone(ws)
		slices.Sort(cp)
		return percentileFloat(cp, 0.50), true
	}

	type pinGroupKey struct {
		pinnedNode model.NodeID
		altNode    model.NodeID
		harness    string
		model      string
	}
	type pinMatch struct {
		obs          *attemptObs
		confirmedFit bool
		altReason    string
	}
	matches := map[pinGroupKey][]pinMatch{}
	// Track all runs for each (harness, model) to compute follow-up status.
	allRunsByHM := map[hmKey]map[model.RunID]time.Time{}

	for _, o := range winObs {
		if o.scratch || o.canary || o.node == "" {
			continue
		}
		hmk := hmKey{o.harness, o.model}
		if allRunsByHM[hmk] == nil {
			allRunsByHM[hmk] = map[model.RunID]time.Time{}
		}
		if o.finishedAt.After(allRunsByHM[hmk][o.key.run]) {
			allRunsByHM[hmk][o.key.run] = o.finishedAt
		}
		if !o.explicitNodePin {
			continue
		}

		// Check placement record first (highest confidence).
		rec := e.placements[o.key.attempt]
		var bestAlt model.NodeID
		confirmedFit := false
		altReason := ""
		if rec != nil {
			for _, alt := range rec.Alternatives {
				if alt.Node == "" || alt.Node == o.node {
					continue
				}
				if alt.Availability == "fits_now" {
					if bestAlt == "" || e.nodePreferenceRank(alt.Node, o.harness, o.model) > e.nodePreferenceRank(bestAlt, o.harness, o.model) {
						bestAlt = alt.Node
						confirmedFit = true
						altReason = "placement record confirmed alternative was fits_now"
					}
				}
			}
		}

		// Historical / fallback check across known fleet nodes offering the same
		// (harness, model) or same run role when no Swarm overlap existed.
		if bestAlt == "" {
			candNodes := map[model.NodeID]bool{}
			for nid := range nodesForHM[hmk] {
				if nid != o.node {
					candNodes[nid] = true
				}
			}
			// Also include nodes offering any candidate model (or alias) of the same role in that run.
			if rs := e.runs[o.key.run]; rs != nil && o.role != "" {
				if rspec, ok := rs.run.Spec.Roles[o.role]; ok {
					for _, rm := range rspec.Models {
						for nid := range nodesForHM[hmKey{o.harness, rm}] {
							if nid != o.node {
								candNodes[nid] = true
							}
						}
						for _, ns := range e.nodes {
							if ns.ID == o.node {
								continue
							}
							if hs, hasH := ns.Info.Harnesses[o.harness]; hasH && hs.Installed {
								if resolved := hs.Aliases[rm]; resolved != "" {
									candNodes[ns.ID] = true
								}
							}
						}
					}
				}
			}
			for nid := range candNodes {
				if e.nodeHadSwarmOverlap(nid, o.harness, obsPlaced(o), o.finishedAt, o.key) {
					continue
				}
				// Verify alternative is genuinely faster or higher priority (never
				// suggest moving off a faster/higher-priority node onto a slower one
				// merely because a short-timeout task timed out).
				if !e.nodeIsFasterOrHigherPriority(nid, o.node, o.harness, o.model, medianWall) {
					continue
				}
				if bestAlt == "" || e.nodePreferenceRank(nid, o.harness, o.model) > e.nodePreferenceRank(bestAlt, o.harness, o.model) {
					bestAlt = nid
					altReason = "no overlapping Swarm occupancy on faster/higher-priority node"
				}
			}
		}
		if bestAlt == "" {
			continue
		}
		gk := pinGroupKey{pinnedNode: o.node, altNode: bestAlt, harness: o.harness, model: o.model}
		matches[gk] = append(matches[gk], pinMatch{obs: o, confirmedFit: confirmedFit, altReason: altReason})
	}

	keys := slices.Collect(maps.Keys(matches))
	slices.SortFunc(keys, func(a, b pinGroupKey) int {
		return cmp.Or(cmp.Compare(a.pinnedNode, b.pinnedNode), cmp.Compare(a.altNode, b.altNode), cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model))
	})

	var out []api.InsightFinding
	for _, k := range keys {
		ms := matches[k]
		anyConfirmed := false
		trigRuns := map[model.RunID]bool{}
		var evs []api.InsightEvidence
		for _, m := range ms {
			trigRuns[m.obs.key.run] = true
			if m.confirmedFit {
				anyConfirmed = true
			}
			if len(evs) < maxEvidenceCitations {
				evs = append(evs, api.InsightEvidence{
					Run:     m.obs.key.run,
					Attempt: m.obs.key.attempt,
					Node:    string(m.obs.node),
					Model:   m.obs.model,
					Detail:  fmt.Sprintf("pinned to %s (wall=%.0fs, %s); %s idle", k.pinnedNode, m.obs.wallS, m.obs.outcome, k.altNode),
				})
			}
		}
		var outcomes []runOutcome
		for rid, at := range allRunsByHM[hmKey{k.harness, k.model}] {
			outcomes = append(outcomes, runOutcome{run: rid, at: at, triggered: trigRuns[rid]})
		}
		caveat := fmt.Sprintf("Historical replay without _placements record: non-Swarm external load on %s during those timestamps is unknown.", k.altNode)
		if anyConfirmed {
			caveat = fmt.Sprintf("Confirmed via decision-time _placements record that %s was fits_now at placement time.", k.altNode)
		}
		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("pinning_opportunity:%s:%s:%s:%s", k.pinnedNode, k.altNode, k.harness, k.model),
			Category:         "pinning_opportunity",
			Severity:         "warn",
			Summary:          fmt.Sprintf("%d explicit placement.node pin(s) to %s for %s:%s while %s had no conflicting Swarm occupancy", len(ms), k.pinnedNode, k.harness, k.model, k.altNode),
			Evidence:         evs,
			EvidenceRuns:     len(trigRuns),
			EvidenceAttempts: len(ms),
			SampleCoverage:   fmt.Sprintf("%d pinned attempt(s) across %d run(s)", len(ms), len(trigRuns)),
			Caveat:           caveat,
			Recommendation:   fmt.Sprintf("Drop task-level placement.node=%q so Swarm can schedule across %s and %s based on live readiness and capacity.", k.pinnedNode, k.altNode, k.pinnedNode),
			ConfigSource:     "run",
			FollowUpStatus:   computeFollowUp(outcomes, now),
		})
	}
	return out
}

func (e *Engine) nodeHadSwarmOverlap(nid model.NodeID, harness string, start, end time.Time, self obsKey) bool {
	for _, o := range e.obs.order {
		if o.key == self || o.node != nid {
			continue
		}
		// Local Pi GPU capacity is unaffected by cloud CLI tasks (agy/codex/claude)
		// running concurrently on the same host.
		if harness == "pi" && o.harness != "pi" {
			continue
		}
		if intervalsOverlap(start, end, obsPlaced(o), o.finishedAt) {
			return true
		}
	}
	return false
}

func (e *Engine) nodePreferenceRank(nid model.NodeID, harness, modelName string) int {
	score := 0
	if ns := e.nodes[nid]; ns != nil {
		score += ns.Info.Priority * 100
		if t := ns.Info.ModelSpeedTiers[modelName]; t != "" {
			score += (speedTierIndex(t) + 1) * 10
		}
	}
	_ = harness
	return score
}

func (e *Engine) nodeIsFasterOrHigherPriority(alt, pinned model.NodeID, harness, modelName string, medianWall func(model.NodeID, string, string) (float64, bool)) bool {
	if altNS, pinNS := e.nodes[alt], e.nodes[pinned]; altNS != nil && pinNS != nil {
		if altNS.Info.Priority > pinNS.Info.Priority {
			return true
		}
		at := speedTierIndex(altNS.Info.ModelSpeedTiers[modelName])
		pt := speedTierIndex(pinNS.Info.ModelSpeedTiers[modelName])
		if at > pt && at >= 0 && pt >= 0 {
			return true
		}
	}
	if aw, okA := medianWall(alt, harness, modelName); okA {
		if pw, okP := medianWall(pinned, harness, modelName); okP && aw < pw*0.85 {
			return true
		}
	}
	// If alt is registered live and pinned isn't (or alt has priority > 0 and pinned has none):
	if altNS := e.nodes[alt]; altNS != nil && altNS.Info.Priority > 0 {
		if pinNS := e.nodes[pinned]; pinNS == nil || altNS.Info.Priority > pinNS.Info.Priority {
			return true
		}
	}
	return false
}

// ---- Detector 3: timeout_incident & timeout_regression --------------------

func isTimeoutObs(o *attemptObs) bool {
	return o.outcome == model.OutcomeTimedOut || o.failureCode == model.FailTimeout
}

func (e *Engine) detectTimeouts(winObs []*attemptObs, now time.Time) []api.InsightFinding {
	var out []api.InsightFinding

	// 3A. Immediate incident: >=2 timeouts on (node, harness, model, stage), even
	// within a single run, strictly excluding scratch/canary attempts.
	type incKey struct {
		node    model.NodeID
		harness string
		model   string
		stage   string
	}
	incAll := map[incKey][]*attemptObs{}
	incTO := map[incKey][]*attemptObs{}
	for _, o := range winObs {
		if o.scratch || o.canary {
			continue
		}
		k := incKey{node: o.node, harness: o.harness, model: o.model, stage: o.stage}
		incAll[k] = append(incAll[k], o)
		if isTimeoutObs(o) {
			incTO[k] = append(incTO[k], o)
		}
	}
	incKeys := slices.Collect(maps.Keys(incTO))
	slices.SortFunc(incKeys, func(a, b incKey) int {
		return cmp.Or(cmp.Compare(a.node, b.node), cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model), cmp.Compare(a.stage, b.stage))
	})
	for _, k := range incKeys {
		tos := incTO[k]
		if len(tos) < 2 {
			continue
		}
		all := incAll[k]
		trigRuns := map[model.RunID]bool{}
		var evs []api.InsightEvidence
		for _, o := range tos {
			trigRuns[o.key.run] = true
			if len(evs) < maxEvidenceCitations {
				evs = append(evs, api.InsightEvidence{
					Run:     o.key.run,
					Attempt: o.key.attempt,
					Node:    string(o.node),
					Model:   o.model,
					Detail:  formatTimeoutEvidence(o, fmt.Sprintf("stage=%s, class=%s", o.stage, o.timeoutClass)),
				})
			}
		}
		runMap := map[model.RunID]*runOutcome{}
		for _, o := range all {
			ro := runMap[o.key.run]
			if ro == nil {
				ro = &runOutcome{run: o.key.run, at: o.finishedAt}
				runMap[o.key.run] = ro
			}
			if o.finishedAt.After(ro.at) {
				ro.at = o.finishedAt
			}
			if isTimeoutObs(o) {
				ro.triggered = true
			}
		}
		outcomes := make([]runOutcome, 0, len(runMap))
		for _, ro := range runMap {
			outcomes = append(outcomes, *ro)
		}
		followUp := computeFollowUp(outcomes, now)
		rate := float64(len(tos)) / float64(len(all))
		// Check whether any single run had a concentrated timeout burst (>=2 timeouts, >=25% of that run's attempts in this bucket).
		runTotal := map[model.RunID]int{}
		runTO := map[model.RunID]int{}
		for _, o := range all {
			runTotal[o.key.run]++
			if isTimeoutObs(o) {
				runTO[o.key.run]++
			}
		}
		hasBurst := false
		for rid, nTO := range runTO {
			if nTO >= 2 && float64(nTO)/float64(runTotal[rid]) >= 0.25 {
				hasBurst = true
				break
			}
		}
		sev := "warn"
		if followUp == "improved" {
			sev = "info"
		} else if rate >= 0.15 || hasBurst {
			sev = "high"
		}
		stageLabel := k.stage
		if stageLabel == "" {
			stageLabel = "default"
		}
		causeSummary, causeRec := timeoutCausalAttribution(tos)
		coverage := fmt.Sprintf("%d/%d attempts timed out across %d run(s); scratch/canary attempts excluded", len(tos), len(all), len(trigRuns))
		if causeSummary != "" {
			coverage += "; " + causeSummary
		}
		rec := fmt.Sprintf("Avoid stacking heavy %s slices on %s %s:%s, reduce per-node concurrency, or route to a faster candidate.", stageLabel, k.node, k.harness, k.model)
		if causeRec != "" {
			rec = causeRec + " " + rec
		}
		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("timeout_incident:%s:%s:%s:%s", k.node, k.harness, k.model, stageLabel),
			Category:         "timeout_incident",
			Severity:         sev,
			Summary:          fmt.Sprintf("%d timeouts on %s %s:%s (stage=%s) out of %d non-canary attempts", len(tos), k.node, k.harness, k.model, stageLabel, len(all)),
			Evidence:         evs,
			EvidenceRuns:     len(trigRuns),
			EvidenceAttempts: len(tos),
			SampleCoverage:   coverage,
			Caveat:           "Incident alert fires on >=2 timeouts even within one run; already-improved or low-rate (<15%) patterns stay warn/info so active incidents stay visible.",
			Recommendation:   rec,
			ConfigSource:     "node",
			FollowUpStatus:   followUp,
		})
	}

	// 3B. Multi-run timeout regression: requires >=2 independent runs in comparable
	// (node, harness, model, workloadClass, timeoutClass) with rate >= 25% and >= 3 attempts.
	type regKey struct {
		node          model.NodeID
		harness       string
		model         string
		workloadClass string
		timeoutClass  string
	}
	regAll := map[regKey][]*attemptObs{}
	regTO := map[regKey][]*attemptObs{}
	for _, o := range winObs {
		if o.scratch || o.canary {
			continue
		}
		k := regKey{node: o.node, harness: o.harness, model: o.model, workloadClass: o.workloadClass, timeoutClass: o.timeoutClass}
		regAll[k] = append(regAll[k], o)
		if isTimeoutObs(o) {
			regTO[k] = append(regTO[k], o)
		}
	}
	regKeys := slices.Collect(maps.Keys(regTO))
	slices.SortFunc(regKeys, func(a, b regKey) int {
		return cmp.Or(cmp.Compare(a.node, b.node), cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model), cmp.Compare(a.workloadClass, b.workloadClass), cmp.Compare(a.timeoutClass, b.timeoutClass))
	})
	for _, k := range regKeys {
		all := regAll[k]
		tos := regTO[k]
		if len(all) < 3 {
			continue
		}
		trigRuns := map[model.RunID]bool{}
		for _, o := range tos {
			trigRuns[o.key.run] = true
		}
		if len(trigRuns) < 2 {
			continue
		}
		rate := float64(len(tos)) / float64(len(all))
		if rate < 0.25 {
			continue
		}
		sev := "warn"
		if rate >= 0.50 {
			sev = "high"
		}
		var evs []api.InsightEvidence
		for _, o := range tos {
			if len(evs) >= maxEvidenceCitations {
				break
			}
			evs = append(evs, api.InsightEvidence{
				Run:     o.key.run,
				Attempt: o.key.attempt,
				Node:    string(o.node),
				Model:   o.model,
				Detail:  formatTimeoutEvidence(o, fmt.Sprintf("%s/%s", k.workloadClass, k.timeoutClass)),
			})
		}
		runMap := map[model.RunID]*runOutcome{}
		for _, o := range all {
			ro := runMap[o.key.run]
			if ro == nil {
				ro = &runOutcome{run: o.key.run, at: o.finishedAt}
				runMap[o.key.run] = ro
			}
			if o.finishedAt.After(ro.at) {
				ro.at = o.finishedAt
			}
			if isTimeoutObs(o) {
				ro.triggered = true
			}
		}
		outcomes := make([]runOutcome, 0, len(runMap))
		for _, ro := range runMap {
			outcomes = append(outcomes, *ro)
		}
		causeSummary, causeRec := timeoutCausalAttribution(tos)
		coverage := fmt.Sprintf("%d timeouts / %d comparable attempts across %d independent runs (scratch/canary excluded)", len(tos), len(all), len(trigRuns))
		if causeSummary != "" {
			coverage += "; " + causeSummary
		}
		rec := causeRec
		if rec == "" {
			rec = fmt.Sprintf("Inspect timeout evidence on %s %s:%s (%s) before raising timeouts or lowering [node.model.%q] max_concurrent.", k.node, k.harness, k.model, k.workloadClass, k.model)
		}
		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("timeout_regression:%s:%s:%s:%s:%s", k.node, k.harness, k.model, k.workloadClass, k.timeoutClass),
			Category:         "timeout_regression",
			Severity:         sev,
			Summary:          fmt.Sprintf("%.0f%% timeout rate (%d/%d) across %d runs on %s %s:%s (%s, timeout=%s)", rate*100, len(tos), len(all), len(trigRuns), k.node, k.harness, k.model, k.workloadClass, k.timeoutClass),
			Evidence:         evs,
			EvidenceRuns:     len(trigRuns),
			EvidenceAttempts: len(tos),
			SampleCoverage:   coverage,
			Caveat:           "Grouped strictly by (workload_class, timeout_class); scratch and canary probes are excluded. Tool-time ratios are only calculated when tool_timing_complete=true.",
			Recommendation:   rec,
			ConfigSource:     "node",
			FollowUpStatus:   computeFollowUp(outcomes, now),
		})
	}
	return out
}

func formatTimeoutEvidence(o *attemptObs, tag string) string {
	parts := []string{fmt.Sprintf("timeout after %.0fs (%s, attempt #%d)", o.wallS, tag, o.attemptN)}
	if o.firstEventMS != nil && *o.firstEventMS > 0 {
		parts = append(parts, fmt.Sprintf("first_event=%.1fs", float64(*o.firstEventMS)/1000.0))
	}
	if o.hasAgentTiming {
		if o.toolTimingComplete && o.hasToolTiming {
			parts = append(parts, fmt.Sprintf("agent=%.0fs tool=%.0fs (%.0f%%)", o.agentS, o.toolS, 100*o.toolS/max(1.0, o.agentS)))
		} else {
			parts = append(parts, fmt.Sprintf("agent=%.0fs tool_timing=incomplete", o.agentS))
		}
	}
	if o.toolCalls > 0 || o.toolErrors > 0 {
		parts = append(parts, fmt.Sprintf("tools=%d err=%d", o.toolCalls, o.toolErrors))
	}
	if o.partial {
		parts = append(parts, "partial_telemetry")
	}
	return strings.Join(parts, ", ")
}

func timeoutCausalAttribution(tos []*attemptObs) (summary, rec string) {
	var startupSilent, toolBound, errorChurn, modelBound, incomplete int
	for _, o := range tos {
		if o.firstEventMS != nil && *o.firstEventMS >= 30_000 && o.toolCalls <= 1 {
			startupSilent++
			continue
		}
		if o.toolErrors >= 3 {
			errorChurn++
		}
		if o.toolTimingComplete && o.hasAgentTiming && o.hasToolTiming && o.agentS > 0 {
			ratio := o.toolS / o.agentS
			switch {
			case ratio >= 0.60:
				toolBound++
			case ratio <= 0.25:
				modelBound++
			}
		} else {
			incomplete++
		}
	}
	var buckets []string
	if startupSilent > 0 {
		buckets = append(buckets, fmt.Sprintf("%d startup-silence", startupSilent))
	}
	if toolBound > 0 {
		buckets = append(buckets, fmt.Sprintf("%d tool-bound", toolBound))
	}
	if errorChurn > 0 {
		buckets = append(buckets, fmt.Sprintf("%d tool-error-churn", errorChurn))
	}
	if modelBound > 0 {
		buckets = append(buckets, fmt.Sprintf("%d model-throughput-bound", modelBound))
	}
	if incomplete > 0 {
		buckets = append(buckets, fmt.Sprintf("%d incomplete-timing", incomplete))
	}
	if len(buckets) > 0 {
		summary = "causal breakdown: " + strings.Join(buckets, ", ")
	}
	switch {
	case startupSilent >= len(tos)/2 && startupSilent > 0:
		rec = "Investigate harness startup latency or local inference readiness before adjusting task timeouts."
	case toolBound >= len(tos)/2 && toolBound > 0:
		rec = "Most measured agent time was spent inside tools; inspect long build/test commands and narrow sandbox verification."
	case errorChurn >= len(tos)/2 && errorChurn > 0:
		rec = "Repeated tool errors preceded timeouts; inspect failing commands and clarify task instructions."
	case modelBound >= len(tos)/2 && modelBound > 0:
		rec = "Little time was spent in tools relative to agent duration; examine model throughput, concurrency, and task decomposition."
	case incomplete == len(tos):
		rec = "Timing telemetry was incomplete across timed-out attempts; inspect agent logs directly for attribution."
	}
	return summary, rec
}

// ---- Detector 6: board_unread_exposure & board_stale_exposure -------------

func (e *Engine) detectBoardUnreadExposure(winObs []*attemptObs) []api.InsightFinding {
	type key struct {
		harness       string
		model         string
		workloadClass string
	}
	grouped := map[key][]*attemptObs{}
	for _, o := range winObs {
		if o.scratch || o.canary || o.infraError || !o.hasBoardExposure || o.boardExposedCount == 0 || o.boardRead == nil {
			continue
		}
		k := key{harness: o.harness, model: o.model, workloadClass: o.workloadClass}
		grouped[k] = append(grouped[k], o)
	}
	keys := slices.Collect(maps.Keys(grouped))
	slices.SortFunc(keys, func(a, b key) int {
		// Prioritize downstream acceptance tasks first.
		aAcc, bAcc := a.workloadClass == "accept", b.workloadClass == "accept"
		if aAcc != bAcc {
			if aAcc {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model), cmp.Compare(a.workloadClass, b.workloadClass))
	})
	var out []api.InsightFinding
	for _, k := range keys {
		all := grouped[k]
		if len(all) < 8 {
			continue
		}
		runs := map[model.RunID]bool{}
		var unread []*attemptObs
		unreadDecisions := 0
		for _, o := range all {
			runs[o.key.run] = true
			if !*o.boardRead {
				unread = append(unread, o)
				if o.boardHasDecisionOrWarn {
					unreadDecisions++
				}
			}
		}
		if len(runs) < 3 {
			continue
		}
		readRate := float64(len(all)-len(unread)) / float64(len(all))
		if readRate >= 0.25 {
			continue
		}
		var evs []api.InsightEvidence
		for _, o := range unread {
			if len(evs) >= maxEvidenceCitations {
				break
			}
			evs = append(evs, api.InsightEvidence{
				Run:     o.key.run,
				Attempt: o.key.attempt,
				Node:    string(o.node),
				Model:   o.model,
				Detail:  fmt.Sprintf("%d board entries (%d B) materialized without observed read", o.boardExposedCount, o.boardExposedBytes),
			})
		}
		decNote := ""
		if unreadDecisions > 0 {
			decNote = fmt.Sprintf(" (%d included Lead decisions or warnings)", unreadDecisions)
		}
		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("board_unread_exposure:%s:%s:%s", k.harness, k.model, k.workloadClass),
			Category:         "board_unread_exposure",
			Severity:         "info",
			Summary:          fmt.Sprintf("%d of %d %s attempts on %s:%s received /inputs/_board.md without an observed read%s", len(unread), len(all), k.workloadClass, k.harness, k.model, decNote),
			Evidence:         evs,
			EvidenceRuns:     len(runs),
			EvidenceAttempts: len(unread),
			SampleCoverage:   fmt.Sprintf("%.0f%% observed read rate across %d instrumented exposures in %d runs (unknown/partial telemetry and infra errors excluded)", readRate*100, len(all), len(runs)),
			Caveat:           "Measures recognized read-tool and direct shell reads of /inputs/_board.md; indirect scripts or unrecognized tools are unobserved.",
			Recommendation:   fmt.Sprintf("Review %s prompt orientation and read-tool coverage on %s:%s before expanding Board exposure.", k.workloadClass, k.harness, k.model),
			ConfigSource:     "flow",
		})
	}
	return out
}

func (e *Engine) detectBoardStaleExposure(winObs []*attemptObs) []api.InsightFinding {
	var stale []*attemptObs
	runs := map[model.RunID]bool{}
	acceptCount := 0
	for _, o := range winObs {
		if o.scratch || o.canary || o.boardStaleExposureCount == 0 {
			continue
		}
		stale = append(stale, o)
		runs[o.key.run] = true
		if o.workloadClass == "accept" {
			acceptCount++
		}
	}
	if len(stale) == 0 {
		return nil
	}
	sev := "info"
	if len(runs) >= 2 || acceptCount >= 2 {
		sev = "warn"
	}
	var evs []api.InsightEvidence
	for _, o := range stale {
		if len(evs) >= maxEvidenceCitations {
			break
		}
		srcInfo := ""
		if len(o.boardStaleSources) > 0 {
			parts := make([]string, len(o.boardStaleSources))
			for i, a := range o.boardStaleSources {
				parts[i] = string(a)
			}
			srcInfo = " from " + strings.Join(parts, ",")
		}
		evs = append(evs, api.InsightEvidence{
			Run:     o.key.run,
			Attempt: o.key.attempt,
			Node:    string(o.node),
			Model:   o.model,
			Detail:  fmt.Sprintf("%d exposed board entries invalidated/retracted while %s was running%s", o.boardStaleExposureCount, o.workloadClass, srcInfo),
		})
	}
	return []api.InsightFinding{{
		ID:               "board_stale_exposure",
		Category:         "board_stale_exposure",
		Severity:         sev,
		Summary:          fmt.Sprintf("%d attempt(s) across %d run(s) executed with Board entries that were invalidated or retracted mid-flight (%d acceptance)", len(stale), len(runs), acceptCount),
		Evidence:         evs,
		EvidenceRuns:     len(runs),
		EvidenceAttempts: len(stale),
		SampleCoverage:   fmt.Sprintf("%d affected consumers across %d unique run(s) (scratch/canary excluded)", len(stale), len(runs)),
		Caveat:           "Flags consumers whose startup BoardExposure.IDs included an entry later retracted or invalidated before the consumer finished.",
		Recommendation:   "Use `message_agent(to: \"board\", kind: \"retraction\", supersedes: ID, notify_active: true)` or supersede entries promptly when corrections affect running consumers.",
		ConfigSource:     "flow",
	}}
}

// ---- Detector 4: throughput_drift -----------------------------------------

func (e *Engine) detectThroughputDrift(winObs []*attemptObs, windowStart, now time.Time) []api.InsightFinding {
	if now.Sub(windowStart) <= 24*time.Hour {
		return nil
	}
	recentCut := now.Add(-24 * time.Hour)
	type driftKey struct {
		nodeKey       string
		harness       string
		model         string
		effort        string
		workloadClass string
	}
	type windowBuckets struct {
		recentEff []*attemptObs
		priorEff  []*attemptObs
		recentRaw []*attemptObs
		priorRaw  []*attemptObs
	}
	groups := map[driftKey]*windowBuckets{}
	for _, o := range winObs {
		if o.scratch || o.canary || o.isManager || o.outcome != model.OutcomeDone || o.partial {
			continue
		}
		nk := string(o.node)
		if o.harness != "pi" {
			nk = "cloud"
		}
		k := driftKey{nodeKey: nk, harness: o.harness, model: o.model, effort: o.effort, workloadClass: o.workloadClass}
		wb := groups[k]
		if wb == nil {
			wb = &windowBuckets{}
			groups[k] = wb
		}
		isRecent := !o.finishedAt.Before(recentCut)
		if _, ok := o.effectiveOutputTokS(); ok {
			if isRecent {
				wb.recentEff = append(wb.recentEff, o)
			} else {
				wb.priorEff = append(wb.priorEff, o)
			}
		}
		if _, ok := o.rawOutputTokS(); ok {
			if isRecent {
				wb.recentRaw = append(wb.recentRaw, o)
			} else {
				wb.priorRaw = append(wb.priorRaw, o)
			}
		}
	}

	keys := slices.Collect(maps.Keys(groups))
	slices.SortFunc(keys, func(a, b driftKey) int {
		return cmp.Or(cmp.Compare(a.nodeKey, b.nodeKey), cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model), cmp.Compare(a.effort, b.effort), cmp.Compare(a.workloadClass, b.workloadClass))
	})

	var out []api.InsightFinding
	for _, k := range keys {
		wb := groups[k]
		var recObs, priObs []*attemptObs
		usedEffective := false
		if len(wb.recentEff) >= 3 && len(wb.priorEff) >= 3 {
			recObs, priObs = wb.recentEff, wb.priorEff
			usedEffective = true
		} else if len(wb.recentRaw) >= 3 && len(wb.priorRaw) >= 3 {
			recObs, priObs = wb.recentRaw, wb.priorRaw
		} else {
			continue
		}
		extract := func(list []*attemptObs) []float64 {
			vals := make([]float64, 0, len(list))
			for _, o := range list {
				if usedEffective {
					if r, ok := o.effectiveOutputTokS(); ok {
						vals = append(vals, r)
					}
				} else {
					if r, ok := o.rawOutputTokS(); ok {
						vals = append(vals, r)
					}
				}
			}
			slices.Sort(vals)
			return vals
		}
		recVals := extract(recObs)
		priVals := extract(priObs)
		if len(recVals) < 3 || len(priVals) < 3 {
			continue
		}
		recMed := percentileFloat(recVals, 0.50)
		priMed := percentileFloat(priVals, 0.50)
		if priMed <= 0 {
			continue
		}
		drop := (priMed - recMed) / priMed
		if drop < 0.30 {
			continue
		}
		sev := "warn"
		if drop >= 0.50 {
			sev = "high"
		}
		runs := map[model.RunID]bool{}
		var evs []api.InsightEvidence
		for _, o := range recObs {
			runs[o.key.run] = true
			if len(evs) < maxEvidenceCitations {
				var r float64
				if usedEffective {
					r, _ = o.effectiveOutputTokS()
				} else {
					r, _ = o.rawOutputTokS()
				}
				evs = append(evs, api.InsightEvidence{
					Run:     o.key.run,
					Attempt: o.key.attempt,
					Node:    string(o.node),
					Model:   o.model,
					Detail:  fmt.Sprintf("recent 24h: %.1f tok/s (prior baseline %.1f)", r, priMed),
				})
			}
		}
		metricLabel := "effective output tok/s (tool+setup excluded)"
		caveat := "Compares non-overlapping last 24h vs prior retention window on identical (node, model, effort, workload_class)."
		if !usedEffective {
			metricLabel = "raw output tok/s"
			caveat += " Fell back to raw wall-time tok/s due to <3 complete tool-timing samples."
		}
		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("throughput_drift:%s:%s:%s:%s:%s", k.nodeKey, k.harness, k.model, k.effort, k.workloadClass),
			Category:         "throughput_drift",
			Severity:         sev,
			Summary:          fmt.Sprintf("%s %s:%s (%s, %s) %s dropped %.0f%% in last 24h (%.1f vs prior %.1f tok/s)", k.nodeKey, k.harness, k.model, k.workloadClass, k.effort, metricLabel, drop*100, recMed, priMed),
			Evidence:         evs,
			EvidenceRuns:     len(runs),
			EvidenceAttempts: len(recObs),
			SampleCoverage:   fmt.Sprintf("%d recent 24h vs %d prior comparable attempts", len(recObs), len(priObs)),
			Caveat:           caveat,
			Recommendation:   fmt.Sprintf("Check host thermal/GPU contention or upstream API latency for %s %s:%s; adjust speed_tier if sustained.", k.nodeKey, k.harness, k.model),
			ConfigSource:     "server",
			FollowUpStatus:   "new",
		})
	}
	return out
}

// ---- Detector 5: retry_and_error_hotspot ----------------------------------

func (e *Engine) detectRetryAndErrorHotspots(winObs []*attemptObs, now time.Time) []api.InsightFinding {
	var out []api.InsightFinding

	// 5A. Retries/replacements/manual escalations separated explicitly per (node, harness, model).
	type retryKey struct {
		node    model.NodeID
		harness string
		model   string
	}
	type retryStats struct {
		total      int
		infraRetry []*attemptObs
		lostRep    []*attemptObs
		manualEsc  []*attemptObs
		all        []*attemptObs
	}
	byRetry := map[retryKey]*retryStats{}
	for _, o := range winObs {
		if o.scratch || o.canary {
			continue
		}
		k := retryKey{node: o.node, harness: o.harness, model: o.model}
		st := byRetry[k]
		if st == nil {
			st = &retryStats{}
			byRetry[k] = st
		}
		st.total++
		st.all = append(st.all, o)
		switch o.cause {
		case model.CauseRetry:
			st.infraRetry = append(st.infraRetry, o)
		case model.CauseLost:
			st.lostRep = append(st.lostRep, o)
		case model.CauseManual:
			st.manualEsc = append(st.manualEsc, o)
		}
	}
	rKeys := slices.Collect(maps.Keys(byRetry))
	slices.SortFunc(rKeys, func(a, b retryKey) int {
		return cmp.Or(cmp.Compare(a.node, b.node), cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model))
	})
	for _, k := range rKeys {
		st := byRetry[k]
		autoCount := len(st.infraRetry) + len(st.lostRep)
		if autoCount >= 3 {
			combined := append(slices.Clone(st.infraRetry), st.lostRep...)
			runs := map[model.RunID]bool{}
			var evs []api.InsightEvidence
			for _, o := range combined {
				runs[o.key.run] = true
				if len(evs) < maxEvidenceCitations {
					evs = append(evs, api.InsightEvidence{
						Run:     o.key.run,
						Attempt: o.key.attempt,
						Node:    string(o.node),
						Model:   o.model,
						Detail:  fmt.Sprintf("cause=%s outcome=%s", o.cause, o.outcome),
					})
				}
			}
			runMap := map[model.RunID]*runOutcome{}
			for _, o := range st.all {
				ro := runMap[o.key.run]
				if ro == nil {
					ro = &runOutcome{run: o.key.run, at: o.finishedAt}
					runMap[o.key.run] = ro
				}
				if o.finishedAt.After(ro.at) {
					ro.at = o.finishedAt
				}
				if o.cause == model.CauseRetry || o.cause == model.CauseLost {
					ro.triggered = true
				}
			}
			outcomes := make([]runOutcome, 0, len(runMap))
			for _, ro := range runMap {
				outcomes = append(outcomes, *ro)
			}
			sev := "warn"
			if autoCount >= 5 {
				sev = "high"
			}
			out = append(out, api.InsightFinding{
				ID:               fmt.Sprintf("retry_hotspot:infra:%s:%s:%s", k.node, k.harness, k.model),
				Category:         "retry_and_error_hotspot",
				Severity:         sev,
				Summary:          fmt.Sprintf("%d automatic retries/replacements on %s %s:%s (%d infra retries, %d lost replacements; %d manual escalations separate)", autoCount, k.node, k.harness, k.model, len(st.infraRetry), len(st.lostRep), len(st.manualEsc)),
				Evidence:         evs,
				EvidenceRuns:     len(runs),
				EvidenceAttempts: autoCount,
				SampleCoverage:   fmt.Sprintf("%d/%d attempts on %s %s:%s", autoCount, st.total, k.node, k.harness, k.model),
				Caveat:           "Automatic infra retries and lost replacements are tracked separately from operator manual escalations.",
				Recommendation:   fmt.Sprintf("Inspect node logs and harness health on %s for %s:%s to fix recurring infra failures.", k.node, k.harness, k.model),
				ConfigSource:     "node",
				FollowUpStatus:   computeFollowUp(outcomes, now),
			})
		}
		if len(st.manualEsc) >= 3 {
			runs := map[model.RunID]bool{}
			var evs []api.InsightEvidence
			for _, o := range st.manualEsc {
				runs[o.key.run] = true
				if len(evs) < maxEvidenceCitations {
					evs = append(evs, api.InsightEvidence{
						Run:     o.key.run,
						Attempt: o.key.attempt,
						Node:    string(o.node),
						Model:   o.model,
						Detail:  fmt.Sprintf("manual retry/escalation (attempt #%d, outcome=%s)", o.attemptN, o.outcome),
					})
				}
			}
			out = append(out, api.InsightFinding{
				ID:               fmt.Sprintf("retry_hotspot:manual:%s:%s:%s", k.node, k.harness, k.model),
				Category:         "retry_and_error_hotspot",
				Severity:         "info",
				Summary:          fmt.Sprintf("%d manual escalations/retries targeting %s %s:%s", len(st.manualEsc), k.node, k.harness, k.model),
				Evidence:         evs,
				EvidenceRuns:     len(runs),
				EvidenceAttempts: len(st.manualEsc),
				SampleCoverage:   fmt.Sprintf("%d/%d attempts on %s %s:%s", len(st.manualEsc), st.total, k.node, k.harness, k.model),
				Caveat:           "Manual escalations reflect Lead retry choices, not necessarily node or harness instability.",
				Recommendation:   "Review whether the initial role/model tier was undersized for these tasks.",
				ConfigSource:     "run",
				FollowUpStatus:   "new",
			})
		}
	}

	// 5B. Harness-grouped tool error rate: sum(tool_errors)/sum(tool_calls) with coverage.
	type harnessErr struct {
		totalAttempts     int
		attemptsWithCalls int
		sumCalls          int
		sumErrors         int
		highErrObs        []*attemptObs
		all               []*attemptObs
	}
	byHarness := map[string]*harnessErr{}
	for _, o := range winObs {
		if o.scratch || o.canary || o.harness == "" {
			continue
		}
		he := byHarness[o.harness]
		if he == nil {
			he = &harnessErr{}
			byHarness[o.harness] = he
		}
		he.totalAttempts++
		he.all = append(he.all, o)
		if o.toolCalls > 0 {
			he.attemptsWithCalls++
			he.sumCalls += o.toolCalls
			he.sumErrors += o.toolErrors
			if float64(o.toolErrors)/float64(o.toolCalls) >= 0.15 {
				he.highErrObs = append(he.highErrObs, o)
			}
		}
	}
	for _, h := range slices.Sorted(maps.Keys(byHarness)) {
		he := byHarness[h]
		if he.attemptsWithCalls < 3 || he.sumCalls < 20 {
			continue
		}
		errRate := float64(he.sumErrors) / float64(he.sumCalls)
		if errRate < 0.15 {
			continue
		}
		runs := map[model.RunID]bool{}
		var evs []api.InsightEvidence
		for _, o := range he.highErrObs {
			runs[o.key.run] = true
			if len(evs) < maxEvidenceCitations {
				evs = append(evs, api.InsightEvidence{
					Run:     o.key.run,
					Attempt: o.key.attempt,
					Node:    string(o.node),
					Model:   o.model,
					Detail:  fmt.Sprintf("%d/%d tool errors", o.toolErrors, o.toolCalls),
				})
			}
		}
		runMap := map[model.RunID]*runOutcome{}
		for _, o := range he.all {
			ro := runMap[o.key.run]
			if ro == nil {
				ro = &runOutcome{run: o.key.run, at: o.finishedAt}
				runMap[o.key.run] = ro
			}
			if o.finishedAt.After(ro.at) {
				ro.at = o.finishedAt
			}
			if o.toolCalls > 0 && float64(o.toolErrors)/float64(o.toolCalls) >= 0.15 {
				ro.triggered = true
			}
		}
		outcomes := make([]runOutcome, 0, len(runMap))
		for _, ro := range runMap {
			outcomes = append(outcomes, *ro)
		}
		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("tool_error_hotspot:%s", h),
			Category:         "retry_and_error_hotspot",
			Severity:         "warn",
			Summary:          fmt.Sprintf("harness %s tool error rate %.1f%% (%d errors / %d tool calls)", h, errRate*100, he.sumErrors, he.sumCalls),
			Evidence:         evs,
			EvidenceRuns:     len(runs),
			EvidenceAttempts: he.attemptsWithCalls,
			SampleCoverage:   fmt.Sprintf("%d/%d %s attempts reported tool calls", he.attemptsWithCalls, he.totalAttempts, h),
			Caveat:           "Tool errors include expected exploratory failures (missing files, failing test runs during TDD) as well as harness/sandbox friction.",
			Recommendation:   fmt.Sprintf("Inspect high-error %s attempt logs for recurring sandbox, path, or tool-schema friction.", h),
			ConfigSource:     "server",
			FollowUpStatus:   computeFollowUp(outcomes, now),
		})
	}

	// 5C. Provider safety/policy refusal hotspots (kept separate from infra/task errors).
	type refusalKey struct {
		harness string
		model   string
	}
	type refusalStats struct {
		total    int
		refusals []*attemptObs
		all      []*attemptObs
	}
	byRefusal := map[refusalKey]*refusalStats{}
	for _, o := range winObs {
		if o.scratch || o.canary || o.harness == "" {
			continue
		}
		k := refusalKey{harness: o.harness, model: o.model}
		st := byRefusal[k]
		if st == nil {
			st = &refusalStats{}
			byRefusal[k] = st
		}
		st.total++
		st.all = append(st.all, o)
		if o.failureCode == model.FailRefusal {
			st.refusals = append(st.refusals, o)
		}
	}
	refKeys := slices.Collect(maps.Keys(byRefusal))
	slices.SortFunc(refKeys, func(a, b refusalKey) int {
		return cmp.Or(cmp.Compare(a.harness, b.harness), cmp.Compare(a.model, b.model))
	})
	for _, k := range refKeys {
		st := byRefusal[k]
		if len(st.refusals) < 2 {
			continue
		}
		runs := map[model.RunID]bool{}
		var evs []api.InsightEvidence
		for _, o := range st.refusals {
			runs[o.key.run] = true
			if len(evs) < maxEvidenceCitations {
				evs = append(evs, api.InsightEvidence{
					Run:     o.key.run,
					Attempt: o.key.attempt,
					Node:    string(o.node),
					Model:   o.model,
					Detail:  "failure_code=refusal",
				})
			}
		}
		runMap := map[model.RunID]*runOutcome{}
		for _, o := range st.all {
			ro := runMap[o.key.run]
			if ro == nil {
				ro = &runOutcome{run: o.key.run, at: o.finishedAt}
				runMap[o.key.run] = ro
			}
			if o.finishedAt.After(ro.at) {
				ro.at = o.finishedAt
			}
			if o.failureCode == model.FailRefusal {
				ro.triggered = true
			}
		}
		outcomes := make([]runOutcome, 0, len(runMap))
		for _, ro := range runMap {
			outcomes = append(outcomes, *ro)
		}
		sev := "warn"
		if len(st.refusals) >= 4 {
			sev = "high"
		}
		out = append(out, api.InsightFinding{
			ID:               fmt.Sprintf("refusal_hotspot:%s:%s", k.harness, k.model),
			Category:         "retry_and_error_hotspot",
			Severity:         sev,
			Summary:          fmt.Sprintf("%d provider policy refusals on %s:%s (%d/%d attempts)", len(st.refusals), k.harness, k.model, len(st.refusals), st.total),
			Evidence:         evs,
			EvidenceRuns:     len(runs),
			EvidenceAttempts: len(st.refusals),
			SampleCoverage:   fmt.Sprintf("%d/%d attempts on %s:%s", len(st.refusals), st.total, k.harness, k.model),
			Caveat:           "Provider safety/policy refusals are tracked separately from infrastructure retries and are not automatically escalated across providers.",
			Recommendation:   fmt.Sprintf("Route security/RE or classifier-sensitive tasks away from %s:%s to a vetted alternative role or local model.", k.harness, k.model),
			ConfigSource:     "server",
			FollowUpStatus:   computeFollowUp(outcomes, now),
		})
	}
	return out
}

// ---- Detector 6: config_and_run_hygiene -----------------------------------

func (e *Engine) detectConfigAndRunHygiene(now time.Time) []api.InsightFinding {
	var out []api.InsightFinding

	// 6A. Unpriced metered models & stale as_of dates.
	for _, key := range slices.Sorted(maps.Keys(e.policy.Models)) {
		prof := e.policy.Models[key]
		if prof.Billing == "metered" && (prof.FreshInput == nil || prof.Output == nil) {
			out = append(out, api.InsightFinding{
				ID:             "hygiene:unpriced_metered:" + key,
				Category:       "config_and_run_hygiene",
				Severity:       "warn",
				Summary:        fmt.Sprintf("metered profile %q is missing fresh_input or output rate", key),
				SampleCoverage: "active [server.models] policy",
				Caveat:         "Standard basket quotes and comparable metered USD are unavailable until rates are configured.",
				Recommendation: fmt.Sprintf("Set fresh_input, cache_read, and output rates in [server.models.%q] and run `swarm config reload`.", key),
				ConfigSource:   "server",
				FollowUpStatus: "new",
			})
		}
		if prof.AsOf != "" {
			if dt, err := time.Parse("2006-01-02", prof.AsOf); err == nil {
				ageDays := int(now.Sub(dt).Hours() / 24)
				if ageDays > staleAsOfDays {
					out = append(out, api.InsightFinding{
						ID:             "hygiene:stale_as_of:" + key,
						Category:       "config_and_run_hygiene",
						Severity:       "info",
						Summary:        fmt.Sprintf("model profile %q pricing/metadata as_of=%s is %d days old", key, prof.AsOf, ageDays),
						SampleCoverage: "active [server.models] policy",
						Caveat:         "Provider pricing or speed tiers may have changed since last review.",
						Recommendation: fmt.Sprintf("Verify rates/tiers in [server.models.%q], refresh as_of, and run `swarm config reload`.", key),
						ConfigSource:   "server",
						FollowUpStatus: "new",
					})
				}
			}
		}
	}

	// 6B. Unknown GPU topology on live nodes.
	for _, ns := range sortedNodes(e.nodes) {
		if !ns.Live(now, e.cfg.Lease) {
			continue
		}
		for _, m := range slices.Sorted(maps.Keys(ns.Info.ModelTopology)) {
			topo := ns.Info.ModelTopology[m]
			if !topo.Unknown || topo.Source == "unconfigured" {
				continue
			}
			out = append(out, api.InsightFinding{
				ID:             fmt.Sprintf("hygiene:unknown_gpu_topology:%s:%s", ns.ID, m),
				Category:       "config_and_run_hygiene",
				Severity:       "warn",
				Summary:        fmt.Sprintf("node %s has unknown GPU topology for local model %q (source=%s); conservatively treated as exclusive", ns.ID, m, topo.Source),
				SampleCoverage: "live node registration",
				Caveat:         "Conservative mutual exclusion protects against VRAM OOM but may block safe parallel models on multi-GPU hosts.",
				Recommendation: fmt.Sprintf("Declare gpu_slots (or gpu_unconstrained=true) under [node.model.%q] on %s, or align its local inference profile.", m, ns.ID),
				ConfigSource:   "node",
				FollowUpStatus: "new",
			})
		}
	}

	// 6C. Replay coverage.
	if len(e.skipped) > 0 {
		total := len(e.runs) + len(e.skipped)
		caveat := "Skipped runs remain on disk outside automatic retention and are excluded from run statistics."
		if e.pruneBlocked {
			caveat += " Run pruning is suspended because at least one event log could not be read."
		}
		out = append(out, api.InsightFinding{
			ID:             "hygiene:replay_coverage",
			Category:       "config_and_run_hygiene",
			Severity:       "info",
			Summary:        fmt.Sprintf("%d/%d stored runs in events.db were skipped during replay", len(e.skipped), total),
			SampleCoverage: fmt.Sprintf("%d loaded / %d stored runs", len(e.runs), total),
			Caveat:         caveat,
			Recommendation: "Check the server log for replay errors. Back up the state directory before recovery or rollback.",
			ConfigSource:   "server",
			FollowUpStatus: "new",
		})
	}

	// 6D. Stale unattended gates using canonical Run.ReadyGate (never cancelled gates).
	for _, rs := range e.order {
		if rs.run.Status != model.StatusOpen {
			continue
		}
		for _, tid := range rs.run.Order {
			t := rs.run.Tasks[tid]
			if !rs.run.ReadyGate(t) {
				continue
			}
			readyAt := gateReadySince(rs.run, t)
			age := now.Sub(readyAt)
			if age < staleGateWarnAge {
				continue
			}
			sev := "warn"
			if age >= staleGateHighAge {
				sev = "high"
			}
			out = append(out, api.InsightFinding{
				ID:               fmt.Sprintf("hygiene:stale_gate:%s:%s", rs.id, tid),
				Category:         "config_and_run_hygiene",
				Severity:         sev,
				Summary:          fmt.Sprintf("held gate %s in open run %s has been ready and unattended for %s", tid, rs.id, age.Round(time.Minute)),
				Evidence:         []api.InsightEvidence{{Run: rs.id, Detail: fmt.Sprintf("task %s ready since %s", tid, readyAt.UTC().Format(time.RFC3339))}},
				EvidenceRuns:     1,
				EvidenceAttempts: 0,
				SampleCoverage:   "live open runs via Run.ReadyGate",
				Caveat:           "Only checks currently open runs where all gate prerequisites are already satisfied (cancelled or blocked gates are never flagged).",
				Recommendation:   fmt.Sprintf("Inspect upstream outputs and release (`swarm update %s --release --run %s`) or cancel (`swarm cancel %s --run %s`).", tid, rs.id, tid, rs.id),
				ConfigSource:     "run",
				FollowUpStatus:   "new",
			})
		}
	}

	return out
}

func gateReadySince(run *model.Run, t *model.Task) time.Time {
	ready := t.Declared
	checkDep := func(id model.TaskID) {
		dep := run.Tasks[id]
		if dep == nil {
			return
		}
		if a := run.Deciding(dep); a != nil && a.Finished.After(ready) {
			ready = a.Finished
		}
	}
	for _, id := range t.Spec.From {
		checkDep(id)
	}
	for _, id := range t.Spec.Ref {
		checkDep(id)
	}
	for _, id := range t.Spec.OptionalRef {
		checkDep(id)
	}
	return ready
}
