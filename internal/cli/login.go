package cli

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/nsetup"
	"github.com/nnnc-org/birdmux/internal/plan"
	"github.com/nnnc-org/birdmux/internal/state"
)

func newLoginCmd(g *globals) *cobra.Command {
	var setupKeyFile string
	var noBrowser, dryRun bool
	cmd := &cobra.Command{
		Use:   "login <profile>",
		Short: "Log a namespace profile's NetBird daemon in and connect it",
		Long: `Run "netbird up" against the profile's own daemon, with its DNS resolver on
the namespace's veth address so apps in the namespace can use it.

Fresh peers register with management_url (SSO in the browser, or
--setup-key-file). Adopted profiles are already registered and just connect.

The NetBird CLI runs with its own config directory per profile, so your
~/.config/netbird (and which profile netbird.service uses) is not touched.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			p, err := oneNamespaceProfile(cfg, args[0])
			if err != nil {
				return err
			}
			st, err := state.Load(layout.StateFile)
			if err != nil {
				return err
			}
			subnet, ok := st.Veth[p.Name]
			if !ok {
				return fmt.Errorf("profile %q has never been started; run: sudo birdmux up %s", p.Name, p.Name)
			}
			nbArgs := []string{"up", "--dns-resolver-address", layout.VethFor(subnet).ResolverAddr().String()}
			if src, _ := config.ParseSource(p.Source); !src.Adopt {
				nbArgs = append(nbArgs, "--management-url", p.ManagementURL)
			}
			if setupKeyFile != "" {
				abs, err := filepath.Abs(setupKeyFile)
				if err != nil {
					return err
				}
				nbArgs = append(nbArgs, "--setup-key-file", abs)
			}
			if noBrowser {
				nbArgs = append(nbArgs, "--no-browser")
			}
			if setupKeyFile == "" && !dryRun {
				return runWithSSORelay(cfg, p, nbArgs, layout.VethFor(subnet).NS, cmd)
			}
			return execNetbird(cfg, p, nbArgs, dryRun, cmd)
		},
	}
	cmd.Flags().StringVar(&setupKeyFile, "setup-key-file", "", "register with a setup key read from this file instead of SSO")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the SSO link instead of opening a browser")
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the netbird command instead of running it")
	return cmd
}

func newNetbirdCmd(g *globals) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "netbird <profile> [--] <netbird args...>",
		Short: "Run any netbird CLI command against a profile's daemon",
		Long: `Run the netbird CLI against a profile's daemon, e.g.

  birdmux netbird client -- status -d
  birdmux netbird client -- networks list

For namespace profiles the CLI gets its own config directory, so it never
reads or changes your ~/.config/netbird. For the host profile this is just
"netbird" with the host socket.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			p, ok := cfg.Profiles[args[0]]
			if !ok {
				return fmt.Errorf("no profile %q in %s", args[0], configName(cfg.Path))
			}
			nbArgs := args[1:]
			if len(nbArgs) > 0 && nbArgs[0] == "--" {
				nbArgs = nbArgs[1:]
			}
			return execNetbird(cfg, p, nbArgs, dryRun, cmd)
		},
	}
	// Everything after the profile name belongs to netbird; birdmux's own
	// flags (like --dry-run) go before it.
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the netbird command instead of running it")
	return cmd
}

func oneNamespaceProfile(cfg *config.Config, name string) (*config.Profile, error) {
	ps, err := namespaceProfiles(cfg, []string{name})
	if err != nil {
		return nil, err
	}
	return ps[0], nil
}

// execNetbird replaces this process with the netbird CLI aimed at a
// profile's daemon, so its prompts, colours and Ctrl-C work normally.
func execNetbird(cfg *config.Config, p *config.Profile, args []string, dryRun bool, cmd *cobra.Command) error {
	path, argv, env, err := netbirdCommand(cfg, p, args, dryRun)
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "NB_DAEMON_ADDR=%s ", plan.QuoteArg(envValue(env, "NB_DAEMON_ADDR")))
		if p.Mode == config.ModeNamespace {
			fmt.Fprintf(cmd.OutOrStdout(), "XDG_CONFIG_HOME=%s ", plan.QuoteArg(envValue(env, "XDG_CONFIG_HOME")))
		}
		fmt.Fprintln(cmd.OutOrStdout(), plan.QuoteArgs(argv))
		return nil
	}
	return syscall.Exec(path, argv, env)
}

// netbirdCommand builds the netbird CLI invocation for a profile.
func netbirdCommand(cfg *config.Config, p *config.Profile, args []string, dryRun bool) (string, []string, []string, error) {
	bin := cfg.Defaults.NetbirdBinary
	if bin == "" {
		bin = "netbird"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return "", nil, nil, fmt.Errorf("find netbird: %w", err)
	}
	sock := p.SocketFor()
	argv := append([]string{path, "--daemon-addr", sock}, args...)
	// The netbird CLI lets NB_* variables override flags, and NixOS's wrapper
	// exports NB_DAEMON_ADDR=unix:///var/run/netbird/sock, so the flag alone
	// would still reach the host daemon.
	env := setEnv(os.Environ(), "NB_DAEMON_ADDR", sock)

	if p.Mode == config.ModeNamespace {
		if sockPath := strings.TrimPrefix(sock, "unix://"); !dryRun && !fileExists(sockPath) {
			return "", nil, nil, fmt.Errorf("profile %q is not running (no %s); run: sudo birdmux up %s", p.Name, sockPath, p.Name)
		}
		dir, err := netbirdCLIConfigDir(p.Name)
		if err != nil {
			return "", nil, nil, err
		}
		if !dryRun {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return "", nil, nil, err
			}
		}
		if !dryRun {
			if env, err = withOpenerShim(env, filepath.Dir(dir)); err != nil {
				return "", nil, nil, err
			}
		}
		env = setEnv(env, "XDG_CONFIG_HOME", dir)
	}
	return path, argv, env, nil
}

