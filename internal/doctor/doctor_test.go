package doctor

import (
	"testing"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/netbird"
)

func healthyHost() *inspect.Host {
	return &inspect.Host{
		Modules:           map[string]bool{"wireguard": true, "tun": true},
		MaxUserNamespaces: "513875",
		Uplink:            inspect.Uplink{V4: "eno1"},
		NetbirdPath:       "/run/current-system/sw/bin/netbird",
		NetbirdVersion:    netbird.TestedVersion,
		PastaPath:         "/run/current-system/sw/bin/pasta",
	}
}

func find(t *testing.T, checks []Check, name string) Check {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check named %q in %+v", name, checks)
	return Check{}
}

func TestHealthy(t *testing.T) {
	for _, c := range Evaluate(config.Default(), healthyHost(), nil) {
		if c.Level == Fail || c.Level == Warn {
			t.Errorf("%s: %s %s", c.Name, c.Level, c.Detail)
		}
	}
}

func TestUsernsDisabled(t *testing.T) {
	h := healthyHost()
	h.MaxUserNamespaces = "0"
	if c := find(t, Evaluate(config.Default(), h, nil), "user namespaces"); c.Level != Fail {
		t.Errorf("level = %s", c.Level)
	}
	h = healthyHost()
	h.UsernsProbe = "unshare: Operation not permitted"
	if c := find(t, Evaluate(config.Default(), h, nil), "user namespaces"); c.Level != Fail {
		t.Errorf("probe failure level = %s", c.Level)
	}
}

func TestMissingPastaAndWireguard(t *testing.T) {
	h := healthyHost()
	h.PastaErr = `exec: "pasta": executable file not found in $PATH`
	h.Modules["wireguard"] = false
	checks := Evaluate(config.Default(), h, nil)
	if c := find(t, checks, "pasta"); c.Level != Fail {
		t.Errorf("pasta level = %s", c.Level)
	}
	if c := find(t, checks, "kernel modules"); c.Level != Warn {
		t.Errorf("modules level = %s", c.Level)
	}
}

func TestDaemonVersionMismatch(t *testing.T) {
	d := &inspect.Daemon{Profile: "client", Mode: config.ModeNamespace, Running: true,
		Status: &netbird.Status{State: "Connected", IP: "100.1.2.3", ManagementConnected: true, DaemonVersion: "0.0.1"}}
	if c := find(t, Evaluate(config.Default(), healthyHost(), []*inspect.Daemon{d}), "daemon client (namespace)"); c.Level != Warn {
		t.Errorf("level = %s", c.Level)
	}
}
