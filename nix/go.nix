{ go_1_27, fetchurl }:
# Keep the pinned Nix environment while taking current Go 1.27 fixes.
go_1_27.overrideAttrs {
  version = "1.27.5";
  src = fetchurl {
    url = "https://go.dev/dl/go1.27.5.src.tar.gz";
    hash = "sha256-cri6xmlmaxpycG8HA7q/iTbzFhg6/UzcR5rbKlmzR3k=";
  };
}
