# Factory native runner candidate

This is an offline assembly step for runner 1.0.6. It produces one OCI layout on
one native Linux architecture. It is intentionally separate from the current
Dockerfile and release workflows. The older flake package named `runner`
contains the tool environment alone and is insufficient for release.

## Custody

Only the authorized Factory build service may provide the input record. Verify
repository, commit, architecture, approved source and pinned toolchain attestations
before staging artifacts. Resolve the Dockerfile's moving SPA and CLI refs once,
record immutable commits, then build from those commits. Do not pass job-supplied
paths, hooks, URLs, hashes or build arguments into this step.

Evaluate the clean, locked Git flake's `lib.nativeRunner` with `system` set to
`x86_64-linux` or `aarch64-linux` and `inputs` containing exactly the following
fields. The service must pre-stage the four fixed outputs in its isolated
Nix store. Missing artifacts stop the derivation. No remote fetching, manual
upload or substitution of those inputs is part of the recipe.

| Record field | Required value |
| --- | --- |
| arch | amd64 or arm64, matching system |
| runnerRevision | full clean flake Git revision |
| spaRevision, cliRevision | approved full revisions of hanzoai/spa and hanzoai/cli |
| runnerSha256 | flat digest of the native runner built as in Dockerfile, Go 1.27.5, CGO disabled |
| spaSha256 | flat digest of native SPA with the v1.4.13 version stamp |
| cliSha256 | flat digest of the native release hanzo binary built against this runnerEnv, with a locked Cargo graph |
| goNarSha256 | recursive NAR digest of the approved Go 1.27.5 tree |

All revisions and hashes are lowercase hexadecimal. Fixed-output names are
`runner-1.0.6-<arch>-<component>` with components `runner`, `spa`, `hanzo`,
`go-1.27.5`. The layout records the source revision, version and digest of
the Nix JSON input record. The digest binds bytes to the record. Factory
must independently authenticate that record. Keep build and push roles
separate. No push capability or signing key is required for assembly.

## Required gates before enabling publication

1. Run `sh scripts/test-runner.sh` for the actual initialization, PQ and
   credential tests. With Nix installed this also runs `bash scripts/test-native-eval.sh`.
   Each Linux image build runs it offline after the locked nixpkgs source has
   been staged in the isolated Nix store. This evaluates both
   native derivations with fixtures, checks fixed-output custody and rejects
   mismatched inputs without building or fetching.
   Run `bash scripts/test-native-runner.sh` on each native
   architecture for metadata parity, layer integrity and repeatability. The
   latter uses inert ELF fixtures and cannot qualify a real release.
2. Build twice from the same verified inputs on isolated native builders. Match
   the OCI manifest digests and verify their config, layer and closure bytes.
   Allow staging space for the closure copy, tar and compressed layout.
3. Start each candidate with its unchanged entrypoint in a disposable,
   networkless Hanzo VM using UID/GID 1000. Override only the image command
   with `sh /checks/test-native-image.sh` and mount that script, `test-vm-tools.sh`,
   `test-bun.sh`, `test-postgres.sh` and `test-rust.sh` read-only in `/checks`.
   No production identities. Verify native Go, Rust, Bun and Node execution
   and the existing broker/PQ tests.
4. Require both platforms, provenance, SBOM, the existing release authorization
   and registry read-back through Factory before approving any release.
   Until those checks exist in the service this layout is a candidate only.

## One-shot runner compilation

The first fixed input can be produced offline with
`scripts/build-native-runner-bin.sh`. Factory must verify the archive and the
declared image first. Mount a complete, trusted local Git snapshot, the
verified Go 1.27.5 distribution and its module cache read-only. Use only trusted
tools on PATH. Pin the worker script in the builder image, never from job input.
Give the worker a fresh private working directory, no network, credentials,
host access or service-account token. The worker does not authenticate its
caller, source provenance, toolchain or cache.

Run the following from that working directory on each native architecture.
All paths and the full commit must come from the authorized build service.

```sh
PATH=/tools/go/bin:/usr/bin:/bin GOMODCACHE=/inputs/go-mod \
  bash /tools/build-native-runner-bin.sh /inputs/runner.git "$verifiedCommit"
```

This compiles only the Dockerfile's runner source set. It suppresses ambient
Git build stamping to match Docker's checkout-free build directory. Reproduce
in a second clean worker, compare the binary bytes and independently verify
their digest before staging. Neither the output nor its printed digest is
release authorization.

The intended Cloud entry point is a suspended, bounded `createBuildJob` for
each native architecture under existing Factory admission and dispatch.
Select the fixed recipe only after the archived-head, image, tier and quota
checks. Require the exact runner repository and image, both platforms, no
recipe overrides and no job-supplied build arguments. Use the existing VM
isolation, deadline and cleanup rules with zero CPU and memory requests.
Do not use a push-enabled BuildKit pod. This step still requires an approved
input mount and a per-build result handoff to a separate verifier. It does
not join images, push, sign or deploy anything.
