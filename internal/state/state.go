// Package state persists what birdmux has allocated: one /30 from the veth
// pool per namespace profile. Allocations are sticky across `down`/`up` so
// a profile keeps its addresses (and its DNS resolver address).
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
)

// State is the content of /var/lib/birdmux/state.json. It holds no secrets
// and is world-readable so unprivileged commands can show addresses.
type State struct {
	Version int                     `json:"version"`
	Veth    map[string]netip.Prefix `json:"veth"`
}

// Load reads the state file; a missing file is an empty state.
func Load(path string) (*State, error) {
	s := &State{Version: 1, Veth: map[string]netip.Prefix{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Veth == nil {
		s.Veth = map[string]netip.Prefix{}
	}
	return s, nil
}

// Save writes the state atomically.
func (s *State) Save(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Allocate returns the profile's /30, assigning the lowest free one in pool
// if it has none. An existing allocation outside the pool (the pool was
// changed) is replaced.
func (s *State) Allocate(pool netip.Prefix, name string) (netip.Prefix, error) {
	if p, ok := s.Veth[name]; ok && pool.Contains(p.Addr()) && p.Bits() == 30 {
		return p, nil
	}
	used := map[netip.Addr]bool{}
	for n, p := range s.Veth {
		if n != name {
			used[p.Masked().Addr()] = true
		}
	}
	for a := pool.Masked().Addr(); pool.Contains(a); {
		if !used[a] {
			p := netip.PrefixFrom(a, 30)
			s.Veth[name] = p
			return p, nil
		}
		// Step to the next /30.
		for range 4 {
			a = a.Next()
		}
	}
	return netip.Prefix{}, fmt.Errorf("veth pool %s is full (%d profiles)", pool, len(s.Veth))
}

// Release forgets a profile's allocation.
func (s *State) Release(name string) { delete(s.Veth, name) }

// Names returns the profiles with allocations, sorted.
func (s *State) Names() []string {
	out := make([]string, 0, len(s.Veth))
	for n := range s.Veth {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
