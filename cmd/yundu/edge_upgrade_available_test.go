package main

import "testing"

func TestEdgeRemoteUpgradeNeverAvailable(t *testing.T) {
	cases := []struct {
		agent, master string
		online        bool
		enabled       bool
		want          bool
	}{
		{"v1.9.2", "v1.9.2-nep.9", true, true, false},
		{"v1.9.2", "v1.9.2-nep.12", true, true, false},
		{"v1.9.2-nep.12", "v1.9.2", true, true, false},
		{"v1.9.2", "v1.9.3-nep.12", true, true, false},
		{"v1.9.2", "v1.9.3-nep.1", true, true, false},
		{"", "v1.9.2-nep.9", true, true, false},
		{"v1.9.2", "v1.9.2", true, true, false},
		{"v1.9.2", "v1.9.2-nep.9", false, true, false},
		{"v1.9.2", "v1.9.3-nep.12", true, false, false},
		{"v1.9.2", "v1.9.3-nep.12", false, false, false},
	}
	for _, c := range cases {
		if got := edgeUpgradeAvailable(c.online, c.enabled, c.agent, c.master); got != c.want {
			t.Errorf("edgeUpgradeAvailable(online=%v, enabled=%v, agent=%q, master=%q) = %v, want %v", c.online, c.enabled, c.agent, c.master, got, c.want)
		}
	}
}
