package model

import (
	"testing"
)

// makeChannel builds a channel at a given priority/weight for selection tests.
func makeChannel(id int, priority int64, weight uint) *Channel {
	p := priority
	w := weight
	return &Channel{
		Id:       id,
		Name:     "channel",
		Priority: &p,
		Weight:   &w,
		Status:   ChannelStatusEnabled,
	}
}

// TestSelectByWeightEmptyAndSingle covers the degenerate inputs.
func TestSelectByWeightEmptyAndSingle(t *testing.T) {
	if got := selectByWeight(nil); got != nil {
		t.Fatalf("empty input should select nothing, got %v", got)
	}

	only := makeChannel(7, 0, 5)
	if got := selectByWeight([]*Channel{only}); got == nil || got.Id != 7 {
		t.Fatal("a lone candidate must always be selected")
	}
}

// TestSelectByWeightHonoursRatio asserts the operator's configured Weight is
// the only selection lever: a 3:1 split should be observed over many draws.
func TestSelectByWeightHonoursRatio(t *testing.T) {
	light := makeChannel(1, 0, 1)
	heavy := makeChannel(2, 0, 3)

	const trials = 20000
	hits := map[int]int{}
	for i := 0; i < trials; i++ {
		hits[selectByWeight([]*Channel{light, heavy}).Id]++
	}
	ratio := float64(hits[2]) / float64(hits[1])
	if ratio < 2.4 || ratio > 3.6 {
		t.Fatalf("weight 3:1 split not honoured, got ratio %.2f (hits %v)", ratio, hits)
	}
}

// TestZeroWeightIsTreatedAsOne asserts a channel left at the default weight of
// zero still participates, rather than silently never being picked.
func TestZeroWeightIsTreatedAsOne(t *testing.T) {
	unweighted := makeChannel(1, 0, 0)
	weighted := makeChannel(2, 0, 1)

	hits := map[int]int{}
	for i := 0; i < 5000; i++ {
		got := selectByWeight([]*Channel{unweighted, weighted})
		if got == nil {
			t.Fatal("selection returned nil")
		}
		hits[got.Id]++
	}
	if hits[1] == 0 || hits[2] == 0 {
		t.Fatalf("both channels must receive traffic, got %v", hits)
	}
}

// TestChannelWantsStreamCutDetection pins the per-channel lookup the relay
// consults before buffering a streaming response.
func TestChannelWantsStreamCutDetection(t *testing.T) {
	channelStreamCutDetectionMu.Lock()
	old := channelStreamCutDetection
	channelStreamCutDetection = map[int]bool{42: true}
	channelStreamCutDetectionMu.Unlock()
	t.Cleanup(func() {
		channelStreamCutDetectionMu.Lock()
		channelStreamCutDetection = old
		channelStreamCutDetectionMu.Unlock()
	})

	if !ChannelWantsStreamCutDetection(42) {
		t.Fatal("channel 42 opted in")
	}
	if ChannelWantsStreamCutDetection(1) {
		t.Fatal("channel 1 did not opt in")
	}
}

// TestChannelStreamCutDetectionFromConfig asserts the flag is read from the
// channel's serialized config.
func TestChannelStreamCutDetectionFromConfig(t *testing.T) {
	on := &Channel{Id: 1, Config: `{"stream_cut_detection":true}`}
	if !on.StreamCutDetectionEnabled() {
		t.Fatal("flag should be enabled")
	}
	off := &Channel{Id: 2, Config: ""}
	if off.StreamCutDetectionEnabled() {
		t.Fatal("default must be disabled")
	}
}

// TestHealthNoLongerGatesSelection documents the deliberate simplification:
// selection does not consult the failure counter. A failing channel is removed
// from the pool by the relay's auto-disable, not by an in-selection gate.
func TestHealthNoLongerGatesSelection(t *testing.T) {
	resetChannelHealthForTest(t)

	healthy := makeChannel(1, 0, 1)
	failing := makeChannel(2, 0, 1)
	RecordChannelObservation(1, ChannelObservation{Kind: OutcomeSuccess})
	for i := 0; i < 10; i++ {
		RecordChannelObservation(2, ChannelObservation{Kind: OutcomeServerError})
	}
	if band := GetChannelHealthBand(2); band != BandUnhealthy {
		t.Fatalf("setup: expected unhealthy, got %s", band)
	}

	hits := map[int]int{}
	for i := 0; i < 2000; i++ {
		hits[selectByWeight([]*Channel{healthy, failing}).Id]++
	}
	if hits[2] == 0 {
		t.Fatal("selection must not gate on health; both channels should receive traffic")
	}
}
