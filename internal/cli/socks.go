package cli

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/socks"
)

func newSocksCmd() *cobra.Command {
	var resolver, listen string
	cmd := &cobra.Command{
		Use:   "socks <profile> --resolver ADDR:PORT",
		Short: "SOCKS5 server for a profile's proxy unit (socket-activated)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if !config.ValidName(args[0]) {
				return fmt.Errorf("invalid profile name %q", args[0])
			}
			res, err := netip.ParseAddrPort(resolver)
			if err != nil {
				return fmt.Errorf("--resolver: %w", err)
			}
			ln, err := activationListener()
			if err != nil {
				return err
			}
			if ln == nil {
				if listen == "" {
					return errors.New("not socket-activated; pass --listen for a manual run")
				}
				if ln, err = net.Listen("tcp", listen); err != nil {
					return err
				}
			}
			logger := log.New(os.Stderr, "", 0)
			logger.Printf("proxy for %s: listening on %s, resolving names via %s", args[0], ln.Addr(), res)
			// Names resolve through the profile's NetBird DNS only, never
			// through whatever resolv.conf this process happens to see.
			d := &net.Dialer{
				Timeout: 20 * time.Second,
				Resolver: &net.Resolver{
					PreferGo: true,
					Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
						return (&net.Dialer{}).DialContext(ctx, network, res.String())
					},
				},
			}
			dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := d.DialContext(ctx, network, addr)
				var dnsErr *net.DNSError
				if errors.As(err, &dnsErr) {
					// Go names the resolv.conf server; the query went to res.
					dnsErr.Server = res.String()
				}
				return c, err
			}
			srv := &socks.Server{Dial: dial, Log: logger}
			return srv.Serve(ln)
		},
	}
	cmd.Flags().StringVar(&resolver, "resolver", "", "DNS server to resolve names with (the profile's NetBird resolver)")
	cmd.Flags().StringVar(&listen, "listen", "", "listen here when not socket-activated (testing)")
	return cmd
}

// activationListener returns the socket systemd passed (LISTEN_FDS), or nil.
func activationListener() (net.Listener, error) {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) {
		return nil, nil
	}
	n, err := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	if err != nil || n < 1 {
		return nil, nil
	}
	if n > 1 {
		return nil, fmt.Errorf("expected one socket from systemd, got %d", n)
	}
	f := os.NewFile(3, "systemd-socket")
	defer f.Close()
	return net.FileListener(f)
}
