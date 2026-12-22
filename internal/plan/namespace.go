package plan

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/layout"
)

// Env is what the plan needs to know about this machine.
type Env struct {
	// Self is the birdmux binary the unit runs; it sets up the private /etc, then execs NetBird.
	Self string
	// Netbird is the netbird binary the unit runs.
	Netbird string
	// Upstream are the DNS servers for the namespace daemon.
	Upstream []netip.Addr
	// AdoptFrom is the NetBird profile file to copy for an adopted
	// profile; empty for a fresh peer.
	AdoptFrom string
}

// RuleBypassPriority is the priority of the rule that keeps namespace
// traffic out of other VPNs' tables (e.g. an exit node in table 7120).
func RuleBypassPriority(cfg *config.Config) int { return cfg.Defaults.RulePriority + 1 }

// HostUp is the shared host-side setup for all namespace profiles. Every
// step is idempotent.
func HostUp(cfg *config.Config) []Step {
	pool := cfg.VethPool().String()
	prio := fmt.Sprint(RuleBypassPriority(cfg))
	return []Step{
		{
			Desc:   "enable IPv4 forwarding so namespaces can reach the network",
			Argv:   []string{"sysctl", "-w", "net.ipv4.ip_forward=1"},
			Unless: []string{"grep", "-qx", "1", "/proc/sys/net/ipv4/ip_forward"},
		},
		{
			Desc:  "nftables: masquerade namespace traffic leaving the host (replaces table inet birdmux atomically)",
			Argv:  []string{"nft", "-f", "-"},
			Stdin: NftTable(cfg),
		},
		{
			Desc:   "let namespace traffic through Docker's FORWARD drop policy",
			Argv:   []string{"nft", "insert", "rule", "ip", "filter", "DOCKER-USER", "iifname", "bm-*", "accept"},
			OnlyIf: []string{"nft", "list", "chain", "ip", "filter", "DOCKER-USER"},
			Unless: Sh(`nft list chain ip filter DOCKER-USER | grep -q 'iifname "bm-\*" accept'`),
		},
		{
			Desc:   "let replies back in through Docker's FORWARD drop policy",
			Argv:   []string{"nft", "insert", "rule", "ip", "filter", "DOCKER-USER", "oifname", "bm-*", "ct", "state", "established,related", "accept"},
			OnlyIf: []string{"nft", "list", "chain", "ip", "filter", "DOCKER-USER"},
			Unless: Sh(`nft list chain ip filter DOCKER-USER | grep -q 'oifname "bm-\*" ct state established,related accept'`),
		},
		{
			Desc:   "route namespace traffic with the main table, before other VPNs' rules (keeps it out of exit nodes)",
			Argv:   []string{"ip", "rule", "add", "pref", prio, "from", pool, "lookup", "main"},
			Unless: Sh(fmt.Sprintf(`[ -n "$(ip rule show pref %s from %s lookup main)" ]`, prio, pool)),
		},
	}
}

// HostDown undoes HostUp. IP forwarding is left on: something else may
// rely on it, and birdmux cannot know whether it was on before.
func HostDown(cfg *config.Config) []Step {
	pool := cfg.VethPool().String()
	prio := fmt.Sprint(RuleBypassPriority(cfg))
	return []Step{
		{
			Desc:        "remove the namespace bypass rule",
			Argv:        []string{"ip", "rule", "del", "pref", prio, "from", pool, "lookup", "main"},
			OnlyIf:      Sh(fmt.Sprintf(`[ -n "$(ip rule show pref %s from %s lookup main)" ]`, prio, pool)),
			IgnoreError: true,
		},
		{
			Desc:        "remove birdmux's rules from Docker's DOCKER-USER chain",
			Argv:        Sh(`nft -a list chain ip filter DOCKER-USER | sed -n 's/.*"bm-\*".* # handle \([0-9]*\)$/\1/p' | while read -r h; do nft delete rule ip filter DOCKER-USER handle "$h"; done`),
			OnlyIf:      []string{"nft", "list", "chain", "ip", "filter", "DOCKER-USER"},
			IgnoreError: true,
		},
		{
			Desc:        "remove nftables table inet birdmux",
			Argv:        []string{"nft", "delete", "table", "inet", "birdmux"},
			OnlyIf:      []string{"nft", "list", "table", "inet", "birdmux"},
			IgnoreError: true,
		},
		{
			Desc:        "remove the sandboxed copy of birdmux",
			Argv:        []string{"rm", "-rf", filepath.Dir(layout.SandboxBinary)},
			OnlyIf:      []string{"test", "-e", layout.SandboxBinary},
			IgnoreError: true,
		},
	}
}

