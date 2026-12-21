package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/gin-middlewares/v7"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/monitor"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// defaultFanOutMinBatchSize is used only when the runtime config value is
	// unavailable (e.g. in unit tests that do not initialize config).
	defaultFanOutMinBatchSize = 10
)

func fanOutMinBatchSize() int {
	if config.FanOutMinBatchSize > 0 {
		return config.FanOutMinBatchSize
	}
	return defaultFanOutMinBatchSize
}

// fanOutMaxShard caps texts per upstream POST. Weight-proportional splits can
// hand one CPU node 16-24 texts; llama.cpp encodes serially, so a giant shard
// hangs the whole fan-out on tail latency and suspends every channel at once.
// Larger shards are sent as sequential sub-batches on the same channel.
func fanOutMaxShard() int {
	if config.FanOutMaxShard > 0 {
		return config.FanOutMaxShard
	}
	return 8
}

// fanoutBackoffDuration mirrors the non-auth branch of the relay circuit
// breaker: base * multiplier^(failures-1), capped at max. Keeps fan-out
// sub-request failures on the same suspension schedule as single-channel
// relay errors so an offline node is skipped within minutes, not hours.
func fanoutBackoffDuration(channelId int) time.Duration {
	failures := model.GetConsecutiveChannelFailures(channelId)
	if failures < 1 {
		failures = 1
	}
	duration := config.ChannelSuspendBackoffBase
	for i := 1; i < failures; i++ {
		duration *= time.Duration(config.ChannelSuspendBackoffMultiplier)
		if duration >= config.ChannelSuspendBackoffMax {
			return config.ChannelSuspendBackoffMax
		}
	}
	return duration
}

// reportFanoutSubRequest feeds one fan-out sub-request outcome back into the
// channel health system. Previously fan-out failures were only logged, so an
// offline node kept receiving slices on every request (full tail latency each
// time). Now a failure suspends the ability (fast circuit breaker) and a
// success resets the consecutive-failure counter.
func reportFanoutSubRequest(ctx context.Context, group, modelName string, channelId int, err error) {
	if channelId == 0 {
		return
	}
	if err != nil {
		monitor.Emit(channelId, false)
		status := statusOfFanoutError(err)
		kind, scoring := model.ClassifyRelayError(status, "", err.Error(), false)
		// A TIMEOUT is a capacity signal, not a dead node. On a local compute
		// cluster "slow" means "busy computing" (or a batch bigger than one
		// node can chew through in the timeout); treating it as a hard failure
		// let a single 120-document rerank request disable every reranker
		// channel at once. The fan-out dispatcher re-dispatches the timed-out
		// slice to a channel that did answer, so the request still completes;
		// RecordChannelObservation records the timeout for the dashboard without
		// counting it toward the consecutive-failure counter, so it can never
		// disable or suspend a channel. Only real faults (auth, connection
		// errors, 5xx) trip the circuit breaker.
		if kind == model.OutcomeTimeout {
			model.RecordChannelObservation(channelId, model.ChannelObservation{Kind: model.OutcomeTimeout})
			return
		}
		if !scoring {
			kind = model.OutcomeClientError
		}
		model.RecordChannelObservation(channelId, model.ChannelObservation{Kind: kind})
		if !scoring {
			return
		}
		threshold := config.ChannelDisableAfterFailures
		if threshold > 0 && model.GetConsecutiveChannelFailures(channelId) >= threshold {
			monitor.DisableChannel(channelId, "",
				fmt.Sprintf("failed %d fan-out sub-requests in a row", threshold))
			return
		}
		backoff := fanoutBackoffDuration(channelId)
		_ = model.SuspendAbility(ctx, group, modelName, channelId, backoff)
		return
	}
	monitor.Emit(channelId, true)
	model.RecordChannelSuccess(channelId)
}

// upstreamStatusPattern extracts the HTTP status from the error text the
// fan-out sub-requests build ("upstream returned status 429: ..."). Fan-out
// wraps upstream failures in plain errors rather than a typed status carrier,
// so this is how the status survives.
var upstreamStatusPattern = regexp.MustCompile(`upstream returned status (\d{3})`)

