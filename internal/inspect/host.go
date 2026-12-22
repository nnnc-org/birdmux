package inspect

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// Host is a snapshot of what birdmux needs from the machine.
type Host struct {
	// Modules says which kernel modules are loaded (or built in).
	Modules map[string]bool `json:"modules"`
	// MaxUserNamespaces is /proc/sys/user/max_user_namespaces; 0 means
	// unprivileged user namespaces are off.
	MaxUserNamespaces string `json:"max_user_namespaces"`
	// UsernsProbe is empty if creating a user+network namespace worked.
	UsernsProbe string `json:"userns_probe,omitempty"`

	Uplink    Uplink `json:"uplink"`
	UplinkErr string `json:"uplink_error,omitempty"`

	NetbirdPath    string `json:"netbird_path,omitempty"`
	NetbirdVersion string `json:"netbird_version,omitempty"`
	NetbirdErr     string `json:"netbird_error,omitempty"`

	PastaPath string `json:"pasta_path,omitempty"`
	PastaErr  string `json:"pasta_error,omitempty"`
}

var modules = []string{"wireguard", "tun"}

// GatherHost reads the facts doctor checks. Binaries default to $PATH.
func GatherHost(ctx context.Context, netbirdBin, pastaBin, uplink string) *Host {
	h := &Host{Modules: map[string]bool{}}
	for _, m := range modules {
		_, err := os.Stat("/sys/module/" + m)
		h.Modules[m] = err == nil
	}
	if b, err := os.ReadFile("/proc/sys/user/max_user_namespaces"); err == nil {
		h.MaxUserNamespaces = strings.TrimSpace(string(b))
	}
	if out, err := exec.CommandContext(ctx, "unshare", "--user", "--net", "true").CombinedOutput(); err != nil {
		h.UsernsProbe = strings.TrimSpace(string(out) + " " + err.Error())
	}
	if u, err := FindUplink(uplink); err != nil {
		h.UplinkErr = err.Error()
	} else {
		h.Uplink = u
	}
	gatherNetbird(ctx, h, netbirdBin)
	if pastaBin == "" {
		pastaBin = "pasta"
	}
	if p, err := exec.LookPath(pastaBin); err != nil {
		h.PastaErr = err.Error()
	} else {
		h.PastaPath = p
	}
	return h
}

func gatherNetbird(ctx context.Context, h *Host, bin string) {
	if bin == "" {
		bin = "netbird"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		h.NetbirdErr = err.Error()
		return
	}
	h.NetbirdPath = path
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		h.NetbirdErr = "netbird version: " + err.Error()
		return
	}
	h.NetbirdVersion = strings.TrimSpace(string(out))
}
