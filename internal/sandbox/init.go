package sandbox

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/socks"
)

// NSInit is "birdmux internal ns-init": the first process inside the
// namespaces. It waits for pasta to configure the network, builds the
// private /etc, starts the NetBird daemon, the SOCKS5 proxy and the control
// socket, and stops everything on SIGTERM or when NetBird exits.
func NSInit() error {
	spec, err := loadSpec()
	if err != nil {
		return err
	}
	logger := log.New(os.Stderr, spec.Profile+": ", 0)
	l := layout.For(spec.Profile)

	if err := refuseHostNamespaces(); err != nil {
		return err
	}
	// Nothing mounted here may leak back to the host.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}
	if lo, err := netlink.LinkByName("lo"); err == nil {
		_ = netlink.LinkSetUp(lo)
	}
	if err := waitForNetwork(15 * time.Second); err != nil {
		return err
	}
	if err := privateEtc(l, spec.Upstream); err != nil {
		return err
	}
	if err := ownSSHConfig(l.OverlayDir); err != nil {
		logger.Printf("ssh config: %v (ssh may refuse the system config)", err)
	}
	// The host's resolver and name-service cache answer from the host's
	// network; apps in here must use resolv.conf (NetBird's DNS) instead.
	for _, d := range []string{"/run/systemd/resolve", "/run/nscd"} {
		if err := hide(d); err != nil {
			return err
		}
	}

	nb := exec.Command(spec.Self, "internal", "nb-daemon")
	nb.Env = append(os.Environ(), specEnv+"="+mustJSON(spec))
	if spec.WGPort > 0 {
		// NixOS's netbird wrapper defaults this to 51820 when unset.
		nb.Env = append(nb.Env, "NB_WIREGUARD_PORT="+strconv.Itoa(spec.WGPort))
	}
	nb.Stdout, nb.Stderr = os.Stderr, os.Stderr
	nb.SysProcAttr = &syscall.SysProcAttr{
		// Its own mount namespace, so the extra mounts below it (state dir,
		// no D-Bus) apply to NetBird only.
		Unshareflags: syscall.CLONE_NEWNS,
		AmbientCaps:  nsCaps,
		Pdeathsig:    syscall.SIGTERM,
	}
	if err := nb.Start(); err != nil {
		return fmt.Errorf("start netbird: %w", err)
	}
	nbDone := make(chan error, 1)
	go func() { nbDone <- nb.Wait() }()

	ctl, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: l.Control, Net: "unixpacket"})
	if err != nil {
		_ = nb.Process.Kill()
		return fmt.Errorf("control socket: %w", err)
	}
	_ = os.Chmod(l.Control, 0o600)
	srv := &server{profile: spec.Profile, self: spec.Self, uid: spec.UID, gid: spec.GID, log: logger}
	go srv.serve(ctl)
	defer ctl.Close()

	if spec.Proxy {
		ln, err := net.FileListener(os.NewFile(3, "proxy"))
		if err != nil {
			return fmt.Errorf("proxy listener: %w", err)
		}
		defer ln.Close()
		// The default resolver reads this namespace's /etc/resolv.conf,
		// which NetBird manages: names resolve through the profile's DNS.
		d := &net.Dialer{Timeout: 20 * time.Second, Resolver: &net.Resolver{PreferGo: true}}
		go func() {
			p := &socks.Server{Dial: d.DialContext, Log: logger}
			if err := p.Serve(ln); err != nil {
				logger.Printf("proxy: %v", err)
			}
		}()
		logger.Printf("SOCKS5 proxy on %s", ln.Addr())
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	select {
	case err := <-nbDone:
		srv.killAll()
		if err != nil {
			return fmt.Errorf("netbird daemon exited: %w", err)
		}
		return errors.New("netbird daemon exited")
	case <-sigs:
	}
	srv.killAll()
	_ = nb.Process.Signal(syscall.SIGTERM)
	select {
	case <-nbDone:
	case <-time.After(15 * time.Second):
		_ = nb.Process.Kill()
		<-nbDone
	}
	return nil
}

// NBDaemon is "birdmux internal nb-daemon": it finishes NetBird's private
// view of the filesystem and execs the daemon.
func NBDaemon() error {
	spec, err := loadSpec()
	if err != nil {
		return err
	}
	l := layout.For(spec.Profile)
	if err := refuseHostNamespaces(); err != nil {
		return err
	}
	// Without the system bus NetBird cannot reach the host's
	// systemd-resolved or NetworkManager (which would apply DNS to the host,
	// for an interface it cannot see) and manages /etc/resolv.conf instead.
	if err := hide("/run/dbus"); err != nil {
		return err
	}
	// Bind mounts rather than flags: NixOS's netbird wrapper exports
	// NB_DAEMON_ADDR and NB_CONFIG, which override the flags.
	if err := bindOver(l.NetbirdState, "/var/lib/netbird"); err != nil {
		return err
	}
	if err := bindOver(l.SocketDir, "/var/run/netbird"); err != nil {
		return err
	}
	if spec.WGPort > 0 {
		if err := setWireguardPort("/var/lib/netbird/config.json", spec.WGPort); err != nil {
			return fmt.Errorf("set WireGuard port: %w", err)
		}
	}
	argv := []string{spec.Netbird, "service", "run",
		"--log-file", "console",
		"--disable-profiles",
	}
	return syscall.Exec(spec.Netbird, argv, os.Environ())
}

