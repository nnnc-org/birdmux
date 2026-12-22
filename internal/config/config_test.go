package config

import (
	"strings"
	"testing"
)

func TestParseExample(t *testing.T) {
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
	if e.SocketFor() != "unix:///run/birdmux/client/daemon/sock" {
		t.Errorf("SocketFor = %q", e.SocketFor())
	}
	if e.ManagementURL != "https://api.netbird.io:443" {
		t.Errorf("management_url not defaulted: %q", e.ManagementURL)
	}
	if c.Defaults.RulePriority != 100 {
		t.Errorf("rule_priority = %d", c.Defaults.RulePriority)
	}
}

func TestDefault(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if h := c.HostProfile(); h == nil || h.Name != ImplicitHostProfile {
		t.Fatalf("no implicit host profile: %+v", h)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := map[string]struct{ cfg, want string }{
		"unknown key":     {`[profile.a]` + "\nmode = \"host\"\nsokcet = \"x\"", "unknown keys: profile.a.sokcet"},
		"bad name":        {`[profile.Work]` + "\nmode = \"host\"", `profile "Work": name`},
		"long name":       {`[profile.abcdefghijklm]` + "\nmode = \"host\"", "name must be 1-12"},
		"no mode":         {`[profile.a]`, "mode is required"},
		"two hosts":       {"[profile.a]\nmode=\"host\"\n[profile.b]\nmode=\"host\"", "only one host profile"},
		"host extras":     {"[profile.a]\nmode=\"host\"\nautostart=true", "host profiles only take"},
		"ns socket":       {"[profile.a]\nmode=\"namespace\"\nsocket=\"unix:///x\"", "cannot set socket"},
		"bad source":      {"[profile.a]\nmode=\"namespace\"\nsource=\"adopt:\"", "source \"adopt:\""},
		"double adopt":    {"[profile.a]\nmode=\"namespace\"\nsource=\"adopt:u/p\"\n[profile.b]\nmode=\"namespace\"\nsource=\"adopt:u/p\"", "one NetBird peer cannot run twice"},
		"route host bits": {"[profile.a]\nmode=\"host\"\n[[route]]\nto=\"10.1.2.3/8\"\nvia=\"a\"", "did you mean 10.0.0.0/8"},
		"route unknown":   {"[[route]]\nto=\"10.0.0.0/8\"\nvia=\"nope\"", `unknown profile "nope"`},
		"route split":     {"[profile.a]\nmode=\"host\"\n[profile.b]\nmode=\"namespace\"\n[[route]]\nto=\"10.0.0.0/8\"\nvia=\"a\"\n[[route]]\nto=\"10.0.0.0/8\"\nvia=\"b\"", "routed via both"},
		"dns tilde":       {"[profile.a]\nmode=\"host\"\n[[dns]]\ndomain=\"~corp\"\nvia=\"a\"", "invalid domain"},
		"proxy to host":   {"[profile.a]\nmode=\"host\"\n[[proxy]]\nprofile=\"a\"\nlisten=\"127.0.0.1:1080\"", "proxies only make sense"},
		"table netbird":   {"[defaults]\ntable=7120", "used by netbird"},
		"pool v6":         {"[defaults]\nveth_pool=\"fd00::/64\"", "must be IPv4"},
		"pool tiny":       {"[defaults]\nveth_pool=\"10.0.0.0/31\"", "/30 or larger"},
		"prio too late":   {"[defaults]\nrule_priority=104", "before NetBird's"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.cfg))
			if err == nil {
				t.Fatalf("no error, want %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestParseSource(t *testing.T) {
	for in, want := range map[string]string{
		"":                     "new",
		"new":                  "new",
		"adopt:default":        "adopt:default",
		"adopt:alice/client": "adopt:alice/client",
	} {
		s, err := ParseSource(in)
		if err != nil {
			t.Errorf("ParseSource(%q): %v", in, err)
			continue
		}
		if s.String() != want {
			t.Errorf("ParseSource(%q) = %q, want %q", in, s, want)
		}
	}
	for _, bad := range []string{"adopt", "adopt:", "adopt:u/", "adopt:/p", "adopt:u/p/q", "clone:x"} {
		if _, err := ParseSource(bad); err == nil {
			t.Errorf("ParseSource(%q): no error", bad)
		}
	}
}

func TestProxyValidation(t *testing.T) {
	base := "[profile.a]\nmode=\"namespace\"\n"
	for name, tc := range map[string]struct{ cfg, want string }{
		"not loopback":    {base + "[[proxy]]\nprofile=\"a\"\nlisten=\"0.0.0.0:1080\"", "not a loopback"},
		"two per profile": {base + "[[proxy]]\nprofile=\"a\"\nlisten=\"127.0.0.1:1080\"\n[[proxy]]\nprofile=\"a\"\nlisten=\"127.0.0.1:1081\"", "already has a proxy"},
	} {
		_, err := Parse([]byte(tc.cfg))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
