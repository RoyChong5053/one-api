package model

// RelayProfile is the set of relay behaviours that differ between a cloud
// upstream and a self-hosted / LAN one. Keeping them in a single authority (and
// not in scattered `if local` branches) is what makes the "local model"
// checkbox a coherent set of settings rather than one timeout tweak.
//
// It is deliberately narrower than the cost-class automation policy that was
// tried and then removed: it only selects transport and failure behaviour the
// operator explicitly opted into, and never re-introduces health-score band
// gating (which starved demoted free channels of the traffic they needed to
// recover).
type RelayProfile struct {
	// LocalModel reports whether the local profile applies.
	LocalModel bool

	// SuspendOnUpstreamError: when false, an upstream 5xx (including a buffered
	// stream cut) neither suspends the ability nor auto-disables the channel.
	// Liveness is owned by the LAN supervisor instead, which distinguishes "the
	// host is off" from "generation was slow".
	SuspendOnUpstreamError bool

	// CountFailures: when false, relay failures are not folded into the
	// consecutive-failure counter used for auto-disable.
	CountFailures bool

	// AllowStreamBuffer: when false, per-channel stream-cut detection
	// (buffered streaming) is ignored for this channel.
	AllowStreamBuffer bool
}

var (
	// cloudRelayProfile is the historical behaviour: a paid/free upstream is
	// judged by its relay failures and may be parked or disabled.
	cloudRelayProfile = RelayProfile{
		LocalModel:             false,
		SuspendOnUpstreamError: true,
		CountFailures:          true,
		AllowStreamBuffer:      true,
	}

	// localRelayProfile treats the upstream as slow-by-nature and always
	// reachable at the LAN level. A cut stream usually means the caller or the
	// relay gave up, so it must not count against the channel.
	localRelayProfile = RelayProfile{
		LocalModel:             true,
		SuspendOnUpstreamError: false,
		CountFailures:          false,
		AllowStreamBuffer:      false,
	}
)

// RelayProfileForConfig returns the relay profile encoded by a channel config.
func RelayProfileForConfig(cfg ChannelConfig) RelayProfile {
	if cfg.LocalModel {
		return localRelayProfile
	}
	return cloudRelayProfile
}

// RelayProfileFor returns the relay profile for a channel row. An unreadable
// config falls back to the cloud profile so a broken row keeps the safe,
// historical behaviour.
func RelayProfileFor(ch *Channel) RelayProfile {
	if ch == nil {
		return cloudRelayProfile
	}
	cfg, err := ch.LoadConfig()
	if err != nil {
		return cloudRelayProfile
	}
	return RelayProfileForConfig(cfg)
}