// statusOfFanoutError digs a status code out of a fan-out sub-request error.
// An unrecognised error is reported as an upstream failure, which is the
// conservative assumption for a circuit breaker.
func statusOfFanoutError(err error) int {
	if err == nil {
		return http.StatusOK
	}
	msg := err.Error()
	if m := upstreamStatusPattern.FindStringSubmatch(msg); len(m) == 2 {
		if code, convErr := strconv.Atoi(m[1]); convErr == nil {
			return code
		}
	}
	if strings.Contains(msg, "context deadline exceeded") || strings.Contains(msg, "timeout") {
		return http.StatusRequestTimeout
	}
	return http.StatusInternalServerError
}

// fanoutRerankResultItem mirrors the rerank result structure for fan-out merging.
type fanoutRerankResultItem struct {
	Index          int     `json:"index"`
	RelevanceScore float64 `json:"relevance_score"`
	Document       string  `json:"document,omitempty"`
}

// fanOutEmbeddingResult holds the result from a single channel's embedding sub-request.
type fanOutEmbeddingResult struct {
	offset int // start index in the original input array
	data   []openai.EmbeddingResponseItem
	usage  relaymodel.Usage
	err    error
	// observability fields, filled in by the fan-out dispatcher (not the adaptor)
	channelId   int
	channelName string
	docCount    int
	latencyMs   int64
}

// FanOutEmbeddingResponse is the merged embedding response from fan-out.
type FanOutEmbeddingResponse struct {
	Response openai.EmbeddingResponse
	Usage    relaymodel.Usage
}

// TryFanOutEmbedding attempts to split a large embedding batch across multiple
// channels for parallel processing. Returns nil if fan-out was not performed
// (caller should use normal single-channel path).
func TryFanOutEmbedding(
	c *gin.Context,
	meta *metalib.Meta,
	textRequest *relaymodel.GeneralOpenAIRequest,
) *FanOutEmbeddingResponse {
	inputs := textRequest.ParseInput()
	if len(inputs) < fanOutMinBatchSize() {
		return nil
	}

	// Get all available channels for this group+model
	group := c.GetString(ctxkey.Group)
	modelName := textRequest.Model
	channels, err := model.GetChannelsFromCache(group, modelName)
	if err != nil || len(channels) < 2 {
		return nil
	}

	// Filter to same-priority tier (highest priority only)
	maxPriority := channels[0].GetPriority()
	var candidateChannels []*model.Channel
	for _, ch := range channels {
		if ch.GetPriority() == maxPriority && !model.IsChannelSuspendedInCache(ch.Id) {
			candidateChannels = append(candidateChannels, ch)
		}
	}
	if len(candidateChannels) < 2 {
		return nil
	}

	lg := gmw.GetLogger(c)

	// Split inputs across channels proportionally by weight
	splits := splitInputsByWeight(inputs, candidateChannels)
	var shardSummary []string
	var maxShardSize int
	for i, ch := range candidateChannels {
		w := ch.GetWeight()
		n := 0
		if i < len(splits) {
			n = len(splits[i].items)
		}
		if n > maxShardSize {
			maxShardSize = n
		}
		shardSummary = append(shardSummary, ch.Name+":"+strconv.Itoa(n)+"x"+strconv.Itoa(int(w)))
	}
	lg.Info("embedding fan-out triggered",
		zap.Int("input_size", len(inputs)),
		zap.Int("channels", len(candidateChannels)),
		zap.Int("max_shard", maxShardSize),
		zap.Int("max_shard_cap", fanOutMaxShard()),
		zap.Strings("shards", shardSummary))

	// Fan-out: send sub-requests in parallel
	results := make([]fanOutEmbeddingResult, len(candidateChannels))
	var wg sync.WaitGroup

	for i, ch := range candidateChannels {
		wg.Add(1)
		go func(idx int, channel *model.Channel) {
			defer wg.Done()
			start := time.Now()
			results[idx] = fanOutEmbeddingSingle(nil, c, meta, channel, textRequest, splits[idx].items, splits[idx].offset)
			results[idx].channelId = channel.Id
			results[idx].channelName = channel.Name
			results[idx].docCount = len(splits[idx].items)
			results[idx].latencyMs = time.Since(start).Milliseconds()
		}(i, ch)
	}
	wg.Wait()

	// Each outcome is reported to the circuit breaker so an offline node is
	// suspended instead of receiving slices on every request.
	reportCtx := gmw.Ctx(c)
	var successful []fanOutEmbeddingResult
	failed := 0
	for _, r := range results {
		reportFanoutSubRequest(reportCtx, group, modelName, r.channelId, r.err)
		if r.err != nil {
			failed++
			lg.Warn("embedding fan-out sub-request failed",
				zap.Int("channel_id", r.channelId),
				zap.String("channel_name", r.channelName),
				zap.Int("doc_count", r.docCount),
				zap.Int64("latency_ms", r.latencyMs),
				zap.Error(r.err))
			continue
		}
		lg.Info("embedding fan-out sub-request completed",
			zap.Int("channel_id", r.channelId),
			zap.String("channel_name", r.channelName),
			zap.Int("doc_count", r.docCount),
			zap.Int64("latency_ms", r.latencyMs))
		successful = append(successful, r)
	}
	// Embedding results are positionally consumed: a merged set with one shard
	// missing leaves the caller with fewer vectors than inputs, which silently
	// breaks every downstream vector/document alignment. Correctness beats the
	// partial work, so any failure falls the whole batch back to the
	// single-channel path, where retry and circuit-breaking already apply.
	if failed > 0 {
		lg.Warn("embedding fan-out incomplete; falling back to single channel to keep the batch whole",
			zap.Int("failed_shards", failed),
			zap.Int("succeeded_shards", len(successful)))
		return nil
	}

	// Merge results in original order
	merged := mergeEmbeddingResults(successful)
	merged.Model = textRequest.Model

	return &FanOutEmbeddingResponse{
		Response: merged,
		Usage:    merged.Usage,
	}
}

