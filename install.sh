#!/usr/bin/env sh
# Install the Swarx standalone CLI binary.
# Configure client integrations with `swarx setup <codex|agy|claude>`.
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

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
LDFLAGS="-X github.com/stillpluto/swarx/internal/buildinfo.BuildID=$BUILD_ID"

echo "正在构建并安装 Swarx…"
(cd "$ROOT" && CGO_ENABLED=0 go install -ldflags "$LDFLAGS" ./cmd/swarx)

SWARX_BIN="$BIN_DIR/swarx"
echo "CLI 已安装到 $SWARX_BIN"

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
  echo "警告：检测到当前运行中的 swarxd 仍为旧版本。请在在途协作任务完成后重启 swarxd 使更新生效。" >&2
fi

echo "按需接入客户端（可选）：swarx setup codex | swarx setup agy | swarx setup claude"
