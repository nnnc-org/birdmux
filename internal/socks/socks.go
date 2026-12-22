// Package socks is a minimal SOCKS5 server (RFC 1928): no authentication,
// CONNECT only. Names are resolved by the server, so with "remote DNS"
// enabled in the client they resolve inside the namespace the server runs in.
package socks

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	version5 = 5

	cmdConnect = 1

	atypIPv4   = 1
	atypDomain = 3
	atypIPv6   = 4

	repSucceeded          = 0
	repGeneralFailure     = 1
	repNetworkUnreachable = 3
	repHostUnreachable    = 4
	repConnectionRefused  = 5
	repTTLExpired         = 6
	repCmdNotSupported    = 7
	repAtypNotSupported   = 8
)

// Server serves SOCKS5 CONNECT requests.
type Server struct {
	// Dial opens the outgoing connection; addr is "host:port", where host
	// may be a name.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Log receives one line per failed request; nil disables it.
	Log *log.Logger
	// HandshakeTimeout bounds the time from accept to a dialled connection.
	HandshakeTimeout time.Duration
}

// Serve accepts connections until ln is closed.
func (s *Server) Serve(ln net.Listener) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handle(c)
		}()
	}
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf(format, args...)
	}
}

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	timeout := s.HandshakeTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	_ = c.SetDeadline(time.Now().Add(timeout))

	target, err := handshake(c)
	if err != nil {
		s.logf("%s: %v", c.RemoteAddr(), err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	up, err := s.Dial(ctx, "tcp", target)
	cancel()
	if err != nil {
		s.logf("%s -> %s: %v", c.RemoteAddr(), target, err)
		_ = reply(c, replyCode(err), nil)
		return
	}
	defer up.Close()
	if err := reply(c, repSucceeded, up.LocalAddr()); err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	pipe(c, up)
}

// handshake reads the greeting and request and returns the target
// "host:port". It answers errors itself.
func handshake(c net.Conn) (string, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return "", fmt.Errorf("read greeting: %w", err)
	}
	if hdr[0] != version5 {
		return "", fmt.Errorf("not SOCKS5 (version %d)", hdr[0])
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return "", fmt.Errorf("read methods: %w", err)
	}
	noAuth := false
	for _, m := range methods {
		if m == 0 {
			noAuth = true
		}
	}
	if !noAuth {
		_, _ = c.Write([]byte{version5, 0xff})
		return "", errors.New("client offers no supported auth method (need: none)")
	}
	if _, err := c.Write([]byte{version5, 0}); err != nil {
		return "", err
	}

	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return "", fmt.Errorf("read request: %w", err)
	}
	if req[0] != version5 {
		return "", fmt.Errorf("bad request version %d", req[0])
	}
	var host string
	switch req[3] {
	case atypIPv4:
		var b [4]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return "", err
		}
		host = netip.AddrFrom4(b).String()
	case atypIPv6:
		var b [16]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return "", err
		}
		host = netip.AddrFrom16(b).String()
	case atypDomain:
		var n [1]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return "", err
		}
		b := make([]byte, n[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		host = string(b)
	default:
		_ = reply(c, repAtypNotSupported, nil)
		return "", fmt.Errorf("address type %d not supported", req[3])
	}
	var pb [2]byte
	if _, err := io.ReadFull(c, pb[:]); err != nil {
		return "", err
	}
	if req[1] != cmdConnect {
		_ = reply(c, repCmdNotSupported, nil)
		return "", fmt.Errorf("command %d not supported (CONNECT only)", req[1])
	}
	return net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(pb[:])))), nil
}

func reply(c net.Conn, code byte, bound net.Addr) error {
	addr := netip.IPv4Unspecified()
	port := uint16(0)
	if ta, ok := bound.(*net.TCPAddr); ok {
		ap := ta.AddrPort()
		addr, port = ap.Addr().Unmap(), ap.Port()
	}
	msg := []byte{version5, code, 0}
	if addr.Is4() {
		msg = append(msg, atypIPv4)
	} else {
		msg = append(msg, atypIPv6)
	}
	msg = append(msg, addr.AsSlice()...)
	msg = binary.BigEndian.AppendUint16(msg, port)
	_, err := c.Write(msg)
	return err
}

func replyCode(err error) byte {
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr):
		return repHostUnreachable
	case errors.Is(err, syscall.ECONNREFUSED):
		return repConnectionRefused
	case errors.Is(err, syscall.ENETUNREACH):
		return repNetworkUnreachable
	case errors.Is(err, syscall.EHOSTUNREACH):
		return repHostUnreachable
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, syscall.ETIMEDOUT):
		return repTTLExpired
	}
	return repGeneralFailure
}

// pipe copies both ways and half-closes, so protocols that rely on EOF
// work.
func pipe(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}