// NftTable is birdmux's nftables table. It is written as add-then-delete-
// then-define so `nft -f` replaces it atomically whether or not it exists.
func NftTable(cfg *config.Config) string {
	return fmt.Sprintf(`table inet birdmux
delete table inet birdmux
table inet birdmux {
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr %s oifname != "bm-*" masquerade comment "namespace profiles reach the network"
	}
}
`, cfg.VethPool())
}

// NamespaceUp creates one profile's namespace, veth link and NetBird unit.
// Every step is idempotent, so `up` can be re-run to repair a profile.
func NamespaceUp(cfg *config.Config, p *config.Profile, veth layout.Veth, env Env) []Step {
	l := layout.For(p.Name)
	ns := l.Netns
	var steps []Step

	steps = append(steps,
		Step{Desc: "create state directory", Mkdir: &Dir{Path: layout.StateRoot, Mode: 0o755}},
		Step{Desc: "create profile state directory (NetBird identity lives here)", Mkdir: &Dir{Path: l.NetbirdState, Mode: 0o700}},
		Step{Desc: "create runtime directory", Mkdir: &Dir{Path: l.RunDir, Mode: 0o755}},
		Step{Desc: "create socket directory", Mkdir: &Dir{Path: l.SocketDir, Mode: 0o755}},
		Step{Desc: "create mount point for the daemon's private /etc overlay", Mkdir: &Dir{Path: l.OverlayDir, Mode: 0o700}},
	)
	if env.AdoptFrom != "" {
		// With --disable-profiles the daemon reads /var/lib/netbird/config.json.
		// The marker (not config.json itself) records that adoption happened,
		// so a config.json the daemon generated before adoption gets replaced.
		dst := filepath.Join(l.NetbirdState, "config.json")
		marker := filepath.Join(l.NetbirdState, ".birdmux-adopted")
		steps = append(steps, Step{
			Desc:   "adopt the existing NetBird profile (copies its identity; only once)",
			Argv:   Sh("install -m 0600 " + shellQuote(env.AdoptFrom) + " " + shellQuote(dst) + " && touch " + shellQuote(marker)),
			Unless: []string{"test", "-e", marker},
		})
	}
	steps = append(steps,
		Step{Desc: "upstream DNS for the namespace's NetBird daemon", File: &File{Path: l.UpstreamResolv, Mode: 0o644, Content: UpstreamResolv(p.Name, env.Upstream)}},
		Step{Desc: "DNS for apps run in the namespace: NetBird's resolver", File: &File{Path: l.AppResolv, Mode: 0o644, Content: AppResolv(p.Name, veth)}},

		Step{Desc: "create network namespace " + ns, Argv: []string{"ip", "netns", "add", ns}, Unless: []string{"test", "-e", l.NetnsPath}},
		Step{Desc: "create veth link " + l.HostIf + " <-> " + ns + ":" + layout.NsIf,
			Argv:   []string{"ip", "link", "add", l.HostIf, "type", "veth", "peer", "name", layout.NsIf, "netns", ns},
			Unless: []string{"ip", "link", "show", "dev", l.HostIf}},
		Step{Desc: "address the host end", Argv: []string{"ip", "addr", "replace", veth.HostCIDR(), "dev", l.HostIf}},
		Step{Desc: "bring up the host end", Argv: []string{"ip", "link", "set", l.HostIf, "up"}},
		Step{Desc: "loose reverse-path filtering on the host end", Argv: []string{"sysctl", "-w", "net.ipv4.conf." + l.HostIf + ".rp_filter=2"}},
		Step{Desc: "bring up loopback in the namespace", Argv: []string{"ip", "-n", ns, "link", "set", "lo", "up"}},
		Step{Desc: "address the namespace end", Argv: []string{"ip", "-n", ns, "addr", "replace", veth.NSCIDR(), "dev", layout.NsIf}},
		Step{Desc: "bring up the namespace end", Argv: []string{"ip", "-n", ns, "link", "set", layout.NsIf, "up"}},
		Step{Desc: "default route out of the namespace via the host", Argv: []string{"ip", "-n", ns, "route", "replace", "default", "via", veth.Host.String()}},

		Step{Desc: "systemd unit for the profile's NetBird daemon", File: &File{Path: l.UnitPath, Mode: 0o644, Content: Unit(p, env)}},
	)
	proxy := cfg.ProxyFor(p.Name)
	if proxy != nil {
		sock, svc := ProxyUnits(p, proxy, veth, env)
		steps = append(steps, Step{
			Desc: "world-readable copy of birdmux for the sandboxed proxy",
			Argv: []string{"install", "-D", "-m", "0755", env.Self, layout.SandboxBinary},
		})
		steps = append(steps,
			Step{Desc: "systemd socket for the SOCKS5 proxy (listens on the host)", File: &File{Path: l.ProxySocketPath, Mode: 0o644, Content: sock}},
			Step{Desc: "systemd service for the SOCKS5 proxy (runs in the namespace)", File: &File{Path: l.ProxyServicePath, Mode: 0o644, Content: svc}},
		)
	} else {
		steps = append(steps, removeProxy(l)...)
	}
	steps = append(steps,
		Step{Desc: "reload systemd", Argv: []string{"systemctl", "daemon-reload"}},
		Step{Desc: "start the NetBird daemon", Argv: []string{"systemctl", "start", l.Unit}},
		Step{Desc: "wait for the daemon's control socket",
			Argv: Sh(fmt.Sprintf(`i=0; while [ ! -S %s ]; do i=$((i+1)); [ $i -gt 100 ] && exit 1; sleep 0.1; done`, strings.TrimPrefix(l.Socket, "unix://")))},
	)
	if proxy != nil {
		ap := netip.MustParseAddrPort(proxy.Listen)
		steps = append(steps, Step{
			Desc: "start the SOCKS5 proxy on " + ap.String(),
			Argv: []string{"systemctl", "restart", l.ProxySocket},
			// Restart only if it is not already listening on this address
			// (e.g. the listen address changed), so re-running up keeps
			// open proxy connections.
			Unless: Sh(fmt.Sprintf("systemctl is-active -q %s && [ -n \"$(ss -Hltn src %s sport = :%d)\" ]", l.ProxySocket, shellQuote(ssAddr(ap.Addr())), ap.Port())),
		})
	}
	return steps
}

