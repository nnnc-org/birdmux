# birdmux

Run several [NetBird](https://netbird.io) profiles at the same time on one
Linux machine, without root.

Your normal `netbird.service` keeps running as it is. Each extra profile gets
its own NetBird daemon inside its own network namespace. From there you can:

- run commands in it: `birdmux exec client -- ssh build01`
- open a shell or a separate browser that uses it: `birdmux shell client`,
  `birdmux browser client`
- point any app at a SOCKS5 proxy that leaves through it:
  `socks5h://127.0.0.1:1081`

> [!WARNING]
> **birdmux is an internal tool, shared as-is, with no guaranteed support.**
> It is built for, and tested on, the author's own machines. It may change or
> break without notice, it leans on NetBird internals that can change between
> releases, and issues or pull requests may go unanswered. Use it if it helps;
> read the code before you trust it with anything important.

## How it works

```
birdmux run client                     (you, no root)
├── pasta                              user-mode networking for the namespace;
│                                      its sockets are bound to your uplink
└── birdmux internal ns-init           user + network + mount namespace
    ├── netbird service run            the profile's NetBird daemon (own wt0)
    ├── SOCKS5 proxy                   listening on a socket opened on the host
    ├── control socket                 exec / shell / browser / login
    └── your commands                  nested namespace, mapped back to your uid
```

- **No root.** Unprivileged user namespaces give birdmux root over its own
  namespaces only. NetBird runs as root *in there*; it needs to, because it
  only marks its own control-plane connections when it is root. Without the
  marks, a network that routes NetBird's own management server swallows them.
  Your commands run in a nested namespace as your own user, with no
  capabilities.
- **Traffic bypasses the host's VPNs.** [pasta](https://passt.top) carries the
  namespace's traffic through ordinary sockets on the host, bound to your
  physical uplink: the interface of the main routing table's default route.
  A NetBird or Tailscale exit node on the host therefore does not capture
  it. When the uplink changes, for example Ethernet to Wi-Fi, pasta is
  restarted on the new one.
- **DNS stays inside.** The namespace has a private `/etc`, an overlay on the
  host's. NetBird manages its `resolv.conf` there and points it at its own
  resolver. The host's systemd-resolved, nscd and D-Bus are hidden from the
  namespace, so lookups cannot leak back to the host.
- **Nothing is published by accident.** pasta forwards exactly one port: the
  profile's WireGuard UDP port (see [Direct connections](#direct-connections)).
  The proxy listens on a socket that birdmux opens on the host and hands to
  the namespace. During login, NetBird's SSO callback is relayed the same
  way.

## Requirements

- Linux with unprivileged user namespaces enabled. This is the default on
  NixOS and most distributions; `birdmux doctor` checks it.
- The NetBird client (`netbird`). birdmux talks to NetBird's daemon API,
  which is internal to NetBird; it is tested with 0.82 and 0.83.
- pasta, from the `passt` package. The Nix package brings its own.
- A systemd user session, for `birdmux up`. `birdmux run` works without one.
- Optional: the `wireguard` kernel module loaded at boot. A user namespace
  cannot load modules, and without it NetBird falls back to userspace
  WireGuard, which is slower. If netbird.service already runs, the module is
  loaded.

birdmux never needs `sudo`, so there is no sudoers rule to set up.

## Install

### NixOS (flake)

```nix
{
  inputs.birdmux.url = "github:nnnc-org/birdmux";

  outputs = { nixpkgs, birdmux, ... }: {
    nixosConfigurations.myhost = nixpkgs.lib.nixosSystem {
      system = "x86_64-linux";
      modules = [
        birdmux.nixosModules.default
        {
          programs.birdmux = {
            enable = true;
            # Optional system-wide config (/etc/birdmux/config.toml); a user's
            # ~/.config/birdmux/config.toml takes precedence.
            settings = {
              profile.work.mode = "host";
              profile.client = {
                mode = "namespace";
                management_url = "https://netbird.client.example";
              };
              proxy = [ { profile = "client"; listen = "127.0.0.1:1081"; } ];
            };
          };
        }
      ];
    };
  };
}
```

The module installs birdmux, writes `/etc/birdmux/config.toml` from `settings`
if you set any, and loads the `wireguard` and `tun` modules at boot (disable
with `loadKernelModules = false`). With `openFirewall = true` it also opens
the WireGuard port of every namespace profile in `settings`.

The flake also has `packages.<system>.default` and `overlays.default`, which
adds `pkgs.birdmux`, for home-manager or `nix profile install`. To try it
without installing anything:

```sh
nix run github:nnnc-org/birdmux -- doctor
```

### From source

```sh
CGO_ENABLED=0 go build -o birdmux ./cmd/birdmux
```

Then install pasta (`passt`) from your distribution.

## Configure

`~/.config/birdmux/config.toml`, falling back to `/etc/birdmux/config.toml`.
`birdmux config example` prints an annotated example.

```toml
# The normal netbird.service: birdmux only reads it.
[profile.work]
mode = "host"

# Another NetBird peer, in its own namespace.
[profile.client]
mode           = "namespace"
management_url = "https://netbird.client.example"   # default: api.netbird.io
# wireguard_port = 51821                              # default: 51821, 51822, ... by name

# Optional SOCKS5 proxy into the profile. Loopback only: it has no auth.
[[proxy]]
profile = "client"
listen  = "127.0.0.1:1081"
```

Settings under `[defaults]`:

| Key | Default | |
|---|---|---|
| `uplink` | interface of the main table's default route | Where namespace traffic leaves. |
| `upstream_dns` | the uplink's DNS servers (from systemd-resolved) | Upstream servers for names NetBird does not own. |
| `netbird_binary` | `netbird` on `$PATH` | |
| `pasta_binary` | the packaged pasta, else `pasta` on `$PATH` | |
| `browser` | `firefox` | What `birdmux browser` starts. |

`birdmux config check` validates the file.

## Use

```sh
birdmux doctor                  # is this machine ready?
birdmux up client               # start the profile (a systemd user service)
birdmux login client            # register / connect; SSO in your browser
birdmux status                  # every profile, the host's included
```

The first `login` registers a new peer with the profile's management server.
In a desktop session it opens your normal browser and relays the
`http://localhost` callback into the namespace. Over SSH, or with
`--device-code`, it prints a link and a code that you can open on any device.
`--setup-key-file FILE` registers with a setup key instead, and
`--management-url URL` overrides the config.

Then:

```sh
birdmux exec client -- curl https://intranet.client.example
birdmux shell client            # $SHELL inside; $BIRDMUX_PROFILE is set
birdmux browser client          # separate Firefox/Chromium instance and profile
birdmux netbird client -- status -d       # any netbird CLI command, aimed at this profile
birdmux down client
```

`exec` passes your terminal, signals, working directory, environment and exit
status through. `birdmux run client` runs a profile in the foreground with its
logs on stderr, which is handy for debugging. Under `up`, the logs are at
`journalctl --user -u birdmux-client`.

### The SOCKS5 proxy

With a `[[proxy]]` entry, the profile's proxy listens on the host while the
profile runs. Use it with remote DNS (`socks5h`), so names resolve through
the profile's NetBird DNS:

```sh
curl --socks5-hostname 127.0.0.1:1081 https://intranet.client.example
```

In Firefox, use a per-site proxy extension such as FoxyProxy or Container
Proxy for the profile's domains and networks, with *Proxy DNS when using SOCKS
v5* enabled. Firefox's own proxy setting sends everything through it.

### Direct connections

NetBird prefers direct (peer-to-peer) WireGuard connections and falls back
to its relays. Each namespace profile gets its own WireGuard port,
`wireguard_port` or 51821, 51822, ... by profile name (51820 is left to
`netbird.service`). pasta forwards that one UDP port from the host into the
namespace, using the same number on both sides, so WireGuard and NAT
traversal leave from the host port peers can reach. `birdmux status` shows the
port and how many peers are connected p2p or relayed (`birdmux netbird
<profile> -- status -d` lists each peer's connection type).

- Direct connections need NAT traversal to work from both ends. If this
  machine's firewall blocks unsolicited UDP, open the port
  (`programs.birdmux.openFirewall = true` on NixOS) so peers can start
  connections too.
- A peer on a multi-homed host must answer from the address it was
  contacted on. NetBird's kernel mode replies through a raw socket, with
  the source address the kernel picks; if that is a different (say,
  private) address than the one peers use, the replies are dropped and the
  peer stays relayed. Fix it on that host, for example by source-NATing its
  WireGuard port to its public address.
- Changing a profile's port takes effect when the profile restarts.

### Keeping profiles up

`birdmux up` starts a transient systemd **user** service. It stops when you
log out completely, unless lingering is enabled for your user:

```sh
loginctl enable-linger "$USER"        # or users.users.<name>.linger = true on NixOS
```

## Limitations

- **Inside a profile, only your own user is mapped.** Files owned by other
  users show as `nobody`, and `sudo` does not work there. X11 clients that
  use the abstract socket cannot reach the display; Wayland and
  filesystem-socket X11 are fine. birdmux gives the namespace its own copy
  of the system `ssh_config` (and the files it includes), because ssh refuses
  config files owned by "nobody"; it is refreshed when the profile restarts.
- **The host profile is read-only.** birdmux never starts, stops or
  reconfigures `netbird.service`.
- **The profile's NetBird identity is a file you own,** at
  `~/.local/state/birdmux/<profile>/netbird/`. Anything running as your user
  can read it, and can enter your profiles.
- **NetBird is not designed for this.** Things like its SSH config
  integration fail harmlessly inside the namespace, and a future NetBird
  release may need changes in birdmux.

## Development

```sh
nix develop                 # go, gopls, passt
go test ./...
go build -o bin/birdmux ./cmd/birdmux
nix build                   # the package, with tests
```

## License

[MIT](LICENSE)
