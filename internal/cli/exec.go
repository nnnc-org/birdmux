package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/layout"
	"github.com/nnnc-org/birdmux/internal/sandbox"
)

func newExecCmd(g *globals) *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "exec <profile> [--] <command> [args...]",
		Short: "Run a command as you inside a profile's namespace",
		Long: `Run a command as you inside the profile's network namespace: its traffic
goes out that profile's VPN, and names resolve through its NetBird DNS.
Everything else (your files, display, sound, session bus) is unchanged.

The profile must be running ("birdmux up"). No root is involved: the
command starts inside the namespace you created. Terminal, signals and
exit status pass through.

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
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the command instead of running it")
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
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the command instead of running it")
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
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "print the command instead of running it")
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

// enterProfile runs argv as the current user inside the profile's running
// namespace and exits with its status.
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
	if dryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "# via %s\n%s\n", l.Control, quoteArgs(argv))
		return nil
	}
	cwd, _ := os.Getwd()
	code, err := sandbox.Exec(l.Control, argv, os.Environ(), cwd)
	if errors.Is(err, sandbox.ErrNotRunning) {
		return fmt.Errorf("profile %q is not running; start it with: birdmux up %s", p.Name, p.Name)
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return exitCode(code)
	}
	return nil
}

// exitCode makes birdmux exit with a command's status, silently.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// quoteArgs renders argv for a shell, for --dry-run output.
func quoteArgs(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = quoteArg(a)
	}
	return strings.Join(out, " ")
}

func quoteArg(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:,+@%") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
