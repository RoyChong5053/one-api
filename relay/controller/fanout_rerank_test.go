package controller

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Laisky/one-api/model"
)

func rrChannel(id int, weight uint) *model.Channel {
	return &model.Channel{Id: id, Name: fmt.Sprintf("ch%d", id), Weight: &weight}
}

// Each returned item's Index must be its ORIGINAL global document index, even
// though every channel receives a slice (and re-dispatched rounds receive a
// different slice).
func rrFakeSender(fail func(channel *model.Channel, docs []string) error) func(int, *model.Channel, []string, []int) fanOutRerankResult {
	return func(round int, ch *model.Channel, docs []string, globalIdx []int) fanOutRerankResult {
		if fail != nil {
			if err := fail(ch, docs); err != nil {
				return fanOutRerankResult{err: err}
			}
		}
		out := make([]fanoutRerankResultItem, 0, len(docs))
		for i, d := range docs {
			orig, _ := strconv.Atoi(d)
			if globalIdx[i] != orig {
				return fanOutRerankResult{err: fmt.Errorf("globalIdx mismatch: %d != %d", globalIdx[i], orig)}
			}
			out = append(out, fanoutRerankResultItem{Index: orig, RelevanceScore: float64(orig) / 100})
		}
		return fanOutRerankResult{results: out}
	}
}

func rrDocs(n int) ([]string, []int) {
	docs := make([]string, n)
	idx := make([]int, n)
	for i := 0; i < n; i++ {
		docs[i] = strconv.Itoa(i)
		idx[i] = i
	}
	return docs, idx
}

func coveredIndices(results []fanOutRerankResult, n int) ([]bool, error) {
	seen := make([]bool, n)
	for _, r := range results {
		for _, it := range r.results {
			if it.Index < 0 || it.Index >= n {
				return nil, fmt.Errorf("index out of range: %d", it.Index)
			}
			if seen[it.Index] {
				return nil, fmt.Errorf("duplicate index %d", it.Index)
			}
			seen[it.Index] = true
		}
	}
	return seen, nil
}

// Happy path: two channels split the batch, nothing is re-dispatched, every
// document is scored exactly once.
func TestDispatchRerankRoundsAllSucceed(t *testing.T) {
	docs, idx := rrDocs(20)
	chs := []*model.Channel{rrChannel(1, 1), rrChannel(2, 1)}
	var calls int32
	res := dispatchRerankRounds(len(docs), docs, idx, chs,
		func(round int, ch *model.Channel, d []string, gi []int) fanOutRerankResult {
			atomic.AddInt32(&calls, 1)
			return rrFakeSender(nil)(round, ch, d, gi)
		}, nil)
	if res == nil {
		t.Fatal("expected successful dispatch")
	}
	if calls != 2 {
		t.Fatalf("expected 2 sub-requests, got %d", calls)
	}
	seen, err := coveredIndices(res, len(docs))
	if err != nil {
		t.Fatal(err)
	}
	for i, ok := range seen {
		if !ok {
			t.Fatalf("document %d was not scored", i)
		}
	}
}

// One channel times out in round 1: its documents must be re-dispatched to
// the channel that answered, and the final result must still cover EVERY
// document (no silent partial results).
func TestDispatchRerankRoundsRedispatchOnFailure(t *testing.T) {
	docs, idx := rrDocs(30)
	chs := []*model.Channel{rrChannel(1, 1), rrChannel(2, 1), rrChannel(3, 1)}
	// Channel 2 fails whenever it gets a slice.
	res := dispatchRerankRounds(len(docs), docs, idx, chs,
		rrFakeSender(func(ch *model.Channel, d []string) error {
			if ch.Id == 2 {
				return errors.New("upstream request failed: context deadline exceeded")
			}
			return nil
		}), nil)
	if res == nil {
		t.Fatal("expected the batch to complete via re-dispatch")
	}
	seen, err := coveredIndices(res, len(docs))
	if err != nil {
		t.Fatal(err)
	}
	for i, ok := range seen {
		if !ok {
			t.Fatalf("document %d was lost instead of re-dispatched", i)
		}
	}
}

// The re-dispatch must not keep hammering the channel that already failed.
func TestDispatchRerankRoundsDropsFailedChannel(t *testing.T) {
	docs, idx := rrDocs(12)
	chs := []*model.Channel{rrChannel(1, 1), rrChannel(2, 1)}
	var mu sync.Mutex
	attempts := map[int]int{}
	res := dispatchRerankRounds(len(docs), docs, idx, chs,
		rrFakeSender(func(ch *model.Channel, d []string) error {
			mu.Lock()
			attempts[ch.Id]++
			mu.Unlock()
			if ch.Id == 1 {
				return errors.New("timeout")
			}
			return nil
		}), nil)
	if res == nil {
		t.Fatal("expected channel 2 to finish everything")
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts[1] != 1 {
		t.Fatalf("failed channel 1 was retried %d times, want 1", attempts[1])
	}
	seen, err := coveredIndices(res, len(docs))
	if err != nil {
		t.Fatal(err)
	}
	for i, ok := range seen {
		if !ok {
			t.Fatalf("document %d missing", i)
		}
	}
}

// Every channel failing is a loud nil (the caller turns it into an error), not
// an empty/partial 200.
func TestDispatchRerankRoundsAllFailReturnsNil(t *testing.T) {
	docs, idx := rrDocs(10)
	chs := []*model.Channel{rrChannel(1, 1), rrChannel(2, 1)}
	var reported int32
	res := dispatchRerankRounds(len(docs), docs, idx, chs,
		rrFakeSender(func(ch *model.Channel, d []string) error {
			return errors.New("upstream request failed: context deadline exceeded")
		}),
		func(ch *model.Channel, r fanOutRerankResult) {
			if r.err != nil {
				atomic.AddInt32(&reported, 1)
			}
		})
	if res != nil {
		t.Fatalf("expected nil when every channel fails, got %+v", res)
	}
	if reported != 2 {
		t.Fatalf("expected 2 failure reports (one per channel, no re-dispatch of a failed channel), got %d", reported)
	}
}
