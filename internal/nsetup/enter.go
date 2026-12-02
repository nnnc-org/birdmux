package nsetup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nnnc-org/birdmux/internal/layout"
)

// Paths an app must not reach, because they resolve names in the host's
// network namespace: nscd answers getaddrinfo for glibc on NixOS, and
// systemd-resolved's varlink socket backs nss-resolve. Each is covered
// with an empty tmpfs.
const (
	nscdDir     = "/run/nscd"
	resolvedDir = "/run/systemd/resolve"
)

// Spec says who runs what in a profile's namespace.
type Spec struct {
	Profile string
	UID     int
	GID     int
	Groups  []int
	Env     []string
	Dir     string
	Argv    []string
}

// Enter runs Spec.Argv inside the profile's network namespace with the
// namespace's DNS, as Spec.UID. It must run as root. On success it does
// not return: the process becomes the command.
//
// The process gets a private mount namespace (mounts never propagate to
// the host) in which name resolution can only go to the profile's NetBird
// resolver, then joins the network namespace, drops privileges and execs.
func Enter(s Spec) error {
	if len(s.Argv) == 0 {
		return errors.New("no command given")
	}
	l := layout.For(s.Profile)
	resolv, err := os.ReadFile(l.AppResolv)
	if err != nil {
		return fmt.Errorf("profile %q is not running (read %s: %v)", s.Profile, l.AppResolv, err)
	}
	nsFD, err := unix.Open(l.NetnsPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("profile %q is not running (open %s: %v)", s.Profile, l.NetnsPath, err)
	}
	defer unix.Close(nsFD)

	// Namespaces belong to threads; keep this goroutine on its thread so
	// the exec below happens from the thread that entered them.
	runtime.LockOSThread()

	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("new mount namespace: %w", err)
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}
	if err := isolateDNS(resolv, l.AppResolv); err != nil {
		return err
	}
	if err := unix.Setns(nsFD, unix.CLONE_NEWNET); err != nil {
		return fmt.Errorf("enter network namespace %s: %w", l.Netns, err)
	}

	// Drop to the user. The syscall package applies these to every thread.
	if err := syscall.Setgroups(s.Groups); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := syscall.Setresgid(s.GID, s.GID, s.GID); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	if err := syscall.Setresuid(s.UID, s.UID, s.UID); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}

	env := append(withoutKey(s.Env, "BIRDMUX_PROFILE"), "BIRDMUX_PROFILE="+s.Profile)
	if err := os.Chdir(s.Dir); err != nil {
		home := lookup(env, "HOME")
		if home == "" || os.Chdir(home) != nil {
			_ = os.Chdir("/")
		}
	}
	path, err := lookPath(s.Argv[0], lookup(env, "PATH"))
	if err != nil {
		return err
	}
	return syscall.Exec(path, s.Argv, env)
}

// isolateDNS makes every resolver path in this mount namespace lead to the
// profile's resolv.conf.
func isolateDNS(resolv []byte, resolvPath string) error {
	if isDir(nscdDir) {
		if err := unix.Mount("tmpfs", nscdDir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0755,size=64k"); err != nil {
			return fmt.Errorf("hide nscd: %w", err)
		}
	}
	if isDir(resolvedDir) {
		if err := unix.Mount("tmpfs", resolvedDir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0755,size=64k"); err != nil {
			return fmt.Errorf("hide systemd-resolved: %w", err)
		}
		// /etc/resolv.conf usually points at one of these; with them
		// rewritten the usual symlink chain lands on the profile's DNS.
		for _, f := range []string{"stub-resolv.conf", "resolv.conf"} {
			if err := os.WriteFile(filepath.Join(resolvedDir, f), resolv, 0o644); err != nil {
				return fmt.Errorf("write %s: %w", f, err)
			}
		}
	}
	target, err := filepath.EvalSymlinks("/etc/resolv.conf")
	if err != nil {
		return fmt.Errorf("find /etc/resolv.conf: %w", err)
	}
	if strings.HasPrefix(target, resolvedDir+"/") {
		return nil
	}
	if err := unix.Mount(resolvPath, target, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s over %s: %w", resolvPath, target, err)
	}
	return nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func lookup(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], key+"="); ok {
			return v
		}
	}
	return ""
}

func withoutKey(env []string, key string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// lookPath resolves a command with the user's PATH (not root's), after
// privileges are dropped, so permission checks are the user's.
func lookPath(name, path string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	if path == "" {
		path = "/run/current-system/sw/bin:/usr/local/bin:/usr/bin:/bin"
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 && unix.Access(p, unix.X_OK) == nil {
			return p, nil
		}
	}
	return "", &exec.Error{Name: name, Err: fs.ErrNotExist}
}
