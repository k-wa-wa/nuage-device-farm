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
        # go.mod の変更に追従できるよう vendorHash は仮値（初回 nix build 時に差し替える）
        commonSrc = pkgs.lib.cleanSource self;
        dfarm = pkgs.buildGoModule {
          pname = "dfarm";
          version = "0.1.0";
          src = commonSrc;
          subPackages = [ "cmd/dfarm" ];
          vendorHash = pkgs.lib.fakeHash;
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
          vendorHash = pkgs.lib.fakeHash;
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
