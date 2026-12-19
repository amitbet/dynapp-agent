#!/usr/bin/env bash
# Fetches the SHA-256-pinned official libjpeg-turbo build for one release
# target and extracts its TurboJPEG shared library under the name
# shellagent/imaging loads from beside the agent, with its license files.
# Nothing is installed system-wide.
#
#   scripts/package-turbojpeg.sh <goos> <goarch> <out-dir>
#
# Writes <out-dir>/<library> and <out-dir>/licenses/libjpeg-turbo/
# {LICENSE.md,README.ijg,README.md}. TURBOJPEG_CACHE=<dir> keeps downloads.
#
# Needs: curl, sha256sum or shasum, od; ar and tar (Linux .deb); hdiutil,
# pkgutil and lipo (macOS .dmg, so macOS only); 7z (Windows installer).
set -euo pipefail

goos=${1:?usage: package-turbojpeg.sh <goos> <goarch> <out-dir>}
goarch=${2:?}
out=${3:?}

version=3.2.0
base="https://github.com/libjpeg-turbo/libjpeg-turbo/releases/download/${version}"
case "$goos-$goarch" in
  darwin-amd64 | darwin-arm64)
    asset="libjpeg-turbo-${version}.dmg"
    sha=e69c4a3bb6bf8d6cc4f329ac9c8cf36c033d69e8f6b02e45cc324cf697ddfe1f
    name=libturbojpeg.dylib
    ;;
  linux-amd64)
    asset="libjpeg-turbo-official_${version}_amd64.deb"
    sha=21297da4a4eb34ebefc54afca5d8dd86c0fdd6a9dfe49b1b962c5d1eeeafd8ec
    name=libturbojpeg.so
    ;;
  linux-arm64)
    asset="libjpeg-turbo-official_${version}_arm64.deb"
    sha=4bf51ee5dc130052ee19ac47cc2b7b613961dcd9519398fce976bead58be36eb
    name=libturbojpeg.so
    ;;
  windows-amd64)
    asset="libjpeg-turbo-${version}-vc-x64.exe"
    sha=662761d8ba8dae04aec74023ebaeceb856c2b56b9b59cfd180759d26300dda42
    name=turbojpeg.dll
    ;;
  windows-arm64)
    asset="libjpeg-turbo-${version}-vc-arm64.exe"
    sha=269fc323bfcf6e1ad45138af808f7bd912447e9282db54635c72f6a889075bba
    name=turbojpeg.dll
    ;;
  *)
    echo "no pinned libjpeg-turbo build for $goos/$goarch" >&2
    exit 1
    ;;
esac

file_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print tolower($1)}'
  else
    shasum -a 256 "$1" | awk '{print tolower($1)}'
  fi
}

# u16le <file> <offset>: a little-endian 16-bit value.
u16le() {
  od -An -tu1 -j"$2" -N2 "$1" | tr '\n' ' ' | awk '{print $1 + 256 * $2}'
}

u32le() {
  od -An -tu1 -j"$2" -N4 "$1" | tr '\n' ' ' | awk '{print $1 + 256 * ($2 + 256 * ($3 + 256 * $4))}'
}

# verify_arch checks the library's machine type without `file`, which Git
# Bash lacks.
verify_arch() {
  library=$1
  case "$goos" in
    darwin)
      want=arm64
      [ "$goarch" = amd64 ] && want=x86_64
      lipo "$library" -verify_arch "$want"
      archs=$(lipo -archs "$library")
      [ "$archs" = "$want" ] || { echo "$library holds $archs, want only $want" >&2; exit 1; }
      ;;
    linux)
      [ "$(od -An -c -N4 "$library" | tr -d ' \n')" = '177ELF' ] || { echo "$library is not ELF" >&2; exit 1; }
      want=62
      [ "$goarch" = arm64 ] && want=183
      [ "$(u16le "$library" 18)" = "$want" ] || { echo "$library is not linux/$goarch (e_machine $(u16le "$library" 18))" >&2; exit 1; }
      ;;
    windows)
      [ "$(od -An -c -N2 "$library" | tr -d ' \n')" = MZ ] || { echo "$library is not a PE file" >&2; exit 1; }
      pe=$(u32le "$library" 60)
      want=34404 # IMAGE_FILE_MACHINE_AMD64
      [ "$goarch" = arm64 ] && want=43620 # IMAGE_FILE_MACHINE_ARM64
      [ "$(u16le "$library" $((pe + 4)))" = "$want" ] || { echo "$library is not windows/$goarch" >&2; exit 1; }
      ;;
  esac
}

