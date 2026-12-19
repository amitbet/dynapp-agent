#!/usr/bin/env bash
# Packages one release target: the agent with its TurboJPEG library and
# licenses, as an archive for installers and package managers, plus the
# library as a separate asset for the self-updater.
#
#   scripts/package-release.sh <agent-binary> <goos> <goarch> <version> <out-dir> [<turbojpeg-dir>]
#
# <turbojpeg-dir> is the output of scripts/package-turbojpeg.sh (on macOS,
# after the library is code-signed); without it the library is fetched here.
# Writes to <out-dir>:
#   dynapp-shell-agent-<version>-<goos>-<goarch>.tar.gz (.zip on Windows)
#     dynapp-shell-agent-<version>-<goos>-<goarch>/
#       dynapp-shell-agent[.exe]  <library>  THIRD-PARTY-NOTICES.md
#       licenses/libjpeg-turbo/{LICENSE.md,README.ijg,README.md}
#   dynapp-shell-agent-<version>-<goos>-<goarch>.<library>
# each with a .sha256 sidecar. Signing (.sig) is a separate step.
set -euo pipefail

binary=${1:?usage: package-release.sh <agent-binary> <goos> <goarch> <version> <out-dir> [<turbojpeg-dir>]}
goos=${2:?}
goarch=${3:?}
version=${4:?}
out=${5:?}
turbojpeg=${6:-}

root=$(cd "$(dirname "$0")/.." && pwd)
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

file_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print tolower($1)}'
  else
    shasum -a 256 "$1" | awk '{print tolower($1)}'
  fi
}

write_sha256() {
  printf '%s  %s\n' "$(file_sha256 "$1")" "$(basename "$1")" >"$1.sha256"
}

mkdir -p "$out"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
if [ -z "$turbojpeg" ]; then
  turbojpeg="$work/turbojpeg"
  "$root/scripts/package-turbojpeg.sh" "$goos" "$goarch" "$turbojpeg" >/dev/null
fi
for required in "$turbojpeg/$library" "$turbojpeg/licenses/libjpeg-turbo/LICENSE.md" "$turbojpeg/licenses/libjpeg-turbo/README.ijg" "$turbojpeg/licenses/libjpeg-turbo/README.md"; do
  [ -f "$required" ] || { echo "missing $required" >&2; exit 1; }
done

name="dynapp-shell-agent-${version}-${goos}-${goarch}"
stage="$work/$name"
mkdir -p "$stage/licenses"
cp "$binary" "$stage/$exe"
cp "$turbojpeg/$library" "$stage/$library"
chmod 0755 "$stage/$exe" "$stage/$library"
cp -R "$turbojpeg/licenses/libjpeg-turbo" "$stage/licenses/"
cp "$root/THIRD-PARTY-NOTICES.md" "$stage/"

if [ "$goos" = windows ]; then
  archive="$out/$name.zip"
  rm -f "$archive"
  if command -v zip >/dev/null 2>&1; then
    (cd "$work" && zip -qrX "$archive" "$name")
  else
    sevenzip=""
    for candidate in 7z 7zz 7za "/c/Program Files/7-Zip/7z.exe"; do
      if command -v "$candidate" >/dev/null 2>&1; then sevenzip=$(command -v "$candidate"); break; fi
    done
    [ -n "$sevenzip" ] || { echo "zip or 7z is required for the Windows archive" >&2; exit 1; }
    (cd "$work" && "$sevenzip" a -tzip "$name.zip" "$name" >/dev/null && mv "$name.zip" "$archive")
  fi
else
  archive="$out/$name.tar.gz"
  # COPYFILE_DISABLE keeps macOS tar from adding AppleDouble ._ files.
  (cd "$work" && COPYFILE_DISABLE=1 tar --no-xattrs -czf "$archive" "$name")
fi
write_sha256 "$archive"

sidecar="$out/$name.$library"
cp "$turbojpeg/$library" "$sidecar"
write_sha256 "$sidecar"

echo "$archive"
echo "$sidecar"
