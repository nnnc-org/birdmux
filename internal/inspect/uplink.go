package inspect

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"sort"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Uplink is the physical interface namespace traffic leaves through.
type Uplink struct {
	// V4 and V6 name the interfaces of the main table's default routes; V6
	// is empty when there is no IPv6 default route.
	V4 string `json:"v4"`
	V6 string `json:"v6,omitempty"`
}

// FindUplink returns the interfaces of the main routing table's default
// routes, or override for both. The main table (not whatever a route
// lookup returns) is the point: VPNs that act as exit nodes (NetBird,
// Tailscale) put their default route in their own table and steer traffic
// there with ip rules. Sockets bound to the main table's interface skip
// those rules' routes, which is how namespace traffic avoids the host's
// exit node without root.
func FindUplink(override string) (Uplink, error) {
	if override != "" {
		if _, err := net.InterfaceByName(override); err != nil {
			return Uplink{}, fmt.Errorf("uplink %q: %w", override, err)
		}
		return Uplink{V4: override, V6: override}, nil
	}
	v4, err := mainDefault(netlink.FAMILY_V4)
	if err != nil {
		return Uplink{}, err
	}
	if v4 == "" {
		return Uplink{}, errors.New("no IPv4 default route in the main routing table; set defaults.uplink")
	}
	v6, _ := mainDefault(netlink.FAMILY_V6)
	return Uplink{V4: v4, V6: v6}, nil
}

func mainDefault(family int) (string, error) {
	routes, err := netlink.RouteListFiltered(family,
		&netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return "", fmt.Errorf("list routes: %w", err)
	}
	var defs []netlink.Route
	for _, r := range routes {
		if (r.Dst == nil || isZero(r.Dst)) && r.LinkIndex > 0 {
			defs = append(defs, r)
		}
	}
	if len(defs) == 0 {
		return "", nil
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Priority < defs[j].Priority })
	link, err := netlink.LinkByIndex(defs[0].LinkIndex)
	if err != nil {
		return "", err
	}
	return link.Attrs().Name, nil
}

func isZero(n *net.IPNet) bool {
	ones, _ := n.Mask.Size()
	return ones == 0
}

// LinkDNS returns the DNS servers systemd-resolved has for one interface
// (what DHCP or the network config gave that link), or nil.
func LinkDNS(iface string) []netip.Addr {
	out, err := exec.Command("resolvectl", "dns", iface).Output()
	if err != nil {
		return nil
	}
	return parseResolvectlDNS(string(out))
}

// parseResolvectlDNS parses "Link 2 (eno1): 10.0.0.1 10.0.0.2".
func parseResolvectlDNS(s string) []netip.Addr {
	_, list, ok := strings.Cut(s, "):")
	if !ok {
		return nil
	}
	var res []netip.Addr
	for _, f := range strings.Fields(list) {
		f, _, _ = strings.Cut(f, "#") // server name suffix (DoT)
		if ap, err := netip.ParseAddrPort(f); err == nil {
			f = ap.Addr().String()
		}
		a, err := netip.ParseAddr(f)
		if err != nil || a.IsLoopback() || a.Zone() != "" {
			continue
		}
		res = append(res, a)
	}
	return res
}