// NamespaceDown stops a profile and removes its namespace. The NetBird
// identity in /var/lib/birdmux/<name> is kept.
func NamespaceDown(name string) []Step {
	l := layout.For(name)
	return append(removeProxy(l), []Step{
		{Desc: "stop the NetBird daemon", Argv: []string{"systemctl", "stop", l.Unit}, OnlyIf: []string{"test", "-e", l.UnitPath}, IgnoreError: true},
		{Desc: "remove the systemd unit", Argv: []string{"rm", "-f", l.UnitPath}, OnlyIf: []string{"test", "-e", l.UnitPath}},
		{Desc: "reload systemd", Argv: []string{"systemctl", "daemon-reload"}},
		{Desc: "remove the veth link", Argv: []string{"ip", "link", "del", l.HostIf}, OnlyIf: []string{"ip", "link", "show", "dev", l.HostIf}, IgnoreError: true},
		{Desc: "remove network namespace " + l.Netns, Argv: []string{"ip", "netns", "del", l.Netns}, OnlyIf: []string{"test", "-e", l.NetnsPath}, IgnoreError: true},
		{Desc: "remove the runtime directory", Argv: []string{"rm", "-rf", "--one-file-system", l.RunDir}, OnlyIf: []string{"test", "-e", l.RunDir}, IgnoreError: true},
	}...)
}

