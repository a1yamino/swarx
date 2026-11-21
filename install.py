#!/usr/bin/env python3
"""Install Swarx from this checkout, optionally connecting it to Codex."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


ROOT = Path(__file__).resolve().parent
MCP_ARGS = ["mcp", "--mode=lead", "--lead-agent", "codex"]
MCP_LEAD_TOOLS = {
    "swarm_list_profiles", "swarm_create_task", "swarm_spawn",
    "swarm_wait", "swarm_inbox", "swarm_post", "swarm_reply",
    "swarm_approve", "swarm_set_approval_mode", "swarm_merge",
    "swarm_switch_profile", "swarm_complete",
}
SWARX_CONTEXT_ENV = {"HOME", "SWARX_SOCKET", "SWARX_STATE_DIR", "SWARX_CONFIG_DIR", "SWARX_TASK_ID"}


def output(*args, cwd=None):
    return subprocess.check_output(args, text=True, cwd=cwd).strip()


def matches_lead_args(args):
    if not args or args[0] != "mcp":
        return False
    options = {"mode": "lead"}
    rest = iter(args[1:])
    for arg in rest:
        flag, equals, value = arg.partition("=")
        if flag not in ("--mode", "-mode", "--lead-agent", "-lead-agent"):
            return False
        options[flag.lstrip("-")] = value if equals else next(rest, None)
    return options == {"mode": "lead", "lead-agent": "codex"}


def verify_codex_server(server, binary):
    transport = server.get("transport", {})
    command = shutil.which(transport.get("command", ""))
    if not server.get("enabled"):
        conflict = "服务已禁用"
    elif not (transport.get("type") == "stdio" and command and os.path.samefile(command, binary)
              and matches_lead_args(transport.get("args"))):
        conflict = "启动命令或参数不同"
    elif transport.get("cwd") is not None:
        conflict = "固定了工作目录，会改变默认工作区"
    elif SWARX_CONTEXT_ENV.intersection(transport.get("env") or {}):
        conflict = "环境变量会改写 Swarx 的后台连接或任务上下文"
    else:
        filtered_tools = MCP_LEAD_TOOLS.intersection(server.get("disabled_tools") or [])
        enabled_tools = server.get("enabled_tools")
        if enabled_tools is not None:
            filtered_tools.update(MCP_LEAD_TOOLS.difference(enabled_tools))
        if not filtered_tools:
            return
        conflict = f"缺少前台工具 {', '.join(sorted(filtered_tools))}"
    raise ValueError(f"Codex 已有同名 swarx 配置且{conflict}，已保留。请用 codex mcp get swarx 查看。")


def configure_codex(binary, skill_dir):
    binary = Path(binary).resolve(strict=True)
    skill_dir = Path(skill_dir).resolve(strict=True)
    link = Path.home() / ".agents" / "skills" / "swarx"
    if os.path.lexists(link) and link.resolve() != skill_dir:
        raise ValueError(f"已有其他 Swarx 技能，已保留。请检查 {link}")

    # Resolve the global registration outside any trusted project configuration.
    with tempfile.TemporaryDirectory(prefix="swarx-codex-") as codex_cwd:
        servers = json.loads(output("codex", "mcp", "list", "--json", cwd=codex_cwd))
        registered = any(s["name"] == "swarx" for s in servers)
        if registered:
            verify_codex_server(json.loads(output("codex", "mcp", "get", "swarx", "--json", cwd=codex_cwd)), binary)

        report = json.loads(output(binary, "--json", "--no-auto-start", "doctor"))["data"]
        if report["daemon_running"] and not report["daemon_health"].get("worker_mcp_overrides_global"):
            raise ValueError("Swarx 已安装。当前后台仍是旧版。请在现有任务和终端结束后重启 swarxd，再运行 --with-codex，以便后台成员使用自己的 MCP 工具。")

        if not registered:
            subprocess.run(["codex", "mcp", "add", "swarx", "--", binary, *MCP_ARGS], cwd=codex_cwd, check=True)
            verify_codex_server(json.loads(output("codex", "mcp", "get", "swarx", "--json", cwd=codex_cwd)), binary)

    if not link.exists():
        link.parent.mkdir(parents=True, exist_ok=True)
        link.symlink_to(skill_dir, target_is_directory=True)
    print("Codex 已接入 Swarx，沿用已有配置。" if registered else "Codex 已接入 Swarx。")


def install_desktop(bin_dir):
    app = Path("/Applications/Swarx.app")
    with tempfile.TemporaryDirectory(prefix=".swarx-install-", dir=app.parent) as temp:
        staged = Path(temp) / app.name
        subprocess.run([bin_dir / "swarx-gui", "--bundle-app", staged], check=True)
        shutil.copy2(bin_dir / "swarx", staged / "Contents/MacOS/swarx")
        subprocess.run(["codesign", "--force", "--deep", "--sign", "-", staged], check=True)
        subprocess.run(["codesign", "--verify", "--deep", "--strict", staged], check=True)
        if app.exists():
            # macOS renamex_np(RENAME_SWAP) keeps the installed app available during replacement.
            import ctypes
            libc = ctypes.CDLL(None, use_errno=True)
            if libc.renamex_np(os.fsencode(staged), os.fsencode(app), 2) != 0:
                raise OSError(ctypes.get_errno(), "无法替换已安装的 Swarx.app")
        else:
            staged.rename(app)
    print(f"桌面应用已安装到 {app}")


def main():
    parser = argparse.ArgumentParser(description="安装 Swarx，在 macOS 上同时安装桌面应用。")
    options = parser.add_mutually_exclusive_group()
    options.add_argument("--with-codex", dest="codex", action="store_true", help="安装技能并注册 Codex MCP")
    options.add_argument("--without-codex", dest="codex", action="store_false", help="跳过 Codex 接入")
    parser.set_defaults(codex=None)
    parser.add_argument("--with-agy", action="store_true", help="为 Antigravity CLI 安装 Swarx 技能")
    args = parser.parse_args()
    choice = args.codex
    if choice is None and not args.with_agy and sys.stdin.isatty():
        choice = input("接入 Codex（安装技能并注册 MCP）？[y/N] ").strip().lower() in ("y", "yes", "是")
    if choice and not shutil.which("codex"):
        raise ValueError("未找到 codex。请先安装 Codex CLI，或使用 --without-codex 仅安装 Swarx。")

    gobin = output("go", "env", "GOBIN")
    bin_dir = Path(gobin) if gobin else Path(output("go", "env", "GOPATH").split(os.pathsep)[0]) / "bin"
    packages = ["./cmd/swarx"]
    if sys.platform == "darwin":
        packages.append("./cmd/swarx-gui")
    subprocess.run(["go", "install", *packages], env={**os.environ, "CGO_ENABLED": "0"}, cwd=ROOT, check=True)
    binary = bin_dir / "swarx"
    print(f"CLI 已安装到 {binary}")
    if sys.platform == "darwin":
        install_desktop(bin_dir)
    if choice:
        configure_codex(binary, ROOT / "skills/swarx")
    if args.with_agy:
        link = Path.home() / ".gemini" / "config" / "skills" / "swarx"
        skill_dir = ROOT / "skills/swarx"
        if os.path.lexists(link) and link.resolve() != skill_dir:
            raise ValueError(f"已有其他 Antigravity Swarx 技能，已保留。请检查 {link}")
        if not link.exists():
            link.parent.mkdir(parents=True, exist_ok=True)
            link.symlink_to(skill_dir, target_is_directory=True)
        print("Antigravity CLI 已接入 Swarx 技能。")
    if shutil.which("swarx") != str(binary):
        print(f"请确保 {bin_dir} 在 PATH 中，以便终端找到刚安装的 swarx。")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, subprocess.CalledProcessError) as e:
        sys.exit(f"安装未完成：{e}")
