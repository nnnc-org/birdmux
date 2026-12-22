package inspect

import (
	"bufio"
	"fmt"
	"net/netip"
	"os"
	"strings"
)

// resolvedUpstream lists the real upstream servers when systemd-resolved
// runs; /etc/resolv.conf only names its 127.0.0.53 stub.
const resolvedUpstream = "/run/systemd/resolve/resolv.conf"

// UpstreamDNS returns the DNS servers a namespace's NetBird daemon should
// use: the configured ones, else the uplink's own servers (from
// systemd-resolved), else the host's real upstream servers. Loopback
// addresses are dropped because they do not exist inside a namespace.
func UpstreamDNS(configured []string, uplink string) ([]netip.Addr, error) {
	if len(configured) > 0 {
		out := make([]netip.Addr, 0, len(configured))
		for _, s := range configured {
			a, err := netip.ParseAddr(s)
			if err != nil {
				return nil, err
			}
			out = append(out, a)
		}
		return out, nil
	}
	if uplink != "" {
		if servers := LinkDNS(uplink); len(servers) > 0 {
			return servers, nil
		}
	}
	for _, path := range []string{resolvedUpstream, "/etc/resolv.conf"} {
		servers, err := nameservers(path)
		if err == nil && len(servers) > 0 {
			return servers, nil
		}
	}
	return nil, fmt.Errorf("found no non-loopback DNS servers in %s or /etc/resolv.conf; set defaults.upstream_dns", resolvedUpstream)
}

func nameservers(path string) ([]netip.Addr, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseNameservers(bufio.NewScanner(f)), nil
}

func parseNameservers(sc *bufio.Scanner) []netip.Addr {
	var out []netip.Addr
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		// Drop a zone (fe80::1%eth0) - a link-local zone is meaningless in
		// another namespace.
		a, err := netip.ParseAddr(f[1])
		if err != nil || a.IsLoopback() || a.Zone() != "" {
			continue
		}
		out = append(out, a)
	}
	return out
}
