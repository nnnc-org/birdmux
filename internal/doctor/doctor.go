// Package doctor turns gathered facts into pass/warn/fail checks. It is
// pure: all system access happens in package inspect, so the logic can be
// tested against recorded or synthetic facts.
package doctor

import (
	"fmt"
	"strings"

	"github.com/nnnc-org/birdmux/internal/config"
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

// Evaluate runs every check.
func Evaluate(cfg *config.Config, host *inspect.Host, daemons []*inspect.Daemon) []Check {
	var out []Check
	out = append(out, checkConfig(cfg))
	out = append(out, checkUserns(host))
	out = append(out, checkPasta(host))
	out = append(out, checkNetbirdBinary(host))
	out = append(out, checkUplink(host))
	out = append(out, checkModules(host))
	out = append(out, checkDaemons(daemons)...)
	return out
}

func checkConfig(cfg *config.Config) Check {
	if cfg.Path == "" {
		return Check{Name: "config", Level: Info,
			Detail: fmt.Sprintf("no %s; using built-in defaults (host daemon only)", config.UserPath()),
			Hint:   "create it (see \"birdmux config example\") to add namespace profiles"}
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

func checkUserns(h *inspect.Host) Check {
	c := Check{Name: "user namespaces"}
	switch {
	case h.MaxUserNamespaces == "0":
		c.Level, c.Detail = Fail, "disabled (user.max_user_namespaces = 0)"
		c.Hint = "birdmux needs unprivileged user namespaces; raise user.max_user_namespaces"
	case h.UsernsProbe != "":
		c.Level, c.Detail = Fail, "cannot create a user+network namespace: "+h.UsernsProbe
		c.Hint = "the kernel, an LSM (AppArmor, SELinux) or a sandbox blocks unprivileged user namespaces"
	default:
		c.Level, c.Detail = OK, "unprivileged user and network namespaces work"
	}
	return c
}

func checkPasta(h *inspect.Host) Check {
	if h.PastaErr != "" {
		return Check{Name: "pasta", Level: Fail, Detail: h.PastaErr,
			Hint: "install pasta (package \"passt\") or set defaults.pasta_binary"}
	}
	return Check{Name: "pasta", Level: OK, Detail: h.PastaPath}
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

func checkUplink(h *inspect.Host) Check {
	c := Check{Name: "uplink"}
	if h.UplinkErr != "" {
		c.Level, c.Detail = Fail, h.UplinkErr
		c.Hint = "namespace traffic leaves through the main table's default route; set defaults.uplink"
		return c
	}
	c.Level, c.Detail = OK, "IPv4 via "+h.Uplink.V4
	if h.Uplink.V6 != "" {
		c.Detail += ", IPv6 via " + h.Uplink.V6
	} else {
		c.Detail += ", no IPv6"
	}
	c.Hint = "namespace traffic is bound to this interface, so a VPN exit node on the host does not carry it"
	return c
}

func checkModules(h *inspect.Host) Check {
	c := Check{Name: "kernel modules"}
	var missing []string
	for _, m := range []string{"wireguard", "tun"} {
		if !h.Modules[m] {
			missing = append(missing, m)
		}
	}
	switch {
	case len(missing) == 0:
		c.Level, c.Detail = OK, "wireguard and tun loaded"
	case !h.Modules["wireguard"]:
		c.Level, c.Detail = Warn, "not loaded: "+strings.Join(missing, ", ")
		c.Hint = "a user namespace cannot load modules; NetBird falls back to userspace WireGuard (slower). Load wireguard at boot to avoid that"
	default:
		c.Level, c.Detail = Info, "not loaded: "+strings.Join(missing, ", ")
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
