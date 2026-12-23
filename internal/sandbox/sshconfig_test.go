package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCopyIncludes(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(src, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a := write("store/a.conf", "Host a\n  ProxyCommand x\n")
	write("conf.d/1.conf", "Include "+a+"\n")
	write("conf.d/2.conf", "ForwardAgent no\n")
	cfg := "Include conf.d/*.conf\nHost *\n  Include /nonexistent/*.conf\n  User me\n"

	n := 0
	out, err := copyIncludes([]byte(cfg), src, dst, 0, &n)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Contains(s, src) {
		t.Errorf("still includes originals:\n%s", s)
	}
	if !strings.Contains(s, "  Include /nonexistent/*.conf\n") || !strings.Contains(s, "  User me\n") {
		t.Errorf("other lines changed:\n%s", s)
	}
	if n != 3 {
		t.Errorf("copied %d files, want 3 (two matches, one nested)", n)
	}
	// The nested include must point at a copy too.
	entries, _ := os.ReadDir(dst)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dst, e.Name()))
		if strings.Contains(string(b), src) {
			t.Errorf("%s still includes an original: %s", e.Name(), b)
		}
	}
}
