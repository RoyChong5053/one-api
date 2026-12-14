package adaptor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestRelayTimeoutFor pins the deadline precedence:
// explicit relay_timeout_sec > local profile > module default > cloud cap.
func TestRelayTimeoutFor(t *testing.T) {
	prevRelay, prevLocal, prevRerank, prevEmbed :=
		config.RelayTimeout, config.LocalRelayTimeout, config.RerankTimeout, config.EmbeddingTimeout
	t.Cleanup(func() {
		config.RelayTimeout = prevRelay
		config.LocalRelayTimeout = prevLocal
		config.RerankTimeout = prevRerank
		config.EmbeddingTimeout = prevEmbed
	})

	config.RelayTimeout = 120
	config.LocalRelayTimeout = 0
	config.RerankTimeout = 45
	config.EmbeddingTimeout = 30

	cloud := &meta.Meta{Mode: relaymode.ChatCompletions}
	local := &meta.Meta{Mode: relaymode.ChatCompletions, Config: model.ChannelConfig{LocalModel: true}}
	localWithCap := &meta.Meta{
		Mode:   relaymode.ChatCompletions,
		Config: model.ChannelConfig{LocalModel: true, RelayTimeoutSec: 300},
	}
	cloudWithCap := &meta.Meta{
		Mode:   relaymode.ChatCompletions,
		Config: model.ChannelConfig{RelayTimeoutSec: 30},
	}
	rerankLocal := &meta.Meta{Mode: relaymode.Rerank, Config: model.ChannelConfig{LocalModel: true}}

	require.Equal(t, 120*time.Second, relayTimeoutFor(cloud), "cloud chat keeps the cap")
	require.Equal(t, time.Duration(0), relayTimeoutFor(local), "local chat has no total-duration deadline")
	require.Equal(t, 300*time.Second, relayTimeoutFor(localWithCap), "explicit cap wins for local")
	require.Equal(t, 30*time.Second, relayTimeoutFor(cloudWithCap), "explicit cap wins for cloud")
	require.Equal(t, 45*time.Second, relayTimeoutFor(rerankLocal), "rerank keeps its module budget")

	// A per-channel cap also applies to rerank/embedding so an operator has one
	// knob for a channel that serves several endpoints.
	rerankWithCap := &meta.Meta{Mode: relaymode.Rerank, Config: model.ChannelConfig{RelayTimeoutSec: 90}}
	require.Equal(t, 90*time.Second, relayTimeoutFor(rerankWithCap))

	// EmbeddingTimeout<=0 preserves the historical RelayTimeout fallback.
	config.EmbeddingTimeout = 0
	embed := &meta.Meta{Mode: relaymode.Embeddings}
	require.Equal(t, 120*time.Second, relayTimeoutFor(embed))
}
