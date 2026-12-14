package adaptor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/gin-middlewares/v7"
	gutils "github.com/Laisky/go-utils/v6"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	extraRequestHeaderPrefix = "X-"
	requestPreviewLimit      = 4096
)

func SetupCommonRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) {
	req.Header.Set("Content-Type", c.Request.Header.Get("Content-Type"))
	req.Header.Set("Accept", c.Request.Header.Get("Accept"))
	for key, values := range c.Request.Header {
		if strings.HasPrefix(key, extraRequestHeaderPrefix) {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	}
	if meta.IsStream && c.Request.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "text/event-stream")
	}
}

// relayTimeoutFor resolves the upstream deadline for one request. Order of
// precedence:
//
//  1. the channel's explicit relay_timeout_sec (0 = unset);
//  2. rerank / embedding have their own module budgets (a local channel that
//     also serves embeddings keeps EmbeddingTimeout, which is already tuned for
//     CPU-only nodes);
//  3. a channel flagged as a local model uses LocalRelayTimeout, which defaults
//     to 0 = no total-duration cap;
//  4. everything else uses RelayTimeout (the cloud cap).
func relayTimeoutFor(meta *meta.Meta) time.Duration {
	var timeout time.Duration
	switch {
	case meta != nil && meta.Mode == relaymode.Rerank:
		timeout = time.Duration(config.RerankTimeout) * time.Second
	case meta != nil && meta.Mode == relaymode.Embeddings:
		timeout = time.Duration(config.EmbeddingTimeout) * time.Second
		if timeout <= 0 {
			timeout = time.Duration(config.RelayTimeout) * time.Second
		}
	case meta != nil && meta.Config.LocalModel:
		timeout = time.Duration(config.LocalRelayTimeout) * time.Second
	default:
		timeout = time.Duration(config.RelayTimeout) * time.Second
	}
	if meta != nil && meta.Config.RelayTimeoutSec > 0 {
		// An explicit per-channel cap wins over the profile default, so a slow
		// free tier can be given more room than the cloud cap without being
		// declared local.
		timeout = time.Duration(meta.Config.RelayTimeoutSec) * time.Second
	}
	return timeout
}

