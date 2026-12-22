package plan

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/layout"
)

func testCfg(t *testing.T) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte("[profile.work]\nmode=\"host\"\n[profile.client]\nmode=\"namespace\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testEnv() Env {
	return Env{
		Self:     "/usr/bin/birdmux",
		Netbird:  "/run/current-system/sw/bin/netbird",
		Upstream: []netip.Addr{netip.MustParseAddr("192.0.2.15")},
	}
}

func TestUnit(t *testing.T) {
	cfg := testCfg(t)
	u := Unit(cfg.Profiles["client"], testEnv())
	for _, want := range []string{
		"NetworkNamespacePath=/run/netns/birdmux-client\n",
		"PrivateMounts=yes\n",
		"BindPaths=/var/lib/birdmux/client/netbird:/var/lib/netbird\n",
		"BindPaths=/run/birdmux/client/daemon:/var/run/netbird\n",
		"InaccessiblePaths=-/run/systemd/resolve\n",
		"InaccessiblePaths=-/run/nscd\n",
		"TemporaryFileSystem=/run/birdmux/client/overlay:mode=0700\n",
		"ExecStart=/usr/bin/birdmux internal run-daemon client -- /run/current-system/sw/bin/netbird service run --log-file console --disable-profiles\n",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q:\n%s", want, u)
		}
	}
}

func TestNamespaceUp(t *testing.T) {
	cfg := testCfg(t)
	veth := layout.VethFor(netip.MustParsePrefix("10.231.0.4/30"))
	env := testEnv()
	steps := NamespaceUp(cfg, cfg.Profiles["client"], veth, env)
	text := renderAll(steps)
	for _, want := range []string{
		"ip link add bm-client type veth peer name bm0 netns birdmux-client",
		"ip addr replace 10.231.0.5/30 dev bm-client",
		"ip -n birdmux-client addr replace 10.231.0.6/30 dev bm0",
		"ip -n birdmux-client route replace default via 10.231.0.5",
		"nameserver 10.231.0.6\n",  // apps -> NetBird's resolver
		"nameserver 192.0.2.15\n", // daemon -> upstream
		"systemctl start birdmux-client.service",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan lacks %q", want)
		}
	}
	if strings.Contains(text, "config.json") {
		t.Error("fresh profile must not adopt anything")
	}

	env.AdoptFrom = "/var/lib/netbird/alice/abc.json"
	text = renderAll(NamespaceUp(cfg, cfg.Profiles["client"], veth, env))
	if !strings.Contains(text, "# skip if: test -e /var/lib/birdmux/client/netbird/.birdmux-adopted\nsh -c 'install -m 0600 /var/lib/netbird/alice/abc.json /var/lib/birdmux/client/netbird/config.json && touch /var/lib/birdmux/client/netbird/.birdmux-adopted'") {
		t.Errorf("adopt step missing or not guarded:\n%s", text)
	}
}

func TestHostUpDown(t *testing.T) {
	cfg := testCfg(t)
	up := renderAll(HostUp(cfg))
	for _, want := range []string{
		"ip rule add pref 101 from 10.231.0.0/16 lookup main",
		`ip saddr 10.231.0.0/16 oifname != "bm-*" masquerade`,
		"delete table inet birdmux\ntable inet birdmux {", // atomic replace
	} {
		if !strings.Contains(up, want) {
			t.Errorf("HostUp lacks %q", want)
		}
	}
	down := renderAll(HostDown(cfg))
	if !strings.Contains(down, "ip rule del pref 101 from 10.231.0.0/16 lookup main") || !strings.Contains(down, "nft delete table inet birdmux") {
		t.Errorf("HostDown incomplete:\n%s", down)
	}
	if strings.Contains(down, "ip_forward") {
		t.Error("HostDown must leave ip_forward alone")
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"plain":      "plain",
		"bm-*":       "'bm-*'",
		"it's":       `'it'\''s'`,
		"":           "''",
		"10.0.0.0/8": "10.0.0.0/8",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestRunnerProbesAndFiles(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "out")
	var out strings.Builder
	r := &Runner{Out: &out}
	err := r.Run(context.Background(), []Step{
		{Desc: "skipped: already done", Argv: []string{"false"}, Unless: []string{"true"}},
		{Desc: "skipped: does not apply", Argv: []string{"false"}, OnlyIf: []string{"false"}},
		{Desc: "ignored failure", Argv: []string{"false"}, IgnoreError: true},
		{Desc: "write", File: &File{Path: f, Mode: 0o640, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f)
	if err != nil || string(b) != "hi\n" {
		t.Fatalf("file = %q, %v", b, err)
	}
	if fi, _ := os.Stat(f); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v", fi.Mode())
	}
	if strings.Contains(out.String(), "skipped") {
		t.Errorf("skipped steps printed without -v:\n%s", out.String())
	}
	if err := r.Run(context.Background(), []Step{{Desc: "boom", Argv: Sh("echo nope >&2; exit 3")}}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("failure did not carry stderr: %v", err)
	}
}

func renderAll(steps []Step) string {
	var b strings.Builder
	for _, s := range steps {
		b.WriteString(s.Render())
	}
	return b.String()
}

func TestProxyUnits(t *testing.T) {
	cfg, err := config.Parse([]byte("[profile.client]\nmode=\"namespace\"\n[[proxy]]\nprofile=\"client\"\nlisten=\"127.0.0.1:1081\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	veth := layout.VethFor(netip.MustParsePrefix("10.231.0.0/30"))
	text := renderAll(NamespaceUp(cfg, cfg.Profiles["client"], veth, testEnv()))
	for _, want := range []string{
		"ListenStream=127.0.0.1:1081\n",
		"NetworkNamespacePath=/run/netns/birdmux-client\nExecStart=/run/birdmux/bin/birdmux internal socks client --resolver 10.231.0.2:53\n",
		"DynamicUser=yes\n",
		"install -D -m 0755 /usr/bin/birdmux /run/birdmux/bin/birdmux",
		"CapabilityBoundingSet=\n",
		"InaccessiblePaths=-/var/lib/birdmux -/var/lib/netbird\n",
		"systemctl restart birdmux-client_proxy.socket",
		"ss -Hltn src 127.0.0.1 sport = :1081",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan lacks %q", want)
		}
	}
	// Unit files are written before the reload that picks them up.
	if strings.Index(text, "birdmux-client_proxy.service <<") > strings.Index(text, "systemctl daemon-reload") {
		t.Error("proxy units written after daemon-reload")
	}

	// Without a proxy, stale proxy units are removed; down always removes them.
	plain := renderAll(NamespaceUp(testCfg(t), testCfg(t).Profiles["client"], veth, testEnv()))
	if !strings.Contains(plain, "rm -f /run/systemd/system/birdmux-client_proxy.socket") {
		t.Error("up without a proxy does not clean up old proxy units")
	}
	if !strings.Contains(renderAll(NamespaceDown("client")), "systemctl stop birdmux-client_proxy.socket birdmux-client_proxy.service") {
		t.Error("down does not stop the proxy")
	}
}
