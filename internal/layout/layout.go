// Package layout names everything birdmux creates for a namespace profile:
// the network namespace, interfaces, directories, socket and systemd unit.
// Keeping it in one place means `up`, `down`, `status` and the generated
// unit can never disagree.
package layout

import (
	"net/netip"
	"path/filepath"
)

const (
	// StateRoot holds persistent data: NetBird identities and state.json.
	StateRoot = "/var/lib/birdmux"
	// RunRoot holds runtime data that is rebuilt by `birdmux up`.
	RunRoot = "/run/birdmux"
	// NetnsDir is where `ip netns` keeps named namespaces.
	NetnsDir = "/run/netns"
	// UnitDir is systemd's runtime unit directory. NixOS's /etc is
	// read-only, and runtime units vanish on reboot, which is what we want.
	UnitDir = "/run/systemd/system"
	// StateFile records veth address allocations.
	StateFile = StateRoot + "/state.json"
	// LockFile serialises concurrent birdmux runs.
	LockFile = RunRoot + "/lock"
	// SandboxBinary is a world-readable copy of birdmux for sandboxed units
	// (the proxy runs as a dynamic user, which cannot reach a binary under
	// a private home directory).
	SandboxBinary = RunRoot + "/bin/birdmux"
	// NsIf is the namespace end of every veth pair.
	NsIf = "bm0"
	// HostIfPrefix starts the host end of every veth pair.
	HostIfPrefix = "bm-"
	// NetnsPrefix starts every birdmux network namespace name.
	NetnsPrefix = "birdmux-"
)

// L is the layout for one namespace profile.
type L struct {
	Name string
	// Netns is the network namespace name, e.g. "birdmux-client".
	Netns string
	// NetnsPath is the namespace's bind-mount, e.g. /run/netns/birdmux-client.
	NetnsPath string
	// HostIf is the host end of the veth pair, e.g. "bm-client".
	HostIf string
	// Unit is the systemd unit running the profile's NetBird daemon.
	Unit string
	// UnitPath is where the unit file is written.
	UnitPath string

	// StateDir is /var/lib/birdmux/<name>; it survives `down`.
	StateDir string
	// NetbirdState is mounted over /var/lib/netbird for the daemon.
	NetbirdState string

	// RunDir is /run/birdmux/<name>; `down` removes it.
	RunDir string
	// SocketDir is mounted over /var/run/netbird for the daemon.
	SocketDir string
	// Socket is the daemon's control socket as a NetBird address.
	Socket string
	// OverlayDir holds the tmpfs that backs the daemon's private /etc.
	OverlayDir string
	// UpstreamResolv is the daemon's /etc/resolv.conf: real upstream
	// servers, so NetBird can resolve its management server and forward
	// names it does not own.
	UpstreamResolv string
	// AppResolv is the resolv.conf for apps run in the namespace; it
	// points at NetBird's resolver.
	AppResolv string
	// ProxySocket and ProxyService are the SOCKS5 proxy's units. "_" cannot
	// appear in profile names, so they never collide with another profile's.
	ProxySocket, ProxySocketPath   string
	ProxyService, ProxyServicePath string
}

// For returns the layout for a profile name. Names are validated by the
// config package (1-12 chars), so HostIf always fits in 15 bytes.
func For(name string) L {
	state := filepath.Join(StateRoot, name)
	run := filepath.Join(RunRoot, name)
	sock := filepath.Join(run, "daemon")
	return L{
		Name:             name,
		Netns:            NetnsPrefix + name,
		NetnsPath:        filepath.Join(NetnsDir, NetnsPrefix+name),
		HostIf:           HostIfPrefix + name,
		Unit:             "birdmux-" + name + ".service",
		UnitPath:         filepath.Join(UnitDir, "birdmux-"+name+".service"),
		StateDir:         state,
		NetbirdState:     filepath.Join(state, "netbird"),
		RunDir:           run,
		SocketDir:        sock,
		Socket:           "unix://" + filepath.Join(sock, "sock"),
		OverlayDir:       filepath.Join(run, "overlay"),
		UpstreamResolv:   filepath.Join(run, "resolv.upstream"),
		AppResolv:        filepath.Join(run, "resolv.conf"),
		ProxySocket:      "birdmux-" + name + "_proxy.socket",
		ProxySocketPath:  filepath.Join(UnitDir, "birdmux-"+name+"_proxy.socket"),
		ProxyService:     "birdmux-" + name + "_proxy.service",
		ProxyServicePath: filepath.Join(UnitDir, "birdmux-"+name+"_proxy.service"),
	}
}

// Veth is the address pair on one profile's veth link.
type Veth struct {
	Subnet netip.Prefix // the /30
	Host   netip.Addr   // .1, on the host end
	NS     netip.Addr   // .2, inside the namespace
}

// VethFor splits a /30 into its two usable addresses.
func VethFor(subnet netip.Prefix) Veth {
	base := subnet.Masked().Addr()
	host := base.Next()
	return Veth{Subnet: subnet.Masked(), Host: host, NS: host.Next()}
}

// HostCIDR is the host end's address with prefix length, for `ip addr`.
func (v Veth) HostCIDR() string { return netip.PrefixFrom(v.Host, 30).String() }

// NSCIDR is the namespace end's address with prefix length.
func (v Veth) NSCIDR() string { return netip.PrefixFrom(v.NS, 30).String() }

// ResolverAddr is where the profile's NetBird DNS resolver listens.
func (v Veth) ResolverAddr() netip.AddrPort { return netip.AddrPortFrom(v.NS, 53) }

// SSOPorts are the ports NetBird's SSO (PKCE) login listens on (all
// addresses) for the browser's redirect to http://localhost:<port>. The
// daemon is in the namespace, so "birdmux login" relays them from the host
// to the namespace's veth address.
var SSOPorts = []uint16{53000, 54000}
