#!/usr/bin/env bash
# ci-scope.sh < CHANGED_FILES
#
# Says which checks a pull request's changed files, one a line, can affect, as
# NAME=VALUE lines for $GITHUB_OUTPUT:
#
#   code      whether to lint and cross-build
#   race      whether to run the race detector
#   packages  the root packages to test, "./..." for all, "none" for none
#   desktop   whether to try packaging the desktop app and the command line
#
# A path no rule names affects everything, so a new directory is checked in
# full until it is given a rule. Pushes to main and releases do not ask: they
# run every check.
set -euo pipefail

code=false race=false desktop=false all=false
packages=()

while IFS= read -r file; do
  case "$file" in
    '') continue ;;
    # Read by the tests of the packages that own the format.
    app/android/app/src/test/resources/*) code=true all=true ;;
    # Built and tested by the Release workflow's Android job.
    app/android/*) ;;
    # The example plugins and the plugin guide are tested with the plugins.
    docs/plugins.md | examples/*) packages+=(./internal/plugin/...) ;;
    docs/* | README.md | README.ko.md | CHANGELOG.md | DEVELOP.md | SECURITY.md | AGENTS.md | app/README.md) ;;
    # Only cmd/mako-gui imports the window. makoenv looks at every package's
    # sources and imports.
    internal/app/gui/* | cmd/mako-gui/*)
      code=true
      packages+=(./internal/app/gui/... ./cmd/mako-gui/... ./internal/sys/makoenv/...)
      ;;
    *) code=true race=true all=true ;;
  esac
  # What decides how the desktop app is packaged, beside its code.
  case "$file" in
    .github/workflows/release.yml | .github/actions/* | .github/test-root.sh | .github/ci-scope.sh | \
      release/* | ggui.toml | go.mod | go.sum) desktop=true ;;
  esac
done

if $all; then
  packages=(./...)
elif ((${#packages[@]})); then
  mapfile -t packages < <(printf '%s\n' "${packages[@]}" | sort -u)
else
  packages=(none)
fi

echo "code=$code"
echo "race=$race"
echo "packages=${packages[*]}"
echo "desktop=$desktop"
