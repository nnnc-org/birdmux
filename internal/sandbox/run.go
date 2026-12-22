// Package sandbox runs a NetBird profile without root, in a user, network
// and mount namespace of its own.
//
// Process tree for one profile (all running as the user):
//
//	birdmux run <profile>                 host side: supervises the rest
//	├── pasta <pid>                       user-mode networking for the namespace,
//	│                                     its sockets pinned to the uplink
//	└── birdmux internal ns-init          inside the namespaces (with namespace-only
//	    │                                 capabilities): private /etc, the SOCKS5
//	    │                                 proxy and the control socket
//	    ├── birdmux internal nb-daemon    → exec netbird service run
//	    └── birdmux internal spawn ...    → exec the user's command (no capabilities)
//
// The namespace owns a private /etc (an overlay) so NetBird's file-mode DNS
// can rewrite /etc/resolv.conf for everything in it, without touching the
// host's.
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/layout"
)

// specEnv carries the Spec from "run" to "ns-init" and "nb-daemon".
const specEnv = "BIRDMUX_NS_SPEC"

// Spec is what the processes inside the namespace need to know.
type Spec struct {
	Profile  string   `json:"profile"`
	Self     string   `json:"self"`
	Netbird  string   `json:"netbird"`
	Upstream []string `json:"upstream"`
	// UID and GID are the user's ids on the host. Inside the namespace the
	// user is root (NetBird only marks its control-plane sockets when it
	// runs as root); commands get a nested namespace that maps them back.
	UID int `json:"uid"`
	GID int `json:"gid"`
	// WGPort is the profile's WireGuard port; pasta forwards it from the host.
	WGPort int `json:"wg_port"`
	// Proxy is true when fd 3 is a listening socket (opened on the host)
	// for the SOCKS5 proxy.
	Proxy bool `json:"proxy"`
}

// Options configure Run.
type Options struct {
	Spec
	Pasta string
	// Uplink is the configured uplink interface; empty means follow the
	// main table's default route.
	Uplink string
	// ProxyListen is the SOCKS5 proxy's host address, or empty.
	ProxyListen string
	Log         *log.Logger
}

// nsCaps are the capabilities, inside the user namespace only, that
// ns-init and the NetBird daemon keep: network setup and mounts.
var nsCaps = []uintptr{unix.CAP_NET_ADMIN, unix.CAP_NET_RAW, unix.CAP_NET_BIND_SERVICE, unix.CAP_SYS_ADMIN}

// initCaps adds what overlayfs wants from whoever mounts it (it creates
// its work directories with the mounter's credentials); only ns-init
// needs them, to build the private /etc.
var initCaps = append([]uintptr{unix.CAP_CHOWN, unix.CAP_DAC_OVERRIDE, unix.CAP_DAC_READ_SEARCH, unix.CAP_FOWNER}, nsCaps...)

