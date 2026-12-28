{
  description = "nuage-device-farm - 実機・常設デバイスの予約・貸出・中継基盤";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs =
    {
      self,
      nixpkgs,
      flake-utils,
    }:
    let
      supportedSystems = [
        "x86_64-linux"
        "aarch64-darwin"
        "x86_64-darwin"
      ];
    in
    flake-utils.lib.eachSystem supportedSystems (
      system:
      let
        pkgs = import nixpkgs { inherit system; };
        commonSrc = pkgs.lib.cleanSource self;
        vendorHash = "sha256-6R+8rfi10QMz80rTpD7MsUl3QvDrERKTJuHXA8lZa4I=";
        dfarm = pkgs.buildGoModule {
          pname = "dfarm";
          version = "0.1.0";
          src = commonSrc;
          subPackages = [ "cmd/dfarm" ];
          inherit vendorHash;
          meta = with pkgs.lib; {
            description = "nuage-device-farm 利用者向け CLI";
            mainProgram = "dfarm";
          };
        };
        relay = pkgs.buildGoModule {
          pname = "device-farm-relay";
          version = "0.1.0";
          src = commonSrc;
          subPackages = [ "cmd/relay" ];
          inherit vendorHash;
          meta = with pkgs.lib; {
            description = "egress-gateway 上で動く TCP 中継役";
            mainProgram = "relay";
          };
        };
      in
      {
        packages = {
          inherit dfarm;
          default = dfarm;
        }
        // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          inherit relay;
        };

        devShells.default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.postgresql
            pkgs.bun
            pkgs.nodejs_24
            pkgs.kustomize
            pkgs.kubeconform
            pkgs.jq
          ];
        };
      }
    );
}
