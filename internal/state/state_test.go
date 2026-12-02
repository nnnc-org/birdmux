package state

import (
	"net/netip"
	"path/filepath"
	"testing"
)

func TestAllocate(t *testing.T) {
	pool := netip.MustParsePrefix("10.231.0.0/28") // room for four /30s
	s := &State{Veth: map[string]netip.Prefix{}}

	want := map[string]string{"a": "10.231.0.0/30", "b": "10.231.0.4/30", "c": "10.231.0.8/30"}
	for _, n := range []string{"a", "b", "c"} {
		p, err := s.Allocate(pool, n)
		if err != nil {
			t.Fatal(err)
		}
		if p.String() != want[n] {
			t.Errorf("Allocate(%s) = %s, want %s", n, p, want[n])
		}
	}
	// Sticky.
	if p, _ := s.Allocate(pool, "b"); p.String() != "10.231.0.4/30" {
		t.Errorf("re-Allocate(b) = %s", p)
	}
	// Reuses gaps.
	s.Release("a")
	if p, _ := s.Allocate(pool, "d"); p.String() != "10.231.0.0/30" {
		t.Errorf("Allocate(d) after release = %s", p)
	}
	if _, err := s.Allocate(pool, "e"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Allocate(pool, "f"); err == nil {
		t.Error("full pool did not error")
	}
}

func TestAllocateMovesOutOfOldPool(t *testing.T) {
	s := &State{Veth: map[string]netip.Prefix{"a": netip.MustParsePrefix("10.9.0.0/30")}}
	p, err := s.Allocate(netip.MustParsePrefix("10.231.0.0/16"), "a")
	if err != nil || p.String() != "10.231.0.0/30" {
		t.Fatalf("Allocate = %s, %v", p, err)
	}
}

func TestSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json")
	s, err := Load(path)
	if err != nil || len(s.Veth) != 0 {
		t.Fatalf("Load(missing) = %+v, %v", s, err)
	}
	s.Allocate(netip.MustParsePrefix("10.231.0.0/16"), "client")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Veth["client"].String() != "10.231.0.0/30" {
		t.Fatalf("round trip lost allocation: %+v", got)
	}
}
