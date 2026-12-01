// Package inspect gathers read-only facts about NetBird daemons and the
// host's network setup. Nothing here changes system state.
package inspect

import (
	"context"
	"errors"
	"time"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/conflict"
	"github.com/nnnc-org/birdmux/internal/netbird"
)

// Timeout bounds each query to a daemon.
const Timeout = 5 * time.Second

// Daemon is what one profile's NetBird daemon reports.
type Daemon struct {
	Profile  string                 `json:"profile"`
	Mode     config.Mode            `json:"mode"`
	Socket   string                 `json:"socket"`
	Running  bool                   `json:"running"`
	Error    string                 `json:"error,omitempty"`
	Active   *netbird.ActiveProfile `json:"active_profile,omitempty"`
	Status   *netbird.Status        `json:"status,omitempty"`
	Networks []netbird.Network      `json:"networks,omitempty"`
}

// QueryDaemon asks a profile's daemon for its status, networks and (for the
// host daemon) which NetBird profile it is running. A daemon that is not
// running is reported with Running=false and no error.
func QueryDaemon(ctx context.Context, p *config.Profile) *Daemon {
	d := &Daemon{Profile: p.Name, Mode: p.Mode, Socket: p.SocketFor()}
	c, err := netbird.Dial(d.Socket)
	if errors.Is(err, netbird.ErrNoDaemon) {
		return d
	}
	if err != nil {
		d.Error = err.Error()
		return d
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	st, err := c.Status(ctx)
	if err != nil {
		d.Error = err.Error()
		return d
	}
	d.Running, d.Status = true, st
	if p.Mode == config.ModeHost {
		if a, err := c.ActiveProfile(ctx); err == nil {
			d.Active = a
		}
	}
	if nets, err := c.ListNetworks(ctx); err == nil {
		d.Networks = nets
	}
	return d
}

// QueryAll queries every configured profile's daemon concurrently, in
// config order.
func QueryAll(ctx context.Context, cfg *config.Config) []*Daemon {
	names := cfg.ProfileNames()
	out := make([]*Daemon, len(names))
	done := make(chan struct{})
	for i, n := range names {
		go func() {
			out[i] = QueryDaemon(ctx, cfg.Profiles[n])
			done <- struct{}{}
		}()
	}
	for range names {
		<-done
	}
	return out
}

// Claims returns the address ranges a daemon occupies: its overlay network
// and every selected routed network.
func (d *Daemon) Claims() []conflict.Owned {
	if d.Status == nil {
		return nil
	}
	var out []conflict.Owned
	if d.Status.Overlay != nil {
		out = append(out, conflict.Owned{Owner: d.Profile, Prefix: *d.Status.Overlay, What: "netbird overlay"})
	}
	for _, n := range d.Networks {
		if !n.Selected {
			continue
		}
		for _, p := range n.Prefixes {
			what := "network " + n.ID
			if p.Bits() == 0 {
				what = "exit node " + n.ID
			}
			out = append(out, conflict.Owned{Owner: d.Profile, Prefix: p, What: what})
		}
	}
	return out
}
