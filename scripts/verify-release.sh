#!/usr/bin/env bash
# Smoke-test the extracted release archive from outside the checkout.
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
cleanup() {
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

mkdir -p "$scratch/work/skills/swarx" "$scratch/cli-home" "$scratch/downloads" "$scratch/tools"
cd "$scratch/work"
printf 'Unrelated workspace skill\n' > skills/swarx/SKILL.md
socket="$scratch/daemon.sock"
clean=(env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin SWARX_SOCKET="$socket")

# Simulate GitHub’s latest release redirect and serve the unpublished archives locally.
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
  "$RELEASES/latest") printf '%s/tag/%s' "$RELEASES" "$RELEASE_TAG" ;;
  "$RELEASES/download/$RELEASE_TAG/SHA256SUMS"|"$RELEASES/download/$RELEASE_TAG/$ASSET")
    cp "$DOWNLOADS/${url##*/}" "$destination" ;;
  *) echo "Unexpected release URL: $url" >&2; exit 1 ;;
esac
SH
chmod +x "$scratch/tools/curl"
install_cli() {
  "${clean[@]}" HOME="$scratch/cli-home" PATH="$scratch/tools:/usr/bin:/bin:/usr/sbin:/sbin" \
    RELEASES="https://github.com/stillpluto/swarx/releases" RELEASE_TAG="$tag" \
    DOWNLOADS="$scratch/downloads" ASSET="$asset" sh "$repo/scripts/install-cli.sh" "$@"
}
install_cli
# An invalid digest on update must leave the working installation usable.
printf '%064d  %s\n' 0 "$asset" > "$scratch/downloads/SHA256SUMS"
if install_cli "$tag" > "$scratch/bad-update.log" 2>&1; then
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

# Exercise a real task lifecycle against the packaged daemon.
lead=("${clean[@]}" HOME="$scratch/cli-home" SWARX_LEAD_SOURCE="verify:smoke" "$cli" --json)
task_id=$("${lead[@]}" create-task --workspace "$PWD" --lead-agent agy --title "Release smoke" --goal "Verify packaged runtime" |
  jq -er 'select(.ok) | .data.task.id')
"${lead[@]}" status --task "$task_id" | jq -e --arg id "$task_id" '.ok and .data.task.id == $id and .data.task.status == "active"' >/dev/null
"${lead[@]}" complete --task "$task_id" --summary "Smoke verified" | jq -e '.ok and .data.status == "completed"' >/dev/null

printf 'Verified %s %s (%s)\n' "$target" "$version" "$revision"
