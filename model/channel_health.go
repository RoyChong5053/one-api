package model

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/logger"
)

// ---------------------------------------------------------------------------
// Channel health: consecutive-failure accounting
//
// Free and paid upstreams are equally unreliable in practice: a provider that
// is "free today, gone tomorrow" answers with an unpredictable mix of 429s,
// 5xxs, truncated streams and — quite often — quotas that silently stop being
// granted. Classifying those responses buys nothing: what matters is only
// whether the channel answered when we asked it to.
//
// So health is a single counter, not a composite score. Every upstream fault
// costs ChannelFailurePoints; once the accumulated loss reaches the disable
// threshold the channel is auto-disabled and only comes back through the
// periodic recovery test. A success restores a clean slate.
//
// The channel's individual error kind is still recorded for diagnostics and to
// keep caller-side faults (a malformed request, the caller cancelling) out of
// the count, but it never changes how heavily a channel is penalised.
// ---------------------------------------------------------------------------

// OutcomeKind classifies a single relay observation. Only the success/client
// distinction changes the failure count; the remaining kinds exist so callers
// can log and route the failure meaningfully.
type OutcomeKind string

const (
	// OutcomeSuccess is a relay that completed cleanly.
	OutcomeSuccess OutcomeKind = "success"
	// OutcomeStreamCut is a stream that ended without a terminal
	// finish_reason. Only observed when the channel opts into stream-cut
	// detection, which buffers the response so a cut can be discarded and
	// retried instead of leaking a truncated answer.
	OutcomeStreamCut OutcomeKind = "stream_cut"
	// OutcomeRateLimit is an upstream rate limit (typically HTTP 429).
	OutcomeRateLimit OutcomeKind = "rate_limit"
	// OutcomeServerError is an upstream 5xx that is not a stream cut.
	OutcomeServerError OutcomeKind = "server_error"
	// OutcomeTimeout is an upstream timeout or deadline.
	OutcomeTimeout OutcomeKind = "timeout"
	// OutcomeAuthError is 401/403 or an authentication-class failure.
	OutcomeAuthError OutcomeKind = "auth_error"
	// OutcomeClientError is a 4xx attributable to the caller's request
	// (400/413 and friends). It says nothing about channel health, so it is
	// recorded for diagnostics but never counted as a channel failure.
	OutcomeClientError OutcomeKind = "client_error"
)

// ChannelObservation is one relay or probe result. Only Kind is used by the
// health counter; the remaining fields are retained for diagnostics.
type ChannelObservation struct {
	// Kind classifies the outcome.
	Kind OutcomeKind
	// LatencyMs is the full request wall clock in milliseconds.
	LatencyMs float64
	// TTFTMs is the time to first token in milliseconds.
	TTFTMs float64
	// GenerationMs is the span from first token to stream end.
	GenerationMs float64
	// CompletionTokens is the number of generated tokens.
	CompletionTokens int
}

// HealthBand is a coarse, UI-facing view of the failure counter. It no longer
// gates channel selection; it exists so the admin page can colour a channel.
type HealthBand string

const (
	// BandUnknown means no observations have been recorded yet.
	BandUnknown HealthBand = "unknown"
	// BandHealthy means no failures since the last success.
	BandHealthy HealthBand = "healthy"
	// BandDegraded means some failures, but below the disable threshold.
	BandDegraded HealthBand = "degraded"
	// BandUnhealthy means at or above the disable threshold.
	BandUnhealthy HealthBand = "unhealthy"
)

// HealthSnapshot is the externally visible view of a channel's health, served
// to the admin UI.
type HealthSnapshot struct {
	ChannelId           int      `json:"channel_id"`
	Score               float64  `json:"score"`
	Band                string   `json:"band"`
	SuccessRate         float64  `json:"success_rate"`
	LatencyMs           float64  `json:"latency_ms"`
	TTFTMs              float64  `json:"ttft_ms"`
	TPS                 float64  `json:"tps"`
	CutRate             float64  `json:"cut_rate"`
	RateLimitRate       float64  `json:"rate_limit_rate"`
	ConsecutiveFailures int      `json:"consecutive_failures"`
	ConsecutiveProbes   int      `json:"consecutive_probes"`
	Samples             int      `json:"samples"`
	Suspended           bool     `json:"suspended"`
	SuspendUntil        int64    `json:"suspend_until"`
	UpdatedTime         int64    `json:"updated_time"`
	LinkReachable       bool     `json:"link_reachable"`
	LinkRTTMs           float64  `json:"link_rtt_ms"`
	LinkChecked         bool     `json:"link_checked"`
	Reasons             []string `json:"reasons"`
}

// channelHealth is the per-channel failure record. All access goes through
// h.mu; the map itself is guarded by channelHealthLock.
type channelHealth struct {
	mu                  sync.RWMutex
	consecutiveFailures int
	samples             int
	lastObservedAt      time.Time
}

var (
	channelHealthStore = make(map[int]*channelHealth)
	channelHealthLock  sync.RWMutex
)

