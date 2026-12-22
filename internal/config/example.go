package config

// Example is printed by "birdmux config example"; the tests parse it.
const Example = `# ~/.config/birdmux/config.toml (or /etc/birdmux/config.toml)

[defaults]
# netbird_binary = "netbird"      # default: found on $PATH
# pasta_binary   = "pasta"        # default: the packaged pasta, else $PATH ("passt")
# uplink         = "eno1"         # where namespace traffic leaves; default:
#                                 # the main table's default route, which skips
#                                 # VPN exit nodes on the host
# upstream_dns   = ["192.0.2.53"] # default: the uplink's DNS servers
# browser        = "firefox"      # what "birdmux browser" runs

# The normal netbird.service. birdmux only reads it; it never starts,
# stops or reconfigures it.
[profile.work]
mode = "host"
# socket = "unix:///var/run/netbird/sock"

# A second NetBird, run by you (no root) in its own namespace.
[profile.client]
mode           = "namespace"
# management_url = "https://netbird.example.com" # default: NetBird's api.netbird.io
# wireguard_port = 51821  # default: 51821, 51822, ... by name; pasta forwards it
#                         # from the host so peers can connect directly

# A SOCKS5 proxy whose connections leave from inside the namespace. Point a
# browser at it with "remote DNS" on (socks5h) so names resolve there too.
[[proxy]]
profile = "client"
listen  = "127.0.0.1:1081"
`
