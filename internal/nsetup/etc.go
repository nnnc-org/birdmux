// Package nsetup runs inside a namespace profile's systemd unit, before the
// NetBird daemon starts, in the same process (systemd gives ExecStartPre
// its own mount namespace, so mounts made there would not reach NetBird).
package nsetup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/nnnc-org/birdmux/internal/layout"
)

// PrepareEtc gives the unit a private, writable /etc: an overlay with the
// host's /etc as the read-only lower layer and a tmpfs (set up by the
// unit's TemporaryFileSystem=) as the upper layer. It then replaces
// /etc/resolv.conf with the profile's upstream DNS servers.
//
// NetBird's file-mode DNS writes /etc/resolv.conf and a backup next to
// it; with the overlay those writes stay inside the unit and vanish when
// it stops.
func PrepareEtc(name string) error {
	if err := refuseHostMountNamespace(); err != nil {
		return err
	}
	l := layout.For(name)
	upper := filepath.Join(l.OverlayDir, "upper")
	work := filepath.Join(l.OverlayDir, "work")
	for _, d := range []string{upper, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	opts := fmt.Sprintf("lowerdir=/etc,upperdir=%s,workdir=%s", upper, work)
	if err := unix.Mount("overlay", "/etc", "overlay", 0, opts); err != nil {
		return fmt.Errorf("mount overlay on /etc (%s): %w", opts, err)
	}
	resolv, err := os.ReadFile(l.UpstreamResolv)
	if err != nil {
		return fmt.Errorf("read upstream DNS: %w", err)
	}
	// On NixOS /etc/resolv.conf is a symlink into the Nix store; remove it
	// (in the overlay) and write a real file NetBird can manage.
	if err := os.Remove("/etc/resolv.conf"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile("/etc/resolv.conf", resolv, 0o644)
}

// refuseHostMountNamespace makes sure we never overlay the host's real
// /etc: the command must run in a private mount namespace (the unit's
// PrivateMounts=yes), not in PID 1's.
func refuseHostMountNamespace() error {
	self, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		return fmt.Errorf("check mount namespace: %w", err)
	}
	init, err := os.Readlink("/proc/1/ns/mnt")
	if err != nil {
		return fmt.Errorf("check mount namespace: %w", err)
	}
	if self == init {
		return errors.New("refusing to overlay /etc in the host's mount namespace; this command only runs inside a birdmux unit")
	}
	return nil
}