func getOrCreateChannelHealth(channelId int) *channelHealth {
	channelHealthLock.RLock()
	h, ok := channelHealthStore[channelId]
	channelHealthLock.RUnlock()
	if ok {
		return h
	}

	channelHealthLock.Lock()
	defer channelHealthLock.Unlock()
	h, ok = channelHealthStore[channelId]
	if ok {
		return h
	}
	h = &channelHealth{}
	channelHealthStore[channelId] = h
	return h
}

// RecordChannelObservation folds one relay or probe result into a channel's
// failure counter. A success resets it; a caller-side fault is ignored; every
// other outcome counts as one upstream failure.
func RecordChannelObservation(channelId int, obs ChannelObservation) {
	if channelId == 0 {
		return
	}
	h := getOrCreateChannelHealth(channelId)
	h.mu.Lock()
	defer h.mu.Unlock()

	h.lastObservedAt = time.Now()
	switch obs.Kind {
	case OutcomeSuccess:
		h.consecutiveFailures = 0
		h.samples++
	case OutcomeClientError:
		// A malformed request or the caller's own quota says nothing about
		// the upstream, so it neither helps nor hurts the channel.
	case OutcomeTimeout:
		// A timeout means the node was busy/slow, not that it is dead: on a
		// local compute cluster "slow is fine, just slower". It is recorded
		// for diagnostics (samples) but does not increment the failure counter,
		// so a capacity timeout can never cascade-disable the channel pool.
		// one-api still fails over to a channel that can answer.
		h.samples++
	default:
		h.consecutiveFailures++
		h.samples++
	}
}

// RecordChannelSuccess records a successful relay for the given channel and
// clears its failure counter.
func RecordChannelSuccess(channelId int) {
	RecordChannelObservation(channelId, ChannelObservation{Kind: OutcomeSuccess})
}

// RecordChannelFailure records a failed relay for the given channel.
func RecordChannelFailure(channelId int) {
	RecordChannelObservation(channelId, ChannelObservation{Kind: OutcomeServerError})
}

func (h *channelHealth) scoreLocked() float64 {
	points := config.ChannelFailurePoints
	if points <= 0 {
		points = 25
	}
	score := 100 - points*h.consecutiveFailures
	if score < 0 {
		score = 0
	}
	return float64(score) / 100.0
}

func (h *channelHealth) bandLocked() HealthBand {
	threshold := config.ChannelDisableAfterFailures
	if threshold <= 0 {
		threshold = 3
	}
	switch {
	case h.samples == 0:
		return BandUnknown
	case h.consecutiveFailures == 0:
		return BandHealthy
	case h.consecutiveFailures < threshold:
		return BandDegraded
	default:
		return BandUnhealthy
	}
}

// GetChannelHealthScore returns the channel's remaining health in [0, 1].
// 1.0 means no failures since the last success; the score falls by
// ChannelFailurePoints per consecutive failure.
func GetChannelHealthScore(channelId int) float64 {
	h := getOrCreateChannelHealth(channelId)
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.scoreLocked()
}

// GetChannelHealthBand returns the UI-facing band for the channel.
func GetChannelHealthBand(channelId int) HealthBand {
	h := getOrCreateChannelHealth(channelId)
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.bandLocked()
}

// GetChannelHealthSnapshot returns the full health record for the admin UI.
func GetChannelHealthSnapshot(channelId int) HealthSnapshot {
	h := getOrCreateChannelHealth(channelId)
	h.mu.RLock()
	snapshot := h.snapshotLocked(channelId)
	h.mu.RUnlock()
	applyLinkSnapshot(&snapshot, channelId)
	return snapshot
}

func (h *channelHealth) snapshotLocked(channelId int) HealthSnapshot {
	score := h.scoreLocked()
	band := h.bandLocked()

	// Surface the live circuit-breaker state so the UI can explain why a
	// channel is temporarily absent from selection even when its score is
	// fine.
	suspended := false
	var suspendUntil int64
	if until, ok := suspendedUntil(channelId); ok {
		suspended = true
		suspendUntil = until.Unix()
	}

	reasons := []string{}
	if h.consecutiveFailures > 0 {
		reasons = append(reasons, "consecutive upstream failures")
	}

	return HealthSnapshot{
		ChannelId:           channelId,
		Score:               round2(score),
		Band:                string(band),
		SuccessRate:         round2(1 - score),
		ConsecutiveFailures: h.consecutiveFailures,
		Samples:             h.samples,
		Suspended:           suspended,
		SuspendUntil:        suspendUntil,
		UpdatedTime:         lastObservedUnix(h.lastObservedAt),
		Reasons:             reasons,
	}
}

func lastObservedUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// ChannelHealthSnapshots returns a snapshot for every channel with recorded
// observations, sorted worst-first so the admin UI leads with problems.
func ChannelHealthSnapshots() []HealthSnapshot {
	channelHealthLock.RLock()
	ids := make([]int, 0, len(channelHealthStore))
	for id := range channelHealthStore {
		ids = append(ids, id)
	}
	channelHealthLock.RUnlock()

	snapshots := make([]HealthSnapshot, 0, len(ids))
	for _, id := range ids {
		h := getOrCreateChannelHealth(id)
		h.mu.RLock()
		snapshot := h.snapshotLocked(id)
		h.mu.RUnlock()
		if snapshot.Samples == 0 {
			continue
		}
		applyLinkSnapshot(&snapshot, id)
		snapshots = append(snapshots, snapshot)
	}
	sort.Slice(snapshots, func(i, j int) bool {
		if snapshots[i].Score != snapshots[j].Score {
			return snapshots[i].Score < snapshots[j].Score
		}
		return snapshots[i].ChannelId < snapshots[j].ChannelId
	})
	return snapshots
}

// GetConsecutiveChannelFailures returns the number of consecutive failures
// for the given channel since its last success.
func GetConsecutiveChannelFailures(channelId int) int {
	h := getOrCreateChannelHealth(channelId)
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.consecutiveFailures
}

// ResetConsecutiveChannelFailures resets the consecutive-failure counter.
func ResetConsecutiveChannelFailures(channelId int) {
	h := getOrCreateChannelHealth(channelId)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.consecutiveFailures = 0
}

// ResetChannelHealthToFull clears a channel's accumulated failure history and
// returns it to a clean state. It is called when an auto-disabled channel
// answers a recovery probe, so the counter reflects the live service rather
// than the failures that caused the disable.
func ResetChannelHealthToFull(channelId int) {
	if channelId == 0 {
		return
	}
	h := getOrCreateChannelHealth(channelId)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.consecutiveFailures = 0
	h.lastObservedAt = time.Now()
}

// ClassifyRelayError maps a relay failure onto an OutcomeKind. ok is false when
// the failure says nothing about channel health (a client error) and the
// observation should not count against the channel.
func ClassifyRelayError(statusCode int, errCode string, errMessage string, isStreamCut bool) (OutcomeKind, bool) {
	if isStreamCut {
		return OutcomeStreamCut, true
	}

	// Check the error code before the status class. A 403 carrying
	// insufficient_user_quota is the caller's own quota running out, not
	// the channel rejecting our credentials; treating it as an auth failure
	// would have the health engine penalise channels for something one-api
	// itself caused.
	lowerCode := strings.ToLower(strings.TrimSpace(errCode))
	if lowerCode == "insufficient_user_quota" {
		return OutcomeClientError, false
	}
	// A compute node (modeldeck) that is saturated or cannot start the model
	// right now answers 503 with code "deck_busy" + Retry-After. That is a
	// capacity signal, not a fault: map it onto OutcomeTimeout, which is
	// recorded for diagnostics but never counts toward channel disable.
	lowerMsg := strings.ToLower(errMessage)
	if lowerCode == "deck_busy" ||
		strings.Contains(lowerMsg, "deck_busy") ||
		strings.Contains(lowerMsg, "model busy:") {
		return OutcomeTimeout, true
	}

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return OutcomeAuthError, true
	case statusCode == http.StatusTooManyRequests:
		return OutcomeRateLimit, true
	case statusCode == http.StatusRequestTimeout:
		return OutcomeTimeout, true
	case statusCode >= 500:
		return OutcomeServerError, true
	}

	// A 200-class response can still signal a dead channel when the body
	// carries a provider error object.
	switch {
	case strings.Contains(lowerCode, "upstream_cut"):
		return OutcomeStreamCut, true
	case strings.Contains(lowerMsg, "insufficient_user_quota"):
		return OutcomeClientError, false
	case strings.Contains(lowerMsg, "context deadline exceeded") ||
		strings.Contains(lowerMsg, "timeout") || strings.Contains(lowerMsg, "timed out"):
		return OutcomeTimeout, true
	case strings.Contains(lowerMsg, "invalid_api_key") ||
		strings.Contains(lowerMsg, "unauthorized") ||
		strings.Contains(lowerMsg, "api key"):
		return OutcomeAuthError, true
	case statusCode >= 400 && statusCode < 500:
		return OutcomeClientError, false
	}
	return OutcomeServerError, true
}

// gcChannelHealth drops health records for channels that no longer exist.
func gcChannelHealth() {
	if DB == nil {
		return
	}

	var liveIds []int
	if err := DB.Model(&Channel{}).Pluck("id", &liveIds).Error; err != nil {
		// A failed lookup must not wipe the store; skip this round.
		return
	}
	live := make(map[int]struct{}, len(liveIds))
	for _, id := range liveIds {
		live[id] = struct{}{}
	}

	channelHealthLock.Lock()
	defer channelHealthLock.Unlock()
	for id := range channelHealthStore {
		if _, ok := live[id]; !ok {
			delete(channelHealthStore, id)
			logger.Logger.Debug("gc channel health record for deleted channel", zap.Int("channel_id", id))
		}
	}
}

// StartChannelHealthJanitor runs the periodic in-memory cleanup for the health
// and suspension stores. Call it once from main.
func StartChannelHealthJanitor() {
	go func() {
		for {
			time.Sleep(30 * time.Second)
			removeExpiredSuspensions()
			gcChannelHealth()
		}
	}()
}
