package cli

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/sandbox"
)

func newLoginCmd(g *globals) *cobra.Command {
	var setupKeyFile, mgmtURL string
	var noBrowser, dryRun, deviceCode, qr bool
	cmd := &cobra.Command{
		Use:   "login <profile>",
		Short: "Log a namespace profile's NetBird daemon in and connect it",
		Long: `Run "netbird up" against the profile's own daemon. The first time, the
peer registers with the profile's management_url (or --management-url;
NetBird's hosted service if neither is set): SSO in your normal browser, or
--setup-key-file. After that it just connects.

Over SSH (or with --device-code) it uses the device-code flow instead: it
prints a link and a code to enter in a browser on any machine. Otherwise
the browser's redirect to http://localhost is relayed into the namespace,
which only works when the browser runs on this machine.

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
			if mgmtURL == "" {
				mgmtURL = p.ManagementURL
			}
			nbArgs := []string{"up", "--wireguard-port", strconv.Itoa(cfg.WireguardPort(p.Name))}
			// Only when given: NetBird remembers the server from the first
			// login, and its own default is api.netbird.io.
			if mgmtURL != "" {
				if !config.ValidURL(mgmtURL) {
					return fmt.Errorf("--management-url %q must start with https:// or http://", mgmtURL)
				}
				nbArgs = append(nbArgs, "--management-url", mgmtURL)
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
			if qr {
				nbArgs = append(nbArgs, "--qr")
			}
			if !cmd.Flags().Changed("device-code") && os.Getenv("SSH_CONNECTION") != "" && setupKeyFile == "" {
				deviceCode = true
				fmt.Fprintln(cmd.ErrOrStderr(), "birdmux: logged in over SSH, so using the device-code flow (--device-code=false to override)")
			}
			if deviceCode {
				forceDeviceCodeFlow()
			}
			if dryRun {
				return execNetbird(cfg, p, nbArgs, dryRun, cmd)
			}
			// The browser redirect only needs relaying for SSO in a local browser.
			return runLogin(cfg, p, nbArgs, setupKeyFile == "" && !deviceCode, cmd)
		},
	}
	cmd.Flags().StringVar(&mgmtURL, "management-url", "", "management server to register with (default: the profile's management_url, else NetBird's api.netbird.io)")
	cmd.Flags().StringVar(&setupKeyFile, "setup-key-file", "", "register with a setup key read from this file instead of SSO")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the SSO link instead of opening a browser")
	cmd.Flags().BoolVar(&deviceCode, "device-code", false, "log in with a link and code usable from any machine (default when over SSH)")
	cmd.Flags().BoolVar(&qr, "qr", false, "also show the login link as a QR code")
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

// execNetbird replaces this process with the netbird CLI aimed at a
// profile's daemon, so its prompts, colours and Ctrl-C work normally.
func execNetbird(cfg *config.Config, p *config.Profile, args []string, dryRun bool, cmd *cobra.Command) error {
	path, argv, env, err := netbirdCommand(cfg, p, args, dryRun)
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "NB_DAEMON_ADDR=%s ", quoteArg(envValue(env, "NB_DAEMON_ADDR")))
		if p.Mode == config.ModeNamespace {
			fmt.Fprintf(cmd.OutOrStdout(), "XDG_CONFIG_HOME=%s ", quoteArg(envValue(env, "XDG_CONFIG_HOME")))
		}
		fmt.Fprintln(cmd.OutOrStdout(), quoteArgs(argv))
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
		// NixOS's wrapper sets NB_CONFIG for the host daemon; the CLI warns
		// about it and it means nothing for this profile.
		env = sandbox.WithoutEnv(env, "NB_CONFIG")
		// The wrapper also defaults NB_WIREGUARD_PORT to the host's 51820, and
		// NB_* variables beat flags: any "netbird up" would move the profile
		// off its forwarded port.
		env = setEnv(env, "NB_WIREGUARD_PORT", strconv.Itoa(cfg.WireguardPort(p.Name)))
		l := layout.For(p.Name)
		if !dryRun && sandbox.Ping(l.Control) != nil {
			return "", nil, nil, fmt.Errorf("profile %q is not running; start it with: birdmux up %s", p.Name, p.Name)
		}
		dir := l.CLIConfig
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

// runLogin runs the netbird CLI as a child; with relay, the namespace
// meanwhile relays the host's localhost SSO callback ports to the daemon inside it.
// Without this the browser's redirect to http://localhost:53000 hits the
// host, where nothing listens. The listening sockets are opened here, on
// the host, and handed to the namespace over its control socket.
func runLogin(cfg *config.Config, p *config.Profile, args []string, relay bool, cmd *cobra.Command) error {
	path, argv, env, err := netbirdCommand(cfg, p, args, false)
	if err != nil {
		return err
	}
	var files []*os.File
	for _, port := range layout.SSOPorts {
		if !relay {
			break
		}
		// Browsers may try localhost as ::1 first; relay both.
		for _, lo := range []string{"127.0.0.1", "::1"} {
			ln, err := net.Listen("tcp", net.JoinHostPort(lo, strconv.Itoa(int(port))))
			if err != nil {
				if lo == "127.0.0.1" {
					fmt.Fprintf(cmd.ErrOrStderr(), "birdmux: cannot relay SSO port %d (%v); if the browser redirect to it fails, retry once it is free\n", port, err)
				}
				continue
			}
			f, err := ln.(*net.TCPListener).File()
			ln.Close()
			if err != nil {
				return err
			}
			defer f.Close()
			files = append(files, f)
		}
	}
	if len(files) > 0 {
		stop, err := sandbox.Relay(layout.For(p.Name).Control, files)
		if err != nil {
			return fmt.Errorf("SSO relay: %w", err)
		}
		defer stop()
	}

	child := exec.Command(path, argv[1:]...)
	child.Env = env
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl-C reaches the child through the terminal's process group; birdmux
	// catches it (to keep relaying until the child exits) rather than
	// ignoring it, because an ignored signal stays ignored in the child.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := child.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return exitCode(128 + int(ws.Signal()))
			}
			return exitCode(ee.ExitCode())
		}
		return err
	}
	return nil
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
` + quoteArg(real) + ` "$@" >/dev/null 2>&1 &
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

// forceDeviceCodeFlow makes the netbird CLI (which inherits this
// environment) choose NetBird's device-code login. NetBird decides from
// the environment alone: any sign of a graphical session (these variables,
// or an x11/wayland XDG_SESSION_TYPE) selects the browser-redirect flow.
func forceDeviceCodeFlow() {
	for _, k := range []string{"DISPLAY", "WAYLAND_DISPLAY", "BROWSER", "DESKTOP_SESSION", "XDG_CURRENT_DESKTOP"} {
		os.Unsetenv(k)
	}
	os.Setenv("XDG_SESSION_TYPE", "tty")
}