// fanOutEmbeddingSingle sends an embedding sub-request to a single channel.
// Order-preserving: texts larger than fanOutMaxShard are sent as sequential
// sub-batches on the SAME channel and re-based to the shard offset, so vector
// order never depends on which channel answered first (unlike rerank, which
// globally re-sorts by score and tolerates partial failure).
func fanOutEmbeddingSingle(
	_ context.Context,
	originalCtx *gin.Context,
	origMeta *metalib.Meta,
	channel *model.Channel,
	origRequest *relaymodel.GeneralOpenAIRequest,
	texts []string,
	offset int,
) fanOutEmbeddingResult {
	if len(texts) == 0 {
		return fanOutEmbeddingResult{offset: offset}
	}

	maxShard := fanOutMaxShard()
	var allData []openai.EmbeddingResponseItem
	var totalUsage relaymodel.Usage
	for start := 0; start < len(texts); start += maxShard {
		end := start + maxShard
		if end > len(texts) {
			end = len(texts)
		}
		chunk := texts[start:end]

		// Build a sub-request with the sliced input
		subRequest := *origRequest
		subRequest.Input = chunk

		// Create a meta clone for this channel
		subMeta := metalib.CloneMeta(origMeta, channel)

		// Create adaptor and build request
		adaptorImpl := relay.GetAdaptor(subMeta.APIType)
		if adaptorImpl == nil {
			return fanOutEmbeddingResult{
				err: errors.Errorf("invalid api type: %d", subMeta.APIType),
			}
		}
		adaptorImpl.Init(subMeta)

		// Convert request
		converted, err := adaptorImpl.ConvertRequest(originalCtx, relaymode.Embeddings, &subRequest)
		if err != nil {
			return fanOutEmbeddingResult{err: errors.Wrap(err, "convert request")}
		}

		bodyBytes, err := json.Marshal(converted)
		if err != nil {
			return fanOutEmbeddingResult{err: errors.Wrap(err, "marshal request")}
		}

		// Send request to upstream
		resp, err := adaptorImpl.DoRequest(originalCtx, subMeta, bytes.NewBuffer(bodyBytes))
		if err != nil {
			return fanOutEmbeddingResult{err: errors.Wrapf(err, "do request (sub-batch %d:%d of %d)", start, end, len(texts))}
		}

		func() {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				err = errors.Errorf("upstream returned status %d: %s", resp.StatusCode, string(body))
				return
			}

			// Parse response
			var respBody []byte
			respBody, err = io.ReadAll(resp.Body)
			if err != nil {
				err = errors.Wrap(err, "read response")
				return
			}

			var embeddingResp openai.EmbeddingResponse
			if err = json.Unmarshal(respBody, &embeddingResp); err != nil {
				err = errors.Wrap(err, "unmarshal response")
				return
			}
			// Re-base chunk-relative indices to shard-relative so the
			// outer merge (offset + Index) restores global input order.
			for i := range embeddingResp.Data {
				embeddingResp.Data[i].Index += start
			}
			allData = append(allData, embeddingResp.Data...)
			totalUsage.PromptTokens += embeddingResp.Usage.PromptTokens
			totalUsage.CompletionTokens += embeddingResp.Usage.CompletionTokens
			totalUsage.TotalTokens += embeddingResp.Usage.TotalTokens
		}()
		if err != nil {
			return fanOutEmbeddingResult{err: err}
		}
	}

	return fanOutEmbeddingResult{
		offset: offset,
		data:   allData,
		usage:  totalUsage,
	}
}

