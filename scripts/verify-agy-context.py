#!/usr/bin/env python3
"""Verify real agy conversation changes and task routing in an isolated Swarx daemon.

Uses the signed-in agy profile and an idle Swarx test conversation. Run against
an uninstalled build with --explicit-title, or an installed CLI with its normal
agy integration. No model prompt is sent.
"""

import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import runpy
import select
import shlex
import shutil
import subprocess
import threading
import time


retention = runpy.run_path(str(Path(__file__).with_name("verify-terminal-retention.py")))
Rig = retention["Rig"]
UnixHTTP = retention["UnixHTTP"]
await_result = retention["await_result"]
require = retention["require"]

TABS = "/v1/tabs"
PTYS = "/v1/pty/sessions"
TASKS = "/v1/tasks"
CONVERSATION_ID = re.compile(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", re.I)
AGY_META = "antigravity.google/root_conversation_id"


def saved_test_conversation(home, requested):
    profile = home / ".gemini/antigravity-cli"
    if requested:
        require(CONVERSATION_ID.fullmatch(requested), "Invalid --test-conversation ID")
        return requested

    cache = json.loads((profile / "cache/last_conversations.json").read_text())
    candidates = []
    for workspace, conversation in cache.items():
        path = Path(workspace)
        name = path.name.lower()
        if not re.search(r"/(?:tmp|var/folders)/", workspace) or not {"swarx", "agy"}.issubset(set(re.split(r"[._-]", name))):
            continue
        if not CONVERSATION_ID.fullmatch(conversation):
            continue
        db = profile / "conversations" / f"{conversation}.db"
        if db.is_file() and time.time() - db.stat().st_mtime > 86400:
            candidates.append((not path.exists(), db.stat().st_mtime, conversation))
    require(candidates, "No older Swarx agy test conversation found. Supply an idle test ID with --test-conversation")
    return min(candidates)[2]


def request(rig, method, path, body=None):
    conn = UnixHTTP(rig.socket)
    if method == "DELETE":
        conn.timeout = 10
    try:
        conn.request(method, path, json.dumps(body) if body is not None else None,
                     {"Content-Type": "application/json"})
        reply = conn.getresponse()
        # Paths and error bodies can include private identifiers. Report only the status.
        require(200 <= reply.status < 300, f"{method} request returned HTTP {reply.status}")
        return json.load(reply)
    finally:
        conn.close()


class MCP:
    def __init__(self, proc):
        self.proc = proc
        self.message_id = 0

    def call(self, method, params=None):
        self.message_id += 1
        message = {"jsonrpc": "2.0", "id": self.message_id, "method": method, "params": params or {}}
        self.proc.stdin.write(json.dumps(message) + "\n")
        self.proc.stdin.flush()
        ready, _, _ = select.select([self.proc.stdout], [], [], 10)
        require(ready, f"MCP timed out on {method}")
        reply = json.loads(self.proc.stdout.readline())
        require(reply.get("id") == self.message_id and "result" in reply, f"Unexpected MCP response to {method}")
        return reply["result"]

    def tool(self, name, conversation, arguments=None):
        reply = self.call("tools/call", {"name": name, "arguments": arguments or {}, "_meta": {AGY_META: conversation}})
        data = json.loads(reply["content"][0]["text"])
        return data, data.get("error", {}).get("code") if reply.get("isError") else None


@contextlib.contextmanager
def launch_mcp(rig, env, workspace):
    proc = subprocess.Popen([rig.binary, "--no-auto-start", "mcp", "--workspace", workspace], cwd=workspace,
                           env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    try:
        mcp = MCP(proc)
        mcp.call("initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
                                "clientInfo": {"name": "verify-agy-context", "version": "1"}})
        proc.stdin.write('{"jsonrpc":"2.0","method":"notifications/initialized"}\n')
        proc.stdin.flush()
        yield mcp
    finally:
        proc.stdin.close()
        try:
            proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=3)
        proc.stdout.close()


def cli(rig, env, workspace, *args):
    proc = subprocess.run([rig.binary, "--no-auto-start", "--json", *args], cwd=workspace, env=env,
                          capture_output=True, text=True, timeout=15)
    require(proc.stdout, f"CLI {args[0]} did not return a JSON envelope (exit {proc.returncode})")
    reply = json.loads(proc.stdout)
    if not reply.get("ok"):
        return {}, reply.get("error", {}).get("code")
    require(proc.returncode == 0, f"CLI {args[0]} exited {proc.returncode} after a success response")
    return reply["data"], None


