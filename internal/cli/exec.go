package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/nsetup"
	"github.com/nnnc-org/birdmux/internal/plan"
)

// nonceVar marks the environment of the unprivileged birdmux that called
// sudo, so the root side can find it again; see callerEnv.
const nonceVar = "BIRDMUX_ENTER_NONCE"

func newExecCmd(g *globals) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "exec <profile> [--] <command> [args...]",
		Short: "Run a command as you inside a profile's namespace",
		Long: `Run a command as you inside the profile's network namespace: its traffic
goes out that profile's VPN, and names resolve through its NetBird DNS.
Everything else (your files, display, sound, session bus) is unchanged.

Entering a namespace needs root, so this goes through sudo; the command
itself runs as you. Terminal, signals and exit status pass through.

  birdmux exec client -- curl http://intranet.client.example
  birdmux exec client -- ssh build01`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			argv := args[1:]
			if argv[0] == "--" {
				argv = argv[1:]
			}
			if len(argv) == 0 {
				return errors.New("no command given")
			}
			return enterProfile(g, cmd, args[0], argv, dryRun)
		},
	}
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the sudo command instead of running it")
	return cmd
}

func newShellCmd(g *globals) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "shell <profile>",
		Short: "Open your shell inside a profile's namespace",
		Long: `Open $SHELL inside the profile's namespace. BIRDMUX_PROFILE is set, so your
prompt can show which VPN you are on.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sh := os.Getenv("SHELL")
			if sh == "" {
				sh = "/bin/sh"
			}
			return enterProfile(g, cmd, args[0], []string{sh}, dryRun)
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the sudo command instead of running it")
	return cmd
}

func newBrowserCmd(g *globals) *cobra.Command {
	var dryRun bool
	var browser string
	cmd := &cobra.Command{
		Use:   "browser <profile> [url...]",
		Short: "Open a separate browser that uses a profile's VPN",
		Long: `Start a separate browser instance inside the profile's namespace, with its
own browser profile in ~/.local/share/birdmux/browser/<profile>/.

It never hands off to a browser you already have open (which would load the
page outside the namespace). Firefox gets DNS-over-HTTPS turned off, so
names resolve through the profile's NetBird DNS.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.loadConfig()
			if err != nil {
				return err
			}
			if browser == "" {
				browser = cfg.Defaults.Browser
			}
			if browser == "" {
				browser = "firefox"
			}
			argv, err := browserArgv(browser, args[0], args[1:], !dryRun)
			if err != nil {
				return err
			}
			return enterProfile(g, cmd, args[0], argv, dryRun)
		},
	}
	cmd.Flags().StringVar(&browser, "browser", "", "browser to run (default: config's browser, else firefox)")
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the sudo command instead of running it")
	return cmd
}

// browserArgv builds a browser command line that starts a new, separate
// instance with a birdmux-owned profile directory.
func browserArgv(browser, profile string, urls []string, create bool) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(home, ".local", "share")
	}
	base := strings.ToLower(filepath.Base(browser))
	chromium := strings.Contains(base, "chrom") || strings.Contains(base, "brave") || strings.Contains(base, "vivaldi") || strings.Contains(base, "edge")
	kind := "firefox"
	if chromium {
		kind = "chromium"
	}
	dir := filepath.Join(data, "birdmux", "browser", profile, kind)
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	if chromium {
		// A distinct --user-data-dir is a separate browser process.
		return append([]string{browser, "--user-data-dir=" + dir, "--class=birdmux-" + profile}, urls...), nil
	}
	if create {
		if err := writeFirefoxPrefs(dir); err != nil {
			return nil, err
		}
	}
	return append([]string{browser, "--no-remote", "--new-instance", "--profile", dir}, urls...), nil
}

// writeFirefoxPrefs writes birdmux's prefs into user.js, which Firefox
// re-applies at every start. It keeps the user's own lines.
func writeFirefoxPrefs(dir string) error {
	const begin, end = "// birdmux begin", "// birdmux end"
	block := begin + `
// DNS over HTTPS would bypass the namespace's NetBird DNS.
user_pref("network.trr.mode", 5);
user_pref("browser.shell.checkDefaultBrowser", false);
` + end + "\n"
	p := filepath.Join(dir, "user.js")
	old, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s := string(old)
	if i := strings.Index(s, begin); i >= 0 {
		if j := strings.Index(s[i:], end); j >= 0 {
			s = s[:i] + s[i+j+len(end):]
			s = strings.TrimPrefix(s, "\n")
		}
	}
	return os.WriteFile(p, []byte(block+s), 0o600)
}

