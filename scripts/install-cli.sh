#!/bin/sh
set -eu

fail() {
  printf 'Swarx 安装未完成：%s\n' "$*" >&2
  exit 1
}

stable_tag() {
  printf '%s\n' "$1" | LC_ALL=C awk '
    NR == 1 && /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/ { valid = 1 }
    END { exit (!valid || NR != 1) }
  '
}

download() {
  curl --disable --fail --silent --show-error --location \
    --proto '=https' --proto-redir '=https' "$@"
}

exists() {
  [ -e "$1" ] || [ -L "$1" ]
}

points_to_install() {
  [ -L "$cli_link" ] && [ "$(readlink "$cli_link")" = "$cli_bin" ]
}

cleanup() {
  status=$?
  trap '' HUP INT TERM
  keep_stage=no

  # The staged directory disappears only after it takes the live path.
  if [ "$publishing" = no ] || [ -d "$stage/payload" ]; then
    if [ -n "$stage" ] && [ -d "$stage/previous" ]; then
      if exists "$install_dir" || ! mv "$stage/previous" "$install_dir"; then
        printf '无法恢复旧版本。旧版本保存在 %s，处理 %s 的冲突后可移回原位。\n' \
          "$stage/previous" "$install_dir" >&2
        keep_stage=yes
      fi
    fi
    if [ "$creating_link" = yes ] && points_to_install; then
      rm -f "$cli_link" || printf '无法清理安装链接 %s。\n' "$cli_link" >&2
    fi
  fi
  if [ "$keep_stage" = no ] && [ -n "$stage" ]; then
    rm -rf "$stage" || printf '无法清理临时目录 %s。\n' "$stage" >&2
  fi
  rmdir "$lock_dir" || printf '无法清理安装锁 %s。\n' "$lock_dir" >&2
  exit "$status"
}

[ "$#" -le 1 ] || fail '用法为 sh install-cli.sh [vX.Y.Z]。'
command -v awk >/dev/null 2>&1 || fail '请先安装 awk，再运行本脚本。'
if [ "$#" -eq 1 ]; then
  stable_tag "$1" || fail '请用 vX.Y.Z 指定稳定版本，例如 v1.2.3。'
