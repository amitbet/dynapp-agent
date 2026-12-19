#!/usr/bin/env bash
# Checks a release archive from scripts/package-release.sh: the agent, its
# TurboJPEG library (right file name and architecture), the licenses and the
# notices are inside, and the updater's library asset beside it matches. When
# this machine can run the target's binary it also runs
# `dynapp-shell-agent --runtime-info` from the extracted archive and requires
# imageDecoder "turbojpeg", proving the library loads from beside the agent.
#
#   scripts/verify-release-archive.sh <archive> <goos> <goarch>
#
# REQUIRE_RUNTIME_CHECK=1 fails instead of skipping when the binary cannot
# run here.
set -euo pipefail

archive=${1:?usage: verify-release-archive.sh <archive> <goos> <goarch>}
goos=${2:?}
goarch=${3:?}

case "$goos" in
  darwin) library=libturbojpeg.dylib ;;
  linux) library=libturbojpeg.so ;;
  windows) library=turbojpeg.dll ;;
  *)
    echo "unsupported GOOS $goos" >&2
    exit 1
    ;;
esac
exe=dynapp-shell-agent
[ "$goos" = windows ] && exe=dynapp-shell-agent.exe

fail() {
  echo "verify-release-archive: $*" >&2
  exit 1
}

file_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print tolower($1)}'
  else
    shasum -a 256 "$1" | awk '{print tolower($1)}'
  fi
}

u16le() {
  od -An -tu1 -j"$2" -N2 "$1" | tr '\n' ' ' | awk '{print $1 + 256 * $2}'
}

u32le() {
  od -An -tu1 -j"$2" -N4 "$1" | tr '\n' ' ' | awk '{print $1 + 256 * ($2 + 256 * ($3 + 256 * $4))}'
}

# machine prints the target a binary was built for, as <goos>-<goarch>.
machine() {
  magic=$(od -An -tx1 -N4 "$1" | tr -d ' \n')
  case "$magic" in
    7f454c46)
      case "$(u16le "$1" 18)" in
        62) echo linux-amd64 ;;
        183) echo linux-arm64 ;;
        *) echo linux-unknown ;;
      esac
      ;;
    cffaedfe)
      # 64-bit Mach-O, little endian: cputype 0x01000007 or 0x0100000c.
      case "$(u32le "$1" 4)" in
        16777223) echo darwin-amd64 ;;
        16777228) echo darwin-arm64 ;;
        *) echo darwin-unknown ;;
      esac
      ;;
    cafebabe) echo darwin-universal ;;
    4d5a*)
      pe=$(u32le "$1" 60)
      case "$(u16le "$1" $((pe + 4)))" in
        34404) echo windows-amd64 ;;
        43620) echo windows-arm64 ;;
        *) echo windows-unknown ;;
      esac
      ;;
    *) echo unknown ;;
  esac
}

[ -f "$archive" ] || fail "$archive does not exist"
if [ -f "$archive.sha256" ]; then
  [ "$(awk '{print tolower($1); exit}' "$archive.sha256")" = "$(file_sha256 "$archive")" ] || fail "$archive does not match its .sha256"
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
case "$archive" in
  *.zip)
    if command -v unzip >/dev/null 2>&1; then
      unzip -q "$archive" -d "$work"
    else
      sevenzip=""
      for candidate in 7z 7zz 7za "/c/Program Files/7-Zip/7z.exe"; do
        if command -v "$candidate" >/dev/null 2>&1; then sevenzip=$(command -v "$candidate"); break; fi
      done
      [ -n "$sevenzip" ] || fail "unzip or 7z is required"
      target=$work
      if command -v cygpath >/dev/null 2>&1; then target=$(cygpath -w "$work"); fi
      "$sevenzip" x "$archive" "-o$target" -y >/dev/null
    fi
    ;;
  *.tar.gz) tar -xzf "$archive" -C "$work" ;;
  *) fail "unknown archive type: $archive" ;;
esac

name=$(basename "$archive")
name=${name%.zip}
name=${name%.tar.gz}
dir="$work/$name"
[ -d "$dir" ] || fail "$archive has no top-level $name/ directory"
for entry in "$exe" "$library" THIRD-PARTY-NOTICES.md licenses/libjpeg-turbo/LICENSE.md licenses/libjpeg-turbo/README.ijg licenses/libjpeg-turbo/README.md; do
  [ -s "$dir/$entry" ] || fail "$archive is missing $name/$entry"
done
grep -q 'Independent JPEG Group' "$dir/THIRD-PARTY-NOTICES.md" || fail "THIRD-PARTY-NOTICES.md lacks the IJG notice"
[ "$(machine "$dir/$exe")" = "$goos-$goarch" ] || fail "$exe is $(machine "$dir/$exe"), want $goos-$goarch"
[ "$(machine "$dir/$library")" = "$goos-$goarch" ] || fail "$library is $(machine "$dir/$library"), want $goos-$goarch"
if [ "$goos" = darwin ]; then
  codesign --verify --strict "$dir/$exe" || fail "$exe is not validly signed"
  codesign --verify --strict "$dir/$library" || fail "$library is not validly signed"
fi

sidecar="$(dirname "$archive")/$name.$library"
if [ -f "$sidecar" ]; then
  [ "$(file_sha256 "$sidecar")" = "$(file_sha256 "$dir/$library")" ] || fail "$sidecar differs from the library in the archive"
  if [ -f "$sidecar.sha256" ]; then
    [ "$(awk '{print tolower($1); exit}' "$sidecar.sha256")" = "$(file_sha256 "$sidecar")" ] || fail "$sidecar does not match its .sha256"
  fi
else
  fail "the updater's library asset $sidecar is missing"
fi

# Run the binary when this machine can.
host_os=$(uname -s)
case "$host_os" in
  Darwin) host_os=darwin ;;
  Linux) host_os=linux ;;
  MINGW* | MSYS* | CYGWIN*) host_os=windows ;;
esac
host_arch=$(uname -m)
case "$host_arch" in
  x86_64 | amd64) host_arch=amd64 ;;
  aarch64 | arm64) host_arch=arm64 ;;
esac
runner=()
if [ "$host_os" = "$goos" ] && [ "$host_arch" != "$goarch" ] && [ "$goos" = darwin ] && [ "$goarch" = amd64 ] && arch -x86_64 /usr/bin/true 2>/dev/null; then
  runner=(arch -x86_64) # Rosetta
elif [ "$host_os" != "$goos" ] || [ "$host_arch" != "$goarch" ]; then
  if [ "${REQUIRE_RUNTIME_CHECK:-}" = 1 ]; then
    fail "cannot run a $goos/$goarch binary on $host_os/$host_arch"
  fi
  echo "verified $archive contents; skipped the runtime check ($goos/$goarch cannot run on $host_os/$host_arch)"
  exit 0
fi
info=$(${runner[@]+"${runner[@]}"} "$dir/$exe" --runtime-info) || fail "$exe --runtime-info failed"
case "$info" in
  *'"imageDecoder":"turbojpeg"'*) ;;
  *) fail "$exe did not load $library: $info" ;;
esac
echo "verified $archive: $exe loads $library (imageDecoder turbojpeg)"