def discard_output(pipe):
    # A resumed conversation can redraw its transcript. Do not record terminal bytes.
    while os.read(pipe.fileno(), 8192):
        pass


def submit(attachment, command):
    attachment.send(command.encode())
    time.sleep(0.2)  # A separate Enter is interpreted as a key instead of pasted text.
    attachment.send(b"\r")


def start_terminal(rig, workspace, entry, agy_argv):
    cwd = str(workspace)
    provider = "agy" if entry == "agy" else "shell"
    tab = request(rig, "POST", TABS, {"workspace_path": cwd, "cwd": cwd, "provider": provider, "title": "AGY switch verification"})
    argv = agy_argv if entry == "agy" else ["/bin/sh", "-i"]
    terminal = request(rig, "POST", PTYS, {
        "workspace_path": cwd, "cwd": cwd, "tab_id": tab["id"], "command": argv[0], "argv": argv,
        "cols": 140, "rows": 36,
        "env": {"PATH": rig.env["PATH"], "HOME": rig.env["HOME"]},
    })["session"]
    require(terminal["tab_id"] == tab["id"], "Created terminal does not belong to its tab")
    return tab["id"], terminal["id"]


def verify_entry(rig, entry, agy, a_id, explicit_title):
    workspace = rig.cwd / entry
    workspace.mkdir()
    settings = {"trustedWorkspaces": [str(workspace)]}
    if explicit_title:
        settings["title"] = {"type": "command", "command": "exec " + shlex.join([str(rig.binary), "session", "agy-title"])}

    native_log = rig.root / f"{entry}-agy.private"
    agy_argv = [str(agy), "--conversation", a_id, "--settings", json.dumps(settings), "--log-file", str(native_log)]
    tab_id, pty_id = start_terminal(rig, workspace, entry, agy_argv)
    tab_path, pty_path = f"{TABS}/{tab_id}", f"{PTYS}/{pty_id}"
    env = {**rig.env, "SWARX_TAB_ID": tab_id, "SWARX_PTY_SESSION_ID": pty_id}

    def pty_state():
        return request(rig, "GET", pty_path)

    def observed(label, matches, task_id):
        def check():
            terminal = pty_state()
            context = terminal.get("activity", {}).get("agy_context")
            if not context or not matches(context["conversation_id"]):
                return None
            tab = request(rig, "GET", tab_path)
            if terminal.get("task_id") == task_id and tab.get("active_task_id") == task_id:
                return context
            return None

        result = await_result(label, check, timeout=25)
        require(result["pid"] > 0 and result["revision"] > 0, "AGY context lacks live process identity")
        rig.event(label, entry=entry, pid=result["pid"], revision=result["revision"], has_task=task_id is not None)
        return result

    def agy_cli(conversation, *args):
        return cli(rig, {**env, "ANTIGRAVITY_CONVERSATION_ID": conversation}, workspace, *args)

    def check_status(mcp, conversation, task_id):
        cli_data, cli_error = agy_cli(conversation, "status")
        mcp_data, mcp_error = mcp.tool("swarm_status", conversation)
        if task_id is None:
            require("task" not in cli_data and "task" not in mcp_data, "Unbound conversation returned a current task")
            require(cli_error in {None, "not_found", "invalid_argument"}, f"Unexpected CLI error for unbound conversation: {cli_error}")
            require(mcp_error in {None, "not_found", "invalid_argument"}, f"Unexpected MCP error for unbound conversation: {mcp_error}")
            return
        require(cli_error is None and cli_data.get("task", {}).get("id") == task_id, f"Implicit CLI status did not select the expected task (error: {cli_error})")
        require(mcp_error is None and mcp_data.get("task", {}).get("id") == task_id, f"Implicit MCP status did not select the expected task (error: {mcp_error})")

    def check_stale_identity(mcp, stale_id):
        _, cli_error = agy_cli(stale_id, "status")
        _, mcp_error = mcp.tool("swarm_status", stale_id)
        require(cli_error == "conflict" and mcp_error == "conflict", "CLI and MCP must reject conversation metadata for the previous chat")
        rig.event("stale metadata rejected", entry=entry, cli=cli_error, mcp=mcp_error)

    def binding(task_id, expected):
        snap = request(rig, "GET", f"{TASKS}/{task_id}")
        saved = snap.get("session_binding", {})
        require(saved.get("provider") == "agy" and saved.get("external_session_id") == expected,
                "Task's original AGY session binding was lost or overwritten")

    try:
        tab = {"id": tab_id}
        with rig.attach(tab, entry) as attachment, launch_mcp(rig, env, workspace) as mcp:
            drain = threading.Thread(target=discard_output, args=(attachment.proc.stdout,), daemon=True)
            drain.start()
            try:
                if entry == "shell":
                    await_result("ordinary Shell foreground", lambda: pty_state().get("activity", {}).get("foreground_provider") == "shell")
                    submit(attachment, shlex.join(agy_argv))
                first = observed("A unbound", lambda value: value == a_id, None)
                check_status(mcp, a_id, None)

                created, error = agy_cli(a_id, "create", "--title", "甲", "--goal", "Verify live AGY routing", "--lead-agent", "agy", "--worktree", "off")
                require(error is None and created.get("task", {}).get("id"), f"CLI did not create task 甲 (error: {error})")
                task_a = created["task"]["id"]
                observed("A task 甲", lambda value: value == a_id, task_a)
                check_status(mcp, a_id, task_a)
                binding(task_a, a_id)

                submit(attachment, "/new")
                new = observed("B unbound", lambda value: bool(value and value != a_id), None)
                require(new["pid"] == first["pid"] and new["revision"] > first["revision"], "/new did not change the live AGY conversation in the same process")
                b_id = new["conversation_id"]
                check_status(mcp, b_id, None)
                check_stale_identity(mcp, a_id)
                binding(task_a, a_id)

                created, error = mcp.tool("swarm_create_task", b_id, {"title": "乙", "goal": "Verify live AGY routing", "lead_agent": "agy", "worktree_mode": "off"})
                task_b = created.get("task", {}).get("id")
                require(error is None and task_b and task_b != task_a, f"MCP did not create distinct task 乙 (error: {error})")
                observed("B task 乙", lambda value: value == b_id, task_b)
                check_status(mcp, b_id, task_b)
                binding(task_b, b_id)

                submit(attachment, f"/resume {a_id}")
                returned = observed("A restored task 甲", lambda value: value == a_id, task_a)
                require(returned["pid"] == first["pid"] and returned["revision"] > new["revision"], "/resume did not restore A in the same AGY process")
                check_status(mcp, a_id, task_a)
                check_stale_identity(mcp, b_id)
                binding(task_a, a_id)
                binding(task_b, b_id)
                print(f"PASS {entry}: A/甲 → B/空 → B/乙 → A/甲; both task bindings preserved, stale metadata rejected", flush=True)
                submit(attachment, "/quit")
            finally:
                if attachment.proc.poll() is None:
                    attachment.proc.terminate()
                drain.join(timeout=3)
    finally:
        try:
            request(rig, "DELETE", pty_path)
        finally:
            native_log.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path, help="Path to the swarx binary to verify")
    parser.add_argument("--test-conversation", help="An existing idle agy test conversation, if automatic selection is unavailable")
    parser.add_argument("--explicit-title", action="store_true", help="Inject test-build callback without installing global agy configuration")
    args = parser.parse_args()
    binary = args.binary.resolve(strict=True)
    agy = shutil.which("agy")
    require(agy, "agy was not found in PATH")
    home = Path.home()
    a_id = saved_test_conversation(home, args.test_conversation)
    os.umask(0o077)
    for entry in ("agy", "shell"):
        # The same test conversation must start unbound for both entry points.
        # A separate daemon prevents the first run's valid task from carrying over.
        with Rig(binary, os.environ.get("MYGO_GHOSTTY_VT")) as rig:
            rig.env["HOME"] = str(home)
            rig.env["PATH"] = f"{binary.parent}:{os.environ['PATH']}"
            rig.start_daemon()
            verify_entry(rig, entry, Path(agy), a_id, args.explicit_title)
            print(f"Anonymized {entry} trace: {rig.root / 'trace.jsonl'}", flush=True)


if __name__ == "__main__":
    main()
