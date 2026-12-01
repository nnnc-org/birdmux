package doctor

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/netbird"
)

func pfx(s string) netip.Prefix { return netip.MustParsePrefix(s) }

// The ip rules seen on the development machine: NetBird and Tailscale
// side by side.
func realRules() []inspect.Rule {
	return []inspect.Rule{
		{Priority: 0, Table: 255, SuppressPrefixlen: -1},
		{Priority: 105, Table: 254, SuppressPrefixlen: 0},
		{Priority: 110, Table: 7120, Mark: 0x1bd00, HasMark: true, Invert: true, SuppressPrefixlen: -1},
		{Priority: 5210, Table: 254, Mark: 0x80000, Mask: 0xff0000, HasMark: true, SuppressPrefixlen: -1},
		{Priority: 5230, Table: 253, Mark: 0x80000, Mask: 0xff0000, HasMark: true, SuppressPrefixlen: -1},
		{Priority: 5250, Table: 0, Mark: 0x80000, Mask: 0xff0000, HasMark: true, SuppressPrefixlen: -1},
		{Priority: 5270, Table: 52, SuppressPrefixlen: -1},
		{Priority: 32766, Table: 254, SuppressPrefixlen: -1},
		{Priority: 32767, Table: 253, SuppressPrefixlen: -1},
	}
}

func healthyHost() *inspect.Host {
	return &inspect.Host{
		Rules: realRules(),
		Routes: []inspect.Route{
			{Table: 254, Dst: pfx("0.0.0.0/0"), Dev: "eth0"},
			{Table: 254, Dst: pfx("192.168.1.0/24"), Dev: "eth0"},
			{Table: 254, Dst: pfx("100.96.0.0/16"), Dev: "wt0"},
			{Table: 7120, Dst: pfx("10.10.0.0/16"), Dev: "wt0"},
			{Table: 52, Dst: pfx("100.100.100.100/32"), Dev: "tailscale0"},
		},
		Sysctl: map[string]string{
			"net/ipv4/ip_forward":             "1",
			"net/ipv4/conf/all/rp_filter":     "0",
			"net/ipv4/conf/default/rp_filter": "1",
		},
		Modules:         map[string]bool{"nf_tables": true, "wireguard": true},
		ResolvConf:      "nameserver 127.0.0.53\n",
		ResolvedRunning: true,
		SystemdRunning:  true,
		NetbirdPath:     "/run/current-system/sw/bin/netbird",
		NetbirdVersion:  netbird.TestedVersion,
	}
}

func find(t *testing.T, checks []Check, name string) Check {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check named %q in %+v", name, checks)
	return Check{}
}

func TestRuleOwners(t *testing.T) {
	cfg := config.Default()
	want := []string{"kernel", "netbird", "netbird", "tailscale", "tailscale", "tailscale", "tailscale", "kernel", "kernel"}
	for i, r := range realRules() {
		if got := RuleOwner(r, cfg); got != want[i] {
			t.Errorf("rule prio %d: owner %q, want %q", r.Priority, got, want[i])
		}
	}
	bm := []inspect.Rule{
		{Priority: 100, Table: 7300},
		{Priority: 101, Table: 254, Src: pfx("10.231.0.0/30")},
	}
	for _, r := range bm {
		if got := RuleOwner(r, cfg); got != "birdmux" {
			t.Errorf("birdmux rule prio %d: owner %q", r.Priority, got)
		}
	}
}

func TestHealthyHost(t *testing.T) {
	cfg := config.Default()
	checks := Evaluate(cfg, healthyHost(), nil)
	for _, c := range checks {
		if c.Level == Fail || c.Level == Warn {
			t.Errorf("unexpected %s: %s: %s", c.Level, c.Name, c.Detail)
		}
	}
	rules := find(t, checks, "ip rules")
	if !strings.Contains(rules.Detail, "netbird (105, 110)") || !strings.Contains(rules.Detail, "tailscale (5210-5270)") {
		t.Errorf("ip rules detail = %q", rules.Detail)
	}
}

