package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/netbird"
)

func newConfigCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Validate or print the birdmux config",
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "check",
			Short: "Validate the config file",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				cfg, err := g.loadConfig()
				if err != nil {
					return err
				}
				if g.json {
					return printJSON(cmd.OutOrStdout(), cfg)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s: ok\n", configName(cfg.Path))
				for _, n := range cfg.ProfileNames() {
					p := cfg.Profiles[n]
					extra := p.SocketFor()
					if p.Mode == config.ModeNamespace {
						extra = p.ManagementURL
						if extra == "" {
							extra = config.DefaultManagementURL + " (NetBird's default)"
						}
					}
					fmt.Fprintf(cmd.OutOrStdout(), "  %-12s %-9s %s\n", n, p.Mode, extra)
				}
				return nil
			},
		},
		&cobra.Command{
			Use:   "example",
			Short: "Print an annotated example config",
			Args:  cobra.NoArgs,
			Run: func(cmd *cobra.Command, _ []string) {
				fmt.Fprint(cmd.OutOrStdout(), config.Example)
			},
		},
	)
	return cmd
}

func newVersionCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print birdmux's version and the NetBird version it targets",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if g.json {
				return printJSON(cmd.OutOrStdout(), map[string]string{
					"birdmux": Version, "netbird_tested": netbird.TestedVersion,
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "birdmux %s (tested with netbird %s)\n", Version, netbird.TestedVersion)
			return nil
		},
	}
}
