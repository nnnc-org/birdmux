package config

// Example is printed by `birdmux config example`; the tests parse it.
const Example = `# /etc/birdmux/config.toml

[defaults]
veth_pool     = "10.231.0.0/16" # one /30 per namespace profile
table         = 7300            # routing table birdmux owns
rule_priority = 100             # birdmux's ip rules: 100 and 101, before NetBird's 105/110
# netbird_binary = "/run/current-system/sw/bin/netbird"
# browser       = "firefox"       # what "birdmux browser" runs; or chromium, brave, ...

# The normal netbird.service. birdmux only reads it; it never starts,
# stops or reconfigures it.
[profile.work]
mode = "host"
# socket = "unix:///var/run/netbird/sock"

# A second NetBird running in its own network namespace.
[profile.client]
mode           = "namespace"
source         = "new"          # fresh peer; or "adopt:<user>/<profile>" to move an existing one
management_url = "https://api.netbird.io:443"
expose_to_host = true           # make its routes and DNS usable from normal apps
auto_routes    = true           # import the networks its management server offers
dns_domains    = ["client.internal"]
autostart      = true

# Explicit routes win over auto-imported ones and settle overlaps.
[[route]]
to  = "10.50.0.0/16"
via = "client"

[[dns]]
domain = "corp.client.example"
via    = "client"

# A SOCKS5 proxy whose connections leave from inside the namespace.
[[proxy]]
profile = "client"
listen  = "127.0.0.1:1081"
`
