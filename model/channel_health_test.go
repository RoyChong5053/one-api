package model

import (
	"net/http"
	"testing"
	"time"

	"github.com/Laisky/one-api/common/config"
)

// resetChannelHealthForTest clears the in-memory health store so each test
// starts from a clean slate.
func resetChannelHealthForTest(t *testing.T) {
	t.Helper()
	channelHealthLock.Lock()
	channelHealthStore = make(map[int]*channelHealth)
	channelHealthLock.Unlock()
	suspendedChannelsMu.Lock()
	suspendedChannels = make(map[int]time.Time)
	suspendedChannelsMu.Unlock()
}

func failurePoints() int {
	if config.ChannelFailurePoints <= 0 {
		return 25
	}
	return config.ChannelFailurePoints
}

func disableAfter() int {
	if config.ChannelDisableAfterFailures <= 0 {
		return 3
	}
	return config.ChannelDisableAfterFailures
}

// TestHealthStartsUnknown asserts a channel with no observations is unknown and
// scores full marks, so it is not punished before it has served anything.
func TestHealthStartsUnknown(t *testing.T) {
	resetChannelHealthForTest(t)

	if band := GetChannelHealthBand(1); band != BandUnknown {
		t.Fatalf("no observations should be unknown, got %s", band)
	}
	if score := GetChannelHealthScore(1); score != 1.0 {
		t.Fatalf("unknown channel should score 1.0, got %v", score)
	}
}

// TestFailureDeductsPoints asserts every upstream failure costs a fixed amount
// of health, and a success restores the channel to full.
func TestFailureDeductsPoints(t *testing.T) {
	resetChannelHealthForTest(t)

	points := failurePoints()
	RecordChannelObservation(1, ChannelObservation{Kind: OutcomeSuccess})
	for i := 1; i <= disableAfter()-1; i++ {
		RecordChannelObservation(1, ChannelObservation{Kind: OutcomeServerError})
		want := float64(100-i*points) / 100.0
		if got := GetChannelHealthScore(1); got != want {
			t.Fatalf("after %d failures: score = %v, want %v", i, got, want)
		}
	}

	RecordChannelObservation(1, ChannelObservation{Kind: OutcomeSuccess})
	if got := GetChannelHealthScore(1); got != 1.0 {
		t.Fatalf("a success must reset the score to 1.0, got %v", got)
	}
	if got := GetConsecutiveChannelFailures(1); got != 0 {
		t.Fatalf("a success must clear the failure counter, got %d", got)
	}
}

// TestClientErrorsDoNotCount asserts caller-side faults never penalise a
// channel, since a broken client must not degrade healthy upstreams.
func TestClientErrorsDoNotCount(t *testing.T) {
	resetChannelHealthForTest(t)

	for i := 0; i < 10; i++ {
		RecordChannelObservation(1, ChannelObservation{Kind: OutcomeClientError})
	}
	if got := GetConsecutiveChannelFailures(1); got != 0 {
		t.Fatalf("client errors must not count, got %d failures", got)
	}
	if got := GetChannelHealthScore(1); got != 1.0 {
		t.Fatalf("client errors must not lower the score, got %v", got)
	}
}

// TestEveryErrorKindCountsTheSame asserts the unified rule: 429, 5xx, auth and
// stream-cut failures are all just "the channel did not answer". A TIMEOUT is
// deliberately excluded: it is a capacity signal (busy/slow node), not a dead
// channel, and must never cascade-disable the channel pool.
func TestEveryErrorKindCountsTheSame(t *testing.T) {
	kinds := []OutcomeKind{
		OutcomeRateLimit,
		OutcomeServerError,
		OutcomeAuthError,
		OutcomeStreamCut,
	}
	for _, kind := range kinds {
		resetChannelHealthForTest(t)
		for i := 0; i < disableAfter()-1; i++ {
			RecordChannelObservation(1, ChannelObservation{Kind: kind})
		}
		if got := GetConsecutiveChannelFailures(1); got != disableAfter()-1 {
			t.Fatalf("kind %s: failures = %d, want %d", kind, got, disableAfter()-1)
		}
		if band := GetChannelHealthBand(1); band != BandDegraded {
			t.Fatalf("kind %s: band = %s, want degraded", kind, band)
		}
	}
}

// TestBandCrossesToUnhealthy asserts the disable threshold maps onto the
// unhealthy band.
func TestBandCrossesToUnhealthy(t *testing.T) {
	resetChannelHealthForTest(t)

	for i := 0; i < disableAfter(); i++ {
		RecordChannelObservation(1, ChannelObservation{Kind: OutcomeServerError})
	}
	if band := GetChannelHealthBand(1); band != BandUnhealthy {
		t.Fatalf("at the disable threshold band = %s, want unhealthy", band)
	}
	if score := GetChannelHealthScore(1); score > 0.75 {
		t.Fatalf("score should have dropped meaningfully, got %v", score)
	}
}

// TestResetToFull clears the failure history after a successful recovery test.
func TestResetToFull(t *testing.T) {
	resetChannelHealthForTest(t)

	for i := 0; i < disableAfter(); i++ {
		RecordChannelObservation(1, ChannelObservation{Kind: OutcomeServerError})
	}
	ResetChannelHealthToFull(1)
	if got := GetConsecutiveChannelFailures(1); got != 0 {
		t.Fatalf("reset left %d failures", got)
	}
	if got := GetChannelHealthScore(1); got != 1.0 {
		t.Fatalf("reset should restore full health, got %v", got)
	}
}

// TestTimeoutsDoNotCount asserts that capacity timeouts are recorded but never
// move the consecutive-failure counter, so a slow node cannot be disabled.
func TestTimeoutsDoNotCount(t *testing.T) {
	resetChannelHealthForTest(t)
	for i := 0; i < disableAfter()+5; i++ {
		RecordChannelObservation(7, ChannelObservation{Kind: OutcomeTimeout})
	}
	if got := GetConsecutiveChannelFailures(7); got != 0 {
		t.Fatalf("timeouts must not count as failures, got %d", got)
	}
	if band := GetChannelHealthBand(7); band != BandHealthy {
		t.Fatalf("channel with only timeouts must stay healthy, got %s", band)
	}
	// A real failure after timeouts still counts normally.
	RecordChannelObservation(7, ChannelObservation{Kind: OutcomeServerError})
	if got := GetConsecutiveChannelFailures(7); got != 1 {
		t.Fatalf("server error after timeouts should count as 1, got %d", got)
	}
}

// A modeldeck "busy/cannot start" 503 is a capacity signal: it must map to
// the non-counting OutcomeTimeout so the node is not disabled for being busy.
func TestDeckBusyIsCapacityNotFault(t *testing.T) {
	kind, scoring := ClassifyRelayError(http.StatusServiceUnavailable, "deck_busy", "model busy: jina-rerank has 1/1 requests in flight", false)
	if !scoring || kind != OutcomeTimeout {
		t.Fatalf("deck_busy 503 => kind=%s scoring=%v, want timeout/true", kind, scoring)
	}
	resetChannelHealthForTest(t)
	for i := 0; i < disableAfter()+2; i++ {
		RecordChannelObservation(9, ChannelObservation{Kind: kind})
	}
	if got := GetConsecutiveChannelFailures(9); got != 0 {
		t.Fatalf("deck_busy must never count toward disable, got %d failures", got)
	}
}
