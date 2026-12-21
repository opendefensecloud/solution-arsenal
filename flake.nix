{
  description = "SOLAR development flake";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";

    go-overlay = {
      url = "github:purpleclay/go-overlay";
      inputs.nixpkgs.follows = "nixpkgs";
      inputs.flake-utils.follows = "flake-utils";
    };

    dev-kit = {
      url = "github:opendefensecloud/dev-kit/v5.2.0";
      inputs.nixpkgs.follows = "nixpkgs";
      inputs.go-overlay.follows = "go-overlay";
      inputs.flake-utils.follows = "flake-utils";
    };
  };

  outputs = { nixpkgs, flake-utils, dev-kit, ... }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = import nixpkgs { inherit system; };
      in
      {
        devShells.default = dev-kit.lib.mkShell {
          inherit system;
          goVersion = "1.27.5";
          packages = with pkgs; [
            fluxcd
            hugo
            nodejs_22
            pnpm
          ] ++ pkgs.lib.optionals pkgs.stdenv.isLinux [ pkgs.chromium ];

          # Use nixpkgs' pnpm instead of letting it download a host binary.
          env.pnpm_config_pm_on_fail = "ignore";

          env.PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD =
            pkgs.lib.optionalString pkgs.stdenv.isLinux "1";
          env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH =
            pkgs.lib.optionalString pkgs.stdenv.isLinux "${pkgs.chromium}/bin/chromium";

          preCommitHooks = {
            commitlint.enable = true;

            # `make lint-fix` is `make lint` with `golangci-lint run --fix`.
            # Linters that can repair their own findings rewrite the file, so
            # pre-commit aborts the first attempt with "files were modified by
            # this hook" and the fix costs a `git add` plus a second `git
            # commit` rather than a hand edit. Unfixable findings fail
            # outright. `pass_filenames = false` is inherited from dev-kit's
            # default, so this lints the whole repo, not just staged files.
            # CI runs plain `make lint`, which reports rather than rewrites.
            lint.entry = "make lint-fix";

            # ESLint for the frontend, only when something under web/ is staged.
            ui-lint = {
              enable = true;
              entry = "make ui-lint";
              files = "^web/";
              pass_filenames = false;
            };
          };
        };
      }
    );
}