// Run starts a profile and blocks until it stops (on SIGINT/SIGTERM, or
// when the NetBird daemon exits).
func Run(ctx context.Context, o Options) error {
	l := layout.For(o.Profile)
	for _, d := range []string{l.RunDir, l.SocketDir, l.OverlayDir, l.StateDir, l.NetbirdState} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if Ping(l.Control) == nil {
		return fmt.Errorf("profile %q is already running", o.Profile)
	}
	_ = os.Remove(l.Control)
	defer os.Remove(l.Control)

	uplink, err := inspect.FindUplink(o.Uplink)
	if err != nil {
		return err
	}

	var extra []*os.File
	if o.ProxyListen != "" {
		// Opened here, in the host's network namespace; the proxy inside the
		// namespace accepts on it and dials out from there.
		ln, err := net.Listen("tcp", o.ProxyListen)
		if err != nil {
			return fmt.Errorf("proxy: %w", err)
		}
		f, err := ln.(*net.TCPListener).File()
		ln.Close()
		if err != nil {
			return err
		}
		defer f.Close()
		extra = append(extra, f)
		o.Spec.Proxy = true
	}

	uid, gid := os.Getuid(), os.Getgid()
	o.Spec.UID, o.Spec.GID = uid, gid
	spec, err := json.Marshal(o.Spec)
	if err != nil {
		return err
	}
	init := exec.Command(o.Self, "internal", "ns-init")
	init.Env = append(cleanEnv(os.Environ()), specEnv+"="+string(spec))
	init.Stdout, init.Stderr = os.Stderr, os.Stderr
	init.ExtraFiles = extra
	init.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET | syscall.CLONE_NEWNS,
		// You are root in here, with power over these namespaces only. NetBird
		// needs that: as non-root it skips marking its management and signal
		// connections, and a routed network that covers its own servers then
		// swallows them. Your commands run as you (see server.exec).
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: uid, Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: gid, Size: 1}},
		GidMappingsEnableSetgroups: false,
		AmbientCaps:                initCaps,
		Pdeathsig:                  syscall.SIGTERM,
	}
	if err := init.Start(); err != nil {
		return fmt.Errorf("create namespaces: %w (are unprivileged user namespaces enabled? see \"birdmux doctor\")", err)
	}
	for _, f := range extra {
		f.Close()
	}
	o.Log.Printf("%s: namespaces created (pid %d); uplink %s", o.Profile, init.Process.Pid, uplink.V4)

	done := make(chan error, 1)
	go func() { done <- init.Wait() }()

	sup := &pastaSupervisor{bin: o.Pasta, pid: init.Process.Pid, wgPort: o.WGPort, log: o.Log, profile: o.Profile}
	if err := sup.start(uplink); err != nil {
		_ = init.Process.Kill()
		<-done
		return err
	}
	defer sup.stop()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	tick := time.NewTicker(5 * time.Second)
	stopping := false
	finished := func(err error) error {
		if err != nil && !stopping {
			return fmt.Errorf("namespace stopped: %w", err)
		}
		return nil
	}
	defer tick.Stop()

	for {
		select {
		case err := <-done:
			return finished(err)
		case s := <-sigs:
			o.Log.Printf("%s: stopping (%v)", o.Profile, s)
			stopping = true
			_ = init.Process.Signal(syscall.SIGTERM)
		case <-sup.exited:
			if stopping {
				// pasta ends with the namespace; nothing to restart.
				sup.cmd, sup.exited = nil, nil
				continue
			}
			// pasta also ends when the namespace does; give that a moment
			// to show before treating it as a crash.
			select {
			case err := <-done:
				return finished(err)
			case <-time.After(time.Second):
			}
			o.Log.Printf("%s: pasta exited; restarting it", o.Profile)
			if err := sup.start(sup.uplink); err != nil {
				o.Log.Printf("%s: %v", o.Profile, err)
			}
		case <-tick.C:
			if o.Uplink != "" || stopping {
				continue
			}
			// Follow the uplink (Ethernet <-> Wi-Fi): pasta binds its
			// sockets to one interface, so a new one needs a new pasta.
			u, err := inspect.FindUplink("")
			if err != nil || u == sup.uplink {
				continue
			}
			o.Log.Printf("%s: uplink changed from %s to %s; reconnecting", o.Profile, sup.uplink.V4, u.V4)
			sup.stop()
			if err := sup.start(u); err != nil {
				o.Log.Printf("%s: %v", o.Profile, err)
			}
		}
	}
}

type pastaSupervisor struct {
	bin     string
	pid     int
	wgPort  int
	profile string
	log     *log.Logger
	uplink  inspect.Uplink
	cmd     *exec.Cmd
	exited  chan struct{}
}

func (s *pastaSupervisor) start(u inspect.Uplink) error {
	args := []string{
		"--config-net", "--foreground", "--quiet",
		// Only the WireGuard port is forwarded (same number on both sides,
		// so WireGuard and NAT traversal leave from the host port peers
		// reach). The proxy and SSO relay use sockets birdmux opens itself.
		// Without these, pasta would publish every port bound in the
		// namespace on the host, and the host's loopback inside it.
		"-t", "none", "-u", udpForward(s.wgPort), "-T", "none", "-U", "none",
		// The gateway address is the real gateway, not the host's loopback.
		"--no-map-gw",
		"--outbound-if4", u.V4,
		// birdmux writes the namespace's resolv.conf itself.
		"--dns", "none",
	}
	if u.V6 != "" {
		args = append(args, "--outbound-if6", u.V6)
	} else {
		args = append(args, "--ipv4-only")
	}
	args = append(args, strconv.Itoa(s.pid))
	cmd := exec.Command(s.bin, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start pasta: %w", err)
	}
	s.cmd, s.uplink = cmd, u
	exited := make(chan struct{})
	s.exited = exited
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	return nil
}

// stop ends pasta without reporting it as an unexpected exit.
func (s *pastaSupervisor) stop() {
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.exited:
	case <-time.After(3 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
	s.cmd = nil
	s.exited = nil // a nil channel never fires in Run's select
}

// cleanEnv drops variables that would point NetBird at another daemon or
// config.
func cleanEnv(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := cutEq(kv)
		if len(k) > 3 && k[:3] == "NB_" || k == specEnv || k == "LISTEN_FDS" || k == "LISTEN_PID" || k == "NOTIFY_SOCKET" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func cutEq(kv string) (string, string, bool) {
	for i := 0; i < len(kv); i++ {
		if kv[i] == '=' {
			return kv[:i], kv[i+1:], true
		}
	}
	return kv, "", false
}

func loadSpec() (Spec, error) {
	var s Spec
	raw := os.Getenv(specEnv)
	if raw == "" {
		return s, errors.New("internal command run outside birdmux")
	}
	os.Unsetenv(specEnv)
	return s, json.Unmarshal([]byte(raw), &s)
}

func udpForward(port int) string {
	if port <= 0 {
		return "none"
	}
	return strconv.Itoa(port)
}
