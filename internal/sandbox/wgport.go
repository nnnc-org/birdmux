package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// setWireguardPort makes NetBird's config use port, changing nothing else.
// NetBird reads the port from its config at start, so this keeps the
// daemon on the port pasta forwards without a new "netbird up". A missing
// config (a profile never logged in) is left alone: login passes the port.
//
// The file holds the peer's private key, so it is only rewritten in place
// (same directory, same mode) and never logged.
func setWireguardPort(path string, port int) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// RawMessage keeps every other field byte for byte.
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("%s is not valid JSON; not touching it", path)
	}
	if cur, ok := doc["WgPort"]; ok && string(cur) == strconv.Itoa(port) {
		return nil
	}
	doc["WgPort"] = json.RawMessage(strconv.Itoa(port))
	out, err := json.MarshalIndent(doc, "", "    ")
	if err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
