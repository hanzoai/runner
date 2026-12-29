# SHA256 of the xz components from the 2026-11-27 Rust 1.100.1 release
# manifest. Keep compiler, Cargo, Clippy, rustfmt and target libraries in sync.
{ lib, stdenv, fetchurl, autoPatchelfHook, zlib }:
let
  version = "1.100.1";
  host = stdenv.hostPlatform.config;
  hashes = {
    rustc = {
      x86_64-unknown-linux-gnu = "e8e8f0a79da23a7526aea34f2da59e96ea8f51e4ef5e5a3831f71f41e63a495e";
      aarch64-unknown-linux-gnu = "1c195c642704e29d908f784e4df6b3fd90bc792f8ac8a1b222b1dfa36c8f9e40";
    };
    cargo = {
      x86_64-unknown-linux-gnu = "f0a81f7ea2e3238e85fadb3b9f5bc03111ed368697a04dd350567f6ed836d638";
      aarch64-unknown-linux-gnu = "c1996df187de68a3b637a211424ad17988c78eed483199067333081f38989ee9";
    };
    clippy = {
      x86_64-unknown-linux-gnu = "b52b5e99cefde12a46f861c39f335a4fc441e5c56bddf1f4884536ebf29a6fd7";
      aarch64-unknown-linux-gnu = "36a39a923464d01444ec50b61704abbeefff2f226ad1b0b12e3081f6852aad9c";
    };
    rustfmt = {
      x86_64-unknown-linux-gnu = "26c96dbf9253c9be9c340233d91ca9e385095335fd8a97a2698373e188620461";
      aarch64-unknown-linux-gnu = "c6a64e6b7fd254fb1aa30c64dc41df583f55a3366f42831b1a2d3103701eeea4";
    };
    rust-std = {
      x86_64-unknown-linux-gnu = "27c6ff8ce7d6a968dc98c74e0c214a92a1e7b61d7c2b027189040bc649a4bdc1";
      aarch64-unknown-linux-gnu = "0d3133492cb063e54073458f05dc59d7ec05a944f6942f47854b6aef74b6ec26";
      x86_64-pc-windows-gnu = "3a0f58898d137dd68c8cfc3533989914420d7f4135cde62fbefec2d9a83058d6";
      x86_64-apple-darwin = "c3e882195d02fc6af0444a67e2929431f041d867ca1018a853acb61052108c4c";
      aarch64-apple-darwin = "8095a1b29a4ea8cc9233515a47aacc7708c2ff79a5b9b914242ce4dff1627b84";
    };
  };
  targets = [ host "x86_64-pc-windows-gnu" "x86_64-apple-darwin" "aarch64-apple-darwin" ];
  unpack = component: target:
    let
      name = "${component}-${version}-${target}";
      archive = fetchurl {
        url = "https://static.rust-lang.org/dist/2026-11-27/${name}.tar.xz";
        sha256 = hashes.${component}.${target};
      };
      dir =
        if component == "rust-std" then "rust-std-${target}"
        else if lib.elem component [ "clippy" "rustfmt" ] then "${component}-preview"
        else component;
    in ''
      tar -xJf ${archive} -C "$out" --strip-components=2 "${name}/${dir}"
    '';
in
stdenv.mkDerivation {
  pname = "runner-rust";
  inherit version;
  passthru = { inherit targets host; };
  dontUnpack = true;
  dontStrip = true;
  # Resolve the GNU loader, libgcc_s and libz in the immutable runtime
  # closure. A scratch image has no system-wide linker cache.
  nativeBuildInputs = [ autoPatchelfHook ];
  buildInputs = [ stdenv.cc.cc.lib zlib ];
  installPhase = ''
    mkdir -p "$out"
    ${unpack "rustc" host}
    ${unpack "cargo" host}
    ${unpack "clippy" host}
    ${unpack "rustfmt" host}
    ${lib.concatMapStringsSep "\n" (unpack "rust-std") targets}
  '';
}
