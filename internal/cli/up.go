package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/netbird"
	"github.com/nnnc-org/birdmux/internal/plan"
	"github.com/nnnc-org/birdmux/internal/state"
)

func newUpCmd(g *globals) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "up [profile...]",
		Short: "Start namespace profiles (all of them if none are named)",
		Long: `Create each profile's network namespace, veth link and NAT, then start its
NetBird daemon as the systemd unit birdmux-<profile>.service.

Safe to re-run: every step checks whether it is already done.
Use --dry-run to print every command and file without changing anything.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			profiles, err := namespaceProfiles(cfg, args)
			if err != nil {
				return err
			}
			if !dryRun {
				unlock, err := lockRoot()
				if err != nil {
					return err
				}
				defer unlock()
			}

			st, err := state.Load(layout.StateFile)
			if err != nil {
				return err
			}
			env, err := baseEnv(cfg)
			if err != nil {
				return err
			}

			steps := plan.HostUp(cfg)
			for _, p := range profiles {
				subnet, err := st.Allocate(cfg.VethPool(), p.Name)
				if err != nil {
					return err
				}
				penv := env
				if penv.AdoptFrom, err = adoptSource(cmd.Context(), cfg, p); err != nil {
					return err
				}
				steps = append(steps, plan.NamespaceUp(cfg, p, layout.VethFor(subnet), penv)...)
			}
			if !dryRun {
				if err := st.Save(layout.StateFile); err != nil {
					return fmt.Errorf("save allocations: %w", err)
				}
			}

			r := &plan.Runner{DryRun: dryRun, Out: cmd.OutOrStdout(), Verbose: g.verbose}
			if err := r.Run(cmd.Context(), steps); err != nil {
				return err
			}
			if !dryRun {
				reportUp(cmd, profiles)
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the steps instead of running them")
	return cmd
}

func newDownCmd(g *globals) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "down [profile...]",
		Short: "Stop namespace profiles (all running ones if none are named)",
		Long: `Stop each profile's NetBird daemon and remove its network namespace, veth
link and runtime files. The NetBird identity in /var/lib/birdmux/<profile>
is kept, so the next "up" reconnects as the same peer.

When the last profile goes down, the shared host setup (nftables table,
ip rule, Docker exceptions) is removed too. IP forwarding is left as is.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			running, err := runningNamespaces()
			if err != nil {
				return err
			}
			names := args
			if len(names) == 0 {
				names = running
			}
			if len(names) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no birdmux namespaces are running")
				return nil
			}
			down := map[string]bool{}
			for _, n := range names {
				if _, ok := cfg.Profiles[n]; !ok && !contains(running, n) {
					return fmt.Errorf("no profile %q in %s and no namespace %s%s is running", n, configName(cfg.Path), layout.NetnsPrefix, n)
				}
				if p, ok := cfg.Profiles[n]; ok && p.Mode == config.ModeHost {
					return fmt.Errorf("profile %q is the host daemon; birdmux does not stop netbird.service", n)
				}
				down[n] = true
			}
			if !dryRun {
				unlock, err := lockRoot()
				if err != nil {
					return err
				}
				defer unlock()
			}

			var steps []plan.Step
			for _, n := range names {
				steps = append(steps, plan.NamespaceDown(n)...)
			}
			othersUp := false
			for _, n := range running {
				if !down[n] {
					othersUp = true
				}
			}
			if !othersUp {
				steps = append(steps, plan.HostDown(cfg)...)
			}
			r := &plan.Runner{DryRun: dryRun, Out: cmd.OutOrStdout(), Verbose: g.verbose}
			return r.Run(cmd.Context(), steps)
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the steps instead of running them")
	return cmd
}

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
			return nil, fmt.Errorf("%s has no namespace profiles; see `birdmux config example`", configName(cfg.Path))
		}
	}
	var out []*config.Profile
	for _, n := range names {
		p, ok := cfg.Profiles[n]
		switch {
		case !ok:
			return nil, fmt.Errorf("no profile %q in %s", n, configName(cfg.Path))
		case p.Mode != config.ModeNamespace:
			return nil, fmt.Errorf("profile %q is the host daemon; birdmux does not manage netbird.service", n)
		}
		out = append(out, p)
	}
	return out, nil
}