// runWithSSORelay runs the netbird CLI as a child while relaying the host's
// localhost SSO callback ports to the namespace's veth address, where the
// daemon's callback server listens. Without this the browser's redirect to
// http://localhost:53000 hits the host, where nothing listens.
func runWithSSORelay(cfg *config.Config, p *config.Profile, args []string, nsAddr netip.Addr, cmd *cobra.Command) error {
	path, argv, env, err := netbirdCommand(cfg, p, args, false)
	if err != nil {
		return err
	}
	var relays []net.Listener
	for _, port := range layout.SSOPorts {
		// Browsers may try localhost as ::1 first; relay both.
		for _, lo := range []string{"127.0.0.1", "::1"} {
			ln, err := net.Listen("tcp", netip.AddrPortFrom(netip.MustParseAddr(lo), port).String())
			if err != nil {
				if lo == "127.0.0.1" {
					fmt.Fprintf(cmd.ErrOrStderr(), "birdmux: cannot relay SSO port %d (%v); if the browser redirect to it fails, retry once it is free\n", port, err)
				}
				continue
			}
			relays = append(relays, ln)
			go relay(ln, netip.AddrPortFrom(nsAddr, port).String())
		}
	}
	defer func() {
		for _, ln := range relays {
			ln.Close()
		}
	}()

	child := exec.Command(path, argv[1:]...)
	child.Env = env
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl-C reaches the child through the terminal's process group; birdmux
	// keeps relaying until the child exits.
	signal.Ignore(os.Interrupt)
	if err := child.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return errSilent
		}
		return err
	}
	return nil
}

func relay(ln net.Listener, to string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			u, err := net.DialTimeout("tcp", to, 5*time.Second)
			if err != nil {
				return
			}
			defer u.Close()
			go func() { io.Copy(u, c); u.(*net.TCPConn).CloseWrite() }()
			io.Copy(c, u)
		}()
	}
}

// netbirdCLIConfigDir isolates the netbird CLI's local state (its
// "active profile" mirror) per birdmux profile.
func netbirdCLIConfigDir(profile string) (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("cannot find your home directory for the netbird CLI's config")
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "birdmux", "netbird-cli", profile), nil
}

func setEnv(env []string, key, val string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return append(out, key+"="+val)
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

func newInternalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "internal",
		Short:  "Commands birdmux's systemd units run; not for direct use",
		Hidden: true,
	}
	run := &cobra.Command{
		Use:   "run-daemon <profile> -- <netbird> <args...>",
		Short: "Give the unit a private /etc with the profile's upstream DNS, then exec NetBird",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			argv := args[1:]
			if argv[0] == "--" {
				argv = argv[1:]
			}
			if len(argv) == 0 {
				return errors.New("no daemon command given")
			}
			if err := nsetup.PrepareEtc(args[0]); err != nil {
				return err
			}
			// Same process, same mount namespace: NetBird sees the overlay.
			return syscall.Exec(argv[0], argv, os.Environ())
		},
	}
	run.Flags().SetInterspersed(false)
	cmd.AddCommand(run, newEnterCmd(), newSocksCmd())
	return cmd
}

// userXDGConfigVar carries the user's own XDG_CONFIG_HOME past the netbird
// CLI (which runs with birdmux's per-profile one) to the xdg-open shim.
// Its absence means XDG_CONFIG_HOME was unset.
const userXDGConfigVar = "BIRDMUX_USER_XDG_CONFIG_HOME"

// withOpenerShim puts an xdg-open shim first on PATH for the netbird CLI.
// Without it, the browser the CLI opens for SSO inherits birdmux's
// XDG_CONFIG_HOME: xdg-open then ignores the user's default browser, starts
// a fresh browser instance with an empty profile there, and blocks until
// it exits. NetBird only starts listening for the SSO redirect after
// xdg-open returns, so the redirect fails. The shim restores the user's
// config and returns at once.
func withOpenerShim(env []string, base string) ([]string, error) {
	real, err := exec.LookPath("xdg-open")
	if err != nil {
		return env, nil // nothing to wrap; netbird will print the URL
	}
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return nil, err
	}
	script := `#!/bin/sh
# Written by birdmux for the netbird CLI it runs; see withOpenerShim.
if [ -n "${` + userXDGConfigVar + `+x}" ]; then
	export XDG_CONFIG_HOME="$` + userXDGConfigVar + `"
else
	unset XDG_CONFIG_HOME
fi
unset ` + userXDGConfigVar + `
` + plan.QuoteArg(real) + ` "$@" >/dev/null 2>&1 &
`
	if err := os.WriteFile(filepath.Join(bin, "xdg-open"), []byte(script), 0o700); err != nil {
		return nil, err
	}
	if v, ok := lookupEnv(env, "XDG_CONFIG_HOME"); ok {
		env = setEnv(env, userXDGConfigVar, v)
	}
	return setEnv(env, "PATH", bin+string(os.PathListSeparator)+envValue(env, "PATH")), nil
}

func lookupEnv(env []string, key string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}