// weightedSplit is a contiguous slice of the original input together with its
// starting offset in the original array. The offset is needed by rerank fan-out
// so that each channel's returned indices can be mapped back to the original
// documents array.
type weightedSplit struct {
	offset int
	items  []string
}

// splitInputsByWeight distributes items across channels proportionally to their
// weights, preserving original order. Each returned split records where in the
// original array it starts.
func splitInputsByWeight(items []string, channels []*model.Channel) []weightedSplit {
	if len(channels) == 0 {
		return nil
	}
	if len(channels) == 1 {
		return []weightedSplit{{offset: 0, items: items}}
	}

	var totalWeight uint
	for _, ch := range channels {
		totalWeight += ch.GetWeight()
	}
	if totalWeight == 0 {
		totalWeight = uint(len(channels))
	}

	total := len(items)
	counts := make([]int, len(channels))
	assigned := 0
	for i, ch := range channels {
		counts[i] = int(math.Round(float64(total) * float64(ch.GetWeight()) / float64(totalWeight)))
		assigned += counts[i]
	}

	// Adjust for rounding errors
	diff := total - assigned
	for i := 0; diff != 0; i++ {
		if diff > 0 {
			counts[i%len(channels)]++
			diff--
		} else {
			idx := len(channels) - 1 - (i % len(channels))
			if counts[idx] > 0 {
				counts[idx]--
				diff++
			}
		}
	}

	result := make([]weightedSplit, len(channels))
	offset := 0
	for i, count := range counts {
		result[i] = weightedSplit{
			offset: offset,
			items:  items[offset : offset+count],
		}
		offset += count
	}

	return result
}

// mergeEmbeddingResults merges results from multiple channels back into a single
// response, preserving the original input order.
func mergeEmbeddingResults(results []fanOutEmbeddingResult) openai.EmbeddingResponse {
	totalItems := 0
	for _, r := range results {
		totalItems += len(r.data)
	}

	merged := make([]openai.EmbeddingResponseItem, 0, totalItems)
	var totalUsage relaymodel.Usage

	// Each result carries its start offset in the original input. A sub-request
	// returns items with indices relative to its own slice, so the global index is
	// offset + item.Index. Sorting by global index restores original input order,
	// which also holds when some sub-requests failed and are skipped.
	for _, r := range results {
		for _, item := range r.data {
			item.Index = r.offset + item.Index
			merged = append(merged, item)
		}
		totalUsage.PromptTokens += r.usage.PromptTokens
		totalUsage.CompletionTokens += r.usage.CompletionTokens
		totalUsage.TotalTokens += r.usage.TotalTokens
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].Index < merged[j].Index
	})

	return openai.EmbeddingResponse{
		Object: "list",
		Data:   merged,
		Usage:  totalUsage,
	}
}