// baseEnv finds the binaries and upstream DNS shared by every profile.
func baseEnv(cfg *config.Config) (plan.Env, error) {
	var env plan.Env
	self, err := os.Executable()
	if err != nil {
		return env, fmt.Errorf("find birdmux binary: %w", err)
	}
	env.Self = self
	bin := cfg.Defaults.NetbirdBinary
	if bin == "" {
		bin = "netbird"
	}
	// Keep the path as found (e.g. /run/current-system/sw/bin/netbird) so
	// the unit follows NixOS upgrades instead of pinning a store path.
	if env.Netbird, err = exec.LookPath(bin); err != nil {
		return env, fmt.Errorf("find netbird: %w", err)
	}
	if env.Netbird, err = filepath.Abs(env.Netbird); err != nil {
		return env, err
	}
	env.Upstream, err = inspect.UpstreamDNS(cfg.Defaults.UpstreamDNS)
	return env, err
}

// adoptSource returns the NetBird profile file to copy for an adopted
// profile, or "" for a fresh peer. It refuses if the host daemon is
// running that profile right now: one peer identity must not run twice.
func adoptSource(ctx context.Context, cfg *config.Config, p *config.Profile) (string, error) {
	src, _ := config.ParseSource(p.Source) // validated at load
	if !src.Adopt {
		return "", nil
	}
	host := cfg.HostProfile()
	if host == nil {
		return "", fmt.Errorf("profile %q adopts %s, but there is no host profile to look it up in", p.Name, src)
	}
	c, err := netbird.Dial(host.SocketFor())
	if err != nil {
		return "", fmt.Errorf("profile %q adopts %s: %w", p.Name, src, err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, inspect.Timeout)
	defer cancel()

	if src.User == "" { // NetBird's shared default profile
		if a, err := c.ActiveProfile(ctx); err == nil && a.Name == "default" {
			return "", fmt.Errorf("profile %q adopts NetBird's default profile, which netbird.service is running; switch it to another profile first", p.Name)
		}
		for _, path := range []string{"/var/lib/netbird/default.json", "/var/lib/netbird/config.json"} {
			if fileExists(path) {
				return path, nil
			}
		}
		return "/var/lib/netbird/default.json", nil
	}

	profiles, err := c.ListProfiles(ctx, src.User)
	if err != nil {
		return "", err
	}
	for _, np := range profiles {
		if np.Name != src.Profile {
			continue
		}
		if np.Active {
			return "", fmt.Errorf("profile %q adopts %s, which netbird.service is running right now; the same peer cannot run twice.\nSwitch netbird.service to another profile first (netbird profile select <other> && netbird up)", p.Name, src)
		}
		if np.ID == "" {
			return "", fmt.Errorf("netbird did not report a file ID for profile %s", src)
		}
		return filepath.Join("/var/lib/netbird", src.User, np.ID+".json"), nil
	}
	return "", fmt.Errorf("profile %q adopts %s, but user %s has no NetBird profile named %q", p.Name, src, src.User, src.Profile)
}

// runningNamespaces lists profiles whose namespace exists.
func runningNamespaces() ([]string, error) {
	entries, err := os.ReadDir(layout.NetnsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if n, ok := strings.CutPrefix(e.Name(), layout.NetnsPrefix); ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// lockRoot checks for root and takes birdmux's lock so two runs cannot
// interleave their steps.
func lockRoot() (func(), error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("this changes network configuration and needs root; run it with sudo, or add --dry-run to see what it would do")
	}
	if err := os.MkdirAll(layout.RunRoot, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(layout.LockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another birdmux is changing the system (lock %s held)", layout.LockFile)
	}
	return func() { f.Close() }, nil
}

func reportUp(cmd *cobra.Command, profiles []*config.Profile) {
	w := cmd.OutOrStdout()
	fmt.Fprintln(w)
	for _, p := range profiles {
		d := inspect.QueryDaemon(cmd.Context(), p)
		switch {
		case d.Error != "":
			fmt.Fprintf(w, "%s: daemon started but not answering: %s\n", p.Name, d.Error)
		case d.Running && d.Status.State == "Connected":
			fmt.Fprintf(w, "%s: connected as %s\n", p.Name, d.Status.IP)
		default:
			state := "not answering yet"
			if d.Running {
				state = d.Status.State
			}
			fmt.Fprintf(w, "%s: daemon is up (%s). Connect it with:  birdmux login %s\n", p.Name, state, p.Name)
		}
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
