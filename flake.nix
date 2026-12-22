{
  description = "birdmux: run several NetBird profiles at once, each in its own rootless network namespace";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      lib = nixpkgs.lib;
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAll = f: lib.genAttrs systems (s: f nixpkgs.legacyPackages.${s});
      version = "0.1.0+${self.shortRev or self.dirtyShortRev or "unknown"}";
      mkBirdmux = pkgs: pkgs.callPackage ./nix/package.nix {
        inherit version;
        src = lib.cleanSource self;
      };
    in
    {
      packages = forAll (pkgs: rec {
        birdmux = mkBirdmux pkgs;
        default = birdmux;
      });

      overlays.default = final: _prev: { birdmux = mkBirdmux final; };

      nixosModules.birdmux = { pkgs, ... }: {
        imports = [ ./nix/module.nix ];
        programs.birdmux.package = lib.mkDefault self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      };
      nixosModules.default = self.nixosModules.birdmux;

      devShells = forAll (pkgs: {
        default = pkgs.mkShell {
          packages = with pkgs; [ go gopls gotools go-tools passt ];
        };
      });

      checks = forAll (pkgs: {
        package = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      });
    };
}