// fanOutRerankResult holds the result from a single channel's rerank sub-request.
type fanOutRerankResult struct {
	results []fanoutRerankResultItem
	usage   relaymodel.Usage
	err     error
	// observability fields, filled in by the fan-out dispatcher (not the adaptor)
	channelId   int
	channelName string
	docCount    int
	latencyMs   int64
}

// FanOutRerankResponse is the merged rerank response from fan-out.
type FanOutRerankResponse struct {
	Response map[string]any
	Usage    relaymodel.Usage
}

// rerankRoundsResult is returned by dispatchRerankRounds: nil means the
// documents could not all be scored within the available channels.
//
// dispatchRerankRounds splits pending documents across the candidate channels
// (by weight), runs one parallel round, then re-dispatches the documents whose
// channel failed to the channels that actually answered. A channel that fails
// is dropped for the rest of this request; a round in which every channel
// fails ends the loop with nil. Each round therefore either empties pending
// or removes at least one channel, so the loop runs at most len(channels)
// rounds.
func dispatchRerankRounds(
	totalDocs int,
	pendingDocs []string,
	pendingIdx []int,
	candidates []*model.Channel,
	send func(round int, ch *model.Channel, docs []string, globalIdx []int) fanOutRerankResult,
	report func(ch *model.Channel, r fanOutRerankResult),
) []fanOutRerankResult {
	pending := pendingDocs
	idx := pendingIdx
	healthy := candidates
	var successful []fanOutRerankResult
	round := 0
	for len(pending) > 0 {
		round++
		if len(healthy) == 0 || round > len(candidates) {
			return nil
		}
		splits := splitInputsByWeight(pending, healthy)
		results := make([]fanOutRerankResult, len(healthy))
		var wg sync.WaitGroup
		for i, ch := range healthy {
			split := splits[i]
			if len(split.items) == 0 {
				continue
			}
			docs := append([]string(nil), split.items...)
			globalIdx := append([]int(nil), idx[split.offset:split.offset+len(split.items)]...)
			wg.Add(1)
			go func(slot int, channel *model.Channel, d []string, gi []int) {
				defer wg.Done()
				results[slot] = send(round, channel, d, gi)
				if results[slot].channelId == 0 {
					results[slot].channelId = channel.Id
					results[slot].channelName = channel.Name
					results[slot].docCount = len(d)
				}
			}(i, ch, docs, globalIdx)
		}
		wg.Wait()

		nextPending := make([]string, 0)
		nextIdx := make([]int, 0)
		nextHealthy := make([]*model.Channel, 0, len(healthy))
		for i, r := range results {
			if len(splits[i].items) == 0 {
				continue
			}
			if report != nil {
				report(healthy[i], r)
			}
			split := splits[i]
			if r.err != nil {
				nextPending = append(nextPending, split.items...)
				nextIdx = append(nextIdx, idx[split.offset:split.offset+len(split.items)]...)
				continue
			}
			successful = append(successful, r)
			nextHealthy = append(nextHealthy, healthy[i])
		}
		pending, idx, healthy = nextPending, nextIdx, nextHealthy
	}
	if len(successful) == 0 {
		return nil
	}
	return successful
}