// Spawn is "birdmux internal spawn -- argv...": the last step before a
// user's command. It drops the namespace capabilities inherited from
// ns-init, then execs the command found on the caller's PATH.
func Spawn(argv []string) error {
	if len(argv) == 0 {
		return errors.New("no command")
	}
	// Capabilities are per thread; clear them on the thread that execs.
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return fmt.Errorf("drop capabilities: %w", err)
	}
	// Empty the inheritable set too, so no file capability can bring any
	// of them back.
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return fmt.Errorf("read capabilities: %w", err)
	}
	for i := range data {
		data[i].Inheritable = 0
	}
	if err := unix.Capset(&hdr, &data[0]); err != nil {
		return fmt.Errorf("drop capabilities: %w", err)
	}
	path := argv[0]
	if !strings.Contains(path, "/") {
		p, err := exec.LookPath(path)
		if err != nil {
			return err
		}
		path = p
	}
	return syscall.Exec(path, argv, os.Environ())
}

// refuseHostNamespaces makes sure the mounts below never happen on the host
// (if someone ran an internal command by hand, say as root): it requires a
// user namespace other than the initial one, whose uid_map maps all ids.
func refuseHostNamespaces() error {
	b, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return fmt.Errorf("check user namespace: %w", err)
	}
	if f := strings.Fields(string(b)); len(f) == 3 && f[0] == "0" && f[1] == "0" && f[2] == "4294967295" {
		return errors.New("refusing to run outside a birdmux namespace")
	}
	return nil
}

// waitForNetwork waits until pasta has configured an interface with an
// IPv4 address and a default route.
func waitForNetwork(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
		if err == nil {
			for _, r := range routes {
				if r.Dst == nil || isZero(r.Dst) {
					return nil
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errors.New("pasta did not configure the namespace's network in time")
}

func isZero(n *net.IPNet) bool {
	ones, _ := n.Mask.Size()
	return ones == 0
}

// privateEtc overlays /etc with a writable tmpfs layer, then replaces
// resolv.conf with the upstream servers. NetBird's file-mode DNS rewrites
// it (pointing at its own resolver) and everything in the namespace
// follows; the host's /etc is untouched.
func privateEtc(l layout.L, upstream []string) error {
	if err := unix.Mount("tmpfs", l.OverlayDir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0700"); err != nil {
		return fmt.Errorf("tmpfs for /etc overlay: %w", err)
	}
	upper, work := filepath.Join(l.OverlayDir, "upper"), filepath.Join(l.OverlayDir, "work")
	for _, d := range []string{upper, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return err
		}
	}
	opts := fmt.Sprintf("lowerdir=/etc,upperdir=%s,workdir=%s", upper, work)
	if err := unix.Mount("overlay", "/etc", "overlay", 0, opts); err != nil {
		// Overlays in a user namespace keep their metadata in user.* xattrs.
		if err2 := unix.Mount("overlay", "/etc", "overlay", 0, opts+",userxattr"); err2 != nil {
			return fmt.Errorf("overlay on /etc: %w", err)
		}
	}
	if err := os.Remove("/etc/resolv.conf"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var b strings.Builder
	b.WriteString("# birdmux: upstream servers for this namespace; NetBird replaces this when it connects\n")
	for _, s := range upstream {
		b.WriteString("nameserver " + s + "\n")
	}
	return os.WriteFile("/etc/resolv.conf", []byte(b.String()), 0o644)
}

// hide mounts an empty tmpfs over dir, if it exists.
func hide(dir string) error {
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0755,size=64k"); err != nil {
		return fmt.Errorf("hide %s: %w", dir, err)
	}
	return nil
}

// bindOver mounts src on target, creating target's parent view if needed.
func bindOver(src, target string) error {
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		// No NetBird installed system-wide: give /var/lib a scratch layer in
		// this private mount namespace so the mount point exists.
		parent := filepath.Dir(target)
		if err := unix.Mount("tmpfs", parent, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755"); err != nil {
			return fmt.Errorf("tmpfs on %s: %w", parent, err)
		}
		if err := os.Mkdir(target, 0o700); err != nil {
			return err
		}
	}
	if err := unix.Mount(src, target, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s on %s: %w", src, target, err)
	}
	return nil
}
