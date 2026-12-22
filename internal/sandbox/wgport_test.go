package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSetWireguardPort(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := setWireguardPort(p, 51821); err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("created a config that did not exist")
	}
	orig := `{"PrivateKey":"secret","WgPort":51820,"Nested":{"a":[1,2]},"ManagementURL":{"Host":"x"}}`
	if err := os.WriteFile(p, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setWireguardPort(p, 51821); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["WgPort"] != float64(51821) || got["PrivateKey"] != "secret" || got["Nested"] == nil || got["ManagementURL"] == nil {
		t.Errorf("config after = %s", b)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode())
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left temp files: %v", entries)
	}
}