// TryFanOutRerank attempts to split a large rerank batch across multiple
// channels for parallel processing. It returns:
//   - (nil, nil) when fan-out does not apply (small batch, <2 candidate
//     channels) — the caller uses the normal single-channel path;
//   - (resp, nil) when EVERY document was scored by some channel;
//   - (nil, err) when fan-out applied but could not score every document.
//
// Correctness rules (learned from the 2026-12-21 incident where one 120-doc
// request made all five rerank nodes time out, every channel got disabled and
// the caller got a 500):
//   - failed slices are re-dispatched to the channels that DID answer, round by
//     round, instead of being dropped as "partial results";
//   - the full batch is never re-sent to a single channel on failure (that is
//     guaranteed to time out again, just slower);
//   - a timeout is a capacity signal, not a dead channel: see
//     reportFanoutSubRequest.
func TryFanOutRerank(
	c *gin.Context,
	meta *metalib.Meta,
	rerankRequest *relaymodel.RerankRequest,
) (*FanOutRerankResponse, error) {
	if len(rerankRequest.Documents) < fanOutMinBatchSize() {
		return nil, nil
	}

	group := c.GetString(ctxkey.Group)
	modelName := rerankRequest.Model
	channels, err := model.GetChannelsFromCache(group, modelName)
	if err != nil || len(channels) < 2 {
		return nil, nil
	}

	maxPriority := channels[0].GetPriority()
	var candidateChannels []*model.Channel
	for _, ch := range channels {
		if ch.GetPriority() == maxPriority && !model.IsChannelSuspendedInCache(ch.Id) {
			candidateChannels = append(candidateChannels, ch)
		}
	}
	if len(candidateChannels) < 2 {
		return nil, nil
	}

	lg := gmw.GetLogger(c)
	lg.Info("rerank fan-out triggered",
		zap.Int("document_count", len(rerankRequest.Documents)),
		zap.Int("channels", len(candidateChannels)))

	// pending holds the documents that still need a score, in original order.
	pending := make([]string, len(rerankRequest.Documents))
	pendingIdx := make([]int, len(rerankRequest.Documents))
	for i, d := range rerankRequest.Documents {
		pending[i] = d
		pendingIdx[i] = i
	}
	reportCtx := gmw.Ctx(c)
	successful := dispatchRerankRounds(
		len(rerankRequest.Documents),
		pending,
		pendingIdx,
		candidateChannels,
		func(round int, channel *model.Channel, docs []string, globalIdx []int) fanOutRerankResult {
			start := time.Now()
			r := fanOutRerankSingle(nil, c, meta, channel, rerankRequest, docs, globalIdx)
			r.channelId = channel.Id
			r.channelName = channel.Name
			r.docCount = len(docs)
			r.latencyMs = time.Since(start).Milliseconds()
			return r
		},
		func(channel *model.Channel, r fanOutRerankResult) {
			reportFanoutSubRequest(reportCtx, group, modelName, channel.Id, r.err)
			if r.err != nil {
				lg.Warn("rerank fan-out sub-request failed, re-dispatching its documents",
					zap.Int("channel_id", r.channelId),
					zap.String("channel_name", r.channelName),
					zap.Int("doc_count", r.docCount),
					zap.Int64("latency_ms", r.latencyMs),
					zap.Error(r.err))
				return
			}
			lg.Info("rerank fan-out sub-request completed",
				zap.Int("channel_id", r.channelId),
				zap.String("channel_name", r.channelName),
				zap.Int("doc_count", r.docCount),
				zap.Int64("latency_ms", r.latencyMs))
		},
	)
	if successful == nil {
		return nil, errors.Errorf(
			"rerank fan-out failed: could not score every document (%d documents, %d channels)",
			len(rerankRequest.Documents), len(candidateChannels))
	}

	merged := mergeRerankResults(successful, rerankRequest.TopN)
	return &FanOutRerankResponse{
		Response: merged,
		Usage:    merged["usage"].(relaymodel.Usage),
	}, nil
}

