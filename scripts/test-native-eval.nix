# Exercise the real, locked packages without evaluating an external flake,
# building an image, connecting to a registry, or trusting fixture inputs.
{ source }:
let
  nixpkgs = { outPath = source; lib = import (source + "/lib"); };
  rev = "1111111111111111111111111111111111111111";
  hash = builtins.hashString "sha256" "fixture";
  self = (import ../flake.nix).outputs { inherit self nixpkgs; } // { inherit rev; };
  fixture = {
    arch = "amd64";
    runnerRevision = rev;
    cliRevision = rev;
    spaRevision = rev;
    runnerSha256 = hash;
    cliSha256 = hash;
    spaSha256 = hash;
    goNarSha256 = hash;
  };
  candidate = system: inputs: self.lib.nativeRunner { inherit system inputs; };
  valid = system: arch:
    let
      inputs = fixture // { inherit arch; };
      drv = candidate system inputs;
      bun = self.packages.${system}.runnerBun;
      bunArch = if arch == "amd64" then "x64-baseline" else "aarch64";
      fixed = part: mode:
        part.outputHashMode == mode && part.outputHash == hash && !part.allowSubstitutes;
    in
    drv.system == system && drv.arch == arch && drv.revision == rev
    && drv.inputsHash == builtins.hashString "sha256" (builtins.toJSON inputs)
    && !drv.allowSubstitutes && drv.preferLocalBuild
    && builtins.all (part: fixed part "flat") [ drv.runnerBin drv.cliBin drv.spaBin ]
    && bun.version == "1.3.9"
    && builtins.attrNames bun.sources == [ "aarch64-linux" "x86_64-linux" ]
    && bun.src.outPath == bun.sources.${system}.outPath
    && bun.src.name == "bun-linux-${bunArch}.zip"
    && fixed drv.goTree "recursive"
    && drv.goTree.name == "runner-${drv.version}-${arch}-go-1.27.5"
    && builtins.stringLength drv.outPath > 0;
  refused = changes:
    !(builtins.tryEval (candidate "x86_64-linux" (fixture // changes)).outPath).success;
in
assert valid "x86_64-linux" "amd64";
assert valid "aarch64-linux" "arm64";
assert builtins.all refused [
  { arch = "arm64"; }
  { runnerRevision = "2222222222222222222222222222222222222222"; }
  { spaRevision = "main"; }
  { cliRevision = "latest"; }
  { runnerSha256 = "missing"; }
  { goNarSha256 = "missing"; }
  { extra = "unsupported"; }
];
true
