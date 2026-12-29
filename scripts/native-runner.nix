# Trusted Factory inputs only. No git checkout, caller-supplied command,
# network access, credential, or registry publication in this derivation.
{ pkgs, runnerEnv, version, inputs }:
let
  arch = pkgs.stdenv.hostPlatform.go.GOARCH;
  fixed = name: hashMode: hash:
    assert builtins.match "[0-9a-f]{64}" hash != null;
    pkgs.requireFile {
      name = "runner-${version}-${arch}-${name}";
      inherit hashMode;
      sha256 = hash;
      message = "Missing approved native Factory artifact for ${name} on ${arch}";
    };
  closure = pkgs.closureInfo { rootPaths = [ runnerEnv ]; };
  commit = x: builtins.match "[0-9a-f]{40}" x != null;
in
assert version == "1.0.5";
assert builtins.attrNames inputs == [
  "arch" "cliRevision" "cliSha256" "goNarSha256" "runnerRevision" "runnerSha256" "spaRevision" "spaSha256"
];
assert pkgs.stdenv.buildPlatform.system == pkgs.stdenv.hostPlatform.system;
assert builtins.elem arch [ "amd64" "arm64" ] && inputs.arch == arch;
assert builtins.all commit [ inputs.runnerRevision inputs.spaRevision inputs.cliRevision ];
pkgs.runCommand "runner-${version}-${arch}-oci-candidate" {
  nativeBuildInputs = with pkgs; [ binutils gnutar gzip jq ];
  inherit runnerEnv arch version;
  paths = "${closure}/store-paths";
  runnerBin = fixed "runner" "flat" inputs.runnerSha256;
  spaBin = fixed "spa" "flat" inputs.spaSha256;
  cliBin = fixed "hanzo" "flat" inputs.cliSha256;
  goTree = fixed "go-1.27.1" "recursive" inputs.goNarSha256;
  revision = inputs.runnerRevision;
  inputsHash = builtins.hashString "sha256" (builtins.toJSON inputs);
  configFile = ./runner-config.json;
  allowSubstitutes = false;
  preferLocalBuild = true;
} ''
  test "$(dirname "$runnerEnv")" = /nix/store
  bash ${./assemble-runner.sh}
''
