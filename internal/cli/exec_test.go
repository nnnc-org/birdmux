package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrowserArgv(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)

	ff, err := browserArgv("firefox", "client", []string{"https://x"}, true)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(data, "birdmux", "browser", "client", "firefox")
	if got := strings.Join(ff, " "); got != "firefox --no-remote --new-instance --profile "+dir+" https://x" {
		t.Errorf("firefox argv = %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "user.js")); !strings.Contains(string(b), `"network.trr.mode", 5`) {
		t.Errorf("user.js lacks DoH off:\n%s", b)
	}

	cr, err := browserArgv("/usr/bin/brave-browser", "client", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cr[1], "--user-data-dir=") || !strings.HasSuffix(cr[1], "/client/chromium") {
		t.Errorf("chromium argv = %v", cr)
	}
}

func TestWriteFirefoxPrefsKeepsUserLines(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "user.js")
	if err := os.WriteFile(p, []byte("user_pref(\"mine\", 1);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := writeFirefoxPrefs(dir); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	s := string(b)
	if strings.Count(s, "// birdmux begin") != 1 || !strings.Contains(s, `user_pref("mine", 1);`) {
		t.Errorf("user.js after two writes:\n%s", s)
	}
}

func TestContainsEntry(t *testing.T) {
	env := []byte("A=1\x00BIRDMUX_ENTER_NONCE=abc\x00B=2\x00")
	if !containsEntry(env, []byte("BIRDMUX_ENTER_NONCE=abc")) {
		t.Error("exact entry not found")
	}
	if containsEntry(env, []byte("BIRDMUX_ENTER_NONCE=ab")) {
		t.Error("prefix must not match")
	}
}
