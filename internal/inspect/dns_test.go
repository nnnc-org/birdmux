package inspect

import (
	"bufio"
	"strings"
	"testing"
)

func TestParseNameservers(t *testing.T) {
	in := `# generated
nameserver 192.0.2.15
nameserver 127.0.0.53
nameserver fe80::1%eno1
nameserver ::1
nameserver 2001:db8::53
search example.org vpn.example.com
`
	got := parseNameservers(bufio.NewScanner(strings.NewReader(in)))
	if len(got) != 2 || got[0].String() != "192.0.2.15" || got[1].String() != "2001:db8::53" {
		t.Fatalf("parseNameservers = %v", got)
	}
}

func TestUpstreamConfigured(t *testing.T) {
	got, err := UpstreamDNS([]string{"1.1.1.1", "9.9.9.9"}, "")
	if err != nil || len(got) != 2 {
		t.Fatalf("UpstreamDNS = %v, %v", got, err)
	}
	if _, err := UpstreamDNS([]string{"nope"}, ""); err == nil {
		t.Fatal("bad address accepted")
	}
}

func TestParseResolvectlDNS(t *testing.T) {
	got := parseResolvectlDNS("Link 2 (eno1): 192.0.2.15 192.0.2.13 1.1.1.1#cloudflare-dns.com 127.0.0.53 fe80::1%eno1\n")
	if len(got) != 3 || got[0].String() != "192.0.2.15" || got[2].String() != "1.1.1.1" {
		t.Fatalf("parseResolvectlDNS = %v", got)
	}
	if got := parseResolvectlDNS("Link 3 (wlp4s0):\n"); len(got) != 0 {
		t.Fatalf("empty link = %v", got)
	}
}
