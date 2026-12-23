#!/usr/bin/env bash
#
# Puts one pinned ShellCheck in bin/ and prints its path, so pull requests, main
# and the release all lint with the same version.
#
#   scripts/fetch-shellcheck.sh v0.12.0
#
# To move to another version, change SHELLCHECK_VERSION in the Makefile and the
# checksums below, which are the ones GitHub lists for the release's .tar.gz files.
set -euo pipefail

version="${1:?usage: fetch-shellcheck.sh vX.Y.Z}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail() { echo "error: $*" >&2; exit 1; }

case "$(uname -s)/$(uname -m)" in
  Darwin/arm64) platform=darwin.aarch64 ;;
  Darwin/x86_64) platform=darwin.x86_64 ;;
  Linux/x86_64) platform=linux.x86_64 ;;
  Linux/aarch64 | Linux/arm64) platform=linux.aarch64 ;;
  *) fail "no pinned ShellCheck for $(uname -s)/$(uname -m)" ;;
esac

case "$version/$platform" in
  v0.12.0/darwin.aarch64) want=c014f7e5f766d68c9ce6f2cd322f8c2b7e531dc7ad7f008b30ec76b6d606a307 ;;
  v0.12.0/darwin.x86_64) want=5d7d970bb3b1f4bbc085bb832931732628969873df9e13678cd0204ab540fc65 ;;
  v0.12.0/linux.x86_64) want=11b3672390576d2dc9d7172d52d51a90f917100b07e0f840a1a96bcc6bc9294e ;;
  v0.12.0/linux.aarch64) want=67c620344c90f87fe229844d537bc45499c9e6bb93efeb136d0ccf05b6f51aed ;;
  *) fail "no checksum for ShellCheck $version on $platform; add it to scripts/fetch-shellcheck.sh" ;;
esac

bin="$root/bin/shellcheck-$version-$platform"
if [[ ! -x "$bin" ]]; then
  mkdir -p "$root/bin"
  curl -fsSL --retry 3 --retry-all-errors -o "$bin.tar.gz" \
    "https://github.com/koalaman/shellcheck/releases/download/$version/shellcheck-$version.$platform.tar.gz" \
    || fail "could not download ShellCheck $version"
  if command -v sha256sum >/dev/null; then got="$(sha256sum "$bin.tar.gz")"; else got="$(shasum -a 256 "$bin.tar.gz")"; fi
  [[ "${got%% *}" == "$want" ]] || fail "ShellCheck $version has checksum ${got%% *}, expected $want"
  tar -xzOf "$bin.tar.gz" "shellcheck-$version/shellcheck" > "$bin.part"
  chmod +x "$bin.part"
  mv "$bin.part" "$bin"
fi
echo "$bin"
