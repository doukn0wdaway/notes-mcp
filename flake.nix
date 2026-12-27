{
  description = "notes — one SQLite memory for all agents, over MCP";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ];
      forAll = f: nixpkgs.lib.genAttrs systems (s: f nixpkgs.legacyPackages.${s});
    in {
      packages = forAll (pkgs: {
        default = pkgs.buildGoModule {
          pname = "notesd";
          version = "0.1.0";
          src = ./.;
          subPackages = [ "cmd/notesd" ];
          vendorHash = "sha256-cdPRslyoWszMRM2Vh4NvDHpa2cZJVUcoiCDzDrFFyvc=";
          env.CGO_ENABLED = 0;
        };
      });

      devShells = forAll (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.go pkgs.gopls pkgs.sqlite ];
        };
      });
    };
}
