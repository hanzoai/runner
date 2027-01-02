# SHA256 of the Bun release archives (the release's SHASUMS256.txt).
{ lib, stdenv, fetchurl, autoPatchelfHook, unzip, openssl }:
let
  version = "1.3.9";
  release = {
    x86_64-linux = {
      name = "bun-linux-x64";
      sha256 = "4680e80e44e32aa718560ceae85d22ecfbf2efb8f3641782e35e4b7efd65a1aa";
    };
    aarch64-linux = {
      name = "bun-linux-aarch64";
      sha256 = "a2c2862bcc1fd1c0b3a8dcdc8c7efb5e2acd871eb20ed2f17617884ede81c844";
    };
  }.${stdenv.hostPlatform.system};
in
stdenv.mkDerivation {
  pname = "runner-bun";
  inherit version;
  src = fetchurl {
    url = "https://github.com/oven-sh/bun/releases/download/bun-v${version}/${release.name}.zip";
    inherit (release) sha256;
  };
  nativeBuildInputs = [ unzip autoPatchelfHook ];
  buildInputs = [ openssl stdenv.cc.cc.lib ];
  dontStrip = true;
  installPhase = ''
    install -Dm755 bun "$out/bin/bun"
    ln -s bun "$out/bin/bunx"
  '';
}
