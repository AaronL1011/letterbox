package ratelimit

import (
	"testing"

	"github.com/aaronl1011/letterbox/internal/platform/config"
)

// Nodes that share a cluster share limits, whether NATS is external or embedded
// and clustered; counted per node, a limit allows that much again per node.
func TestLimitsAreSharedWhenThereAreOtherNodes(t *testing.T) {
	for name, c := range map[string]struct {
		cfg  config.Config
		want string
	}{
		"single node":       {config.Config{}, "local"},
		"external NATS":     {config.Config{NATSURL: "nats://nats:4222"}, "kv"},
		"embedded, cluster": {config.Config{Cluster: config.Cluster{Listen: "127.0.0.1:6250"}}, "kv"},
	} {
		if got := defaultMode(c.cfg); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}
