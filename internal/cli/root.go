// Package cli implements birdmux's command-line interface.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"

	"github.com/spf13/cobra"

	"github.com/nnnc-org/birdmux/internal/config"
)

// Version is set at build time with -ldflags "-X .../cli.Version=...".
var Version = "dev"

// DefaultPasta is the pasta used when the config names none. Packagers set
// it to an absolute path at build time:
//
//	-ldflags "-X github.com/nnnc-org/birdmux/internal/cli.DefaultPasta=/nix/store/.../bin/pasta"
var DefaultPasta = "pasta"

func pastaBinary(configured string) string {
	if configured != "" {
		return configured
	}
	return DefaultPasta
}

// errSilent makes the process exit non-zero without printing anything more;
// the command has already explained the problem.
var errSilent = errors.New("")

type globals struct {
	configPath string
	json       bool
	verbose    bool
}

func (g *globals) loadConfig() (*config.Config, error) {
	return config.Load(g.configPath)
}

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	cmd := newRoot()
	if err := cmd.Execute(); err != nil {
		var code exitCode
		if errors.As(err, &code) {
			return int(code)
		}
		if !errors.Is(err, errSilent) {
			fmt.Fprintln(os.Stderr, "birdmux:", err)
		}
		return 1
	}
	return 0
}

func newRoot() *cobra.Command {
	g := &globals{}
	root := &cobra.Command{
		Use:   "birdmux",
		Short: "Run several NetBird profiles at once and route traffic between them",
		Long: `birdmux runs extra NetBird profiles side by side, each in its own network
namespace, next to the normal netbird.service. No root needed: you get a
shell, apps, or a SOCKS5 proxy whose traffic goes out that profile.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	defPath := config.DefaultPath()
	if p := os.Getenv("BIRDMUX_CONFIG"); p != "" {
		defPath = p
	}
	root.PersistentFlags().StringVar(&g.configPath, "config", defPath, "config file (env BIRDMUX_CONFIG)")
	root.PersistentFlags().BoolVar(&g.json, "json", false, "print machine-readable JSON")
	root.PersistentFlags().BoolVarP(&g.verbose, "verbose", "v", false, "print more detail")

	root.AddCommand(
		newProfilesCmd(g),
		newStatusCmd(g),
		newDoctorCmd(g),
		newConfigCmd(g),
		newRunCmd(g),
		newUpCmd(g),
		newDownCmd(g),
		newLoginCmd(g),
		newNetbirdCmd(g),
		newExecCmd(g),
		newShellCmd(g),
		newBrowserCmd(g),
		newVersionCmd(g),
		newInternalCmd(),
	)
	return root
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// invokingUser is the OS user whose NetBird profiles to show: the sudo
// caller when running under sudo, otherwise the current user.
func invokingUser() string {
	if os.Geteuid() == 0 {
		if u := os.Getenv("SUDO_USER"); u != "" {
			return u
		}
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}
