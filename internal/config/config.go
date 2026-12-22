// Package config loads and validates birdmux's config file.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/nnnc-org/birdmux/internal/layout"
)

// SystemPath is read when the user has no config of their own.
const SystemPath = "/etc/birdmux/config.toml"

// UserPath is $XDG_CONFIG_HOME/birdmux/config.toml.
func UserPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(dir) {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "birdmux", "config.toml")
}

// DefaultPath is the user's config if it exists, else the system one.
func DefaultPath() string {
	if p := UserPath(); fileExists(p) {
		return p
	}
	if fileExists(SystemPath) {
		return SystemPath
	}
	return UserPath()
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// DefaultHostSocket is the control socket of the system netbird.service.
const DefaultHostSocket = "unix:///var/run/netbird/sock"

// ImplicitHostProfile is the name given to the host daemon when no config
// file exists.
const ImplicitHostProfile = "host"

// HostWireguardPort is NetBird's default port, normally held on the host by
// netbird.service.
const HostWireguardPort = 51820

// DefaultManagementURL is NetBird's hosted management service, which the
// NetBird client uses when no management_url is given.
const DefaultManagementURL = "https://api.netbird.io:443"

// Mode says where a profile's NetBird daemon runs.
type Mode string

const (
	// ModeHost is the existing netbird.service in the host network
	// namespace. birdmux never starts, stops or reconfigures it.
	ModeHost Mode = "host"
	// ModeNamespace is a NetBird daemon birdmux runs, as the user, in its
	// own user and network namespace.
	ModeNamespace Mode = "namespace"
)

// Config is the parsed config file.
type Config struct {
	Defaults Defaults            `toml:"defaults"`
	Profiles map[string]*Profile `toml:"profile"`
	Proxies  []Proxy             `toml:"proxy"`

	// Path is the file the config was loaded from; empty for built-in
	// defaults.
	Path string `toml:"-"`
}

// Defaults holds machine-wide settings.
type Defaults struct {
	// NetbirdBinary overrides the netbird executable; default is $PATH.
	NetbirdBinary string `toml:"netbird_binary"`
	// PastaBinary overrides the pasta executable; default is $PATH.
	PastaBinary string `toml:"pasta_binary"`
	// Uplink is the interface namespace traffic leaves through. Default:
	// the interface of the main routing table's default route, which
	// bypasses any VPN that routes through its own table (a NetBird or
	// Tailscale exit node on the host).
	Uplink string `toml:"uplink"`
	// UpstreamDNS are the servers namespace profiles' NetBird daemons use
	// for names NetBird does not own. Default: the uplink's DNS servers
	// from systemd-resolved, else the host's resolv.conf.
	UpstreamDNS []string `toml:"upstream_dns"`
	// Browser is what "birdmux browser" runs: firefox (default) or a
	// Chromium-family browser, as a name on $PATH or an absolute path.
	Browser string `toml:"browser"`
}

// Profile is one NetBird identity birdmux knows about.
type Profile struct {
	Name          string `toml:"-"`
	Mode          Mode   `toml:"mode"`
	Socket        string `toml:"socket"`
	ManagementURL string `toml:"management_url"`
	// WireguardPort is the UDP port of the profile's WireGuard interface, and
	// the one host port pasta forwards into the namespace so peers can
	// connect directly. Default: see WireguardPort.
	WireguardPort int `toml:"wireguard_port"`
}

// Proxy is a SOCKS5 listener whose connections leave from a profile's
// namespace.
type Proxy struct {
	Profile string `toml:"profile"`
	Listen  string `toml:"listen"`
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,11}$`)

// Default returns the built-in config: the host daemon only.
func Default() *Config {
	c := &Config{Profiles: map[string]*Profile{}}
	c.Profiles[ImplicitHostProfile] = &Profile{Mode: ModeHost}
	c.applyDefaults()
	return c
}

// Load reads the config at path. A missing file at a default path yields
// Default(); a missing file anywhere else is an error.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && (path == UserPath() || path == SystemPath) {
		return Default(), nil
	}
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Path = path
	return c, nil
}

// Parse decodes and validates config text.
func Parse(data []byte) (*Config, error) {
	c := &Config{}
	md, err := toml.Decode(string(data), c)
	if err != nil {
		return nil, err
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	if c.Profiles == nil {
		c.Profiles = map[string]*Profile{}
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) applyDefaults() {
	for name, p := range c.Profiles {
		p.Name = name
		if p.Mode == ModeHost && p.Socket == "" {
			p.Socket = DefaultHostSocket
		}
	}
}

// Validate checks the config for mistakes. It reports all of them at once.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	for _, s := range c.Defaults.UpstreamDNS {
		if a, err := netip.ParseAddr(s); err != nil {
			add("defaults.upstream_dns: %v", err)
		} else if a.IsLoopback() {
			add("defaults.upstream_dns %s: loopback addresses are not reachable from inside a namespace", a)
		}
	}

	hosts := 0
	for _, name := range c.ProfileNames() {
		p := c.Profiles[name]
		if !nameRE.MatchString(name) {
			add("profile %q: name must be 1-12 chars of a-z, 0-9 and '-', starting with a letter or digit", name)
		}
		switch p.Mode {
		case ModeHost:
			hosts++
			if !strings.HasPrefix(p.Socket, "unix://") && !strings.HasPrefix(p.Socket, "tcp://") {
				add("profile %q: socket %q must start with unix:// or tcp://", name, p.Socket)
			}
			if p.ManagementURL != "" {
				add("profile %q: host profiles only take \"mode\" and \"socket\"; birdmux does not manage the host daemon", name)
			}
		case ModeNamespace:
			if p.Socket != "" {
				add("profile %q: namespace profiles cannot set socket (birdmux uses %s)", name, layout.For(name).Socket)
			}
			if p.ManagementURL != "" && !ValidURL(p.ManagementURL) {
				add("profile %q: management_url %q must be http(s)://", name, p.ManagementURL)
			}
		case "":
			add("profile %q: mode is required (\"host\" or \"namespace\")", name)
		default:
			add("profile %q: unknown mode %q (want \"host\" or \"namespace\")", name, p.Mode)
		}
	}
	ports := map[int]string{}
	for _, name := range c.ProfileNames() {
		p := c.Profiles[name]
		if p.Mode != ModeNamespace {
			if p.WireguardPort != 0 {
				add("profile %q: wireguard_port only applies to namespace profiles", name)
			}
			continue
		}
		port := c.WireguardPort(name)
		switch {
		case port < 1 || port > 65535:
			add("profile %q: wireguard_port %d is not a port", name, port)
		case port == HostWireguardPort && c.HostProfile() != nil:
			add("profile %q: wireguard_port %d is netbird.service's port on the host", name, port)
		case ports[port] != "":
			add("profiles %q and %q both use wireguard_port %d", ports[port], name, port)
		default:
			ports[port] = name
		}
	}
	if hosts > 1 {
		add("only one host profile is allowed; there is one netbird.service in the host namespace")
	}

	listens := map[string]bool{}
	perProfile := map[string]bool{}
	for i, p := range c.Proxies {
		ap, err := netip.ParseAddrPort(p.Listen)
		if err != nil {
			add("proxy[%d]: listen: %v", i, err)
		} else if !ap.Addr().IsLoopback() {
			add("proxy[%d]: listen %s is not a loopback address; the proxy has no authentication, so it only listens on 127.0.0.1 or ::1", i, ap)
		} else if listens[ap.String()] {
			add("proxy[%d]: %s is used twice", i, ap)
		} else {
			listens[ap.String()] = true
		}
		if perProfile[p.Profile] {
			add("proxy[%d]: profile %q already has a proxy (one per profile)", i, p.Profile)
		}
		perProfile[p.Profile] = true
		if prof, ok := c.Profiles[p.Profile]; !ok {
			add("proxy[%d]: unknown profile %q", i, p.Profile)
		} else if prof.Mode != ModeNamespace {
			add("proxy[%d]: profile %q is a host profile; proxies only make sense into a namespace", i, p.Profile)
		}
	}
	return errors.Join(errs...)
}

// ProfileNames returns profile names sorted, host profile first.
func (c *Config) ProfileNames() []string {
	names := make([]string, 0, len(c.Profiles))
	for n := range c.Profiles {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		hi, hj := c.Profiles[names[i]].Mode == ModeHost, c.Profiles[names[j]].Mode == ModeHost
		if hi != hj {
			return hi
		}
		return names[i] < names[j]
	})
	return names
}

// HostProfile returns the host profile, or nil if none is configured.
func (c *Config) HostProfile() *Profile {
	for _, p := range c.Profiles {
		if p.Mode == ModeHost {
			return p
		}
	}
	return nil
}

// SocketFor returns the NetBird daemon address for a profile.
func (p *Profile) SocketFor() string {
	if p.Mode == ModeHost {
		return p.Socket
	}
	return layout.For(p.Name).Socket
}

// ValidURL reports whether s looks like a management URL.
func ValidURL(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// ValidName reports whether s is a valid profile name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// WireguardPort is a namespace profile's WireGuard port: wireguard_port, or
// 51821, 51822, ... by the profile's place among namespace profiles
// sorted by name (51820 is left to netbird.service).
func (c *Config) WireguardPort(profile string) int {
	if p := c.Profiles[profile]; p != nil && p.WireguardPort != 0 {
		return p.WireguardPort
	}
	n := 0
	for _, name := range c.ProfileNames() {
		p := c.Profiles[name]
		if p.Mode != ModeNamespace {
			continue
		}
		n++
		if name == profile {
			return HostWireguardPort + n
		}
	}
	return 0
}

// ProxyFor returns the profile's SOCKS5 proxy, or nil.
func (c *Config) ProxyFor(profile string) *Proxy {
	for i := range c.Proxies {
		if c.Proxies[i].Profile == profile {
			return &c.Proxies[i]
		}
	}
	return nil
}
