#!/usr/bin/env bash
# Build release archives for the current host.
set -euo pipefail
export LC_ALL=C

fail() {
  printf 'package-release: %s\n' "$*" >&2
  exit 1
}

if [[ $# -ne 2 || ! ${1-} =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ || -z ${2-} ]]; then
  fail "usage: $0 vX.Y.Z /path/to/output"
fi
version=${1#v}
output=$2
[[ $output = /* ]] || output="$PWD/$output"

case "$(uname -s)" in
  Darwin) os=darwin; library=libghostty-vt.dylib; checksum=(shasum -a 256) ;;
  Linux) os=linux; library=libghostty-vt.so; checksum=(sha256sum) ;;
  *) fail "unsupported operating system: $(uname -s)" ;;
esac

machine=$(uname -m)
if [[ $os == darwin && $(/usr/sbin/sysctl -n hw.optional.arm64 2>/dev/null || :) == 1 ]]; then
  machine=arm64 # Detect the native CPU even when the shell runs under Rosetta.
fi
case "$machine" in
  x86_64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) fail "unsupported CPU architecture: $machine" ;;
esac
target="$os-$arch"
tar_name="swarx-$target.tar.gz"
zip_name="Swarx-macos-$arch.zip"

tools=(go git curl jq tar "${checksum[0]}")
if [[ $os == darwin ]]; then
  tools+=(codesign ditto)
fi
for tool in "${tools[@]}"; do
  command -v "$tool" >/dev/null || fail "required command not found: $tool"
done

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd -- "$root"
build_id=$(git rev-parse --short=12 HEAD)
git_status=$(git status --porcelain)
if [[ -n $git_status ]]; then
  build_id+=-dirty
fi
toolchain=$(awk '
  $1 == "go" { version = "go" $2 }
  $1 == "toolchain" && $2 != "default" { toolchain = $2 }
  END { print (toolchain == "" ? version : toolchain) }
' go.mod)
[[ -n $toolchain ]] || fail "go.mod does not declare a Go version"
export GOTOOLCHAIN="$toolchain" GOWORK=off GOENV=off GOFLAGS=
export CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" GOAMD64=v1 GOARM64=v8.0
ldflags="-s -w -X main.Version=$version -X github.com/a1yamino/swarx/internal/buildinfo.BuildID=$build_id"

mkdir -p -- "$output"
[[ ! -d "$output/$tar_name" ]] || fail "archive path is a directory: $output/$tar_name"
if [[ $os == darwin ]]; then
  [[ ! -d "$output/$zip_name" ]] || fail "archive path is a directory: $output/$zip_name"
fi
stage=$(mktemp -d "$output/.swarx-package.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cli_dir="$stage/cli"
mkdir -p "$cli_dir/skills"
cp -R "$root/skills/swarx" "$cli_dir/skills/"

mygo_dir=$(go list -mod=readonly -f '{{.Module.Dir}}' github.com/egoist/mygo/plugins/terminal)
manifest="$mygo_dir/plugins/terminal/mygo-plugin.json"
native=$(jq -er --arg target "$target" --arg name "$library" '
  .libraries[] | select(.name == "libghostty-vt")
  | .source as $source | .files[$target]
  | select(.name == $name and (.url | test("^https://")) and (.sha256 | test("^[0-9a-f]{64}$")))
  | [$source, .url, .sha256] | @tsv
' "$manifest") || fail "no valid $target entry for $library in $manifest"
IFS=$'\t' read -r ghostty_source library_url library_sha <<< "$native"
[[ $ghostty_source =~ ^https://github\.com/ghostty-org/ghostty/tree/([0-9a-f]{40})$ ]] ||
  fail "invalid pinned Ghostty source in $manifest"
ghostty_revision=${BASH_REMATCH[1]}
notice_dir="$root/scripts/release-notices"
ghostty_notice="$notice_dir/ghostty-$ghostty_revision.txt"
[[ -s $ghostty_notice ]] || fail "add third-party notices for Ghostty $ghostty_revision at $ghostty_notice"

download() {
  curl --disable --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --retry 3 --connect-timeout 15 --max-time 120 --output "$2" "$1"
}

verify_library() {
  local actual
  actual=$("${checksum[@]}" < "$1")
  [[ ${actual%% *} == "$library_sha" ]] || fail "SHA-256 mismatch for $1 (expected $library_sha)"
}

download "$library_url" "$cli_dir/$library"
verify_library "$cli_dir/$library"
chmod 755 "$cli_dir/$library"

write_notices() {
  local goroot dep_dir dep_name license themes_notice
  goroot=$(go env GOROOT)
  printf 'Go toolchain (%s)\n' "$toolchain"
  cat "$goroot/LICENSE" "$goroot/PATENTS"
  # Use the Go package graph so build-only and test-only modules stay out.
  go list -deps -mod=readonly -f '
{{- if .Module -}}
  {{- if not .Module.Main -}}
    {{- .Module.Dir}}{{"\t"}}{{.Module.Path}} {{.Module.Version}}
    {{- if ne .Dir .Module.Dir -}}{{"\n"}}{{.Dir}}{{"\t"}}{{.ImportPath}}{{- end -}}
  {{- end -}}
{{- else if not .Standard -}}
  {{- .Dir}}{{"\t"}}{{.ImportPath}}
{{- end -}}
' "$@" | sort -u | while IFS=$'\t' read -r dep_dir dep_name; do
    [[ -n $dep_dir && $dep_dir != "$root" && $dep_dir != "$root/"* ]] || continue
    for license in "$dep_dir"/LICENSE* "$dep_dir"/NOTICE* "$dep_dir"/COPYING* "$dep_dir"/PATENTS; do
      [[ -f $license ]] || continue
      printf '\n%s (%s)\n' "$dep_name" "${license##*/}"
      cat "$license"
    done
  done
  printf '\n'
  cat "$ghostty_notice"
  themes_notice=$(sed -n '/^\/\/[[:space:]]*MIT License$/,/^var ghosttyThemes /{
    /^\/\//s/^\/\/[[:blank:]]\{0,1\}//p
  }' "$mygo_dir/plugins/terminal/ghostty_themes.go")
  [[ -n $themes_notice ]] || fail "could not locate the MyGo terminal themes license"
  printf '\niTerm2-Color-Schemes (distributed by MyGo as Ghostty terminal themes)\n'
  printf '%s\n' "$themes_notice"
}

go build -mod=readonly -trimpath -ldflags "$ldflags" -o "$cli_dir/swarx" ./cmd/swarx
write_notices ./cmd/swarx > "$cli_dir/THIRD-PARTY-NOTICES.txt"
COPYFILE_DISABLE=1 tar -czf "$stage/$tar_name" -C "$cli_dir" swarx "$library" skills THIRD-PARTY-NOTICES.txt

if [[ $os == darwin ]]; then
  app="$stage/Swarx.app"
  go build -mod=readonly -trimpath -ldflags "$ldflags" -o "$stage/swarx-gui" ./cmd/swarx-gui
  MYGO_GHOSTTY_VT="$cli_dir/$library" "$stage/swarx-gui" --bundle-app "$app" --bundle-version "$version"
  cp "$cli_dir/swarx" "$app/Contents/MacOS/swarx"
  cp -R "$cli_dir/skills" "$app/Contents/Resources/"
  write_notices ./cmd/swarx ./cmd/swarx-gui > "$app/Contents/Resources/THIRD-PARTY-NOTICES.txt"
  printf '\n' >> "$app/Contents/Resources/THIRD-PARTY-NOTICES.txt"
  cat "$notice_dir/desktop-icons.txt" >> "$app/Contents/Resources/THIRD-PARTY-NOTICES.txt"
  codesign --force --deep --sign - "$app"
  codesign --verify --deep --strict "$app"
  verify_library "$app/Contents/Resources/$library"
  ditto -c -k --norsrc --keepParent "$app" "$stage/$zip_name"
fi

mv -f -- "$stage/$tar_name" "$output/$tar_name"
printf '%s\n' "$output/$tar_name"
if [[ $os == darwin ]]; then
  mv -f -- "$stage/$zip_name" "$output/$zip_name"
  printf '%s\n' "$output/$zip_name"
fi
