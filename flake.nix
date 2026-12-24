{
  description = "tigerAgent development environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = {
    self,
    nixpkgs,
    flake-utils,
  }:
    flake-utils.lib.eachDefaultSystem (
      system: let
        pkgs = nixpkgs.legacyPackages.${system};
      in {
        devShells.default = pkgs.mkShell {
          buildInputs = with pkgs; [
            go_1_26

            gopls
            golangci-lint
            gofumpt
            go-task
            delve

            git
            gh
            svu
            sqlc
          ];

          shellHook = ''
            export CGO_ENABLED=0
          '';
        };
      }
    );
}
