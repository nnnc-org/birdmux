package sandbox

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// systemSSHConfig is OpenSSH's system-wide client config.
const systemSSHConfig = "/etc/ssh/ssh_config"

// ownSSHConfig gives the namespace a copy of the system ssh_config, and of
// every file it Includes, owned by the user.
//
// Only the user's uid is mapped in the namespace, so root-owned files show
// up as owned by "nobody", and ssh refuses included config files that are
// not owned by root or the user ("Bad owner or permissions"). NixOS's
// ssh_config includes files straight from the Nix store. The copies live in
// the namespace's scratch tmpfs and are bind-mounted over the original in
// the namespace's own mount namespace; the host's files are not touched.
// They are a snapshot: a changed system config shows up on the next start.
func ownSSHConfig(scratch string) error {
	data, err := os.ReadFile(systemSSHConfig)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	dir := filepath.Join(scratch, "ssh")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	n := 0
	out, err := copyIncludes(data, filepath.Dir(systemSSHConfig), dir, 0, &n)
	if err != nil {
		return err
	}
	cp := filepath.Join(dir, "ssh_config")
	if err := os.WriteFile(cp, out, 0o644); err != nil {
		return err
	}
	// The target is usually a symlink into the Nix store; mount(2) follows
	// it, so whatever path reaches the file sees the copy.
	if err := unix.Mount(cp, systemSSHConfig, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s: %w", systemSSHConfig, err)
	}
	return nil
}

// copyIncludes rewrites the Include lines of an ssh config to point at
// copies (in dir) of the files they name, recursively. Relative Include
// paths are resolved against base, as ssh does for the system config.
func copyIncludes(data []byte, base, dir string, depth int, n *int) ([]byte, error) {
	if depth > 8 {
		return nil, fmt.Errorf("ssh config Includes nest too deep")
	}
	var out bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		f := strings.Fields(line)
		if len(f) < 2 || !strings.EqualFold(f[0], "include") {
			out.WriteString(line + "\n")
			continue
		}
		var copies []string
		for _, arg := range f[1:] {
			pat := strings.Trim(arg, `"`)
			if !filepath.IsAbs(pat) && !strings.HasPrefix(pat, "~") {
				pat = filepath.Join(base, pat)
			}
			matches, _ := filepath.Glob(pat)
			for _, m := range matches {
				body, err := os.ReadFile(m)
				if err != nil {
					continue // ssh skips unreadable includes too
				}
				body, err = copyIncludes(body, base, dir, depth+1, n)
				if err != nil {
					return nil, err
				}
				*n++
				cp := filepath.Join(dir, strconv.Itoa(*n)+"-"+filepath.Base(m))
				if err := os.WriteFile(cp, body, 0o644); err != nil {
					return nil, err
				}
				copies = append(copies, cp)
			}
		}
		if len(copies) == 0 {
			out.WriteString(line + "\n") // nothing matched: leave it to ssh
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		out.WriteString(indent + "Include " + strings.Join(copies, " ") + "\n")
	}
	return out.Bytes(), sc.Err()
}
