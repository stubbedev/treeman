{
  perSystem = { go, lib, pkgs, ... }:
    let
      version = "2.5.138";
      treeman = pkgs.buildGoModule.override { inherit go; } {
        pname = "treeman";
        inherit version;
        src = lib.fileset.toSource {
          root = ../.;
          fileset = lib.fileset.difference (lib.fileset.gitTracked ../.) (
            lib.fileset.unions [
              ../flake.nix
              ../flake.lock
              ../nix
            ]
          );
        };
        # buildGoModule fetches Go deps through the module proxy and
        # hashes the resulting vendor tree; `vendorHash` pins that
        # hash so the sandboxed build is reproducible. Bump after
        # any `go get` / `go mod tidy` that changes go.sum — `nix
        # build` will print the expected hash on mismatch.
        # go-sum: ff76a5f72c74bddb09be5c9ceaab7b89cde88240e78849224ea21e6e76271c8e
        vendorHash = "sha256-F3hZ4Q8JqmeVoBWwhgbunpSIQT4YokNpSGWkuGztmEY=";
        # subPackages also scopes the default checkPhase — `go test`
        # only runs against these two paths (neither has test files),
        # so `nix build` / `nix profile install` finishes the check
        # phase in milliseconds instead of running the full unit
        # suite (let alone the docker-backed e2e suite, which is
        # `//go:build e2e`-gated and would fail in the sandbox).
        # DO NOT remove subPackages without also setting
        # `doCheck = false` — otherwise install will start running
        # internal/* tests against an empty sandboxed environment.
        subPackages = [ "cmd/treeman" "cmd/treemand" ];
        ldflags = [
          "-s"
          "-w"
          "-X github.com/stubbedev/treeman/internal/version.Version=${version}"
        ];
        doCheck = true;
      };
    in
    {
      packages = {
        default = treeman;
        treeman = treeman;
        treemand = treeman; # same derivation; subPackages covers both binaries
      };

      apps.default = {
        type = "app";
        program = lib.getExe' treeman "treeman";
      };

      checks.build = treeman;
    };
}
