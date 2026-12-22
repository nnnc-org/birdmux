// Package config loads and validates /etc/birdmux/config.toml.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/nnnc-org/birdmux/internal/layout"
)

// DefaultPath is where birdmux looks for its config unless told otherwise.
const DefaultPath = "/etc/birdmux/config.toml"

// DefaultHostSocket is the control socket of the system netbird.service.
const DefaultHostSocket = "unix:///var/run/netbird/sock"

// ImplicitHostProfile is the name given to the host daemon when no config
// file exists.
const ImplicitHostProfile = "host"

// Mode says where a profile's NetBird daemon runs.
type Mode string

const (
	// ModeHost is the existing netbird.service in the host network
	// namespace. birdmux never starts, stops or reconfigures it.
	ModeHost Mode = "host"
	// ModeNamespace is a NetBird daemon birdmux runs in its own network
	// namespace.
	ModeNamespace Mode = "namespace"
)

// Config is the parsed config file.
type Config struct {
	Defaults Defaults            `toml:"defaults"`
	Profiles map[string]*Profile `toml:"profile"`
	Routes   []Route             `toml:"route"`
	DNS      []DNSRule           `toml:"dns"`
	Proxies  []Proxy             `toml:"proxy"`

	// Path is the file the config was loaded from; empty for built-in
	// defaults.
	Path string `toml:"-"`
}

// Defaults holds machine-wide settings.
type Defaults struct {
	// VethPool is carved into /30s, one per namespace profile.
	VethPool string `toml:"veth_pool"`
	// Table is the routing table birdmux owns in the host namespace.
	Table int `toml:"table"`
	// RulePriority is the ip rule priority for Table. RulePriority+1 is
	// used for the "veth pool bypasses other VPNs" rule. It must sit
	// below NetBird's rules (105/110).
	RulePriority int `toml:"rule_priority"`
	// NetbirdBinary overrides the netbird executable; default is $PATH.
	NetbirdBinary string `toml:"netbird_binary"`
	// UpstreamDNS are the servers namespace profiles' NetBird daemons use
	// for names NetBird does not own. Default: the host's real upstream
	// servers from systemd-resolved. They must be reachable without any
	// VPN, because namespace traffic leaves through the host directly.
	UpstreamDNS []string `toml:"upstream_dns"`
	// Browser is what "birdmux browser" runs: firefox (default) or a
	// Chromium-family browser, as a name on $PATH or an absolute path.
	Browser string `toml:"browser"`
}

// Profile is one NetBird identity birdmux knows about.
type Profile struct {
	Name          string   `toml:"-"`
	Mode          Mode     `toml:"mode"`
	Socket        string   `toml:"socket"`
	Source        string   `toml:"source"`
	ManagementURL string   `toml:"management_url"`
	ExposeToHost  bool     `toml:"expose_to_host"`
	AutoRoutes    bool     `toml:"auto_routes"`
	DNSDomains    []string `toml:"dns_domains"`
	Autostart     bool     `toml:"autostart"`
}

// Route sends a destination prefix through a profile.
type Route struct {
	To  string `toml:"to"`
	Via string `toml:"via"`
}

// DNSRule sends queries for a domain to a profile's resolver.
type DNSRule struct {
	Domain string `toml:"domain"`
	Via    string `toml:"via"`
}

// Proxy is a SOCKS5 listener whose connections leave from a profile's
// namespace.
type Proxy struct {
	Profile string `toml:"profile"`
	Listen  string `toml:"listen"`
}

// Source describes where a namespace profile's peer identity comes from.
type Source struct {
	// Adopt is false for a fresh peer.
	Adopt bool
	// User and Profile identify the NetBird profile to adopt. User is
	// empty for NetBird's shared "default" profile.
	User, Profile string
}

// String renders the source in config-file syntax.
func (s Source) String() string {
	switch {
	case !s.Adopt:
		return "new"
	case s.User == "":
		return "adopt:" + s.Profile
	default:
		return "adopt:" + s.User + "/" + s.Profile
	}
}

// ParseSource parses "new", "adopt:default" or "adopt:<user>/<profile>".
func ParseSource(s string) (Source, error) {
	if s == "" || s == "new" {
		return Source{}, nil
	}
	rest, ok := strings.CutPrefix(s, "adopt:")
	if !ok || rest == "" {
		return Source{}, fmt.Errorf("source %q: want \"new\", \"adopt:default\" or \"adopt:<user>/<profile>\"", s)
	}
	if rest == "default" {
		return Source{Adopt: true, Profile: "default"}, nil
	}
	user, prof, ok := strings.Cut(rest, "/")
	if !ok || user == "" || prof == "" || strings.Contains(prof, "/") {
		return Source{}, fmt.Errorf("source %q: want \"adopt:<user>/<profile>\"", s)
	}
	return Source{Adopt: true, User: user, Profile: prof}, nil
}

