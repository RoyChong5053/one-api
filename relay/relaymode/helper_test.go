package relaymode

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetByPathRealtime(t *testing.T) {
	t.Parallel()
	require.Equal(t, Realtime, GetByPath("/v1/realtime"), "expected Realtime")
	require.Equal(t, Realtime, GetByPath("/v1/realtime?model=gpt-4o-realtime-preview"), "expected Realtime with query")
}

func TestGetByPathVideos(t *testing.T) {
	t.Parallel()
	require.Equal(t, Videos, GetByPath("/v1/videos"), "expected Videos")
	require.Equal(t, Videos, GetByPath("/v1/videos/video_123"), "expected Videos with path segment")
}

func TestGetByPathFFmpeg(t *testing.T) {
	t.Parallel()
	require.Equal(t, FFmpeg, GetByPath("/v1/ffmpeg"), "expected FFmpeg for /v1/ffmpeg")
	require.Equal(t, FFmpeg, GetByPath("/v1/ffmpeg?model=ffmpeg-avif"), "expected FFmpeg with query params")
}

func TestGetByPathFFmpeg_NotMatched(t *testing.T) {
	t.Parallel()
	// Paths that should NOT match FFmpeg
	require.Equal(t, Unknown, GetByPath("/ffmpeg"), "bare path should not match FFmpeg")
	require.Equal(t, Unknown, GetByPath("/v2/ffmpeg"), "v2 should not match FFmpeg")
	// Prefix match is intentional (same as /v1/videos): subpaths resolve to FFmpeg
	require.Equal(t, FFmpeg, GetByPath("/v1/ffmpeg/status"), "subpath should prefix-match FFmpeg")
}

func TestFFmpegModeString(t *testing.T) {
	t.Parallel()
	require.Equal(t, "ffmpeg", String(FFmpeg))
}
