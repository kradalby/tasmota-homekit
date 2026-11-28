{
  description = "Tasmota HomeKit Bridge - Control Tasmota plugs via HomeKit";

  # Inputs are tack pins (.tack/pins.toml); `tack update` moves them.
  outputs =
    { self, ... }@args:
    let
      inputs = (import ./.tack) { overrides = args.tackOverrides or { }; };
      inherit (inputs) nixpkgs flake-utils kranix;
      # Rebuild the Go dev tools against the latest Go so the formatter and
      # linters can parse the language version go.mod targets. A gofumpt built
      # against an older Go rejects newer syntax outright, and goimports ships
      # wrapped with a `go` on PATH that must be at least the go.mod directive
      # or GOTOOLCHAIN=auto tries to fetch a toolchain from inside the
      # network-less treefmt sandbox.
      goToolsOverlay = _: prev: {
        gofumpt = prev.gofumpt.override { buildGoModule = prev.buildGoLatestModule; };
        gotools = prev.gotools.override {
          buildGoModule = prev.buildGoLatestModule;
          go = prev.go_latest;
        };
      };
    in
    # eachDefaultSystem still lists x86_64-darwin, which nixpkgs 26.11 dropped:
    # evaluating any output for it throws.
    flake-utils.lib.eachSystem [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ] (
      system:
      let
        pkgs = import nixpkgs {
          inherit system;
          overlays = [ goToolsOverlay ];
        };

        go = pkgs.go_latest;

        kn = kranix.lib;
        common = {
          inherit pkgs;
          root = ./.;
          pname = "tasmota-homekit";
          version = self.rev or "dev";
          vendorHash = "sha256-D/K6Lrq1DiyREqkOo7S27wJcLznGd+J6iEl15oWqPNg=";
          goPkg = go;
          embedDirs = [ ./assets ];
          # main_test.go reads this fixture by relative path.
          extraSrc = [ ./plugs.hujson.example ];
        };

      in
      {
        # Development shell
        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            go
            golangci-lint
            gopls
            gotools
            gofumpt
            go-tools
            delve

            # Nix tooling
            nixfmt

            # Pre-commit hooks
            prek
            prettier

            # Useful utilities
            git
            gnumake
          ];
        };

        # Package definition
        packages.default = kn.goBuild common;

        formatter = kn.formatter common;

        # Alias for the package
        packages.tasmota-homekit = self.packages.${system}.default;

        apps = {
          test = {
            type = "app";
            meta.description = "Run go test";
            program = toString (
              pkgs.writeShellScript "test" ''
                set -euo pipefail
                echo "Running go test ./..."
                ${go}/bin/go test -v ./...
              ''
            );
          };

          lint = {
            type = "app";
            meta.description = "Run golangci-lint";
            program = toString (
              pkgs.writeShellScript "lint" ''
                set -euo pipefail
                echo "Running golangci-lint..."
                ${pkgs.golangci-lint}/bin/golangci-lint run ./...
              ''
            );
          };

          test-race = {
            type = "app";
            meta.description = "Run go test with the race detector";
            program = toString (
              pkgs.writeShellScript "test-race" ''
                set -euo pipefail
                echo "Running go test -race ./..."
                ${go}/bin/go test -race ./...
              ''
            );
          };

          coverage = {
            type = "app";
            meta.description = "Generate an HTML coverage report";
            program = toString (
              pkgs.writeShellScript "coverage" ''
                set -euo pipefail
                echo "Generating coverage report..."
                ${go}/bin/go test -coverprofile=coverage.out ./...
                ${go}/bin/go tool cover -html=coverage.out -o coverage.html
                echo "Coverage report written to coverage.html"
              ''
            );
          };
        };

        checks = {
          build = kn.goBuild common;
          gotest = kn.goTest common;
          golangci-lint = kn.goLint common;
          formatting = kn.goFormat common;
        }
        // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          module-test = import ./nix/test.nix { inherit pkgs system self; };
        };
      }
    )
    // {
      nixosModules.default = import ./nix/module.nix;
      overlays.default = final: prev: {
        tasmota-homekit = self.packages.${final.stdenv.hostPlatform.system}.default;
      };
    };
}