// enterProfile runs argv in the profile's namespace as the current user,
// going through sudo when not already root.
func enterProfile(g *globals, cmd *cobra.Command, name string, argv []string, dryRun bool) error {
	cfg, err := g.loadConfig()
	if err != nil {
		return err
	}
	p, err := oneNamespaceProfile(cfg, name)
	if err != nil {
		return err
	}
	l := layout.For(p.Name)
	if !dryRun && (!fileExists(l.NetnsPath) || !fileExists(l.AppResolv)) {
		return fmt.Errorf("profile %q is not running; run: sudo birdmux up %s", p.Name, p.Name)
	}
	cwd, _ := os.Getwd()

	if os.Geteuid() == 0 && !dryRun {
		// Already root (e.g. "sudo birdmux exec"): run as root.
		return nsetup.Enter(nsetup.Spec{Profile: p.Name, UID: 0, GID: 0, Env: os.Environ(), Dir: cwd, Argv: argv})
	}

	self, err := os.Executable()
	if err != nil {
		return err
	}
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return fmt.Errorf("entering a namespace needs root and sudo was not found: %w", err)
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	n := hex.EncodeToString(nonce)
	sudoArgv := append([]string{"sudo", "--", self, "internal", "enter", "--nonce", n, p.Name, "--"}, argv...)
	if dryRun {
		fmt.Fprintln(cmd.OutOrStdout(), plan.QuoteArgs(sudoArgv))
		return nil
	}
	env := setEnv(os.Environ(), nonceVar, n)
	return syscall.Exec(sudo, sudoArgv, env)
}

func newEnterCmd() *cobra.Command {
	var nonce string
	cmd := &cobra.Command{
		Use:   "enter --nonce N <profile> -- <command...>",
		Short: "Root half of exec/shell/browser (run through sudo)",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			name, argv := args[0], args[1:]
			if argv[0] == "--" {
				argv = argv[1:]
			}
			if !config.ValidName(name) {
				return fmt.Errorf("invalid profile name %q", name)
			}
			if os.Geteuid() != 0 {
				return errors.New("internal enter must run as root (through sudo)")
			}
			spec, err := sudoCaller(nonce)
			if err != nil {
				return err
			}
			spec.Profile, spec.Argv = name, argv
			spec.Dir, _ = os.Getwd()
			return nsetup.Enter(spec)
		},
	}
	cmd.Flags().SetInterspersed(false)
	cmd.Flags().StringVar(&nonce, "nonce", "", "marker in the caller's environment")
	return cmd
}

// sudoCaller works out who called sudo and with what environment. The
// identity comes only from sudo's SUDO_UID, never from arguments, so a
// passwordless sudo rule for this command cannot be used to run as
// anyone else.
func sudoCaller(nonce string) (nsetup.Spec, error) {
	var s nsetup.Spec
	uidStr := os.Getenv("SUDO_UID")
	if uidStr == "" {
		return s, errors.New("internal enter must be run through sudo")
	}
	uid, err := strconv.Atoi(uidStr)
	if err != nil {
		return s, fmt.Errorf("bad SUDO_UID %q", uidStr)
	}
	u, err := user.LookupId(uidStr)
	if err != nil {
		return s, fmt.Errorf("look up uid %d: %w", uid, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return s, err
	}
	gids, err := u.GroupIds()
	if err != nil {
		return s, fmt.Errorf("groups of %s: %w", u.Username, err)
	}
	for _, g := range gids {
		if n, err := strconv.Atoi(g); err == nil {
			s.Groups = append(s.Groups, n)
		}
	}
	s.UID, s.GID = uid, gid
	s.Env, err = callerEnv(nonce, uid)
	return s, err
}

// callerEnv recovers the caller's environment, which sudo resets. The
// unprivileged birdmux exec'd sudo with a random nonce in its environment;
// that process (now sudo, same PID) is an ancestor of this one, and its
// /proc/<pid>/environ still holds the environment it was started with.
// It must belong to the same user who called sudo.
func callerEnv(nonce string, uid int) ([]string, error) {
	if len(nonce) < 16 {
		return nil, errors.New("missing --nonce")
	}
	want := []byte(nonceVar + "=" + nonce)
	pid := os.Getppid()
	for i := 0; i < 8 && pid > 1; i++ {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		if err == nil && containsEntry(raw, want) && realUID(pid) == uid {
			var env []string
			for _, kv := range bytes.Split(raw, []byte{0}) {
				if len(kv) > 0 && !bytes.HasPrefix(kv, []byte(nonceVar+"=")) {
					env = append(env, string(kv))
				}
			}
			return env, nil
		}
		pid = parentPID(pid)
	}
	return nil, errors.New("could not find the calling birdmux's environment; run birdmux exec, not internal enter")
}

func containsEntry(environ, entry []byte) bool {
	for _, kv := range bytes.Split(environ, []byte{0}) {
		if bytes.Equal(kv, entry) {
			return true
		}
	}
	return false
}

// procStatusField returns the first value of a /proc/<pid>/status field.
func procStatusField(pid int, field string) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, field+":"); ok {
			if f := strings.Fields(v); len(f) > 0 {
				return f[0]
			}
		}
	}
	return ""
}

func parentPID(pid int) int {
	n, _ := strconv.Atoi(procStatusField(pid, "PPid"))
	return n
}

func realUID(pid int) int {
	n, err := strconv.Atoi(procStatusField(pid, "Uid"))
	if err != nil {
		return -1
	}
	return n
}
