package cli

import (
	"context"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/inspect"
	"github.com/nnnc-org/birdmux/internal/netbird"
)

type profileRow struct {
	Name      string `json:"name"`
	Source    string `json:"source"` // "netbird" or "birdmux"
	Mode      string `json:"mode"`   // "host", "namespace" or "" (not running anywhere)
	State     string `json:"state"`
	ClaimedBy string `json:"claimed_by,omitempty"`
	Notes     string `json:"notes,omitempty"`
	Conflict  bool   `json:"conflict,omitempty"`
}

func newProfilesCmd(g *globals) *cobra.Command {
	var userName string
	cmd := &cobra.Command{
		Use:     "profiles",
		Aliases: []string{"ls"},
		Short:   "List NetBird profiles and birdmux profiles",
		Long: `List the NetBird profiles the host daemon knows for a user, plus the
namespace profiles in birdmux's config, and show which ones run where.

Read-only; does not need root.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			if userName == "" {
				userName = invokingUser()
			}
			rows, err := buildProfileRows(cmd.Context(), cfg, userName)
			if err != nil {
				return err
			}
			if g.json {
				return printJSON(cmd.OutOrStdout(), rows)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tSOURCE\tMODE\tSTATE\tNOTES")
			for _, r := range rows {
				mode := r.Mode
				if mode == "" {
					mode = "-"
				}
				notes := r.Notes
				if r.Conflict {
					notes = "CONFLICT: " + notes
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.Source, mode, r.State, notes)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&userName, "user", "", "OS user whose NetBird profiles to list (default: you, or $SUDO_USER)")
	return cmd
}

func buildProfileRows(ctx context.Context, cfg *config.Config, userName string) ([]profileRow, error) {
	// Which NetBird profiles do birdmux namespace profiles adopt?
	claims := map[string]string{} // "user/profile" or "default" -> birdmux profile
	for _, name := range cfg.ProfileNames() {
		p := cfg.Profiles[name]
		if p.Mode != config.ModeNamespace {
			continue
		}
		src, _ := config.ParseSource(p.Source) // validated at load
		if src.Adopt {
			claims[adoptKey(src.User, src.Profile)] = name
		}
	}

	var rows []profileRow
	if host := cfg.HostProfile(); host != nil {
		nbRows, err := hostProfileRows(ctx, host, userName, claims)
		if err != nil {
			return nil, err
		}
		rows = append(rows, nbRows...)
	}

	for _, name := range cfg.ProfileNames() {
		p := cfg.Profiles[name]
		if p.Mode != config.ModeNamespace {
			continue
		}
		d := inspect.QueryDaemon(ctx, p)
		r := profileRow{Name: name, Source: "birdmux", Mode: string(config.ModeNamespace)}
		switch {
		case d.Error != "":
			r.State, r.Notes = "error", d.Error
		case d.Running:
			r.State = "running"
			r.Notes = d.Status.State
			if d.Status.IP != "" {
				r.Notes += " " + d.Status.IP
			}
		default:
			r.State = "stopped"
		}
		src, _ := config.ParseSource(p.Source)
		if src.Adopt {
			r.Notes = joinNotes(r.Notes, "adopts "+src.String())
		} else {
			r.Notes = joinNotes(r.Notes, "own peer")
		}
		rows = append(rows, r)
	}
	return rows, nil
}

func hostProfileRows(ctx context.Context, host *config.Profile, userName string, claims map[string]string) ([]profileRow, error) {
	c, err := netbird.Dial(host.SocketFor())
	if err != nil {
		return nil, fmt.Errorf("host profile %q: %w", host.Name, err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(ctx, inspect.Timeout)
	defer cancel()

	profiles, err := c.ListProfiles(ctx, userName)
	if err != nil {
		return nil, err
	}
	active, _ := c.ActiveProfile(ctx)
	st, _ := c.Status(ctx)

	rows := make([]profileRow, 0, len(profiles))
	for _, p := range profiles {
		r := profileRow{Name: p.Name, Source: "netbird", State: "available"}
		if p.Active {
			r.Mode = string(config.ModeHost)
			r.State = "selected"
			if st != nil {
				r.State = st.State
				if st.IP != "" {
					r.Notes = st.IP
				}
			}
			r.Notes = joinNotes(r.Notes, "in netbird.service")
			if active != nil && active.User != "" && active.User != userName {
				r.Notes = joinNotes(r.Notes, "selected by "+active.User)
			}
		}
		key := adoptKey(userName, p.Name)
		if p.Name == "default" {
			key = adoptKey("", "default")
		}
		if by, ok := claims[key]; ok {
			r.ClaimedBy = by
			r.Notes = joinNotes(r.Notes, "adopted by birdmux profile "+by)
			if p.Active {
				r.Conflict = true
				r.Notes = joinNotes(r.Notes, "also selected in netbird.service; the same peer cannot run twice")
			}
		}
		rows = append(rows, r)
	}
	return rows, nil
}

func adoptKey(user, profile string) string {
	if user == "" {
		return profile
	}
	return user + "/" + profile
}

func joinNotes(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}
