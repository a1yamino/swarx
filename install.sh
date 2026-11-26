#!/usr/bin/env sh
# Install Swarx standalone binaries (and Swarx.app on macOS).
# Client integrations (MCP / skills / hooks) are configured on demand via
# `swarx setup <codex|agy|claude>` or lazily on first desktop terminal launch.
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
OS=$(uname -s)

if ! command -v go >/dev/null 2>&1; then
  echo "安装未完成：未找到 go，请先安装 Go。" >&2
  exit 1
fi

GOBIN=$(go env GOBIN)
if [ -n "$GOBIN" ]; then
  BIN_DIR=$GOBIN
else
  GOPATH=$(go env GOPATH)
  BIN_DIR="${GOPATH%%:*}/bin"
fi

BUILD_ID=""
if command -v git >/dev/null 2>&1 && git -C "$ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  REV=$(git -C "$ROOT" rev-parse --short=12 HEAD 2>/dev/null || true)
  if [ -n "$REV" ]; then
    BUILD_ID="$REV"
    if [ -n "$(git -C "$ROOT" status --porcelain 2>/dev/null || true)" ]; then
      BUILD_ID="${BUILD_ID}-dirty"
    fi
  fi
fi
if [ -z "$BUILD_ID" ]; then
  BUILD_ID=$(date -u +%Y%m%d%H%M%S)
fi
LDFLAGS="-X github.com/a1yamino/swarx/internal/buildinfo.BuildID=$BUILD_ID"

echo "正在构建并安装 Swarx…"
if [ "$OS" = "Darwin" ]; then
  (cd "$ROOT" && CGO_ENABLED=0 go install -ldflags "$LDFLAGS" ./cmd/swarx ./cmd/swarx-gui)
else
  (cd "$ROOT" && CGO_ENABLED=0 go install -ldflags "$LDFLAGS" ./cmd/swarx)
fi

SWARX_BIN="$BIN_DIR/swarx"
echo "CLI 已安装到 $SWARX_BIN"

install_macos_app() {
  app_dir="/Applications"
  app_path="$app_dir/Swarx.app"
  stage_dir=$(mktemp -d "$app_dir/.swarx-install-XXXXXX")
  cleanup_stage() {
    rm -rf "$stage_dir"
  }
  trap cleanup_stage EXIT INT TERM

  staged="$stage_dir/Swarx.app"
  "$BIN_DIR/swarx-gui" --bundle-app "$staged"
  cp -p "$SWARX_BIN" "$staged/Contents/MacOS/swarx"
  codesign --force --deep --sign - "$staged"
  codesign --verify --deep --strict "$staged"

  if [ -e "$app_path" ]; then
    backup="$stage_dir/Swarx.app.old"
    mv "$app_path" "$backup"
    if ! mv "$staged" "$app_path"; then
      mv "$backup" "$app_path" || :
      echo "安装未完成：无法替换 $app_path" >&2
      exit 1
    fi
  else
    mv "$staged" "$app_path"
  fi

  rm -rf "$stage_dir"
  trap - EXIT INT TERM
  echo "桌面应用已安装到 $app_path"
}

if [ "$OS" = "Darwin" ]; then
  install_macos_app
fi

# Register the repo's skill directory in ~/.local/share/swarx/skills/swarx so
# `swarx setup <client>` can locate it from any working directory.
SKILL_SRC="$ROOT/skills/swarx"
if [ -f "$SKILL_SRC/SKILL.md" ]; then
  SKILL_STORE="$HOME/.local/share/swarx/skills"
  SKILL_LINK="$SKILL_STORE/swarx"
  mkdir -p "$SKILL_STORE"
  if [ -L "$SKILL_LINK" ]; then
    ln -sfn "$SKILL_SRC" "$SKILL_LINK"
  elif [ ! -e "$SKILL_LINK" ]; then
    ln -s "$SKILL_SRC" "$SKILL_LINK"
  fi
fi

RESOLVED_SWARX=$(command -v swarx 2>/dev/null || true)
if [ "$RESOLVED_SWARX" != "$SWARX_BIN" ]; then
  echo "提示：请确保 $BIN_DIR 在 PATH 中，以便终端找到刚安装的 swarx。"
fi

if "$SWARX_BIN" doctor --json 2>/dev/null | grep -q '"daemon_stale":true'; then
  echo "警告：检测到当前运行中的 swarxd 仍为旧版本（已保留运行以免中断活跃终端）。请在所有终端空闲后重启 swarxd 使守护进程修复生效。" >&2
fi

echo "按需接入客户端（可选）：swarx setup codex | swarx setup agy | swarx setup claude"
