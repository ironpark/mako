{
  description = "mako: run coding agents on multiple computers and manage them from one window";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    ggui = {
      url = "github:ironpark/ggui";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      ggui,
    }:
    let
      inherit (nixpkgs) lib;

      forAllSystems =
        f:
        lib.genAttrs [
          "x86_64-linux"
          "aarch64-linux"
          "aarch64-darwin"
        ] (system: f nixpkgs.legacyPackages.${system});

      # mako is Go without cgo: what it needs of the system it opens at run
      # time through purego, by name. Nix has no global library path for those
      # names to resolve in, so the Linux ones are listed here.
      runtimeLibraries =
        pkgs:
        lib.optionals pkgs.stdenv.hostPlatform.isLinux (
          with pkgs;
          [
            # The window: Wayland or X11, drawn with Vulkan or OpenGL.
            libGL
            vulkan-loader
            wayland
            libxkbcommon
            libx11
            libxcursor
            libxext
            libxi
            libxinerama
            libxrandr
            libxrender
            sqlite
          ]
        );

      mako =
        pkgs:
        pkgs.buildGoModule (finalAttrs: {
          pname = "mako";
          version = (lib.importTOML ./ggui.toml).app.version;

          src = lib.fileset.toSource {
            root = ./.;
            # app/ is the Android app, a Go module of its own.
            fileset = lib.fileset.unions [
              ./go.mod
              ./go.sum
              ./cmd
              ./internal
              ./pkg
            ];
          };

          vendorHash = "sha256-kgbMjth7RMuDAfdZRATKgHAHMKuBThU+3kH2OjKOOSY=";

          subPackages = [
            "cmd/mako"
            "cmd/makod"
            "cmd/mako-core"
            "cmd/mako-gui"
          ];

          env.CGO_ENABLED = 0;
          env.GOEXPERIMENT = "simd";

          # As `make build` stamps it, with the flake's revision standing in
          # for `git describe`.
          ldflags = [
            "-X github.com/ironpark/mako/internal/wire/config.Version=v${finalAttrs.version}+${
              self.shortRev or self.dirtyShortRev or "dirty"
            }"
          ]
          # A run path rather than a wrapper setting LD_LIBRARY_PATH: the
          # daemon starts the user's shells and agents, which would inherit
          # the variable. Go's linker writes it, since patchelf adding one
          # afterwards leaves a Go binary that crashes on start.
          ++ lib.optionals pkgs.stdenv.hostPlatform.isLinux [
            "-r ${lib.makeLibraryPath (runtimeLibraries pkgs)}"
          ];

          # Nothing links these libraries, so shrinking the run path to what
          # is linked would empty it.
          dontPatchELF = true;

          # The tests start daemons, agents and git; CI runs them (`make test`).
          doCheck = false;

          meta = {
            description = "Run coding agents on multiple computers and manage them from one window";
            homepage = "https://github.com/ironpark/mako";
            mainProgram = "mako";
            platforms = lib.platforms.linux ++ lib.platforms.darwin;
          };
        });
    in
    {
      packages = forAllSystems (pkgs: {
        default = mako pkgs;
      });

      # `nix flake check` builds the package.
      checks = self.packages;

      overlays.default = final: _prev: { mako = mako final; };

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = with pkgs; [
            # The version go.mod names; nixpkgs-unstable follows Go's releases.
            go
            gopls
            # CI's linter (.github/workflows/go.yml).
            go-tools
            # `make app`, `make dev`, `make i18n-check`.
            ggui.packages.${pkgs.stdenv.hostPlatform.system}.default
            # `make proto`.
            buf
            protoc-gen-go
            # `make ratex`: nixpkgs' rustc has the wasm32 target, and links
            # it with lld.
            cargo
            rustc
            lld
          ];

          env.CGO_ENABLED = 0;
          env.GOEXPERIMENT = "simd";

          # `make build` and `make dev` leave binaries without the package's
          # rpath, so the shell lends them the libraries instead.
          LD_LIBRARY_PATH = lib.makeLibraryPath (runtimeLibraries pkgs);
        };
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt);
    };
}
