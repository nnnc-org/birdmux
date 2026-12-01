package netbird

import (
	"errors"
	"testing"
)

func TestParseRanges(t *testing.T) {
	got := parseRanges("10.0.0.0/8, 192.168.1.5/24,bogus,")
	if len(got) != 2 || got[0].String() != "10.0.0.0/8" || got[1].String() != "192.168.1.0/24" {
		t.Fatalf("parseRanges = %v", got)
	}
	if got := parseRanges(""); len(got) != 0 {
		t.Fatalf("empty range parsed as %v", got)
	}
}

func TestDialMissingSocket(t *testing.T) {
	_, err := Dial("unix://" + t.TempDir() + "/nope")
	if !errors.Is(err, ErrNoDaemon) {
		t.Fatalf("Dial on missing socket = %v, want ErrNoDaemon", err)
	}
}
