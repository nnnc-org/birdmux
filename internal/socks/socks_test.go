package socks

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"testing"
)

// fakeDialer maps "name:port" to a real listener, standing in for the
// namespace's resolver.
func startServer(t *testing.T, dial func(ctx context.Context, network, addr string) (net.Conn, error)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go (&Server{Dial: dial}).Serve(ln)
	return ln.Addr().String()
}

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

func TestConnectByName(t *testing.T) {
	echo := echoServer(t)
	_, echoPort, _ := net.SplitHostPort(echo)
	var asked string
	proxy := startServer(t, func(ctx context.Context, network, addr string) (net.Conn, error) {
		asked = addr
		return (&net.Dialer{}).DialContext(ctx, network, echo)
	})

	c, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	name := "intranet.client.example"
	port := mustPort(t, echoPort)
	req := []byte{5, 1, 0, 5, 1, 0, 3, byte(len(name))}
	req = append(req, name...)
	req = append(req, byte(port>>8), byte(port))
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(c)
	greet := make([]byte, 2)
	io.ReadFull(r, greet)
	if greet[1] != 0 {
		t.Fatalf("greeting reply %v", greet)
	}
	rep := make([]byte, 10)
	if _, err := io.ReadFull(r, rep); err != nil {
		t.Fatal(err)
	}
	if rep[1] != repSucceeded {
		t.Fatalf("reply code %d", rep[1])
	}
	if asked != name+":"+echoPort {
		t.Errorf("dialled %q; the name must reach the dialer unresolved", asked)
	}
	c.Write([]byte("ping\n"))
	line, _ := r.ReadString('\n')
	if line != "ping\n" {
		t.Errorf("echo = %q", line)
	}
}

func TestRefusesAuthOnlyClients(t *testing.T) {
	proxy := startServer(t, nil)
	c, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte{5, 1, 2}) // username/password only
	b := make([]byte, 2)
	io.ReadFull(c, b)
	if b[1] != 0xff {
		t.Errorf("reply %v, want no acceptable methods", b)
	}
}

func TestDialFailureReply(t *testing.T) {
	proxy := startServer(t, func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, &net.DNSError{Err: "no such host", Name: addr, IsNotFound: true}
	})
	c, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte{5, 1, 0, 5, 1, 0, 1, 10, 0, 0, 1, 0, 80})
	b := make([]byte, 12)
	io.ReadFull(c, b)
	if b[3] != repHostUnreachable {
		t.Errorf("reply %v, want host unreachable", b[2:])
	}
}

func mustPort(t *testing.T, s string) int {
	t.Helper()
	var n int
	for _, r := range strings.TrimSpace(s) {
		n = n*10 + int(r-'0')
	}
	return n
}
