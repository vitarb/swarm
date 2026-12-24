package server

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

type statsKey struct {
	repoID               api.RepoIdentity
	role, harness, model string
}

type statsBucket struct {
	row       api.StatsRow
	durations []float64
	tokens    []int64
}

// Stats aggregates attempt-attributed reliability, duration, and token metrics
// across runs, grouped by canonical RepoKey (tagged distinctly from legacy or
// scratch Repo names) and optionally filtered by repo (canonical key, display
// label, or worktree basename alias) and run creation time.
func (e *Engine) Stats(repo string, since time.Time) api.StatsResponse {
	return e.StatsFiltered(repo, "", since)
}

// StatsFiltered aggregates reliability, duration, token, economics, timing,
// and Run Blackboard metrics, optionally scoped to one repo, one run ID,
// and/or runs created at or after since.
func (e *Engine) StatsFiltered(repo, runID string, since time.Time) api.StatsResponse {
	e.mu.Lock()
	defer e.mu.Unlock()

	runFilter := strings.TrimSpace(runID)
	resp := api.StatsResponse{Run: runFilter, Repo: repo, Since: since, Rows: []api.StatsRow{}}

	// Resolve --repo filters to canonical RepoIdentity values BEFORE
	// aggregation so filtering by one worktree basename includes all worktrees
	// of the same repository while keeping distinct keys separate.
	var matchedRepoIDs map[api.RepoIdentity]bool
	if filter := strings.TrimSpace(repo); filter != "" {
		var allIDs []api.RepoIdentity
		for _, rs := range e.order {
			r := rs.run
			allIDs = append(allIDs, api.RepoIdentityOf(r.Spec.Repo, r.Spec.RepoKey, r.Spec.Workspace.Scratch))
		}
		allLabels := api.DisambiguateRepoLabels(allIDs)
		matchedRepoIDs = map[api.RepoIdentity]bool{}
		// Exact canonical RepoKey match takes strict precedence so callers can
		// always disambiguate distinct repos with identical basenames.
		for _, id := range allIDs {
			if id.HasKey && id.Value == filter {
				matchedRepoIDs[id] = true
			}
		}
		if len(matchedRepoIDs) == 0 {
			for id, lbl := range allLabels {
				if lbl == filter {
					matchedRepoIDs[id] = true
				}
			}
			for _, rs := range e.order {
				r := rs.run
				if r.Spec.Repo == filter || (r.Spec.Workspace.Scratch && filter == "scratch") {
					matchedRepoIDs[api.RepoIdentityOf(r.Spec.Repo, r.Spec.RepoKey, r.Spec.Workspace.Scratch)] = true
				}
			}
		}
	}

	buckets := map[statsKey]*statsBucket{}
	bucketFor := func(k statsKey) *statsBucket {
		b := buckets[k]
		if b == nil {
			rk := ""
			if k.repoID.HasKey {
				rk = k.repoID.Value
			}
			b = &statsBucket{row: api.StatsRow{
				RepoKey: rk, Role: k.role, Tier: modelTier(k.harness, k.model), Harness: k.harness, Model: k.model,
			}}
			buckets[k] = b
		}
		return b
	}

	var (
		boardTotalBytes int
		queueWaits      []float64
		queueWaitSum    float64
		singleRun       *model.Run
		singleLastEnd   time.Time
	)
	for _, rs := range e.order {
		r := rs.run
		if runFilter != "" && string(r.ID) != runFilter {
			continue
		}
		repoID := api.RepoIdentityOf(r.Spec.Repo, r.Spec.RepoKey, r.Spec.Workspace.Scratch)
		if matchedRepoIDs != nil && !matchedRepoIDs[repoID] {
			continue
		}
		if !since.IsZero() && r.Created.Before(since) {
			continue
		}
		resp.Summary.Runs++
		if resp.Summary.Runs == 1 {
			singleRun = r
		} else {
			singleRun = nil
		}
		for _, be := range r.BoardEntries() {
			resp.Summary.BoardPosts++
			if be.Kind == model.MsgWarning {
				resp.Summary.BoardWarnings++
			}
			if be.Kind == model.MsgDecision {
				resp.Summary.BoardDecisions++
			}
			switch be.Validity {
			case model.BoardSuperseded:
				resp.Summary.BoardSuperseded++
			case model.BoardRetracted:
				resp.Summary.BoardRetracted++
			case model.BoardInvalidated:
				resp.Summary.BoardInvalidated++
			}
		}
		for _, id := range r.Order {
			t := r.Tasks[id]
			if t.Spec.Kind != model.KindAgent {
				continue
			}
			resp.Summary.Agents++
			if wasGate(t) {
				resp.Summary.Gates++
			}
			if t.Accepted != nil {
				resp.Summary.AcceptedPartial++
			}
			if t.Applied {
				resp.Summary.AppliedTasks++
			}
			execN := 0
			for _, a := range t.Attempts {
				// Skip unplaced attempts retired before ever executing on a node
				// (e.g. retargeted via update/retry while pending): they neither
				// consumed a run slot nor represent a model retry/failure.
				if a.Node == "" && a.Phase == model.PhaseFinished && a.Result != nil && a.Result.Outcome == model.OutcomeStopped {
					continue
				}
				execN++
				if execN > 1 {
					resp.Summary.Retries++
					if a.ID == t.Winner {
						resp.Summary.RetryWins++
					}
				}
				resp.Summary.Demotions += len(a.Demoted)
				if a.Phase != model.PhaseFinished || a.Result == nil {
					continue
				}
				resp.Summary.Attempts++
				spec := t.SpecAt(a.SpecRev)
				if !spec.Isolated && a.Board != nil {
					resp.Summary.BoardEligibleAttempts++
					resp.Summary.BoardExposedOmitted += a.Board.Omitted
					if len(a.Board.IDs) > 0 {
						resp.Summary.BoardExposedAttempts++
						boardTotalBytes += a.Board.Bytes
						if a.Result.Metrics.BoardRead == nil {
							resp.Summary.BoardReadUnknown++
						} else {
							resp.Summary.BoardReadInstrumented++
							if *a.Result.Metrics.BoardRead {
								resp.Summary.BoardReadObserved++
							}
						}
					}
				}
				modelName := a.ResolvedModel(spec)
				// Do not attribute an unplaced unschedulable failure to an
				// arbitrary first preference when multiple candidate models exist.
				if a.Node == "" && a.Model == "" && len(spec.Models) > 1 {
					modelName = strings.Join(spec.Models, ",")
				}
				b := bucketFor(statsKey{
					repoID:  repoID,
					role:    spec.Role,
					harness: spec.Harness,
					model:   modelName,
				})
				b.row.Attempts++
				if execN == 1 {
					b.row.FirstAttempts++
					if a.Result.Outcome == model.OutcomeDone {
						b.row.FirstDone++
					}
				}
				switch a.Result.Outcome {
				case model.OutcomeDone:
					b.row.Done++
				case model.OutcomeFailed:
					b.row.Failed++
				case model.OutcomeOOM:
					b.row.OOM++
				case model.OutcomeTimedOut:
					b.row.TimedOut++
				case model.OutcomeInputConflict:
					b.row.InputConflict++
				case model.OutcomeStopped:
					if t.Cancelled != nil {
						b.row.Cancelled++
					} else {
						b.row.Stopped++
					}
				}
				if dur := attemptDurationSeconds(a); dur >= 0 {
					b.durations = append(b.durations, dur)
				}
				if !a.Created.IsZero() {
					start := a.Started
					if start.IsZero() {
						start = a.Placed
					}
					if !start.IsZero() {
						q := max(0.0, start.Sub(a.Created).Seconds())
						queueWaits = append(queueWaits, q)
						queueWaitSum += q
					}
				}
				if singleRun != nil && !a.Finished.IsZero() && a.Finished.After(singleLastEnd) {
					singleLastEnd = a.Finished
				}
				var tokTotal int64
				if u, _, ok := api.NormalizeUsage(spec.Harness, a.Result.Usage); ok {
					b.row.TokensReported++
					tokTotal = u.Total()
					b.tokens = append(b.tokens, tokTotal)
				}
				switch b.row.Tier {
				case "local":
					resp.Summary.LocalAttempts++
					resp.Summary.LocalTokens += tokTotal
				case "cloud":
					resp.Summary.CloudAttempts++
					resp.Summary.CloudTokens += tokTotal
				}
			}
		}
	}

	if resp.Summary.Runs > 0 {
		resp.Summary.AvgAgents = round2(float64(resp.Summary.Agents) / float64(resp.Summary.Runs))
	}
	if len(queueWaits) > 0 {
		slices.Sort(queueWaits)
		resp.Summary.QueueWaitMedSeconds = round2(percentileFloat(queueWaits, 0.50))
		resp.Summary.QueueWaitMaxSeconds = round2(queueWaits[len(queueWaits)-1])
		resp.Summary.QueueWaitSumSeconds = round2(queueWaitSum)
	}
	if singleRun != nil && !singleRun.Created.IsZero() {
		if !singleLastEnd.IsZero() && singleLastEnd.After(singleRun.Created) {
			resp.Summary.WorkerSpanSeconds = round2(singleLastEnd.Sub(singleRun.Created).Seconds())
		}
		if singleRun.Closed != nil && !singleRun.Closed.Time.IsZero() && singleRun.Closed.Time.After(singleRun.Created) {
			resp.Summary.WallSeconds = round2(singleRun.Closed.Time.Sub(singleRun.Created).Seconds())
			if !singleLastEnd.IsZero() && singleRun.Closed.Time.After(singleLastEnd) {
				resp.Summary.LeadTailSeconds = round2(singleRun.Closed.Time.Sub(singleLastEnd).Seconds())
			}
		}
	}
	if resp.Summary.BoardExposedAttempts > 0 {
		resp.Summary.BoardMeanBytes = boardTotalBytes / resp.Summary.BoardExposedAttempts
	}
	if e.summaryFunnel.Requested > 0 {
		cp := e.summaryFunnel
		resp.Summary.SummaryFunnel = &cp
	}

	keys := make([]statsKey, 0, len(buckets))
	bucketIDs := make([]api.RepoIdentity, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
		bucketIDs = append(bucketIDs, k.repoID)
	}
	labels := api.DisambiguateRepoLabels(bucketIDs)
	for _, k := range keys {
		buckets[k].row.Repo = labels[k.repoID]
	}
	slices.SortFunc(keys, func(a, b statsKey) int {
		return cmp.Or(
			cmp.Compare(labels[a.repoID], labels[b.repoID]),
			cmp.Compare(a.repoID.Value, b.repoID.Value),
			cmp.Compare(a.role, b.role),
			cmp.Compare(a.harness, b.harness),
			cmp.Compare(a.model, b.model),
		)
	})
	for _, k := range keys {
		b := buckets[k]
		if len(b.durations) > 0 {
			slices.Sort(b.durations)
			b.row.MedianSeconds = round2(percentileFloat(b.durations, 0.50))
			b.row.P90Seconds = round2(percentileFloat(b.durations, 0.90))
		}
		if len(b.tokens) > 0 {
			slices.Sort(b.tokens)
			b.row.MedianTokens = medianInt64(b.tokens)
		}
		resp.Rows = append(resp.Rows, b.row)
	}
	return resp
}

func modelTier(harness, modelName string) string {
	return api.ModelLocality(harness, modelName, nil)
}

func wasGate(t *model.Task) bool {
	if t.Spec.Hold {
		return true
	}
	for i := range t.PriorSpecs {
		if t.PriorSpecs[i].Spec.Hold {
			return true
		}
	}
	return false
}

func attemptDurationSeconds(a *model.Attempt) float64 {
	if a.Result != nil && a.Result.Metrics.DurationMS > 0 {
		return float64(a.Result.Metrics.DurationMS) / 1000.0
	}
	if !a.Started.IsZero() && !a.Finished.IsZero() && !a.Finished.Before(a.Started) {
		return a.Finished.Sub(a.Started).Seconds()
	}
	if a.Result != nil {
		return float64(a.Result.Metrics.DurationMS) / 1000.0
	}
	return -1
}

func percentileFloat(sorted []float64, q float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sorted[0]
	}
	pos := q * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

func medianInt64(sorted []int64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
