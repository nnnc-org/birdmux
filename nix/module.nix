{ config, lib, pkgs, ... }:

let
  cfg = config.programs.birdmux;
  toml = pkgs.formats.toml { };

  # The WireGuard port of each namespace profile, as birdmux computes it:
  # wireguard_port, else 51821, 51822, ... by name (see config.WireguardPort).
  namespaceNames = lib.sort lib.lessThan (lib.attrNames (lib.filterAttrs (_: p: (p.mode or "") == "namespace") (cfg.settings.profile or { })));
  wireguardPorts = lib.imap1 (i: name: cfg.settings.profile.${name}.wireguard_port or (51820 + i)) namespaceNames;
in
{
  options.programs.birdmux = {
    enable = lib.mkEnableOption "birdmux, which runs extra NetBird profiles in rootless network namespaces";

    package = lib.mkOption {
      type = lib.types.package;
      description = "The birdmux package. The flake's module sets this to its own build.";
    };

    settings = lib.mkOption {
      type = toml.type;
      default = { };
      description = ''
        System-wide config, written to /etc/birdmux/config.toml. Each user's
        ~/.config/birdmux/config.toml, if present, is used instead. See
        `birdmux config example` for every key.
      '';
      example = lib.literalExpression ''
        {
          profile.work = { mode = "host"; };
          profile.client = {
            mode = "namespace";
            management_url = "https://netbird.client.example";
          };
          proxy = [ { profile = "client"; listen = "127.0.0.1:1081"; } ];
        }
      '';
    };

    openFirewall = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Open the WireGuard UDP port of every namespace profile in `settings`,
        so peers can start direct connections to this machine. Without it,
        direct connections still work when NAT traversal succeeds from this
        side; otherwise peers use NetBird's relays.
      '';
    };

    loadKernelModules = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = ''
        Load the wireguard and tun modules at boot. A user namespace cannot
        load kernel modules, and without wireguard NetBird falls back to the
        slower userspace implementation.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = config.security.allowUserNamespaces;
        message = "programs.birdmux needs security.allowUserNamespaces = true.";
      }
    ];

    environment.systemPackages = [ cfg.package ];
    environment.etc."birdmux/config.toml" = lib.mkIf (cfg.settings != { }) {
      source = toml.generate "birdmux.toml" cfg.settings;
    };
    boot.kernelModules = lib.mkIf cfg.loadKernelModules [ "wireguard" "tun" ];
    networking.firewall.allowedUDPPorts = lib.mkIf cfg.openFirewall wireguardPorts;
  };
}
