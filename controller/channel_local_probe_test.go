package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Laisky/one-api/model"
)

// The readiness probe must authenticate with the channel's own key, the same
// way the relay does. Upstreams behind a bearer token (modeldeck) answer 401
// to an anonymous GET /v1/models, which used to look like a dead service and
// got the channel auto-disabled on every supervisor tick.
func TestProbeLocalChannelAuthenticatesWithChannelKey(t *testing.T) {
	const want = "Bearer secret-token"
	var gotAuth, gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if gotAuth != want {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	base := srv.URL
	ch := &model.Channel{Id: 1, BaseURL: &base, Key: "secret-token"}

	verdict, why, _ := probeLocalChannel(ch, 2*time.Second)
	if verdict != localProbeOK {
		t.Fatalf("verdict=%q why=%q, want OK (probe must send the channel key)", verdict, why)
	}
	if gotAuth != want {
		t.Fatalf("Authorization=%q, want %q", gotAuth, want)
	}
	if gotPath != "/v1/models" {
		t.Fatalf("probed path=%q, want /v1/models", gotPath)
	}

	// A wrong key must still be reported as a broken service.
	ch.Key = "wrong-token"
	verdict, why, _ = probeLocalChannel(ch, 2*time.Second)
	if verdict != localProbeServiceDown {
		t.Fatalf("verdict=%q why=%q, want service_down", verdict, why)
	}
}

func TestChannelProbeKey(t *testing.T) {
	cases := []struct {
		name string
		key  string
		want string
	}{
		{"empty", "", ""},
		{"plain", "deck-abc", "deck-abc"},
		{"padded", "  deck-abc\n", "deck-abc"},
		{"multiline uses first", "deck-abc\ndeck-def", "deck-abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := &model.Channel{Id: 1, Key: tc.key}
			if got := channelProbeKey(ch); got != tc.want {
				t.Fatalf("channelProbeKey=%q want %q", got, tc.want)
			}
		})
	}
}
