package cli

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/sandbox"
)

func newRunCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "run <profile>",
		Short: "Run a namespace profile in the foreground (what \"up\" starts)",
		Long: `Create the profile's user, network and mount namespace, connect it to the
network with pasta, and run its NetBird daemon, SOCKS5 proxy and control
socket inside. No root needed. Stops on Ctrl-C or SIGTERM.

Traffic leaves through the uplink (the main routing table's default route,
or defaults.uplink), so a VPN exit node on the host does not carry it.

"birdmux up" runs this as a systemd user service; use "run" directly to
watch the logs while trying things out.`,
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
			self, err := os.Executable()
			if err != nil {
				return err
			}
			nb, err := findBinary(cfg.Defaults.NetbirdBinary, "netbird", "install netbird or set defaults.netbird_binary")
			if err != nil {
				return err
			}
			pasta, err := findBinary(pastaBinary(cfg.Defaults.PastaBinary), "pasta", "install pasta (package \"passt\") or set defaults.pasta_binary")
			if err != nil {
				return err
			}
			uplink, err := inspect.FindUplink(cfg.Defaults.Uplink)
			if err != nil {
				return err
			}
			upstream, err := inspect.UpstreamDNS(cfg.Defaults.UpstreamDNS, uplink.V4)
			if err != nil {
				return err
			}
			o := sandbox.Options{
				Spec:   sandbox.Spec{Profile: p.Name, Self: self, Netbird: nb, WGPort: cfg.WireguardPort(p.Name)},
				Pasta:  pasta,
				Uplink: cfg.Defaults.Uplink,
				Log:    log.New(os.Stderr, "", 0),
			}
			for _, a := range upstream {
				o.Upstream = append(o.Upstream, a.String())
			}
			if px := cfg.ProxyFor(p.Name); px != nil {
				o.ProxyListen = px.Listen
			}
			return sandbox.Run(cmd.Context(), o)
		},
	}
}

func newUpCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "up [profile...]",
		Short: "Start namespace profiles as systemd user services (all if none named)",
		Long: `Start each profile's "birdmux run" as the transient systemd user service
birdmux-<profile>.service. It runs until "birdmux down", logout, or reboot.

Logs: journalctl --user -u birdmux-<profile>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			profiles, err := namespaceProfiles(cfg, args)
			if err != nil {
				return err
			}
			self, err := os.Executable()
			if err != nil {
				return err
			}
			for _, p := range profiles {
				l := layout.For(p.Name)
				if sandbox.Ping(l.Control) == nil {
					fmt.Fprintf(cmd.OutOrStdout(), "%s: already running\n", p.Name)
					continue
				}
				unit := unitName(p.Name)
				// A failed earlier run leaves the unit name taken until reset.
				_ = exec.Command("systemctl", "--user", "reset-failed", unit).Run()
				argv := []string{"--user", "--unit=" + unit, "--collect", "--quiet",
					"--description=birdmux: NetBird profile " + p.Name,
					"--property=KillMode=mixed", "--property=TimeoutStopSec=20"}
				for _, k := range []string{"XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "PATH"} {
					if v, ok := os.LookupEnv(k); ok {
						argv = append(argv, "--setenv="+k+"="+v)
					}
				}
				argv = append(argv, self)
				if cfg.Path != "" {
					argv = append(argv, "--config", cfg.Path)
				}
				argv = append(argv, "run", p.Name)
				c := exec.Command("systemd-run", argv...)
				c.Stdout, c.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
				if err := c.Run(); err != nil {
					return fmt.Errorf("%s: systemd-run: %w", p.Name, err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s: started (%s)\n", p.Name, unit)
			}
			return nil
		},
	}
}

func newDownCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "down [profile...]",
		Short: "Stop namespace profiles (all if none named)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			profiles, err := namespaceProfiles(cfg, args)
			if err != nil {
				return err
			}
			for _, p := range profiles {
				unit := unitName(p.Name)
				out, err := exec.Command("systemctl", "--user", "stop", unit).CombinedOutput()
				if err != nil {
					return fmt.Errorf("%s: %s", p.Name, strings.TrimSpace(string(out)))
				}
				if sandbox.Ping(layout.For(p.Name).Control) == nil {
					fmt.Fprintf(cmd.OutOrStdout(), "%s: still running outside systemd (a \"birdmux run\" in a terminal?)\n", p.Name)
					continue
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s: stopped\n", p.Name)
			}
			return nil
		},
	}
}

func unitName(profile string) string { return "birdmux-" + profile + ".service" }

// namespaceProfiles resolves names to namespace profiles; no names means
// all of them.
func namespaceProfiles(cfg *config.Config, names []string) ([]*config.Profile, error) {
	if len(names) == 0 {
		for _, n := range cfg.ProfileNames() {
			if cfg.Profiles[n].Mode == config.ModeNamespace {
				names = append(names, n)
			}
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("%s has no namespace profiles", configName(cfg.Path))
		}
	}
	var out []*config.Profile
	for _, n := range names {
		p, ok := cfg.Profiles[n]
		if !ok {
			return nil, fmt.Errorf("no profile %q in %s", n, configName(cfg.Path))
		}
		if p.Mode != config.ModeNamespace {
			return nil, fmt.Errorf("profile %q is the host daemon; birdmux does not manage netbird.service", n)
		}
		out = append(out, p)
	}
	return out, nil
}

func oneNamespaceProfile(cfg *config.Config, name string) (*config.Profile, error) {
	ps, err := namespaceProfiles(cfg, []string{name})
	if err != nil {
		return nil, err
	}
	return ps[0], nil
}

// findBinary resolves a configured or default program name to a path.
func findBinary(configured, def, hint string) (string, error) {
	name := configured
	if name == "" {
		name = def
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found (%s): %w", name, hint, err)
	}
	return p, nil
}

func newInternalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "internal",
		Short:  "Steps birdmux runs inside a namespace; not for direct use",
		Hidden: true,
	}
	spawn := &cobra.Command{
		Use:  "spawn -- <command...>",
		Args: cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if args[0] == "--" {
				args = args[1:]
			}
			err := sandbox.Spawn(args)
			if errors.Is(err, exec.ErrNotFound) {
				fmt.Fprintf(os.Stderr, "birdmux: %s: command not found\n", args[0])
				return exitCode(127)
			}
			return err
		},
	}
	spawn.Flags().SetInterspersed(false)
	cmd.AddCommand(
		&cobra.Command{Use: "ns-init", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error { return sandbox.NSInit() }},
		&cobra.Command{Use: "nb-daemon", Args: cobra.NoArgs, RunE: func(*cobra.Command, []string) error { return sandbox.NBDaemon() }},
		spawn,
	)
	return cmd
}