find_7z() {
  for candidate in 7z 7zz 7za "/c/Program Files/7-Zip/7z.exe"; do
    if command -v "$candidate" >/dev/null 2>&1; then
      command -v "$candidate"
      return
    fi
  done
  echo "7-Zip (7z) is required to extract $asset" >&2
  exit 1
}

# native_path converts a Git Bash path for a Windows program argument.
native_path() {
  if command -v cygpath >/dev/null 2>&1; then cygpath -w "$1"; else echo "$1"; fi
}

mkdir -p "$out/licenses/libjpeg-turbo"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
mounted=""
cleanup() {
  if [ -n "$mounted" ]; then hdiutil detach "$mounted" -quiet || true; fi
  rm -rf "$work"
}
trap cleanup EXIT

download="$work/$asset"
if [ -n "${TURBOJPEG_CACHE:-}" ]; then
  mkdir -p "$TURBOJPEG_CACHE"
  download="$TURBOJPEG_CACHE/$asset"
fi
if [ ! -f "$download" ] || [ "$(file_sha256 "$download")" != "$sha" ]; then
  curl --fail --silent --show-error --location --retry 3 --connect-timeout 30 "$base/$asset" --output "$download"
fi
actual=$(file_sha256 "$download")
if [ "$actual" != "$sha" ]; then
  rm -f "$download"
  echo "checksum mismatch for $asset: got $actual, want $sha" >&2
  exit 1
fi

extracted="$work/extracted"
mkdir -p "$extracted"
case "$goos" in
  linux)
    (cd "$extracted" && ar x "$download")
    data=$(find "$extracted" -maxdepth 1 -name 'data.tar.*' -print -quit)
    [ -n "$data" ] || { echo "$asset has no data archive" >&2; exit 1; }
    tar -xf "$data" -C "$extracted"
    library=$(find "$extracted" -type f -name 'libturbojpeg.so.*' -print -quit)
    [ -n "$library" ] || { echo "$asset has no libturbojpeg.so" >&2; exit 1; }
    cp "$library" "$out/$name"
    ;;
  darwin)
    mounted="$work/mount"
    mkdir "$mounted"
    hdiutil attach "$download" -mountpoint "$mounted" -nobrowse -readonly -quiet
    package=$(find "$mounted" -maxdepth 1 -name '*.pkg' -print -quit)
    [ -n "$package" ] || { echo "$asset has no installer package" >&2; exit 1; }
    pkgutil --expand-full "$package" "$extracted/pkg"
    hdiutil detach "$mounted" -quiet
    mounted=""
    library=$(find "$extracted" -type f -name 'libturbojpeg.*.dylib' -print -quit)
    [ -n "$library" ] || { echo "$asset has no libturbojpeg.dylib" >&2; exit 1; }
    want=arm64
    [ "$goarch" = amd64 ] && want=x86_64
    # The official build is universal; ship only the agent's architecture.
    if [ "$(lipo -archs "$library")" = "$want" ]; then
      cp "$library" "$out/$name"
    else
      lipo "$library" -thin "$want" -output "$out/$name"
    fi
    ;;
  windows)
    sevenzip=$(find_7z)
    "$sevenzip" x "$(native_path "$download")" "-o$(native_path "$extracted")" -y >/dev/null
    library="$extracted/bin/turbojpeg.dll"
    [ -f "$library" ] || { echo "$asset has no bin/turbojpeg.dll" >&2; exit 1; }
    cp "$library" "$out/$name"
    ;;
esac
chmod 0755 "$out/$name"
verify_arch "$out/$name"

for license in LICENSE.md README.ijg README.md; do
  file=$(find "$extracted" -type f -name "$license" -print -quit)
  [ -n "$file" ] || { echo "$asset is missing $license" >&2; exit 1; }
  cp "$file" "$out/licenses/libjpeg-turbo/$license"
done
echo "$out/$name"
