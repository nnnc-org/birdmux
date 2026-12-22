// Package layout names the files birdmux keeps for a namespace profile.
// Everything lives under the user's own directories; nothing needs root.
// Keeping the names in one place means "run", "exec", "login" and "status"
// can never disagree.
package layout

import (
	"os"
	"path/filepath"
	"strconv"
)

// L is the layout for one namespace profile.
type L struct {
	Name string

	// StateDir is $XDG_STATE_HOME/birdmux/<name>; it persists.
	StateDir string
	// NetbirdState holds the profile's NetBird identity and state. It is
	// mounted over /var/lib/netbird for the profile's daemon.
	NetbirdState string
	// CLIConfig is XDG_CONFIG_HOME for the netbird CLI aimed at this
	// profile, so it never touches the user's ~/.config/netbird.
	CLIConfig string

	// RunDir is $XDG_RUNTIME_DIR/birdmux/<name>; it is rebuilt by "run".
	RunDir string
	// SocketDir is mounted over /var/run/netbird for the daemon, so the
	// daemon's socket appears here on the host.
	SocketDir string
	// Socket is the daemon's control socket as a NetBird address.
	Socket string
	// Control is birdmux's own socket into the running namespace: exec,
	// shell, browser and login talk to it.
	Control string
	// OverlayDir backs the namespace's private, writable /etc.
	OverlayDir string
}

// For returns the layout for a profile name. Names are validated by the
// config package, so they are safe as path elements.
func For(name string) L {
	state := filepath.Join(StateHome(), "birdmux", name)
	run := filepath.Join(RuntimeDir(), "birdmux", name)
	sock := filepath.Join(run, "netbird")
	return L{
		Name:         name,
		StateDir:     state,
		NetbirdState: filepath.Join(state, "netbird"),
		CLIConfig:    filepath.Join(state, "cli"),
		RunDir:       run,
		SocketDir:    sock,
		Socket:       "unix://" + filepath.Join(sock, "sock"),
		Control:      filepath.Join(run, "control.sock"),
		OverlayDir:   filepath.Join(run, "etc"),
	}
}

// StateHome is $XDG_STATE_HOME, defaulting to ~/.local/state.
func StateHome() string {
	if d := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state")
}

// RuntimeDir is $XDG_RUNTIME_DIR, defaulting to /run/user/<uid>.
func RuntimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) {
		return d
	}
	return "/run/user/" + strconv.Itoa(os.Getuid())
}

// SSOPorts are the ports NetBird's SSO (PKCE) login listens on for the
// browser's redirect to http://localhost:<port>. The daemon is in the
// namespace, so "birdmux login" relays them from the host.
var SSOPorts = []uint16{53000, 54000}
