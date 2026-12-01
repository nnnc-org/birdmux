package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/doctor"
	"github.com/nnnc-org/birdmux/internal/inspect"
)

var levelMark = map[doctor.Level]string{
	doctor.OK:   "✓",
	doctor.Info: "i",
	doctor.Warn: "!",
	doctor.Fail: "✗",
	doctor.Skip: "-",
}

func newDoctorCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check this machine for anything that would stop birdmux working",
		Long: `Check the NetBird install, the daemons, ip rules and routing tables, the
veth address pool, forwarding, reverse-path filtering, DNS, kernel modules
and firewall tables.

Read-only. Run it with sudo to include the nftables check.
Exits non-zero if any check fails.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			host := inspect.GatherHost(ctx, cfg.Defaults.NetbirdBinary)
			daemons := inspect.QueryAll(ctx, cfg)
			checks := doctor.Evaluate(cfg, host, daemons)

			failed := false
			for _, c := range checks {
				if c.Level == doctor.Fail {
					failed = true
				}
			}
			if g.json {
				if err := printJSON(cmd.OutOrStdout(), checks); err != nil {
					return err
				}
			} else {
				w := cmd.OutOrStdout()
				for _, c := range checks {
					fmt.Fprintf(w, "%s %-26s %s\n", levelMark[c.Level], c.Name, c.Detail)
					if c.Hint != "" && (c.Level != doctor.OK || g.verbose) {
						fmt.Fprintf(w, "  %-26s → %s\n", "", c.Hint)
					}
				}
			}
			if failed {
				return errSilent
			}
			return nil
		},
	}
}