func TestRuleClash(t *testing.T) {
	h := healthyHost()
	h.Rules = append(h.Rules, inspect.Rule{Priority: 100, Table: 99})
	c := find(t, Evaluate(config.Default(), h, nil), "rule clashes")
	if c.Level != Fail || !strings.Contains(c.Detail, "priority 100") {
		t.Errorf("clash not reported: %+v", c)
	}
}

func TestVethPoolOverlap(t *testing.T) {
	h := healthyHost()
	h.Routes = append(h.Routes,
		inspect.Route{Table: 254, Dst: pfx("10.231.5.0/24"), Dev: "docker0"},
		inspect.Route{Table: 7120, Dst: pfx("10.0.0.0/8"), Dev: "wt0"},
		inspect.Route{Table: 254, Dst: pfx("10.231.0.0/30"), Dev: "bm-client"}, // ours: ignored
	)
	c := find(t, Evaluate(config.Default(), h, nil), "veth pool 10.231.0.0/16")
	if c.Level != Fail || !strings.Contains(c.Detail, "collides with 10.231.5.0/24 (table 254 dev docker0)") ||
		!strings.Contains(c.Detail, "sits inside 10.0.0.0/8") || strings.Contains(c.Detail, "bm-client") {
		t.Errorf("veth pool check = %+v", c)
	}
}

func TestVethPoolShadowOnly(t *testing.T) {
	h := healthyHost()
	h.Routes = append(h.Routes, inspect.Route{Table: 7120, Dst: pfx("10.0.0.0/8"), Dev: "wt0"})
	c := find(t, Evaluate(config.Default(), h, nil), "veth pool 10.231.0.0/16")
	if c.Level != Warn || strings.Contains(c.Detail, "collides") {
		t.Errorf("broader route should only warn: %+v", c)
	}
}

func TestOverlaps(t *testing.T) {
	ov := func(s string) *netip.Prefix { p := pfx(s); return &p }
	daemons := []*inspect.Daemon{
		{Profile: "work", Mode: config.ModeHost, Running: true,
			Status:   &netbird.Status{Overlay: ov("100.96.0.0/16"), DaemonVersion: netbird.TestedVersion, ManagementConnected: true},
			Networks: []netbird.Network{{ID: "lan", Prefixes: []netip.Prefix{pfx("10.0.0.0/8")}, Selected: true}}},
		{Profile: "client", Mode: config.ModeNamespace, Running: true,
			Status: &netbird.Status{Overlay: ov("100.80.0.0/16"), DaemonVersion: netbird.TestedVersion, ManagementConnected: true},
			Networks: []netbird.Network{
				{ID: "office", Prefixes: []netip.Prefix{pfx("10.50.0.0/16")}, Selected: true},
				{ID: "unused", Prefixes: []netip.Prefix{pfx("100.96.0.0/24")}, Selected: false},
			}},
	}
	cfg := config.Default()
	c := find(t, Evaluate(cfg, healthyHost(), daemons), "address overlaps")
	if c.Level != Warn || !strings.Contains(c.Detail, "10.50.0.0/16") || strings.Contains(c.Detail, "unused") {
		t.Errorf("overlap check = %+v", c)
	}

	cfg.Routes = []config.Route{{To: "10.50.0.0/16", Via: "client"}}
	c = find(t, Evaluate(cfg, healthyHost(), daemons), "address overlaps")
	if c.Level != OK || !strings.Contains(c.Detail, "resolved by a [[route]]") {
		t.Errorf("explicit route did not resolve overlap: %+v", c)
	}
}

func TestNftNeedsRoot(t *testing.T) {
	c := find(t, Evaluate(config.Default(), healthyHost(), nil), "nftables")
	if c.Level != Skip {
		t.Errorf("nft check without root = %+v", c)
	}
}
