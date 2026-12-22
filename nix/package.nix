{ lib
, buildGoModule
, passt
, version ? "dev"
, src
}:

buildGoModule {
  pname = "birdmux";
  inherit version src;

  vendorHash = "sha256-7oyt+KjVcZbJe+8Um1dsKZv5QKHlU5NZn8XXWB4KAHM=";

  subPackages = [ "cmd/birdmux" ];
  env.CGO_ENABLED = 0;

  ldflags = [
    "-s"
    "-w"
    "-X github.com/nnnc-org/birdmux/internal/cli.Version=${version}"
    # pasta (from passt) connects each namespace to the network.
    "-X github.com/nnnc-org/birdmux/internal/cli.DefaultPasta=${passt}/bin/pasta"
  ];

  meta = {
    description = "Run several NetBird profiles at once, each in its own rootless network namespace";
    homepage = "https://github.com/nnnc-org/birdmux";
    license = lib.licenses.mit;
    platforms = lib.platforms.linux;
    mainProgram = "birdmux";
  };
}