// Unit renders the systemd unit for a namespace profile's NetBird daemon.
//
// The daemon gets the profile's network namespace and a private view of
// the filesystem: its own /var/lib/netbird and /var/run/netbird, and an
// overlay on /etc so NetBird's file-mode DNS handling (which rewrites
// /etc/resolv.conf and keeps a backup next to it) never touches the host.
// systemd-resolved, D-Bus and nscd are hidden so NetBird does not configure
// the host's resolver for an interface that lives in another namespace.
func Unit(p *config.Profile, env Env) string {
	l := layout.For(p.Name)
	return fmt.Sprintf(`# Generated by birdmux; removed by "birdmux down %[1]s". Do not edit.
[Unit]
Description=birdmux: NetBird profile %[1]s in network namespace %[2]s
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
NetworkNamespacePath=%[3]s
PrivateMounts=yes
BindPaths=%[4]s:/var/lib/netbird
BindPaths=%[5]s:/var/run/netbird
InaccessiblePaths=-/run/dbus/system_bus_socket
InaccessiblePaths=-/run/systemd/resolve
InaccessiblePaths=-/run/nscd
TemporaryFileSystem=%[6]s:mode=0700
ExecStart=%[7]s internal run-daemon %[1]s -- %[8]s service run --log-file console --disable-profiles
Restart=on-failure
RestartSec=5
`, p.Name, l.Netns, l.NetnsPath, l.NetbirdState, l.SocketDir, l.OverlayDir, env.Self, env.Netbird)
}

// UpstreamResolv is the namespace daemon's /etc/resolv.conf.
func UpstreamResolv(name string, servers []netip.Addr) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Generated by birdmux: upstream DNS for profile %s's NetBird daemon.\n", name)
	for _, s := range servers {
		fmt.Fprintf(&b, "nameserver %s\n", s)
	}
	return b.String()
}

// AppResolv is /etc/resolv.conf for apps run in the namespace.
func AppResolv(name string, veth layout.Veth) string {
	return fmt.Sprintf("# Generated by birdmux: DNS for apps in profile %s's namespace (NetBird's resolver).\nnameserver %s\n", name, veth.NS)
}

// removeProxy stops and deletes a profile's proxy units if they exist.
// The caller reloads systemd afterwards.
func removeProxy(l layout.L) []Step {
	return []Step{
		{Desc: "stop the SOCKS5 proxy", Argv: []string{"systemctl", "stop", l.ProxySocket, l.ProxyService},
			OnlyIf: []string{"test", "-e", l.ProxySocketPath}, IgnoreError: true},
		{Desc: "remove the SOCKS5 proxy units", Argv: []string{"rm", "-f", l.ProxySocketPath, l.ProxyServicePath},
			OnlyIf: Sh("test -e " + shellQuote(l.ProxySocketPath) + " || test -e " + shellQuote(l.ProxyServicePath))},
	}
}

// ProxyUnits renders a profile's SOCKS5 proxy as a socket unit and a
// service. systemd creates the listening socket in the host's network
// namespace (the socket unit has no NetworkNamespacePath) and hands it to
// the service, which runs inside the profile's namespace: connections
// arrive on host loopback and leave from the namespace, with no
// capabilities and no relay.
func ProxyUnits(p *config.Profile, proxy *config.Proxy, veth layout.Veth, env Env) (socket, service string) {
	l := layout.For(p.Name)
	socket = fmt.Sprintf(`# Generated by birdmux; removed by "birdmux down %[1]s". Do not edit.
[Unit]
Description=birdmux: SOCKS5 proxy into profile %[1]s (listener)

[Socket]
ListenStream=%[2]s
`, p.Name, proxy.Listen)
	service = fmt.Sprintf(`# Generated by birdmux; removed by "birdmux down %[1]s". Do not edit.
[Unit]
Description=birdmux: SOCKS5 proxy into profile %[1]s
BindsTo=%[2]s
After=%[2]s

[Service]
Type=simple
NetworkNamespacePath=%[3]s
ExecStart=%[4]s internal socks %[1]s --resolver %[5]s
# An unprivileged throwaway user that cannot read NetBird identities.
DynamicUser=yes
CapabilityBoundingSet=
NoNewPrivileges=yes
ProtectHome=yes
PrivateDevices=yes
InaccessiblePaths=-%[6]s -/var/lib/netbird
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
Restart=on-failure
`, p.Name, l.Unit, l.NetnsPath, layout.SandboxBinary, veth.ResolverAddr(), layout.StateRoot)
	return socket, service
}

// ssAddr formats an address for an ss(8) filter.
func ssAddr(a netip.Addr) string {
	if a.Is6() {
		return "[" + a.String() + "]"
	}
	return a.String()
}
