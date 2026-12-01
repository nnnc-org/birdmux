package conflict

import (
	"net/netip"
	"testing"
)

func p(s string) netip.Prefix { return netip.MustParsePrefix(s) }

func TestFind(t *testing.T) {
	claims := []Owned{
		{Owner: "work", Prefix: p("100.96.0.0/16"), What: "overlay"},
		{Owner: "work", Prefix: p("10.0.0.0/8"), What: "route"},
		{Owner: "work", Prefix: p("0.0.0.0/0"), What: "exit node"},
		{Owner: "client", Prefix: p("100.96.0.0/16"), What: "overlay"},
		{Owner: "client", Prefix: p("10.50.0.0/16"), What: "route"},
		{Owner: "client", Prefix: p("192.168.7.0/24"), What: "route"},
		{Owner: "client", Prefix: p("fd00::/8"), What: "route"},
	}
	got := Find(claims)
	if len(got) != 2 {
		t.Fatalf("got %d overlaps, want 2: %+v", len(got), got)
	}
	want := map[string]bool{"100.96.0.0/16": true, "10.0.0.0/8": true}
	for _, o := range got {
		if !want[o.A.Prefix.String()] {
			t.Errorf("unexpected overlap %+v", o)
		}
	}
}

func TestOverlapsFamilies(t *testing.T) {
	if Overlaps(p("0.0.0.0/0"), p("::/0")) {
		t.Error("v4 and v6 must not overlap")
	}
	if !Overlaps(p("10.0.0.0/8"), p("10.231.4.0/30")) {
		t.Error("containment must overlap")
	}
}

func TestAgainst(t *testing.T) {
	claims := []Owned{
		{Owner: "main", Prefix: p("10.231.0.0/24")},
		{Owner: "main", Prefix: p("0.0.0.0/0")},
		{Owner: "main", Prefix: p("192.168.1.0/24")},
	}
	got := Against(p("10.231.0.0/16"), claims)
	if len(got) != 1 || got[0].Prefix != p("10.231.0.0/24") {
		t.Fatalf("Against = %+v", got)
	}
}