// fanOutRerankSingle sends a rerank sub-request to a single channel.
// globalIdx maps each document in this slice back to its position in the
// original documents array, so each returned index is the caller's index.
func fanOutRerankSingle(
	_ context.Context,
	originalCtx *gin.Context,
	origMeta *metalib.Meta,
	channel *model.Channel,
	origRequest *relaymodel.RerankRequest,
	documents []string,
	globalIdx []int,
) fanOutRerankResult {
	if len(documents) == 0 {
		return fanOutRerankResult{}
	}

	subRequest := origRequest.Clone()
	subRequest.Documents = documents
	// Ask for every document in this slice back (not the caller's top_n): the
	// merged response is what trims to top_n, and a slice that only returned
	// its local top-3 would silently leave the rest of its documents unscored.
	all := len(documents)
	subRequest.TopN = &all

	subMeta := metalib.CloneMeta(origMeta, channel)

	adaptorImpl := relay.GetAdaptor(subMeta.APIType)
	if adaptorImpl == nil {
		return fanOutRerankResult{
			err: errors.Errorf("invalid api type: %d", subMeta.APIType),
		}
	}
	adaptorImpl.Init(subMeta)

	rerankAdaptor, ok := adaptorImpl.(adaptor.RerankAdaptor)
	if !ok {
		return fanOutRerankResult{
			err: errors.Errorf("rerank not supported by adaptor %s", adaptorImpl.GetChannelName()),
		}
	}

	converted, err := rerankAdaptor.ConvertRerankRequest(originalCtx, subRequest)
	if err != nil {
		return fanOutRerankResult{err: errors.Wrap(err, "convert rerank request")}
	}

	bodyBytes, err := json.Marshal(converted)
	if err != nil {
		return fanOutRerankResult{err: errors.Wrap(err, "marshal rerank request")}
	}

	resp, err := adaptorImpl.DoRequest(originalCtx, subMeta, bytes.NewBuffer(bodyBytes))
	if err != nil {
		return fanOutRerankResult{err: errors.Wrap(err, "do rerank request")}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fanOutRerankResult{
			err: errors.Errorf("upstream returned status %d: %s", resp.StatusCode, string(body)),
		}
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fanOutRerankResult{err: errors.Wrap(err, "read rerank response")}
	}

	var rerankResp struct {
		Results []fanoutRerankResultItem `json:"results,omitempty"`
		Data    []fanoutRerankResultItem `json:"data,omitempty"`
		Usage   *relaymodel.Usage        `json:"usage,omitempty"`
	}
	if err := json.Unmarshal(respBody, &rerankResp); err != nil {
		return fanOutRerankResult{err: errors.Wrap(err, "unmarshal rerank response")}
	}

	results := rerankResp.Results
	if len(results) == 0 {
		results = rerankResp.Data
	}
	if len(results) != len(documents) {
		return fanOutRerankResult{
			err: errors.Errorf("rerank channel returned %d results for %d documents", len(results), len(documents)),
		}
	}

	// Map each result back to its original global position in the documents
	// array; a local index outside this slice makes the response unusable.
	for i := range results {
		local := results[i].Index
		if local < 0 || local >= len(globalIdx) {
			return fanOutRerankResult{
				err: errors.Errorf("rerank channel returned out-of-range index %d for %d documents", local, len(documents)),
			}
		}
		results[i].Index = globalIdx[local]
	}

	var usage relaymodel.Usage
	if rerankResp.Usage != nil {
		usage = *rerankResp.Usage
	}

	return fanOutRerankResult{
		results: results,
		usage:   usage,
	}
}

// mergeRerankResults merges rerank results from multiple channels, sorts by
// relevance score, and applies top_n. The original (global) document indices
// are preserved so the caller can map results back to the documents it sent.
func mergeRerankResults(results []fanOutRerankResult, topN *int) map[string]any {
	var allResults []fanoutRerankResultItem
	var totalUsage relaymodel.Usage

	for _, r := range results {
		allResults = append(allResults, r.results...)
		totalUsage.PromptTokens += r.usage.PromptTokens
		totalUsage.CompletionTokens += r.usage.CompletionTokens
		totalUsage.TotalTokens += r.usage.TotalTokens
	}

	sort.Slice(allResults, func(i, j int) bool {
		return allResults[i].RelevanceScore > allResults[j].RelevanceScore
	})

	if topN != nil && *topN < len(allResults) {
		allResults = allResults[:*topN]
	}

	return map[string]any{
		"object":  "list",
		"results": allResults,
		"usage":   totalUsage,
	}
}
