package inspect

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Rule is an IPv4 policy-routing rule, reduced to what birdmux cares about.
type Rule struct {
	Priority          int          `json:"priority"`
	Table             int          `json:"table"`
	Mark              uint32       `json:"mark,omitempty"`
	Mask              uint32       `json:"mask,omitempty"`
	HasMark           bool         `json:"has_mark,omitempty"`
	Src               netip.Prefix `json:"src,omitzero"`
	Invert            bool         `json:"invert,omitempty"`
	SuppressPrefixlen int          `json:"suppress_prefixlen"`
}

// Route is an IPv4 route in any table.
type Route struct {
	Table int          `json:"table"`
	Dst   netip.Prefix `json:"dst"`
	Dev   string       `json:"dev,omitempty"`
}

// Host is a snapshot of the host namespace's network-related state.
type Host struct {
	Root bool `json:"root"`

	Rules     []Rule  `json:"rules"`
	RulesErr  string  `json:"rules_error,omitempty"`
	Routes    []Route `json:"routes"`
	RoutesErr string  `json:"routes_error,omitempty"`

	// Sysctl maps a /proc/sys path suffix (e.g. "net/ipv4/ip_forward") to
	// its trimmed value; missing files are absent.
	Sysctl map[string]string `json:"sysctl"`
	// Modules says which kernel modules are loaded (or built in).
	Modules map[string]bool `json:"modules"`

	ResolvConf      string `json:"resolv_conf"`
	ResolvedRunning bool   `json:"resolved_running"`
	SystemdRunning  bool   `json:"systemd_running"`

	NetbirdPath    string `json:"netbird_path,omitempty"`
	NetbirdVersion string `json:"netbird_version,omitempty"`
	NetbirdErr     string `json:"netbird_error,omitempty"`

	// NftTables is "family name" per table; only filled when running as
	// root, because listing nftables needs CAP_NET_ADMIN.
	NftTables []string `json:"nft_tables,omitempty"`
	NftErr    string   `json:"nft_error,omitempty"`
}

var sysctls = []string{
	"net/ipv4/ip_forward",
	"net/ipv4/conf/all/rp_filter",
	"net/ipv4/conf/default/rp_filter",
}

var modules = []string{"wireguard", "nf_tables", "veth"}

// GatherHost reads the host's routing, sysctl, DNS and tooling state.
// netbirdBin is the configured netbird binary ("" means look in $PATH).
func GatherHost(ctx context.Context, netbirdBin string) *Host {
	h := &Host{
		Root:    os.Geteuid() == 0,
		Sysctl:  map[string]string{},
		Modules: map[string]bool{},
	}
	gatherRouting(h)

	for _, s := range sysctls {
		if b, err := os.ReadFile("/proc/sys/" + s); err == nil {
			h.Sysctl[s] = strings.TrimSpace(string(b))
		}
	}
	for _, m := range modules {
		_, err := os.Stat("/sys/module/" + m)
		h.Modules[m] = err == nil
	}
	if b, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		h.ResolvConf = string(b)
	}
	_, err := os.Stat("/run/systemd/resolve/io.systemd.Resolve")
	h.ResolvedRunning = err == nil
	_, err = os.Stat("/run/systemd/system")
	h.SystemdRunning = err == nil

	gatherNetbird(ctx, h, netbirdBin)
	if h.Root {
		gatherNft(ctx, h)
	}
	return h
}

func gatherRouting(h *Host) {
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		h.RulesErr = err.Error()
	}
	for _, r := range rules {
		ru := Rule{
			Priority:          r.Priority,
			Table:             r.Table,
			Mark:              r.Mark,
			Invert:            r.Invert,
			SuppressPrefixlen: r.SuppressPrefixlen,
		}
		if r.Mask != nil {
			ru.Mask = *r.Mask
		}
		ru.HasMark = r.Mark != 0 || ru.Mask != 0
		ru.Src = ipnetToPrefix(r.Src)
		h.Rules = append(h.Rules, ru)
	}

	names := map[int]string{}
	if links, err := netlink.LinkList(); err == nil {
		for _, l := range links {
			names[l.Attrs().Index] = l.Attrs().Name
		}
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4,
		&netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
	if err != nil {
		h.RoutesErr = err.Error()
	}
	for _, r := range routes {
		dst := ipnetToPrefix(r.Dst)
		if !dst.IsValid() {
			dst = netip.MustParsePrefix("0.0.0.0/0")
		}
		h.Routes = append(h.Routes, Route{Table: r.Table, Dst: dst, Dev: names[r.LinkIndex]})
	}
}

func ipnetToPrefix(n *net.IPNet) netip.Prefix {
	if n == nil {
		return netip.Prefix{}
	}
	addr, ok := netip.AddrFromSlice(n.IP)
	if !ok {
		return netip.Prefix{}
	}
	ones, _ := n.Mask.Size()
	return netip.PrefixFrom(addr.Unmap(), ones).Masked()
}

func gatherNetbird(ctx context.Context, h *Host, bin string) {
	if bin == "" {
		bin = "netbird"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		h.NetbirdErr = err.Error()
		return
	}
	h.NetbirdPath = path
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		h.NetbirdErr = "netbird version: " + err.Error()
		return
	}
	h.NetbirdVersion = strings.TrimSpace(string(out))
}

func gatherNft(ctx context.Context, h *Host) {
	out, err := exec.CommandContext(ctx, "nft", "-j", "list", "tables").Output()
	if err != nil {
		h.NftErr = err.Error()
		return
	}
	var doc struct {
		Nftables []struct {
			Table *struct {
				Family string `json:"family"`
				Name   string `json:"name"`
			} `json:"table"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		h.NftErr = "parsing nft output: " + err.Error()
		return
	}
	for _, e := range doc.Nftables {
		if e.Table != nil {
			h.NftTables = append(h.NftTables, e.Table.Family+" "+e.Table.Name)
		}
	}
}
