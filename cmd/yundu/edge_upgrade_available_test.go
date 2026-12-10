package main

import "testing"

func TestEdgeUpgradeAvailableBaseVersion(t *testing.T) {
	cases := []struct {
		agent, master string
		online        bool
		want          bool
	}{
		{"v1.9.2", "v1.9.2-nep.9", true, false},
		{"v1.9.2", "v1.9.2-nep.12", true, false},
		{"v1.9.2-nep.12", "v1.9.2", true, false},
		{"v1.9.2", "v1.9.3-nep.12", true, true},
		{"v1.9.2", "v1.9.3-nep.1", true, true},
		{"", "v1.9.2-nep.9", true, false},
		{"v1.9.2", "v1.9.2", true, false},
		{"v1.9.2", "v1.9.2-nep.9", false, false},
	}
	for _, c := range cases {
		if got := edgeUpgradeAvailable(c.online, c.agent, c.master); got != c.want {
			t.Errorf("edgeUpgradeAvailable(online=%v, agent=%q, master=%q) = %v, want %v", c.online, c.agent, c.master, got, c.want)
		}
	}
}