func DoRequestHelper(a Adaptor, c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	fullRequestURL, err := a.GetRequestURL(meta)
	if err != nil {
		return nil, errors.Wrap(err, "get request url failed")
	}
	if meta != nil {
		meta.UpstreamRequestURL = fullRequestURL
	}

	var (
		preview   []byte
		truncated bool
		bodySize  = -1
	)
	if requestBody != nil {
		if sized, ok := requestBody.(interface{ Len() int }); ok {
			bodySize = sized.Len()
		} else if sized64, ok := requestBody.(interface{ Size() int64 }); ok {
			bodySize = int(sized64.Size())
		}
		if seeker, ok := requestBody.(io.ReadSeeker); ok {
			currentPos, _ := seeker.Seek(0, io.SeekCurrent)
			if bodySize < 0 {
				total, err := seeker.Seek(0, io.SeekEnd)
				if err == nil {
					bodySize = int(total)
				}
			}
			_, _ = seeker.Seek(currentPos, io.SeekStart)
			buf := make([]byte, requestPreviewLimit+1)
			n, err := seeker.Read(buf)
			if err != nil && !errors.Is(err, io.EOF) {
				n = 0
			}
			if n > requestPreviewLimit {
				preview = append([]byte(nil), buf[:requestPreviewLimit]...)
				truncated = true
			} else {
				preview = append([]byte(nil), buf[:n]...)
				truncated = false
			}
			_, _ = seeker.Seek(currentPos, io.SeekStart)
		}
	}

	// Apply a per-request context deadline so that different relay modes can use
	// different upstream timeouts. Rerank and embedding (many docs on slow
	// CPU-only llama.cpp nodes) use their own timeouts; everything else uses
	// RelayTimeout. EmbeddingTimeout=0 falls back to RelayTimeout. A per-channel
	// relay_timeout_sec wins over every default, and a channel flagged as a
	// local model is exempt from the cloud cap (see relayTimeoutFor).
	reqCtx := gmw.Ctx(c)
	timeout := relayTimeoutFor(meta)
	if timeout > 0 {
		// Keep the deadline for the whole upstream exchange (including response
		// body read), but do NOT call cancel() here: resp.Body is consumed by
		// the caller after this function returns, and canceling immediately
		// aborts that read with "context canceled". The deadline fires
		// automatically at timeout, matching the historical http.Client.Timeout
		// behavior (total request + body read capped at the timeout).
		reqCtx, _ = context.WithTimeout(reqCtx, timeout)
	}

	req, err := gutils.NewReusableRequest(reqCtx,
		c.Request.Method, fullRequestURL, requestBody)
	if err != nil {
		return nil, errors.Wrap(err, "new request failed")
	}

	req.Header.Set("Content-Type", c.GetString(ctxkey.ContentType))

	err = a.SetupRequestHeader(c, req, meta)
	if err != nil {
		return nil, errors.Wrap(err, "setup request header failed")
	}

	// Prepare tagged logger and propagate to context
	lg := gmw.GetLogger(c).With(
		zap.String("url", fullRequestURL),
		zap.Int("channelId", meta.ChannelId),
		zap.Int("userId", meta.UserId),
		zap.String("model", meta.ActualModelName),
		zap.String("channelName", a.GetChannelName()),
	)
	ctx := gmw.Ctx(c)
	ctx = gmw.SetLogger(ctx, lg)

	// Log upstream request for billing tracking
	fields := []zap.Field{
		zap.String("method", req.Method),
		zap.String("url", fullRequestURL),
		zap.Bool("body_truncated", truncated),
		zap.ByteString("body_preview", preview),
	}
	if bodySize >= 0 {
		fields = append(fields, zap.Int("body_bytes", bodySize))
	}
	lg.Debug("forwarding request to upstream channel", fields...)

	// Optionally: Record when request is forwarded to upstream (non-standard event)
	tracing.RecordTraceTimestamp(c, model.TimestampRequestForwarded)
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)

	resp, err := DoRequest(c, req)
	if err != nil {
		// Return error without logging - let the calling ErrorWrapper function handle logging
		// This prevents duplicate logging when ErrorWrapper also logs the error
		return nil, errors.Wrapf(err, "upstream request failed for channel %s (id: %d)", a.GetChannelName(), meta.ChannelId)
	}
	// Add debug log for non-200 statuses to help diagnose model mapping issues
	if resp != nil && resp.StatusCode >= 400 {
		lg.Debug("upstream returned error status",
			zap.Int("status", resp.StatusCode),
			zap.String("model", meta.ActualModelName),
			zap.String("url", fullRequestURL),
		)
	}

	return resp, nil
}

func DoRequest(c *gin.Context, req *http.Request) (*http.Response, error) {
	// keep logger from context if available
	httpClient := client.HTTPClient
	if httpClient == nil {
		client.Init()
		httpClient = client.HTTPClient
		if httpClient == nil {
			httpClient = http.DefaultClient
		}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, errors.Wrap(err, "perform upstream request")
	}
	if resp == nil {
		return nil, errors.New("resp is nil")
	}

	// Optionally: Record when first response is received from upstream (non-standard event)
	tracing.RecordTraceTimestamp(c, model.TimestampFirstUpstreamResponse)

	// Stamp the arrival of the first body byte so the health engine can derive
	// time-to-first-token. Wrapping resp.Body here is deliberate: DoRequest is
	// the single choke point every adaptor funnels through, and measuring on the
	// upstream side keeps the signal independent of client-side buffering — for
	// buffered-stream models the client only observes bytes at commit time, which
	// is the end of the stream rather than the first token.
	if resp.Body != nil {
		resp.Body = &firstByteStampingBody{ReadCloser: resp.Body, c: c}
	}

	if req.Body != nil {
		_ = req.Body.Close()
	}
	if c.Request != nil && c.Request.Body != nil {
		_ = c.Request.Body.Close()
	}

	return resp, nil
}

// firstByteStampingBody records the time the first upstream body byte becomes
// available, once. It is a thin pass-through otherwise.
type firstByteStampingBody struct {
	io.ReadCloser
	c       *gin.Context
	stamped atomic.Bool
}

func (b *firstByteStampingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.stamped.CompareAndSwap(false, true) {
		b.c.Set(ctxkey.UpstreamFirstByteAt, time.Now())
	}
	return n, err
}
