package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/sandbox"
)

func newStatusCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "status [profile]",
		Short: "Show the state of every profile's NetBird daemon",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			var daemons []*inspect.Daemon
			if len(args) == 1 {
				p, ok := cfg.Profiles[args[0]]
				if !ok {
					return fmt.Errorf("no profile %q in %s", args[0], configName(cfg.Path))
				}
				daemons = []*inspect.Daemon{inspect.QueryDaemon(cmd.Context(), p)}
			} else {
				daemons = inspect.QueryAll(cmd.Context(), cfg)
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), daemons)
			}
			for i, d := range daemons {
				if i > 0 {
					fmt.Fprintln(cmd.OutOrStdout())
				}
				printDaemon(cmd.OutOrStdout(), d, g.verbose)
				if p := cfg.Profiles[d.Profile]; p != nil && p.Mode == config.ModeNamespace && d.Running && d.Status != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "  %-16s %s\n", "wireguard", wgPortState(cfg.WireguardPort(d.Profile), d.Status.WGPort))
				}
				if px := cfg.ProxyFor(d.Profile); px != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "  %-16s %s\n", "proxy", proxyState(d.Profile, px))
				}
			}
			return nil
		},
	}
}

func configName(path string) string {
	if path == "" {
		return "the built-in config"
	}
	return path
}

func printDaemon(w io.Writer, d *inspect.Daemon, verbose bool) {
	head := fmt.Sprintf("%s (%s)", d.Profile, d.Mode)
	switch {
	case d.Error != "":
		fmt.Fprintf(w, "%s  ✗ error\n  %s\n", head, d.Error)
		return
	case !d.Running:
		fmt.Fprintf(w, "%s  ○ not running\n", head)
		return
	}
	s := d.Status
	mark := "●"
	if s.State != "Connected" {
		mark = "◐"
	}
	fmt.Fprintf(w, "%s  %s %s\n", head, mark, s.State)

	line := func(k, v string) { fmt.Fprintf(w, "  %-16s %s\n", k, v) }
	if d.Active != nil {
		v := d.Active.Name
		if d.Active.User != "" {
			v += " (user " + d.Active.User + ")"
		}
		line("netbird profile", v)
	}
	if s.IP != "" {
		v := s.IP
		if s.FQDN != "" {
			v += "  " + s.FQDN
		}
		line("ip", v)
	}
	mgmt := "disconnected"
	if s.ManagementConnected {
		mgmt = "connected"
	} else if s.ManagementError != "" {
		mgmt += ": " + s.ManagementError
	}
	line("management", s.ManagementURL+"  "+mgmt)
	line("peers", fmt.Sprintf("%d/%d connected (%d p2p, %d relayed)", s.Peers.Connected, s.Peers.Total, s.Peers.P2P, s.Peers.Relayed))

	var sel, other []string
	for _, n := range d.Networks {
		desc := n.Range
		if len(n.Domains) > 0 {
			desc = strings.Join(n.Domains, ",")
		}
		if verbose {
			desc = n.ID + "=" + desc
		}
		if n.Selected {
			sel = append(sel, desc)
		} else {
			other = append(other, desc)
		}
	}
	if len(sel)+len(other) > 0 {
		v := fmt.Sprintf("%d selected", len(sel))
		if len(sel) > 0 {
			v += ": " + strings.Join(sel, ", ")
		}
		if len(other) > 0 {
			v += fmt.Sprintf(" (%d not selected", len(other))
			if verbose {
				v += ": " + strings.Join(other, ", ")
			}
			v += ")"
		}
		line("networks", v)
	}
	if s.SessionExpiresAt != nil {
		left := time.Until(*s.SessionExpiresAt).Round(time.Minute)
		v := s.SessionExpiresAt.Local().Format("2006-01-02 15:04")
		if left > 0 {
			v += fmt.Sprintf(" (in %s)", humanDuration(left))
		} else {
			v += " (expired)"
		}
		line("session expires", v)
	}
	iface := "userspace"
	if s.KernelInterface {
		iface = "kernel"
	}
	line("daemon", fmt.Sprintf("%s, %s wireguard, via %s", s.DaemonVersion, iface, d.Socket))
}

func humanDuration(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

// wgPortState describes the forwarded WireGuard port for status output.
func wgPortState(want, running int) string {
	s := fmt.Sprintf("udp/%d, forwarded from the host for direct connections", want)
	if running != 0 && running != want {
		s += fmt.Sprintf(" (daemon still on %d; restart the profile)", running)
	}
	return s
}

// proxyState describes a profile's SOCKS5 proxy for status output. The
// proxy lives and dies with the namespace.
func proxyState(profile string, px *config.Proxy) string {
	url := "socks5h://" + px.Listen
	if sandbox.Ping(layout.For(profile).Control) != nil {
		return url + "  (profile not running)"
	}
	return url + "  listening"
}
