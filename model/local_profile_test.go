package model

import "testing"

// TestRelayProfileForConfig pins the two profiles selected by the "local model"
// checkbox. The local profile must opt out of every automated reaction that
// would take a reachable self-hosted server out of rotation.
func TestRelayProfileForConfig(t *testing.T) {
	cloud := RelayProfileForConfig(ChannelConfig{})
	if cloud.LocalModel {
		t.Fatal("empty config must be the cloud profile")
	}
	if !cloud.SuspendOnUpstreamError || !cloud.CountFailures || !cloud.AllowStreamBuffer {
		t.Fatalf("cloud profile changed: %+v", cloud)
	}

	local := RelayProfileForConfig(ChannelConfig{LocalModel: true})
	if !local.LocalModel {
		t.Fatal("local_model:true must select the local profile")
	}
	if local.SuspendOnUpstreamError {
		t.Fatal("local profile must not suspend on upstream errors")
	}
	if local.CountFailures {
		t.Fatal("local profile must not count relay failures toward auto-disable")
	}
	if local.AllowStreamBuffer {
		t.Fatal("local profile must not buffer streams")
	}
}

// TestLocalModelEnabled asserts the flag is read from the channel's serialized
// config, and that a nil channel is not local.
func TestLocalModelEnabled(t *testing.T) {
	on := &Channel{Id: 1, Config: `{"local_model":true}`}
	if !on.LocalModelEnabled() {
		t.Fatal("flag should be enabled")
	}

	off := &Channel{Id: 2, Config: `{"stream_cut_detection":true}`}
	if off.LocalModelEnabled() {
		t.Fatal("flag should be disabled")
	}

	if (&Channel{}).LocalModelEnabled() {
		t.Fatal("empty config should not be local")
	}

	var nilChannel *Channel
	if nilChannel.LocalModelEnabled() {
		t.Fatal("nil channel should not be local")
	}
	if RelayProfileFor(nilChannel).LocalModel {
		t.Fatal("nil channel should fall back to the cloud profile")
	}
}
