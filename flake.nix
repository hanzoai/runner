{
  description = "Hanzo OS Unified Native Runner (oci.hanzo.ai/hanzoai/runner) — reproducible Nix closure for CI, CD/GitOps, and Agentic Coding on hanzo-vm";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-25.05";
  };

  outputs = { self, nixpkgs }:
    let
      lib = nixpkgs.lib;
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forLinux = f: lib.genAttrs systems (system: f system (import nixpkgs { inherit system; }));
      version = lib.removeSuffix "\n" (builtins.readFile ./runner.version);
    in
    {
      packages = forLinux (system: pkgs:
        let
          inherit (pkgs) buildEnv runCommand writeTextDir;

          user = "sandbox";
          uid = "1000";
          gid = "1000";
          runnerCompatUid = "1001";
          home = "/home/${user}";
          rust = pkgs.callPackage ./scripts/rust-toolchain.nix { };
          bun = pkgs.callPackage ./scripts/bun.nix { };

          runnerPackages = (with pkgs; [
            bashInteractive
            coreutils
            findutils
            gnugrep
            gnused
            gawk
            diffutils
            patch
            gnutar
            gzip
            xz
            zstd
            curl
            wget
            cacert
            git
            openssh
            jq
            yq-go
            ripgrep
            fd
            tree
            less
            procps
            tini
            python3
            uv
            nodejs_22
            gcc
            gnumake
            bison
            flex
            zlib.dev
            cmake
            ninja
            perl
            (lib.lowPrio clang)
            (lib.getLib llvmPackages.libclang)
            pkg-config
            rust
            bun
            stdenv.cc.libc
            kubectl
            skopeo
            unzip
            zip
            rsync
          ])
          ++ lib.optional (pkgs ? pnpm) pkgs.pnpm
          ++ lib.optional (pkgs ? yarn) pkgs.yarn

          ++ lib.optional (pkgs ? lld) pkgs.lld
          ++ lib.optional (pkgs ? openssl) pkgs.openssl
          ++ lib.optional (pkgs ? openssl && pkgs.openssl ? dev) pkgs.openssl.dev
          ++ lib.optional (pkgs ? sqlite) pkgs.sqlite
          ++ lib.optional (pkgs ? sqlite && pkgs.sqlite ? dev) pkgs.sqlite.dev;

          hanzoRunnerInit = runCommand "hanzo-runner-init" { } ''
            mkdir -p "$out/bin" "$out/usr/local/bin"
            install -m 0755 ${./scripts/hanzo-runner-init.sh} "$out/bin/hanzo-runner-init"
            ln -s /bin/hanzo-runner-init "$out/usr/local/bin/hanzo-runner-init"
          '';

          passwd = writeTextDir "etc/passwd" ''
            root:x:0:0:root:/root:/bin/sh
            ${user}:x:${uid}:${gid}:sandbox:${home}:${pkgs.bashInteractive}/bin/bash
            runner:x:${runnerCompatUid}:${runnerCompatUid}:runner:${home}:${pkgs.bashInteractive}/bin/bash
            nobody:x:65534:65534:nobody:/:/bin/false
          '';

          group = writeTextDir "etc/group" ''
            root:x:0:
            ${user}:x:${gid}:
            runner:x:${runnerCompatUid}:
            nobody:x:65534:
          '';

          nsswitch = writeTextDir "etc/nsswitch.conf" ''
            passwd: files
            group: files
            shadow: files
            hosts: files dns
            networks: files
            protocols: files
            services: files
          '';

          hostsFile = writeTextDir "etc/hosts" ''
            127.0.0.1 localhost
            ::1 localhost
          '';

          osRelease = writeTextDir "etc/os-release" ''
            PRETTY_NAME="Hanzo OS Unified Runner ${version}"
            NAME="Hanzo OS"
            ID=hanzo
            VARIANT_ID=runner
            VERSION_ID="${version}"
            HOME_URL="https://hanzo.ai"
          '';

          caCertificates = runCommand "hanzo-runner-cacert" { } ''
            mkdir -p "$out/etc/ssl/certs" "$out/etc/hanzo/pq-zap-tls"
            ln -s "${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" "$out/etc/ssl/certs/ca-bundle.crt"
            ln -s "${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" "$out/etc/ssl/certs/ca-certificates.crt"
          '';

          ociRegistriesConfig = runCommand "hanzo-runner-oci-zt" { } ''
            mkdir -p "$out/etc/hanzo" "$out/etc/containers"
            cat > "$out/etc/hanzo/registries.yaml" <<'EOF'
# Managed declaratively by Hanzo OS Unified Runner.
# Mirrors oci.hanzo.ai directly over native Hanzo ZT Pure-PQ TLS 1.3 (https://oci.zt).
mirrors:
  "oci.hanzo.ai":
    endpoint:
      - "https://oci.zt"
EOF
            cat > "$out/etc/containers/registries.conf" <<'EOF'
unqualified-search-registries = ["oci.zt", "oci.hanzo.ai"]

[[registry]]
prefix = "oci.hanzo.ai"
location = "oci.hanzo.ai"
insecure = false

[[registry.mirror]]
location = "oci.zt"
insecure = false

[[registry]]
prefix = "oci.zt"
location = "oci.zt"
insecure = false
EOF
            cat > "$out/etc/containers/policy.json" <<'EOF'
{
  "default": [{ "type": "insecureAcceptAnything" }],
  "transports": {
    "docker-daemon": { "": [{ "type": "reject" }] }
  }
}
EOF
          '';

          # Only expose the clients used by the node tests. No privileged
          # mounts, system bus or new capabilities are required by the image.
          vmTools = runCommand "hanzo-runner-vm-tools" { } ''
            mkdir -p "$out/bin" "$out/etc"
            ln -s ${lib.getBin pkgs.e2fsprogs}/bin/mke2fs "$out/bin/mke2fs"
            ln -s ${pkgs.e2fsprogs.out}/etc/mke2fs.conf "$out/etc/mke2fs.conf"
            ln -s ${lib.getBin pkgs.systemd}/bin/systemctl "$out/bin/systemctl"
            ln -s ${lib.getBin pkgs.nftables}/bin/nft "$out/bin/nft"
            ln -s ${lib.getBin pkgs.util-linux}/bin/unshare "$out/bin/unshare"
            ln -s ${lib.getBin pkgs.util-linux}/bin/flock "$out/bin/flock"
            ln -s ${lib.getBin pkgs.util-linux}/bin/setpriv "$out/bin/setpriv"
            sh ${./scripts/test-vm-tools.sh} "$out"
          '';

          # Only this command exposes the pinned database tools. A test
          # cluster lives for one command inside an unprivileged job.
          postgresTest = pkgs.writeShellScriptBin "hanzo-test-postgres" ''
            export PATH=${lib.makeBinPath [ pkgs.postgresql_17 ]}:$PATH
            ${builtins.readFile ./scripts/hanzo-test-postgres.sh}
          '';

          # The desktop app links WebKitGTK. Only the .pc files are linked in: each
          # names its headers and libraries by store path, so the image holds them
          # and none stands beside the libraries of the tools above.
          desktop = pkgs.runCommandCC "hanzo-runner-desktop" {
            nativeBuildInputs = [ pkgs.pkg-config ];
            buildInputs = with pkgs; [
              webkitgtk_4_1
              gtk3
              libsoup_3
              librsvg
              libayatana-appindicator
              alsa-lib
              dbus
            ];
          } ''
            mkdir -p "$out/lib/pkgconfig"
            IFS=: read -ra dirs <<<"$PKG_CONFIG_PATH"
            find "''${dirs[@]}" -maxdepth 1 -name '*.pc' -exec ln -sft "$out/lib/pkgconfig" {} +
            PKG_CONFIG_PATH="$out/lib/pkgconfig" bash ${./scripts/test-desktop.sh}
          '';

          # Match downloaded toolchains and Playwright's headless Chromium by
          # SONAME. Never add entire package directories to LD_LIBRARY_PATH.
          fonts = pkgs.makeFontsConf {
            fontDirectories = [ ]; # The pinned template includes DejaVu Sans.
            impureFontDirectories = [ ];
            includes = [ ];
          };
          loader = runCommand "hanzo-runner-loader" { } ''
            mkdir -p "$out/lib/loader" "$out/bin" "$out/etc/fonts"
            ln -s ${lib.getBin pkgs.glibc}/bin/ldd "$out/bin/ldd"
            ln -s ${fonts} "$out/etc/fonts/fonts.conf"
            for lib in ${lib.getLib pkgs.stdenv.cc.cc}/lib/{libstdc++.so.6,libgcc_s.so.1,libatomic.so.1} \
              ${lib.getLib pkgs.zlib}/lib/libz.so.1 \
              ${lib.getLib pkgs.alsa-lib}/lib/libasound.so.2 \
              ${lib.getLib pkgs.at-spi2-core}/lib/{libatk-1.0.so.0,libatk-bridge-2.0.so.0,libatspi.so.0} \
              ${lib.getLib pkgs.cairo}/lib/libcairo.so.2 \
              ${lib.getLib pkgs.cups}/lib/libcups.so.2 \
              ${lib.getLib pkgs.dbus}/lib/libdbus-1.so.3 \
              ${lib.getLib pkgs.expat}/lib/libexpat.so.1 \
              ${lib.getLib pkgs.fontconfig}/lib/libfontconfig.so.1 \
              ${lib.getLib pkgs.glib}/lib/{libgio-2.0.so.0,libglib-2.0.so.0,libgobject-2.0.so.0} \
              ${lib.getLib pkgs.libdrm}/lib/libdrm.so.2 \
              ${lib.getLib pkgs.libgbm}/lib/libgbm.so.1 \
              ${lib.getLib pkgs.libxkbcommon}/lib/libxkbcommon.so.0 \
              ${lib.getLib pkgs.nspr}/lib/libnspr4.so \
              ${lib.getLib pkgs.nss}/lib/{libnss3.so,libnssutil3.so,libsmime3.so} \
              ${lib.getLib pkgs.pango}/lib/libpango-1.0.so.0 \
              ${lib.getLib pkgs.udev}/lib/libudev.so.1 \
              ${lib.getLib pkgs.xorg.libX11}/lib/libX11.so.6 \
              ${lib.getLib pkgs.xorg.libXcomposite}/lib/libXcomposite.so.1 \
              ${lib.getLib pkgs.xorg.libXdamage}/lib/libXdamage.so.1 \
              ${lib.getLib pkgs.xorg.libXext}/lib/libXext.so.6 \
              ${lib.getLib pkgs.xorg.libXfixes}/lib/libXfixes.so.3 \
              ${lib.getLib pkgs.xorg.libXrandr}/lib/libXrandr.so.2 \
              ${lib.getLib pkgs.xorg.libxcb}/lib/libxcb.so.1; do
              ln -s "$(readlink -e "$lib")" "$out/lib/loader/''${lib##*/}"
            done
          '';

          # What cc finds with no flags, on CPATH and LIBRARY_PATH. It stands apart
          # because /include must not come before the compiler's own headers.
          devel = runCommand "hanzo-runner-devel" { } ''
            mkdir -p "$out/lib/devel/include" "$out/lib/devel/lib"
            ln -s ${lib.getDev pkgs.zlib}/include/{zlib.h,zconf.h} "$out/lib/devel/include/"
            ln -s ${lib.getLib pkgs.zlib}/lib/libz.so "$out/lib/devel/lib/"
          '';

          runnerEnv = buildEnv {
            name = "hanzo-os-runner-env-${version}";
            paths = runnerPackages ++ [
              vmTools
              postgresTest
              desktop
              loader
              devel
              hanzoRunnerInit
              passwd
              group
              nsswitch
              hostsFile
              osRelease
              caCertificates
              ociRegistriesConfig
            ];
            ignoreCollisions = true;
            pathsToLink = [ "/bin" "/usr" "/lib" "/share" "/etc" "/include" ];
            # Cargo uses CMake for boring-sys and libclang for bindgen on both architectures.
            postBuild = ''
              "$out/bin/cmake" --version
              "$out/bin/perl" -e 'exit 0'
              test -x "$out/bin/clang"
              test -r "$out/lib/libclang.so"
              "$out/bin/gcc" --version
              "$out/bin/jq" --version
              "$out/bin/yq" --version
              "$out/bin/uv" --version
              "$out/bin/bun" --version
              sh ${./scripts/test-vm-tools.sh} "$out"
              PATH="$out/bin:$PATH" sh ${./scripts/test-postgres.sh} "$out"
              LD_LIBRARY_PATH="$out/lib/loader" PATH="$out/bin:$PATH" sh ${./scripts/test-loader.sh}
              PATH="$out/bin:$PATH" sh ${./scripts/test-rust.sh} ${rust.version} ${lib.concatStringsSep " " rust.targets}
            '';
          };
        in
        {
          inherit runnerEnv rust vmTools postgresTest;
          # Test the original ELF and its loader, not the Nix-patched browser.
          chromiumTest = pkgs.playwright-driver.components.chromium-headless-shell.src;
        }
      );
    };
}
