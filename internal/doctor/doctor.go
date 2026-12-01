// Package doctor turns gathered facts into pass/warn/fail checks. It is
// pure: all system access happens in package inspect, so the logic can be
// tested against recorded or synthetic facts.
package doctor

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/conflict"
	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/netbird"
)

// Level is a check's outcome.
type Level string

const (
	OK   Level = "ok"
	Info Level = "info"
	Warn Level = "warn"
	Fail Level = "fail"
	Skip Level = "skip"
)

// Check is one finding.
type Check struct {
	Name   string `json:"name"`
	Level  Level  `json:"level"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

// Well-known neighbours' routing numbers.
const (
	netbirdTable    = 7120
	netbirdMark     = 0x1bd00
	netbirdPrioLow  = 105
	netbirdPrioHigh = 110
	tailscaleTable  = 52
	tailscaleMark   = 0x80000
	tailscaleMask   = 0xff0000
	tableMain       = 254
	tableLocal      = 255
	tableDefault    = 253
)

// RuleOwner guesses which program installed an ip rule.
func RuleOwner(r inspect.Rule, cfg *config.Config) string {
	pool := cfg.VethPool()
	switch {
	case r.Priority == cfg.Defaults.RulePriority && r.Table == cfg.Defaults.Table:
		return "birdmux"
	case r.Priority == cfg.Defaults.RulePriority+1 && r.Table == tableMain && r.Src.IsValid() && pool.Contains(r.Src.Addr()):
		return "birdmux"
	case r.Table == netbirdTable || r.Mark == netbirdMark:
		return "netbird"
	case r.Priority == netbirdPrioLow && r.Table == tableMain && r.SuppressPrefixlen == 0:
		return "netbird"
	case r.Table == tailscaleTable || (r.HasMark && r.Mask == tailscaleMask && r.Mark&tailscaleMask == tailscaleMark):
		return "tailscale"
	case (r.Priority == 0 && r.Table == tableLocal) ||
		(r.Priority == 32766 && r.Table == tableMain) ||
		(r.Priority == 32767 && r.Table == tableDefault):
		return "kernel"
	}
	return "unknown"
}

// Evaluate runs every check.
func Evaluate(cfg *config.Config, host *inspect.Host, daemons []*inspect.Daemon) []Check {
	var out []Check
	out = append(out, checkConfig(cfg))
	out = append(out, checkNetbirdBinary(host))
	out = append(out, checkDaemons(daemons)...)
	out = append(out, checkOverlaps(cfg, daemons))
	out = append(out, checkRules(cfg, host)...)
	out = append(out, checkTable(cfg, host))
	out = append(out, checkVethPool(cfg, host))
	out = append(out, checkForwarding(host))
	out = append(out, checkRPFilter(host))
	out = append(out, checkDNS(host))
	out = append(out, checkModules(host))
	out = append(out, checkSystemd(host))
	out = append(out, checkNft(host))
	return out
}

func checkConfig(cfg *config.Config) Check {
	if cfg.Path == "" {
		return Check{Name: "config", Level: Info,
			Detail: fmt.Sprintf("no %s; using built-in defaults (host daemon only)", config.DefaultPath),
			Hint:   "create it to add namespace profiles"}
	}
	ns := 0
	for _, p := range cfg.Profiles {
		if p.Mode == config.ModeNamespace {
			ns++
		}
	}
	return Check{Name: "config", Level: OK,
		Detail: fmt.Sprintf("%s: %d profile(s), %d in namespaces", cfg.Path, len(cfg.Profiles), ns)}
}

func checkNetbirdBinary(h *inspect.Host) Check {
	c := Check{Name: "netbird binary"}
	switch {
	case h.NetbirdErr != "":
		c.Level, c.Detail = Fail, h.NetbirdErr
		c.Hint = "install netbird or set defaults.netbird_binary"
	case h.NetbirdVersion != netbird.TestedVersion:
		c.Level = Warn
		c.Detail = fmt.Sprintf("%s is version %s; birdmux is tested against %s", h.NetbirdPath, h.NetbirdVersion, netbird.TestedVersion)
		c.Hint = "the daemon API is internal to NetBird and may have changed"
	default:
		c.Level, c.Detail = OK, fmt.Sprintf("%s (%s)", h.NetbirdPath, h.NetbirdVersion)
	}
	return c
}

func checkDaemons(daemons []*inspect.Daemon) []Check {
	var out []Check
	for _, d := range daemons {
		c := Check{Name: fmt.Sprintf("daemon %s (%s)", d.Profile, d.Mode)}
		switch {
		case d.Error != "":
			c.Level, c.Detail = Fail, d.Error
			if strings.Contains(d.Error, "permission denied") {
				c.Hint = "your user cannot open the socket; check its permissions"
			}
		case !d.Running && d.Mode == config.ModeHost:
			c.Level, c.Detail = Warn, "netbird.service is not running at "+d.Socket
		case !d.Running:
			c.Level, c.Detail = Info, "not running"
		default:
			s := d.Status
			c.Level = OK
			c.Detail = fmt.Sprintf("%s, %s", s.State, s.IP)
			if d.Active != nil {
				c.Detail = fmt.Sprintf("profile %q, %s", d.Active.Name, c.Detail)
			}
			if !s.ManagementConnected {
				c.Level = Warn
				c.Detail += ", management disconnected"
				if s.ManagementError != "" {
					c.Detail += ": " + s.ManagementError
				}
			}
			if s.DaemonVersion != netbird.TestedVersion {
				c.Level = Warn
				c.Detail += fmt.Sprintf(", daemon %s (tested: %s)", s.DaemonVersion, netbird.TestedVersion)
			}
		}
		out = append(out, c)
	}
	return out
}

func checkOverlaps(cfg *config.Config, daemons []*inspect.Daemon) Check {
	c := Check{Name: "address overlaps"}
	var claims []conflict.Owned
	running := 0
	for _, d := range daemons {
		if d.Running {
			running++
			claims = append(claims, d.Claims()...)
		}
	}
	if running < 2 {
		c.Level, c.Detail = Skip, "needs at least two running daemons to compare"
		return c
	}
	overlaps := conflict.Find(claims)
	if len(overlaps) == 0 {
		c.Level, c.Detail = OK, fmt.Sprintf("no overlaps between %d daemons", running)
		return c
	}
	explicit := map[netip.Prefix]bool{}
	for _, r := range cfg.Routes {
		explicit[netip.MustParsePrefix(r.To)] = true
	}
	var lines []string
	unresolved := 0
	for _, o := range overlaps {
		line := fmt.Sprintf("%s %s (%s) overlaps %s %s (%s)", o.A.Owner, o.A.Prefix, o.A.What, o.B.Owner, o.B.Prefix, o.B.What)
		if explicit[o.A.Prefix] || explicit[o.B.Prefix] {
			line += " [resolved by a [[route]]]"
		} else {
			unresolved++
		}
		lines = append(lines, line)
	}
	c.Detail = strings.Join(lines, "; ")
	if unresolved > 0 {
		c.Level = Warn
		c.Hint = "the host can only route each address one way; add [[route]] entries or use `birdmux exec` for the overlapping ranges"
	} else {
		c.Level = OK
	}
	return c
}

func checkRules(cfg *config.Config, h *inspect.Host) []Check {
	if h.RulesErr != "" {
		return []Check{{Name: "ip rules", Level: Fail, Detail: h.RulesErr}}
	}
	byOwner := map[string][]int{}
	var clashes []string
	for _, r := range h.Rules {
		owner := RuleOwner(r, cfg)
		byOwner[owner] = append(byOwner[owner], r.Priority)
		if owner == "birdmux" {
			continue
		}
		if r.Table == cfg.Defaults.Table {
			clashes = append(clashes, fmt.Sprintf("%s rule at priority %d uses table %d", owner, r.Priority, r.Table))
		}
		if r.Priority == cfg.Defaults.RulePriority || r.Priority == cfg.Defaults.RulePriority+1 {
			clashes = append(clashes, fmt.Sprintf("%s rule already at priority %d", owner, r.Priority))
		}
	}
	owners := make([]string, 0, len(byOwner))
	for o := range byOwner {
		if o != "kernel" {
			owners = append(owners, o)
		}
	}
	sort.Strings(owners)
	var parts []string
	for _, o := range owners {
		parts = append(parts, fmt.Sprintf("%s (%s)", o, prioRange(byOwner[o])))
	}
	coexist := Check{Name: "ip rules", Level: Info, Detail: "only kernel defaults"}
	if len(parts) > 0 {
		coexist.Detail = "found: " + strings.Join(parts, ", ")
	}
	if len(byOwner["unknown"]) > 0 {
		coexist.Hint = "unknown rules may override birdmux's routing; inspect them with `ip rule`"
	}
	out := []Check{coexist}
	if len(clashes) > 0 {
		out = append(out, Check{Name: "rule clashes", Level: Fail, Detail: strings.Join(clashes, "; "),
			Hint: "pick a free defaults.table / defaults.rule_priority"})
	} else {
		out = append(out, Check{Name: "rule clashes", Level: OK,
			Detail: fmt.Sprintf("table %d and priorities %d-%d are free for birdmux", cfg.Defaults.Table, cfg.Defaults.RulePriority, cfg.Defaults.RulePriority+1)})
	}
	return out
}

func prioRange(prios []int) string {
	sort.Ints(prios)
	if len(prios) == 1 || prios[0] == prios[len(prios)-1] {
		return fmt.Sprint(prios[0])
	}
	if len(prios) == 2 {
		return fmt.Sprintf("%d, %d", prios[0], prios[1])
	}
	return fmt.Sprintf("%d-%d", prios[0], prios[len(prios)-1])
}

func checkTable(cfg *config.Config, h *inspect.Host) Check {
	c := Check{Name: fmt.Sprintf("table %d", cfg.Defaults.Table)}
	if h.RoutesErr != "" {
		c.Level, c.Detail = Fail, h.RoutesErr
		return c
	}
	n := 0
	for _, r := range h.Routes {
		if r.Table == cfg.Defaults.Table {
			n++
		}
	}
	active := false
	for _, r := range h.Rules {
		if RuleOwner(r, cfg) == "birdmux" {
			active = true
		}
	}
	switch {
	case n == 0:
		c.Level, c.Detail = OK, "empty"
	case active:
		c.Level, c.Detail = OK, fmt.Sprintf("%d birdmux route(s)", n)
	default:
		c.Level, c.Detail = Warn, fmt.Sprintf("%d route(s) but no birdmux rule points at it", n)
		c.Hint = "leftovers from a crashed birdmux, or another program uses this table"
	}
	return c
}

func checkVethPool(cfg *config.Config, h *inspect.Host) Check {
	pool := cfg.VethPool()
	c := Check{Name: "veth pool " + pool.String()}
	var claims []conflict.Owned
	for _, r := range h.Routes {
		if r.Table == cfg.Defaults.Table || strings.HasPrefix(r.Dev, "bm-") {
			continue
		}
		owner := fmt.Sprintf("table %d", r.Table)
		if r.Dev != "" {
			owner += " dev " + r.Dev
		}
		claims = append(claims, conflict.Owned{Owner: owner, Prefix: r.Dst})
	}
	hits := conflict.Against(pool, claims)
	if len(hits) == 0 {
		c.Level, c.Detail = OK, "does not overlap any existing route or address"
		return c
	}
	// A route inside the pool (or equal to it) collides with the /30s
	// birdmux hands out. A broader route that contains the pool still
	// works, but birdmux's more specific routes hide that slice of it.
	var collide, shadow []string
	seen := map[string]bool{}
	for _, hit := range hits {
		s := fmt.Sprintf("%s (%s)", hit.Prefix, hit.Owner)
		if seen[s] {
			continue
		}
		seen[s] = true
		if hit.Prefix.Bits() < pool.Bits() {
			shadow = append(shadow, s)
		} else {
			collide = append(collide, s)
		}
	}
	var parts []string
	if len(collide) > 0 {
		parts = append(parts, "collides with "+strings.Join(collide, ", "))
	}
	if len(shadow) > 0 {
		parts = append(parts, "sits inside "+strings.Join(shadow, ", ")+
			"; those destinations in "+pool.String()+" would become unreachable")
	}
	c.Detail = strings.Join(parts, "; ")
	c.Hint = "set defaults.veth_pool to a range nothing else uses"
	c.Level = Warn
	if len(collide) > 0 {
		c.Level = Fail
	}
	return c
}

func checkForwarding(h *inspect.Host) Check {
	c := Check{Name: "ip forwarding"}
	switch h.Sysctl["net/ipv4/ip_forward"] {
	case "1":
		c.Level, c.Detail = OK, "enabled"
	case "0":
		c.Level, c.Detail = Warn, "disabled; namespace profiles need it to reach the internet"
		c.Hint = "`birdmux up` will enable it; with it on, this machine forwards between all interfaces unless the firewall's forward chain says otherwise"
	default:
		c.Level, c.Detail = Skip, "could not read net.ipv4.ip_forward"
	}
	return c
}

func checkRPFilter(h *inspect.Host) Check {
	all, def := h.Sysctl["net/ipv4/conf/all/rp_filter"], h.Sysctl["net/ipv4/conf/default/rp_filter"]
	c := Check{Name: "reverse path filter", Detail: fmt.Sprintf("all=%s default=%s", all, def)}
	if all == "1" || def == "1" {
		c.Level = Info
		c.Detail += " (strict)"
		c.Hint = "birdmux sets rp_filter=2 (loose) on its bm-* interfaces; the kernel uses the higher of 'all' and the interface value"
	} else {
		c.Level = OK
	}
	return c
}

func checkDNS(h *inspect.Host) Check {
	c := Check{Name: "dns"}
	stub := strings.Contains(h.ResolvConf, "127.0.0.53")
	switch {
	case h.ResolvedRunning && stub:
		c.Level, c.Detail = OK, "systemd-resolved stub; per-interface DNS routing available"
	case h.ResolvedRunning:
		c.Level, c.Detail = Warn, "systemd-resolved is running but /etc/resolv.conf does not use its stub"
		c.Hint = "host apps will bypass resolved, so per-profile DNS domains will not apply to them"
	default:
		c.Level, c.Detail = Warn, "systemd-resolved not found"
		c.Hint = "without resolved, birdmux cannot route DNS domains per profile in the host namespace"
	}
	return c
}

func checkModules(h *inspect.Host) Check {
	c := Check{Name: "kernel modules"}
	var missing []string
	for _, m := range []string{"nf_tables", "wireguard"} {
		if !h.Modules[m] {
			missing = append(missing, m)
		}
	}
	switch {
	case len(missing) == 0:
		c.Level, c.Detail = OK, "nf_tables and wireguard loaded"
	case !h.Modules["nf_tables"]:
		c.Level, c.Detail = Warn, "not loaded: "+strings.Join(missing, ", ")
		c.Hint = "birdmux needs nf_tables for NAT; it may load on demand"
	default:
		c.Level, c.Detail = Info, "wireguard module not loaded"
		c.Hint = "NetBird falls back to userspace WireGuard, which is slower"
	}
	return c
}

func checkSystemd(h *inspect.Host) Check {
	if h.SystemdRunning {
		return Check{Name: "systemd", Level: OK, Detail: "running; namespace profiles run as runtime units"}
	}
	return Check{Name: "systemd", Level: Fail, Detail: "not running as init",
		Hint: "birdmux runs NetBird instances and `exec` commands as systemd units"}
}

// Well-known nftables tables and who owns them.
var nftOwners = map[string]string{
	"netbird":      "netbird",
	"netbird-snat": "netbird",
	"nixos-fw":     "NixOS firewall",
	"incus":        "incus",
	"birdmux":      "birdmux",
}

func checkNft(h *inspect.Host) Check {
	c := Check{Name: "nftables"}
	switch {
	case !h.Root:
		c.Level, c.Detail = Skip, "listing nftables needs root"
		c.Hint = "run `sudo birdmux doctor` to check for firewall tables that drop forwarded traffic"
		return c
	case h.NftErr != "":
		c.Level, c.Detail = Fail, h.NftErr
		return c
	}
	var parts []string
	hasForwardFilters := false
	for _, t := range h.NftTables {
		_, name, _ := strings.Cut(t, " ")
		owner, ok := nftOwners[name]
		if !ok {
			owner = "unknown"
		}
		if name == "nixos-fw" || name == "incus" || name == "filter" {
			hasForwardFilters = true
		}
		parts = append(parts, fmt.Sprintf("%s [%s]", t, owner))
	}
	c.Level, c.Detail = Info, strings.Join(parts, ", ")
	if hasForwardFilters {
		c.Hint = "in nftables a drop in any table is final; if namespace traffic does not get out, check these tables' forward chains"
	}
	return c
}
