#!/usr/bin/env bash
# Smoke-test the extracted artifacts from outside the checkout.
set -euo pipefail

if [[ $# -ne 3 ]]; then
  echo "usage: $0 vX.Y.Z output-directory <darwin|linux>-<amd64|arm64>" >&2
  exit 2
fi
tag=$1
version=${tag#v}
output=$(cd "$2" && pwd -P)
target=$3
repo=$(cd "$(dirname "$0")/.." && pwd -P)
revision=$(git -C "$repo" rev-parse --short=12 HEAD)
if [[ -n $(git -C "$repo" status --porcelain) ]]; then
  revision+=-dirty
fi

# A short path also keeps the Unix socket within the macOS length limit.
scratch=$(mktemp -d /tmp/swarx-verify.XXXXXXXX)
scratch=$(cd "$scratch" && pwd -P)
daemon_pid=
holder_pid=
cleanup() {
  if [[ -n $holder_pid && -S $socket ]] &&
     [[ $(curl -fsS --max-time 1 --unix-socket "$socket" http://localhost/v1/health 2>/dev/null | jq -r '.pty_holder_pid // 0') == "$holder_pid" ]]; then
    kill "$holder_pid" 2>/dev/null || true
  fi
  if [[ -n $daemon_pid ]]; then
    kill "$daemon_pid" 2>/dev/null || true
    wait "$daemon_pid" 2>/dev/null || true
  fi
  if [[ $1 -ne 0 && -f "$scratch/daemon.log" ]]; then
    cat "$scratch/daemon.log" >&2
  fi
  rm -rf "$scratch"
}
trap 'cleanup "$?"' EXIT
trap 'exit 1' INT TERM

mkdir -p "$scratch/work/skills/swarx" "$scratch/cli-home" "$scratch/app-home" "$scratch/downloads" "$scratch/tools"
cd "$scratch/work"
printf 'Unrelated workspace skill\n' > skills/swarx/SKILL.md
socket="$scratch/daemon.sock"
clean=(env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin SWARX_SOCKET="$socket")

# Before publication, serve the two pinned release URLs from local build outputs.
# Installation, digest checks, filesystem updates and CLI execution are all real.
asset="swarx-$target.tar.gz"
ln -s "$output/$asset" "$scratch/downloads/$asset"
if command -v sha256sum >/dev/null; then digest=(sha256sum); else digest=(shasum -a 256); fi
(cd "$scratch/downloads" && "${digest[@]}" "$asset" > SHA256SUMS)
cat > "$scratch/tools/curl" <<'SH'
#!/bin/sh
set -eu
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) destination=$2; shift ;;
    https://*) url=$1 ;;
  esac
  shift
done
case "$url" in
  "$RELEASE_BASE/SHA256SUMS"|"$RELEASE_BASE/$ASSET") cp "$DOWNLOADS/${url##*/}" "$destination" ;;
  *) echo "Unexpected release URL: $url" >&2; exit 1 ;;
esac
SH
chmod +x "$scratch/tools/curl"
install_cli() {
  "${clean[@]}" HOME="$scratch/cli-home" PATH="$scratch/tools:/usr/bin:/bin:/usr/sbin:/sbin" \
    RELEASE_BASE="https://github.com/a1yamino/swarx/releases/download/$tag" \
    DOWNLOADS="$scratch/downloads" ASSET="$asset" sh "$repo/scripts/install-cli.sh" "$tag"
}
install_cli
# An invalid digest on update must leave the working installation usable.
printf '%064d  %s\n' 0 "$asset" > "$scratch/downloads/SHA256SUMS"
if install_cli > "$scratch/bad-update.log" 2>&1; then
  echo "Installer accepted a mismatched SHA-256" >&2
  exit 1
fi
grep -F '校验失败' "$scratch/bad-update.log" >/dev/null

verify_cli() {
  local bin=$1 resources=$2 test_home=$3 link
  local runner=("${clean[@]}" HOME="$test_home" "$bin")
  "${runner[@]}" doctor --json |
    jq -e --arg v "$version" --arg id "$revision" '.ok and .data.version == $v and .data.build_id == $id' >/dev/null
  "${runner[@]}" setup agy
  link="$test_home/.gemini/config/skills/swarx"
  [[ $(readlink "$link") == "$resources/skills/swarx" ]]
  diff -r "$repo/skills/swarx" "$link/"
}

cli="$scratch/cli-home/.local/bin/swarx"
resources="$scratch/cli-home/.local/share/swarx/cli"
verify_cli "$cli" "$resources" "$scratch/cli-home"
"${clean[@]}" HOME="$scratch/cli-home" "$cli" daemon >"$scratch/daemon.log" 2>&1 &
daemon_pid=$!
for ((attempt = 0; attempt < 100; attempt++)); do
  [[ -S $socket ]] && break
  kill -0 "$daemon_pid" || exit 1
  sleep 0.1
done
"${clean[@]}" HOME="$scratch/cli-home" "$cli" doctor --json |
  jq -e --arg id "$revision" '.ok and .data.daemon_running and .data.daemon_health.build_id == $id' >/dev/null
request=$(jq -nc --arg wd "$PWD" '{workspace_path:$wd, cwd:$wd, command:"/bin/sh", args:["-c", "echo swarx > shell-result"]}')
curl -fsS --unix-socket "$socket" -H 'Content-Type: application/json' \
  -d "$request" http://localhost/v1/pty/sessions | jq -e --arg wd "$PWD" '.session.cwd == $wd and (.session.id | length > 0)' >/dev/null
for ((attempt = 0; attempt < 50; attempt++)); do
  [[ -s shell-result ]] && break
  sleep 0.1
done
[[ $(cat shell-result) == swarx ]]
holder_pid=$(curl -fsS --unix-socket "$socket" http://localhost/v1/health |
  jq -er 'select(.terminal_retention_supported) | .pty_holder_pid | select(. > 0)')
case "$target" in
  darwin-*) /usr/sbin/lsof -Fn -p "$holder_pid" | grep -Fx "n$resources/libghostty-vt.dylib" >/dev/null ;;
  linux-*) grep -F " $resources/libghostty-vt.so" "/proc/$holder_pid/maps" >/dev/null ;;
esac

if [[ $target == darwin-* ]]; then
  ditto -x -k "$output/Swarx-macos-${target#darwin-}.zip" "$scratch"
  app="$scratch/Swarx.app/Contents"
  codesign --verify --deep --strict "$scratch/Swarx.app"
  for plist in "$app/Info.plist" "$app/Helpers/Swarx Tray.app/Contents/Info.plist"; do
    [[ $(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$plist") == "$version" ]]
  done
  verify_cli "$app/MacOS/swarx" "$app/Resources" "$scratch/app-home"
  "${clean[@]}" HOME="$scratch/app-home" "$app/MacOS/swarx-gui" --verify-startup > "$scratch/startup"
  grep -Fx "libghostty-vt loaded: $app/Resources/libghostty-vt.dylib" "$scratch/startup"
  grep -Fx "ApplicationVersion: $version" "$scratch/startup"
  grep -Fx 'NotificationsSupported: true' "$scratch/startup"
fi
printf 'Verified %s %s (%s)\n' "$target" "$version" "$revision"