fi
case "${HOME:-}" in
  /*) ;;
  *) fail '请把 HOME 设为用户主目录的绝对路径。' ;;
esac

os=$(uname -s)
arch=$(uname -m)
case "$os" in
  Darwin)
    goos=darwin
    vt_lib=libghostty-vt.dylib
    # Rosetta shells report x86_64 even when the hardware supports arm64.
    if [ "$arch" = x86_64 ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null || :)" = 1 ]; then
      arch=arm64
    fi
    ;;
  Linux)
    goos=linux
    vt_lib=libghostty-vt.so
    ;;
  *) fail "此脚本支持 macOS 和 Linux，当前系统为 ${os}。" ;;
esac
case "$arch" in
  x86_64) goarch=amd64 ;;
  arm64|aarch64) goarch=arm64 ;;
  *) fail "此脚本支持 x86_64 和 ARM64，当前架构为 ${arch}。" ;;
esac

for tool in curl tar mktemp readlink; do
  command -v "$tool" >/dev/null 2>&1 || fail "请先安装 ${tool}，再运行本脚本。"
done
if command -v sha256sum >/dev/null 2>&1; then
  archive_hash() { sha256sum; }
elif command -v shasum >/dev/null 2>&1; then
  archive_hash() { shasum -a 256; }
else
  fail '请先安装 sha256sum 或 shasum，以便校验下载文件。'
fi

share_dir="$HOME/.local/share/swarx"
install_dir="$share_dir/cli"
cli_bin="$install_dir/swarx"
bin_dir="$HOME/.local/bin"
cli_link="$bin_dir/swarx"
marker="$install_dir/.swarx-release-cli"
marker_value=swarx-release-cli-v1
lock_dir="$share_dir/.cli-install.lock"
stage=
publishing=no
creating_link=no

mkdir -p "$share_dir" || fail "无法建立 ${share_dir}，请检查用户目录权限。"
if ! mkdir "$lock_dir" 2>/dev/null; then
  if exists "$lock_dir"; then
    fail "安装锁 $lock_dir 已存在。若已确认没有安装进程在运行，请用 rmdir 移除空的锁目录后重试。"
  fi
  fail "无法建立安装锁 ${lock_dir}，请检查目录权限。"
fi
trap cleanup 0
trap 'fail "安装已中断，请重新运行本脚本。"' HUP INT TERM

updating=no
if exists "$install_dir"; then
  if [ -L "$install_dir" ] || [ ! -d "$install_dir" ] ||
    [ -L "$marker" ] || [ ! -f "$marker" ] || [ "$(cat "$marker")" != "$marker_value" ]; then
    fail "安装位置 $install_dir 已被占用。请检查并移走冲突文件或目录后重试。"
  fi
  updating=yes
fi
if exists "$cli_link"; then
  if [ "$updating" = no ] || ! points_to_install; then
    fail "命令位置 $cli_link 已被占用。请检查并移走冲突文件或链接后重试。"
  fi
fi

releases=https://github.com/a1yamino/swarx/releases
if [ "$#" -eq 1 ]; then
  tag=$1
else
  latest=$(download --head --output /dev/null --write-out '%{url_effective}' "$releases/latest") ||
    fail '无法查询 GitHub 上的最新发布，请检查网络后重试。'
  tag=${latest#"$releases/tag/"}
  if [ "$latest" != "$releases/tag/$tag" ] || ! stable_tag "$tag"; then
    fail '暂未找到最新稳定发布，请检查 GitHub Releases 或指定稳定版本 vX.Y.Z。'
  fi
fi

asset="swarx-$goos-$goarch.tar.gz"
release="$releases/download/$tag"
stage=$(mktemp -d "$share_dir/.cli-install-XXXXXX") ||
  fail "无法在 $share_dir 建立临时目录，请检查权限和可用空间。"

download --output "$stage/SHA256SUMS" "$release/SHA256SUMS" ||
  fail "无法下载 $tag 的 SHA256SUMS，请确认该版本已发布并检查网络。"
expected=$(LC_ALL=C awk -v asset="$asset" '
  $2 == asset || $2 == "*" asset {
    matches++
    if (NF == 2 && length($1) == 64 && $1 !~ /[^0-9A-Fa-f]/) digest = tolower($1)
  }
  END {
    if (matches != 1 || digest == "") exit 1
    print digest
  }
' "$stage/SHA256SUMS") ||
  fail "$tag 的 SHA256SUMS 必须包含一条有效且唯一的 $asset 校验记录，请检查发布文件。"

download --output "$stage/$asset" "$release/$asset" ||
  fail "无法下载 $tag 的 ${asset}，请确认该平台的安装包已发布并检查网络。"
actual=$(archive_hash < "$stage/$asset") || fail "无法计算 $asset 的 SHA-256，请重新运行安装脚本。"
[ "${actual%% *}" = "$expected" ] ||
  fail "$tag 的 $asset 校验失败。请重新运行安装脚本，或检查 GitHub Releases 上的发布文件。"

payload="$stage/payload"
mkdir "$payload" || fail "无法准备解包目录 ${payload}，请检查权限和可用空间。"
tar -xzf "$stage/$asset" -C "$payload" ||
  fail "无法解包 ${asset}，请检查发布文件和可用空间。"
if [ -L "$payload/swarx" ] || [ ! -f "$payload/swarx" ] || [ ! -x "$payload/swarx" ] ||
  [ -L "$payload/$vt_lib" ] || [ ! -f "$payload/$vt_lib" ] ||
  [ -L "$payload/skills" ] || [ -L "$payload/skills/swarx" ] ||
  [ -L "$payload/skills/swarx/SKILL.md" ] || [ ! -f "$payload/skills/swarx/SKILL.md" ] ||
  exists "$payload/.swarx-release-cli"; then
  fail "$tag 的 $asset 包结构有误，请检查发布文件中的可执行文件、$vt_lib 和 skills/swarx/SKILL.md。"
fi
if ! staged_version=$("$payload/swarx" version); then
  if [ "$goos" = linux ]; then
    fail "无法运行 $tag 的 swarx。请确认当前系统是兼容 $goarch 架构的 glibc Linux。"
  fi
  fail "无法运行 $tag 的 swarx。请检查当前 macOS 版本及 $goarch 架构兼容性。"
fi
[ "$staged_version" = "swarx ${tag#v}" ] ||
  fail "$asset 的 CLI 版本与发布标签 $tag 不符（实际输出为 ${staged_version}）。请检查发布文件。"
printf '%s\n' "$marker_value" > "$payload/.swarx-release-cli" ||
  fail "无法写入安装标记，请检查 $share_dir 的权限和可用空间。"

if ! exists "$cli_link"; then
  mkdir -p "$bin_dir" || fail "无法建立 ${bin_dir}，请检查用户目录权限。"
  creating_link=yes
  ln -s "$cli_bin" "$cli_link" || fail "无法建立 ${cli_link}，请检查目标位置。"
fi
# Keep the skill directory at the same physical path. The previous tree stays
# in the staging directory until the replacement reaches that path.
publishing=yes
if [ "$updating" = yes ]; then
  mv "$install_dir" "$stage/previous" || fail "无法暂存旧版本 ${install_dir}，请检查目录权限。"
fi
mv "$payload" "$install_dir" || fail "无法安装到 ${install_dir}，请检查目录权限。"

printf 'Swarx %s 已安装到 %s。\n' "$tag" "$cli_link"
active_cli=$(command -v swarx 2>/dev/null || :)
if [ "$active_cli" != "$cli_link" ] && [ "$active_cli" != "$cli_bin" ]; then
  if [ -n "$active_cli" ]; then
    printf '当前 PATH 中的 swarx 为 %s。\n' "$active_cli"
  fi
  printf '%s\n' '要让当前终端优先使用刚安装的版本，请执行：' \
    '  export PATH="$HOME/.local/bin:$PATH"' \
    '也可以直接执行 "$HOME/.local/bin/swarx"。'
fi