// Interface and unit names are derived from profile names ("bm-<name>"),
// and Linux caps interface names at 15 bytes.
var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,11}$`)

// Tables the kernel or well-known neighbours own.
var reservedTables = map[int]string{
	0:    "unspec",
	52:   "tailscale",
	253:  "default",
	254:  "main",
	255:  "local",
	7120: "netbird",
}

// Default returns the built-in config: the host daemon only.
func Default() *Config {
	c := &Config{Profiles: map[string]*Profile{}}
	c.applyDefaults()
	c.Profiles[ImplicitHostProfile] = &Profile{
		Name:   ImplicitHostProfile,
		Mode:   ModeHost,
		Socket: DefaultHostSocket,
	}
	return c
}

// Load reads the config at path. A missing file at the default path yields
// Default(); a missing file anywhere else is an error.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && path == DefaultPath {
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
	d := &c.Defaults
	if d.VethPool == "" {
		d.VethPool = "10.231.0.0/16"
	}
	if d.Table == 0 {
		d.Table = 7300
	}
	if d.RulePriority == 0 {
		d.RulePriority = 100
	}
	for name, p := range c.Profiles {
		p.Name = name
		if p.Mode == ModeHost && p.Socket == "" {
			p.Socket = DefaultHostSocket
		}
		if p.Mode == ModeNamespace && p.ManagementURL == "" {
			p.ManagementURL = "https://api.netbird.io:443"
		}
	}
}

// Validate checks the config for mistakes. It reports all of them at once.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	pool, err := netip.ParsePrefix(c.Defaults.VethPool)
	switch {
	case err != nil:
		add("defaults.veth_pool: %v", err)
	case !pool.Addr().Is4():
		add("defaults.veth_pool %s: must be IPv4", pool)
	case pool.Bits() > 30:
		add("defaults.veth_pool %s: must be /30 or larger", pool)
	case pool.Masked() != pool:
		add("defaults.veth_pool %s: host bits set (did you mean %s?)", pool, pool.Masked())
	}
	if owner, ok := reservedTables[c.Defaults.Table]; ok {
		add("defaults.table %d is used by %s", c.Defaults.Table, owner)
	}
	for _, s := range c.Defaults.UpstreamDNS {
		if a, err := netip.ParseAddr(s); err != nil {
			add("defaults.upstream_dns: %v", err)
		} else if a.IsLoopback() {
			add("defaults.upstream_dns %s: loopback addresses are not reachable from inside a namespace", a)
		}
	}
	if c.Defaults.Table < 0 {
		add("defaults.table %d: must be positive", c.Defaults.Table)
	}
	if p := c.Defaults.RulePriority; p < 1 || p+1 >= 105 {
		add("defaults.rule_priority %d: must be between 1 and 103 so birdmux's rules run before NetBird's (105, 110)", p)
	}

	hosts := 0
	adopted := map[string]string{}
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
			if p.Source != "" || p.ExposeToHost || p.AutoRoutes || p.Autostart || len(p.DNSDomains) > 0 || p.ManagementURL != "" {
				add("profile %q: host profiles only take \"mode\" and \"socket\"; birdmux does not manage the host daemon", name)
			}
		case ModeNamespace:
			if p.Socket != "" {
				add("profile %q: namespace profiles cannot set socket (birdmux uses %s)", name, layout.For(name).Socket)
			}
			src, err := ParseSource(p.Source)
			if err != nil {
				add("profile %q: %v", name, err)
			} else if src.Adopt {
				if other, dup := adopted[src.String()]; dup {
					add("profiles %q and %q both adopt %s; one NetBird peer cannot run twice", other, name, src)
				}
				adopted[src.String()] = name
			}
			if !strings.HasPrefix(p.ManagementURL, "https://") && !strings.HasPrefix(p.ManagementURL, "http://") {
				add("profile %q: management_url %q must be http(s)://", name, p.ManagementURL)
			}
			for _, d := range p.DNSDomains {
				if err := checkDomain(d); err != nil {
					add("profile %q: dns_domains: %v", name, err)
				}
			}
		case "":
			add("profile %q: mode is required (\"host\" or \"namespace\")", name)
		default:
			add("profile %q: unknown mode %q (want \"host\" or \"namespace\")", name, p.Mode)
		}
	}
	if hosts > 1 {
		add("only one host profile is allowed; there is one netbird.service in the host namespace")
	}

	routed := map[netip.Prefix]string{}
	for i, r := range c.Routes {
		pfx, err := netip.ParsePrefix(r.To)
		if err != nil {
			add("route[%d]: to: %v", i, err)
		} else if pfx.Masked() != pfx {
			add("route[%d]: %s has host bits set (did you mean %s?)", i, pfx, pfx.Masked())
		} else if prev, dup := routed[pfx]; dup && prev != r.Via {
			add("route[%d]: %s is routed via both %q and %q", i, pfx, prev, r.Via)
		} else {
			routed[pfx] = r.Via
		}
		c.checkVia(fmt.Sprintf("route[%d]", i), r.Via, add)
	}
	for i, d := range c.DNS {
		if err := checkDomain(d.Domain); err != nil {
			add("dns[%d]: %v", i, err)
		}
		c.checkVia(fmt.Sprintf("dns[%d]", i), d.Via, add)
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

func (c *Config) checkVia(where, via string, add func(string, ...any)) {
	if via == "" {
		add("%s: via is required", where)
		return
	}
	if _, ok := c.Profiles[via]; !ok {
		add("%s: unknown profile %q", where, via)
	}
}

func checkDomain(d string) error {
	if d == "" || strings.HasPrefix(d, ".") || strings.HasSuffix(d, ".") || strings.ContainsAny(d, " ~*") {
		return fmt.Errorf("invalid domain %q (write it as example.com, without ~, * or dots at the ends)", d)
	}
	return nil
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

// VethPool returns the parsed veth pool. Only valid after Validate.
func (c *Config) VethPool() netip.Prefix {
	return netip.MustParsePrefix(c.Defaults.VethPool)
}

// ValidName reports whether s is a valid profile name. Code that runs as
// root checks names with it before turning them into paths.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// ProxyFor returns the profile's SOCKS5 proxy, or nil.
func (c *Config) ProxyFor(profile string) *Proxy {
	for i := range c.Proxies {
		if c.Proxies[i].Profile == profile {
			return &c.Proxies[i]
		}
	}
	return nil
}
