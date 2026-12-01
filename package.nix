# callPackage-style, so `.override { buildGoModule = …; }` swaps the Go.
{
  lib,
  buildGoModule,
}:
buildGoModule (finalAttrs: {
  pname = "tasmota-homekit";
  version = "0-unstable-2026-12-01";
  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.unions [
      ./go.mod
      ./go.sum
      ./assets
      ./testdata
      # main_test.go reads this fixture by relative path.
      ./plugs.hujson.example
      (lib.fileset.fileFilter (f: f.hasExt "go") ./.)
    ];
  };
  vendorHash = "sha256-4ix5HtNIvqsoCmTxoC0XIU8oAkv8wkSsS+oVP1TSKqw=";
  ldflags = [ "-X github.com/kradalby/tasmota-homekit.version=${finalAttrs.version}" ];
  meta.mainProgram = "tasmota-homekit";
})
