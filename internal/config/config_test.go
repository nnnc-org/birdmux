package config

import (
	"strings"
	"testing"
)

func TestParseExample(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	c, err := Parse([]byte(Example))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ProfileNames(); strings.Join(got, ",") != "work,client" {
		t.Errorf("ProfileNames = %v, want host first", got)
	}
	if h := c.HostProfile(); h == nil || h.Socket != DefaultHostSocket {
		t.Errorf("host profile socket not defaulted: %+v", h)
	}
	e := c.Profiles["client"]
	if e.SocketFor() != "unix:///run/user/1000/birdmux/client/netbird/sock" {
		t.Errorf("SocketFor = %q", e.SocketFor())
	}
	if c.ProxyFor("client") == nil {
		t.Error("example proxy not parsed")
	}
}

func TestDefault(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if h := c.HostProfile(); h == nil || h.Name != ImplicitHostProfile || h.Socket != DefaultHostSocket {
		t.Fatalf("no implicit host profile: %+v", h)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]struct{ cfg, want string }{
		"unknown key":   {"[profile.a]\nmode = \"host\"\nsokcet = \"x\"", "unknown keys: profile.a.sokcet"},
		"old key":       {"[profile.a]\nmode = \"namespace\"\nsource = \"new\"", "unknown keys: profile.a.source"},
		"bad name":      {"[profile.Work]\nmode = \"host\"", `profile "Work": name`},
		"long name":     {"[profile.abcdefghijklm]\nmode = \"host\"", "name must be 1-12"},
		"no mode":       {"[profile.a]", "mode is required"},
		"two hosts":     {"[profile.a]\nmode=\"host\"\n[profile.b]\nmode=\"host\"", "only one host profile"},
		"host extras":   {"[profile.a]\nmode=\"host\"\nmanagement_url=\"https://x\"", "host profiles only take"},
		"ns socket":     {"[profile.a]\nmode=\"namespace\"\nsocket=\"unix:///x\"", "cannot set socket"},
		"bad mgmt":      {"[profile.a]\nmode=\"namespace\"\nmanagement_url=\"api.netbird.io\"", "must be http(s)"},
		"loopback dns":  {"[defaults]\nupstream_dns=[\"127.0.0.53\"]", "loopback addresses"},
		"proxy to host": {"[profile.a]\nmode=\"host\"\n[[proxy]]\nprofile=\"a\"\nlisten=\"127.0.0.1:1080\"", "proxies only make sense"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestProxyValidation(t *testing.T) {
	base := "[profile.a]\nmode=\"namespace\"\n[profile.b]\nmode=\"namespace\"\n"
	cases := map[string]struct{ cfg, want string }{
		"not loopback": {base + "[[proxy]]\nprofile=\"a\"\nlisten=\"0.0.0.0:1080\"", "not a loopback address"},
		"two per prof": {base + "[[proxy]]\nprofile=\"a\"\nlisten=\"127.0.0.1:1080\"\n[[proxy]]\nprofile=\"a\"\nlisten=\"127.0.0.1:1081\"", "one per profile"},
		"same listen":  {base + "[[proxy]]\nprofile=\"a\"\nlisten=\"127.0.0.1:1080\"\n[[proxy]]\nprofile=\"b\"\nlisten=\"127.0.0.1:1080\"", "used twice"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	if _, err := Parse([]byte(base + "[[proxy]]\nprofile=\"a\"\nlisten=\"[::1]:1080\"")); err != nil {
		t.Errorf("valid v6 loopback proxy rejected: %v", err)
	}
}

func TestWireguardPorts(t *testing.T) {
	c, err := Parse([]byte("[profile.h]\nmode=\"host\"\n[profile.b]\nmode=\"namespace\"\n[profile.a]\nmode=\"namespace\"\n[profile.c]\nmode=\"namespace\"\nwireguard_port=52000\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := []int{c.WireguardPort("a"), c.WireguardPort("b"), c.WireguardPort("c")}; got[0] != 51821 || got[1] != 51822 || got[2] != 52000 {
		t.Errorf("ports = %v, want [51821 51822 52000]", got)
	}
	cases := map[string]struct{ cfg, want string }{
		"host port": {"[profile.h]\nmode=\"host\"\n[profile.a]\nmode=\"namespace\"\nwireguard_port=51820", "netbird.service's port"},
		"clash":     {"[profile.a]\nmode=\"namespace\"\n[profile.b]\nmode=\"namespace\"\nwireguard_port=51821", "both use wireguard_port 51821"},
		"range":     {"[profile.a]\nmode=\"namespace\"\nwireguard_port=70000", "not a port"},
		"on host":   {"[profile.h]\nmode=\"host\"\nwireguard_port=51830", "only applies to namespace"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
