{
  description = "Tasmota HomeKit Bridge - Control Tasmota plugs via HomeKit";

  # Pins live in .tack/pins.toml; `tack update` moves them. These placeholders
  # only let a plain flake `follows` a pin (manic-systems/tack#260).
  inputs = {
    empty = {
      url = "file+https://raw.githubusercontent.com/NixOS/nixpkgs/619c39f6eac5d1ed6b8f073a9414baf7034b2356/nixos/tests/empty-file";
      flake = false;
    };
    nixpkgs.follows = "empty";
    go.follows = "empty";
    flake-utils.follows = "empty";
  };

  outputs =
    { self, ... }@args:
    let
      inputs = (import ./.tack) {
        overrides = args.tackOverrides or { };
        flakeInputs = args;
      };
      inherit (inputs) nixpkgs flake-utils kranix;
      kn = kranix.lib;
      # The one build, on whichever nixpkgs it is given, so the overlay,
      # packages, module default and checks are one derivation.
      callApp = pkgs: kn.callGoApp pkgs inputs.go ./package.nix { };
      common = {
        root = ./.;
        pname = "tasmota-homekit";
        # nixpkgs lags Go releases; kranix builds Go and the tools from this.
        goSource = inputs.go;
        embedDirs = [ ./assets ];
      };
    in
    # eachDefaultSystem still lists x86_64-darwin, which nixpkgs 26.11 dropped:
    # evaluating any output for it throws.
    flake-utils.lib.eachSystem [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ] (
      system:
      let
        pkgs = nixpkgs.legacyPackages.${system};
        package = callApp pkgs;
        c = common // {
          inherit pkgs package;
          inherit (package) vendorHash;
        };
        tools = kn.goDevTools c;
        inherit (tools) go;
      in
      {
        # Development shell
        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            tools.go
            tools.golangci-lint
            tools.gopls
            tools.gotools
            tools.gofumpt
            tools.go-tools
            tools.delve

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

        packages.default = package;

        formatter = kn.formatter c;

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
                ${tools.golangci-lint}/bin/golangci-lint run ./...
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
          build = package;
          golangci-lint = kn.goLint c;
          formatting = kn.goFormat c;
        }
        // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          module-test = import ./nix/test.nix { inherit pkgs self; };
        };
      }
    )
    // {
      nixosModules.default = import ./nix/module.nix callApp;
      overlays.default = final: _: { tasmota-homekit = callApp final; };
    };
}
