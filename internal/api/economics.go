package api

import (
	"math"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// StandardBasketV1Spec documents the fixed v1 reference token vector used to
// compare metered models independently of repo or task size:
// 100K fresh input + 1M cache read + 0 cache write + 20K output tokens.
const (
	StandardBasketV1Spec = "v1: 100K fresh_in + 1M cache_read + 20K out"
	basketFreshIn        = 100_000.0
	basketCacheRead      = 1_000_000.0
	basketCacheWrite     = 0.0
	basketOutput         = 20_000.0
)

// ModelProfile is the wire representation of a machine-configured operational
// 4-axis model profile ([server.models."<harness>:<canonical_selector>"]).
type ModelProfile struct {
	QualityTier string   `json:"quality_tier,omitempty"` // standard | strong | frontier | apex
	SpeedTier   string   `json:"speed_tier,omitempty"`   // slow | medium | fast | very_fast
	Billing     string   `json:"billing,omitempty"`      // local | subscription | metered | unknown
	CostTier    string   `json:"cost_tier,omitempty"`    // free | low | frontier | apex
	FreshInput  *float64 `json:"fresh_input,omitempty"`  // USD per 1M fresh input tokens
	CacheRead   *float64 `json:"cache_read,omitempty"`   // USD per 1M cache read tokens
	CacheWrite  *float64 `json:"cache_write,omitempty"`  // USD per 1M cache write tokens
	Output      *float64 `json:"output,omitempty"`       // USD per 1M output tokens
	Source      string   `json:"source,omitempty"`
	AsOf        string   `json:"as_of,omitempty"`
}

// SchedulerPolicy is the active server scheduler configuration.
type SchedulerPolicy struct {
	Mode           string  `json:"mode"`             // shadow | rank_fit | wait
	MaxWaitSeconds int     `json:"max_wait_seconds"` // policy cap on voluntary deferral
	ETAMargin      float64 `json:"eta_margin"`       // global-minimum uncertainty band
}

// SpeedTierPrior maps a coarse declarative speed tier to an ordinal generation
// speed multiplier used only as a cold-start generation prior in ETA scoring.
func SpeedTierPrior(tier string) float64 {
	switch tier {
	case "very_fast":
		return 2.0
	case "fast":
		return 1.0
	case "medium":
		return 0.5
	case "slow":
		return 0.25
	default:
		return 1.0
	}
}

// StandardBasketQuote returns the USD cost of StandardBasketV1 for a metered
// ModelProfile. Returns (nil, false) when required metered rates are absent.
func StandardBasketQuote(p ModelProfile) (*float64, bool) {
	if p.Billing != "metered" || p.FreshInput == nil || p.Output == nil {
		return nil, false
	}
	cr := 0.0
	if p.CacheRead != nil {
		cr = *p.CacheRead
	} else {
		cr = *p.FreshInput
	}
	cw := 0.0
	if p.CacheWrite != nil {
		cw = *p.CacheWrite
	}
	usd := (basketFreshIn*(*p.FreshInput) + basketCacheRead*cr + basketCacheWrite*cw + basketOutput*(*p.Output)) / 1_000_000.0
	usd = math.Round(usd*10000) / 10000
	return &usd, true
}

// ComputeUsageUSD computes metered USD for one attempt using NormalizeUsage
// while preserving missing-counter and partial flags BEFORE zeroing.
// Local and subscription models return (nil, false) so live operational spend
// never fabricates synthetic cloud bills for local hardware.
func ComputeUsageUSD(harness string, raw model.Usage, p ModelProfile) (*float64, bool) {
	if p.Billing != "metered" || p.FreshInput == nil || p.Output == nil {
		return nil, false
	}
	if raw.InputTokens == nil || raw.OutputTokens == nil {
		return nil, false
	}
	norm, normPartial, reported := NormalizeUsage(harness, raw)
	if !reported {
		return nil, false
	}
	crRate := *p.FreshInput
	if p.CacheRead != nil {
		crRate = *p.CacheRead
	}
	cwRate := 0.0
	if p.CacheWrite != nil {
		cwRate = *p.CacheWrite
	}
	usd := (float64(norm.InputTokens)*(*p.FreshInput) +
		float64(norm.CacheReadTokens)*crRate +
		float64(norm.CacheWriteTokens)*cwRate +
		float64(norm.OutputTokens)*(*p.Output)) / 1_000_000.0
	usd = math.Round(usd*10000) / 10000
	complete := !normPartial && (norm.CacheReadTokens == 0 || p.CacheRead != nil) && (norm.CacheWriteTokens == 0 || p.CacheWrite != nil)
	return &usd, complete
}

// ReplayCoverage reports how many stored runs in events.db loaded cleanly into
// the observation engine versus legacy/incompatible runs that were skipped.
type ReplayCoverage struct {
	StoredRuns  int `json:"stored_runs"`
	LoadedRuns  int `json:"loaded_runs"`
	SkippedRuns int `json:"skipped_runs"`
}

// CandidateCapacity is the server-computed, run-aware live availability and
// slot headroom for one concrete (node, harness, model) candidate.
type CandidateCapacity struct {
	Availability          string   `json:"availability"` // fits_now | waiting | sleeping | parked | offline | unready | unknown
	EffectiveFreeSlots    *int     `json:"effective_free_slots,omitempty"`
	TotalSlots            *int     `json:"total_slots,omitempty"`
	ActiveSwarmAttempts   int      `json:"active_swarm_attempts,omitempty"`
	RunReservedSlots      int      `json:"run_reserved_slots,omitempty"`
	ExternalReservedSlots int      `json:"external_reserved_slots,omitempty"`
	HarnessFreeSlots      *int     `json:"harness_free_slots,omitempty"`
	InferenceState        string   `json:"inference_state,omitempty"` // ready | sleeping | loading | offline | unknown
	InferenceBusy         *int     `json:"inference_busy,omitempty"`  // nil=unprobed, -1=unknown occupancy, 0=idle, >0=busy
	InferenceSlots        int      `json:"inference_slots,omitempty"`
	InferenceQueued       int      `json:"inference_queued,omitempty"`
	ParkedBlockers        []string `json:"parked_blockers,omitempty"`
	GPUSlots              []string `json:"gpu_slots,omitempty"`
	GPUWildcard           bool     `json:"gpu_wildcard,omitempty"`
	GPUUnknown            bool     `json:"gpu_unknown,omitempty"`
}

// CandidateEconomics summarizes one live (node, harness, canonical_model)
// candidate across all four operational axes plus observed performance and
// reliability evidence.
type CandidateEconomics struct {
	Node                     string            `json:"node"`
	Harness                  string            `json:"harness"`
	Model                    string            `json:"model"`
	Locality                 string            `json:"locality"` // local | cloud | unknown
	QualityTier              string            `json:"quality_tier,omitempty"`
	SpeedTier                string            `json:"speed_tier,omitempty"`
	SpeedTierSource          string            `json:"speed_tier_source,omitempty"` // node | server
	Billing                  string            `json:"billing,omitempty"`
	CostTier                 string            `json:"cost_tier,omitempty"`
	BasketUSD                *float64          `json:"basket_usd,omitempty"`
	AsOf                     string            `json:"as_of,omitempty"`
	Source                   string            `json:"source,omitempty"`
	Capacity                 CandidateCapacity `json:"capacity"`
	Samples                  int               `json:"samples"`
	TimingSamples            int               `json:"timing_samples,omitempty"`
	Calibration              string            `json:"calibration"` // uncalibrated | low_n | calibrated
	MedianWallS              float64           `json:"median_wall_s,omitempty"`
	P90WallS                 float64           `json:"p90_wall_s,omitempty"`
	MedianAgentS             float64           `json:"median_agent_s,omitempty"`
	EffectiveOutTokS         float64           `json:"effective_out_tok_s,omitempty"` // tool+setup excluded when TimingSamples > 0
	RawOutTokS               float64           `json:"raw_out_tok_s,omitempty"`
	ComparableUSD            *float64          `json:"comparable_usd,omitempty"`
	ComparableSpendScope     string            `json:"comparable_spend_scope,omitempty"` // repo_stage | stage | none
	SpendSamples             int               `json:"spend_samples,omitempty"`
	FirstAttemptCompleteRate float64           `json:"first_attempt_complete_rate,omitempty"`
	TimeoutRate              float64           `json:"timeout_rate,omitempty"`
	InfraErrorRate           float64           `json:"infra_error_rate,omitempty"`
	RetryRate                float64           `json:"retry_rate,omitempty"`
	RequiredCheckPassRate    *float64          `json:"required_check_pass_rate,omitempty"`
	RequiredCheckCoverage    int               `json:"required_check_coverage,omitempty"`
}

// EconomicsResponse answers GET /v1/economics.
type EconomicsResponse struct {
	PolicyRev      uint64                  `json:"policy_rev"`
	PolicyLoadedAt time.Time               `json:"policy_loaded_at,omitzero"`
	Scheduler      SchedulerPolicy         `json:"scheduler"`
	ReplayCoverage ReplayCoverage          `json:"replay_coverage"`
	BasketSpec     string                  `json:"basket_spec"`
	Profiles       map[string]ModelProfile `json:"profiles,omitempty"`
	Candidates     []CandidateEconomics    `json:"candidates"`
}

// ConfigReloadResponse answers POST /v1/config/reload.
type ConfigReloadResponse struct {
	PolicyRev   uint64          `json:"policy_rev"`
	LoadedAt    time.Time       `json:"loaded_at"`
	ModelsCount int             `json:"models_count"`
	Scheduler   SchedulerPolicy `json:"scheduler"`
	Note        string          `json:"note,omitempty"`
}
