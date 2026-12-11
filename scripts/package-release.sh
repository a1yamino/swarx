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
  Darwin) os=darwin ;;
  Linux) os=linux ;;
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

for tool in go git tar; do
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
ldflags="-s -w -X main.Version=$version -X github.com/stillpluto/swarx/internal/buildinfo.BuildID=$build_id"

mkdir -p -- "$output"
[[ ! -d "$output/$tar_name" ]] || fail "archive path is a directory: $output/$tar_name"
stage=$(mktemp -d "$output/.swarx-package.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cli_dir="$stage/cli"
mkdir -p "$cli_dir/skills"
cp -R "$root/skills/swarx" "$cli_dir/skills/"

write_notices() {
  local goroot dep_dir dep_name license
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
}

go build -mod=readonly -trimpath -ldflags "$ldflags" -o "$cli_dir/swarx" ./cmd/swarx
write_notices ./cmd/swarx > "$cli_dir/THIRD-PARTY-NOTICES.txt"
COPYFILE_DISABLE=1 tar -czf "$stage/$tar_name" -C "$cli_dir" swarx skills THIRD-PARTY-NOTICES.txt

mv -f -- "$stage/$tar_name" "$output/$tar_name"
printf '%s\n' "$output/$tar_name"
