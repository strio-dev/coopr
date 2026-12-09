{
  pkgs,
  nix2container,
  coopr,
  exporter ? pkgs.callPackage ./exporter.nix {
    go_1_27 = pkgs.callPackage ./go.nix { };
  },
}:
import ./build-image.nix {
  inherit
    pkgs
    nix2container
    coopr
    exporter
    ;
  artifact = "component";
}
