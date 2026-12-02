// Package netbird talks to a NetBird daemon over its control socket, the
// same gRPC API the `netbird` CLI uses.
//
// The API is internal to NetBird and changes between releases, so this
// package is the only place that imports it and it converts everything into
// birdmux's own types.
package netbird

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/netbirdio/netbird/client/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// TestedVersion is the NetBird release birdmux was built and tested
// against. It must match the version pinned in go.mod.
const TestedVersion = "0.82.0"

// ErrNoDaemon means nothing is listening on the socket.
var ErrNoDaemon = errors.New("netbird daemon not running")

// Client is a connection to one NetBird daemon.
type Client struct {
	Addr string
	conn *grpc.ClientConn
	svc  proto.DaemonServiceClient
}

// Dial connects to a daemon at an address like unix:///var/run/netbird/sock.
// For unix sockets it fails fast with ErrNoDaemon if the socket file is
// missing, instead of waiting for gRPC to time out.
func Dial(addr string) (*Client, error) {
	if path, ok := strings.CutPrefix(addr, "unix://"); ok {
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w (no socket at %s)", ErrNoDaemon, path)
		} else if err != nil {
			return nil, fmt.Errorf("netbird socket %s: %w", path, err)
		}
	}
	target := strings.TrimPrefix(addr, "tcp://")
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("netbird socket %s: %w", addr, err)
	}
	return &Client{Addr: addr, conn: conn, svc: proto.NewDaemonServiceClient(conn)}, nil
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// Status is a summary of a daemon's state.
type Status struct {
	DaemonVersion       string        `json:"daemon_version"`
	State               string        `json:"state"`
	ManagementURL       string        `json:"management_url"`
	ManagementConnected bool          `json:"management_connected"`
	ManagementError     string        `json:"management_error,omitempty"`
	SignalConnected     bool          `json:"signal_connected"`
	IP                  string        `json:"ip,omitempty"`
	IPv6                string        `json:"ipv6,omitempty"`
	FQDN                string        `json:"fqdn,omitempty"`
	KernelInterface     bool          `json:"kernel_interface"`
	WGPort              int           `json:"wg_port,omitempty"`
	Peers               PeerSummary   `json:"peers"`
	SessionExpiresAt    *time.Time    `json:"session_expires_at,omitempty"`
	Overlay             *netip.Prefix `json:"overlay,omitempty"`
}

// PeerSummary counts remote peers by connection state.
type PeerSummary struct {
	Total     int `json:"total"`
	Connected int `json:"connected"`
	P2P       int `json:"p2p"`
	Relayed   int `json:"relayed"`
}

// Status fetches the daemon's current state.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	r, err := c.svc.Status(ctx, &proto.StatusRequest{GetFullPeerStatus: true})
	if err != nil {
		return nil, c.wrap("status", err)
	}
	fs := r.GetFullStatus()
	lp := fs.GetLocalPeerState()
	s := &Status{
		DaemonVersion:       r.GetDaemonVersion(),
		State:               r.GetStatus(),
		ManagementURL:       fs.GetManagementState().GetURL(),
		ManagementConnected: fs.GetManagementState().GetConnected(),
		ManagementError:     fs.GetManagementState().GetError(),
		SignalConnected:     fs.GetSignalState().GetConnected(),
		IP:                  lp.GetIP(),
		IPv6:                lp.GetIpv6(),
		FQDN:                lp.GetFqdn(),
		KernelInterface:     lp.GetKernelInterface(),
		WGPort:              int(lp.GetWgPort()),
	}
	if pfx, err := netip.ParsePrefix(s.IP); err == nil {
		m := pfx.Masked()
		s.Overlay = &m
	}
	if t := r.GetSessionExpiresAt(); t != nil {
		at := t.AsTime()
		s.SessionExpiresAt = &at
	}
	for _, p := range fs.GetPeers() {
		s.Peers.Total++
		if strings.EqualFold(p.GetConnStatus(), "Connected") {
			s.Peers.Connected++
			if p.GetRelayed() {
				s.Peers.Relayed++
			} else {
				s.Peers.P2P++
			}
		}
	}
	return s, nil
}

// Profile is a NetBird profile as the daemon lists it.
type Profile struct {
	Name   string `json:"name"`
	Active bool   `json:"active"`
	// ID names the profile's files: /var/lib/netbird/<user>/<id>.json.
	ID string `json:"id"`
}

// ListProfiles lists the profiles the daemon knows for an OS user. NetBird
// stores them under /var/lib/netbird/<user>/, plus the shared "default".
func (c *Client) ListProfiles(ctx context.Context, user string) ([]Profile, error) {
	r, err := c.svc.ListProfiles(ctx, &proto.ListProfilesRequest{Username: user})
	if err != nil {
		return nil, c.wrap("list profiles", err)
	}
	out := make([]Profile, 0, len(r.GetProfiles()))
	for _, p := range r.GetProfiles() {
		out = append(out, Profile{Name: p.GetName(), Active: p.GetIsActive(), ID: p.GetId()})
	}
	return out, nil
}

// ActiveProfile is the profile the daemon is currently running.
type ActiveProfile struct {
	Name string `json:"name"`
	User string `json:"user"`
}

// ActiveProfile returns the profile the daemon is running and its owner.
func (c *Client) ActiveProfile(ctx context.Context) (*ActiveProfile, error) {
	r, err := c.svc.GetActiveProfile(ctx, &proto.GetActiveProfileRequest{})
	if err != nil {
		return nil, c.wrap("active profile", err)
	}
	return &ActiveProfile{Name: r.GetProfileName(), User: r.GetUsername()}, nil
}

// Network is a route or network resource the management server offers.
type Network struct {
	ID       string         `json:"id"`
	Range    string         `json:"range,omitempty"`
	Prefixes []netip.Prefix `json:"prefixes,omitempty"`
	Domains  []string       `json:"domains,omitempty"`
	Selected bool           `json:"selected"`
}

// ListNetworks returns the networks the daemon offers, selected or not.
func (c *Client) ListNetworks(ctx context.Context) ([]Network, error) {
	r, err := c.svc.ListNetworks(ctx, &proto.ListNetworksRequest{})
	if err != nil {
		return nil, c.wrap("list networks", err)
	}
	out := make([]Network, 0, len(r.GetRoutes()))
	for _, n := range r.GetRoutes() {
		nw := Network{ID: n.GetID(), Range: n.GetRange(), Domains: n.GetDomains(), Selected: n.GetSelected()}
		nw.Prefixes = parseRanges(nw.Range)
		out = append(out, nw)
	}
	return out, nil
}

// parseRanges accepts a single CIDR or a comma-separated list and drops
// anything it cannot parse (domain routes have no range).
func parseRanges(s string) []netip.Prefix {
	var out []netip.Prefix
	for _, part := range strings.Split(s, ",") {
		if p, err := netip.ParsePrefix(strings.TrimSpace(part)); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

func (c *Client) wrap(op string, err error) error {
	return fmt.Errorf("netbird %s via %s: %w", op, c.Addr, err)
}
