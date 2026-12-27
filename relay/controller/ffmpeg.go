package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/gin-middlewares/v7"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// ffmpegRequest is the minimal envelope of a /v1/ffmpeg request. The full
// body is passed through to the upstream ffmpeg worker untouched; only these
// fields are inspected here (model drives routing + model mapping, op is
// recorded in the audit log).
type ffmpegRequest struct {
	Model string `json:"model"`
	Op    string `json:"op"`
}

// RelayFFmpegHelper handles POST /v1/ffmpeg: image transcoding requests for
// stateless ffmpeg workers. The request body is forwarded verbatim and the
// worker's JSON response is written back verbatim (no OpenAI-shape parsing).
//
// Billing: ffmpeg-* capability models carry no pricing, so quota is always
// zero — no pre-consume/refund dance, just a zero-quota audit log like the
// proxy helper. Channels serving this endpoint should be flagged local_model
// (no relay timeout cap) so slow AVIF jobs are not cut off.
func RelayFFmpegHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	meta := metalib.GetByContext(c)

	if err := logClientRequestPayload(c, "ffmpeg"); err != nil {
		return openai.ErrorWrapper(err, "invalid_ffmpeg_request", http.StatusBadRequest)
	}

	// The body is already cached by the auth middleware (getRequestModel →
	// UnmarshalBodyReusable); parse the minimal envelope for routing, then
	// forward the raw bytes.
	body, err := common.GetRequestBody(c)
	if err != nil {
		return openai.ErrorWrapper(err, "read_ffmpeg_request_failed", http.StatusBadRequest)
	}
	var req ffmpegRequest
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return openai.ErrorWrapper(errors.Wrap(err, "parse ffmpeg request"), "invalid_ffmpeg_request", http.StatusBadRequest)
		}
	}
	if strings.TrimSpace(req.Model) == "" {
		return openai.ErrorWrapper(errors.New("ffmpeg request missing model field"), "invalid_ffmpeg_request", http.StatusBadRequest)
	}

	meta.IsStream = false
	meta.OriginModelName = req.Model
	meta.ActualModelName = metalib.GetMappedModelName(req.Model, meta.ModelMapping)
	meta.EnsureActualModelName(req.Model)
	metalib.Set2Context(c, meta)

	adaptorImpl := relay.GetAdaptor(meta.APIType)
	if adaptorImpl == nil {
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", meta.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	adaptorImpl.Init(meta)

	// For OpenAICompatible channels GetRequestURL passes the request path
	// through, so /v1/ffmpeg reaches the worker as {base_url}/v1/ffmpeg.
	resp, err := adaptorImpl.DoRequest(c, meta, bytes.NewReader(body))
	if err != nil {
		return openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}
	defer resp.Body.Close()

	if isErrorHappened(meta, resp) {
		return RelayErrorHandlerWithContext(c, resp)
	}

	writeFFmpegResponse(c, resp)

	// Zero-quota audit log (mirrors RelayProxyHelper).
	quotaId := c.GetInt(ctxkey.Id)
	requestId := c.GetString(ctxkey.RequestId)
	traceId := tracing.GetTraceID(c)
	modelName := meta.ActualModelName
	tokenName := meta.TokenName
	userId := meta.UserId
	channelId := meta.ChannelId
	elapsed := helper.CalcElapsedTime(meta.StartTime)
	op := strings.TrimSpace(req.Op)
	go func() {
		gctx, cancel := context.WithTimeout(gmw.BackgroundCtx(c), 30*time.Second)
		defer cancel()

		model.RecordConsumeLog(gctx, &model.Log{
			UserId:           userId,
			ChannelId:        channelId,
			PromptTokens:     0,
			CompletionTokens: 0,
			ModelName:        modelName,
			TokenName:        tokenName,
			Quota:            0,
			Content:          "ffmpeg request, no quota consumption (op=" + op + ")",
			IsStream:         false,
			ElapsedTime:      elapsed,
			TraceId:          traceId,
			RequestId:        requestId,
		})
		model.UpdateUserUsedQuotaAndRequestCount(userId, 0)
		model.UpdateChannelUsedQuota(channelId, 0)

		if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, 0); err != nil {
			gmw.GetLogger(gctx).Error("update user request cost failed", zap.Error(err))
		}
	}()

	return nil
}

// writeFFmpegResponse copies the upstream worker's response to the client
// verbatim: status code, non-hop-by-hop headers, and the raw JSON body.
// Content-Length is intentionally skipped (net/http re-frames the body).
func writeFFmpegResponse(c *gin.Context, resp *http.Response) {
	skip := map[string]bool{
		"Connection":        true,
		"Transfer-Encoding": true,
		"Content-Length":    true,
	}
	for key, values := range resp.Header {
		if skip[key] {
			continue
		}
		for _, value := range values {
			c.Writer.Header().Add(key, value)
		}
	}
	c.Status(resp.StatusCode)
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		gmw.GetLogger(c).Warn("write ffmpeg response to client failed",
			zap.Error(err), zap.Int("status_code", resp.StatusCode))
	}
}
