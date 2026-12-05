#!/usr/bin/env python3
"""Exercise terminal retention with built Swarx binaries and a private state directory.

Same build: python3 scripts/verify-terminal-retention.py /path/to/swarx
Upgrade:    python3 scripts/verify-terminal-retention.py /path/to/A/swarx --candidate /path/to/B/swarx
Set --ghostty /path/to/libghostty-vt.dylib (or .so) for standalone source builds.
"""

import argparse
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import select
import signal
import socket
import sqlite3
import subprocess
import tempfile
import time


ATTACH_TIMEOUT = 10
FIXTURE_SESSION = "fcd08827-2dd1-45f6-a136-345dcad5aac0"


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def fields(record, **expected):
    require(all(record.get(key) == value for key, value in expected.items()),
            f"Expected {expected}, got {record}")


def await_result(message, check, timeout=10):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        time.sleep(0.05)
    raise RuntimeError(f"Timed out waiting for {message}")


def process_exists(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    return True


class UnixHTTP(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("localhost", timeout=2)
        self.path = path

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(str(self.path))


def get_json(socket_path, path):
    conn = UnixHTTP(socket_path)
    try:
        conn.request("GET", path)
        response = conn.getresponse()
        require(response.status == 200, f"GET {path} returned {response.status}")
        return json.load(response)
    finally:
        conn.close()


class Attachment:
    def __init__(self, proc, log):
        self.proc = proc
        self.log = log
        self.output = bytearray()

    def send(self, data):
        self.proc.stdin.write(data)
        self.proc.stdin.flush()

    def expect(self, marker):
        def received():
            if marker in self.output:
                return True
            if select.select([self.proc.stdout], [], [], 0.1)[0]:
                chunk = os.read(self.proc.stdout.fileno(), 8192)
                require(chunk, f"Attach closed while waiting for {marker!r}. See {self.log}")
                self.record(chunk)
            return marker in self.output

        await_result(f"{marker!r} in {self.log}", received, ATTACH_TIMEOUT)

    def record(self, chunk):
        self.output.extend(chunk)
        with self.log.open("ab") as target:
            target.write(chunk)

    def finish(self, code=0):
        tail, _ = self.proc.communicate(timeout=ATTACH_TIMEOUT)
        self.record(tail)
        require(self.proc.returncode == code,
                f"Attach exited {self.proc.returncode}, expected {code}. See {self.log}")

    def detach(self):
        self.send(b"\x1d")
        self.finish()


class Rig:
    def __init__(self, binary, ghostty):
        self.binary = binary
        self.daemon = None
        self.generation = 0
        self.root = Path(tempfile.mkdtemp(prefix="swrx-test-", dir="/tmp")).resolve()
        self.cwd = self.root / "work"
        self.socket = self.root / "d.sock"
        self.holder = self.root / "state" / "pty" / "host.sock"
        self.db_uri = (self.root / "state" / "state.db").as_uri() + "?mode=ro"
        self.env = {
            "HOME": str(self.root / "home"),
            "PATH": f"{self.root / 'tools'}:/usr/bin:/bin:/usr/sbin:/sbin",
            "SHELL": "/bin/sh",
            "TERM": "xterm-256color",
            "SWARX_SOCKET": str(self.socket),
            "SWARX_STATE_DIR": str(self.root / "state"),
            "SWARX_CONFIG_DIR": str(self.root / "config"),
        }
        if ghostty:
            self.env["MYGO_GHOSTTY_VT"] = str(ghostty)
        for directory in (self.cwd, self.root / "home", self.root / "tools"):
            directory.mkdir()

    def __enter__(self):
        print(f"Evidence directory: {self.root}", flush=True)
        return self

    def __exit__(self, *_):
        try:
            self.stop_daemon(signal.SIGTERM, allow_failure=True)
        finally:
            with contextlib.suppress(FileNotFoundError, ConnectionRefusedError, ProcessLookupError):
                self.stop_holder(self.holder_identity())

    def event(self, name, **values):
        with (self.root / "trace.jsonl").open("a", encoding="utf-8") as target:
            target.write(json.dumps({"event": name, **values}) + "\n")

    def health(self):
        try:
            return get_json(self.socket, "/v1/health")
        except (FileNotFoundError, ConnectionRefusedError):
            return None

    def start_daemon(self, binary=None):
        if binary:
            self.binary = binary
        require(self.daemon is None, "Previous daemon is still running")
        self.generation += 1
        with (self.root / f"daemon-{self.generation}.log").open("wb") as log:
            self.daemon = subprocess.Popen([self.binary, "daemon"], cwd=self.cwd, env=self.env,
                                           stdin=subprocess.DEVNULL, stdout=log, stderr=log)
        health = await_result(f"daemon {self.generation} health", self.health)
        fields(health, pid=self.daemon.pid, socket_path=str(self.socket), terminal_retention_supported=True)
        self.event("daemon-start", binary=str(self.binary), **health)
        return health

    def stop_daemon(self, sig, allow_failure=False):
        if self.daemon is None:
            return
        proc, self.daemon = self.daemon, None
        if proc.poll() is None:
            proc.send_signal(sig)
        try:
            code = proc.wait(timeout=7)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=3)
            if not allow_failure:
                raise
            return
        expected = 0 if sig == signal.SIGTERM else -sig
        require(allow_failure or code == expected, f"Daemon exited {code} after {sig.name}, expected {expected}")
        self.event("daemon-stop", pid=proc.pid, signal=sig.name, exit_code=code)

    def holder_identity(self):
        return get_json(self.holder, "/internal/pty-holder/v1/identity")

    def stop_holder(self, expected):
        fields(self.holder_identity(), id=expected["id"], pid=expected["pid"])
        os.kill(expected["pid"], signal.SIGKILL)
        self.event("holder-stop", **expected)

    def cli(self, *args, json_output=True, stdin=None, cwd=None):
        flags = ["--no-auto-start"] + (["--json"] if json_output else [])
        cmd = subprocess.run([self.binary, *flags, *args], cwd=cwd or self.cwd, env=self.env,
                             input=stdin, capture_output=True, text=True, timeout=15)
        require(cmd.returncode == 0, f"{cmd.args} exited {cmd.returncode}: {cmd.stdout} {cmd.stderr}")
        if not json_output:
            return cmd.stdout
        payload = json.loads(cmd.stdout)
        require(payload["ok"], f"{cmd.args} failed: {payload}")
        return payload["data"]

    def run(self, *argv, cwd=None):
        args = ("--", *argv) if argv else ()
        tab = self.cli("term", "run", "--detach", *args, cwd=cwd)
        self.event("terminal-start", **tab)
        return tab

    def tab(self, terminal):
        tabs = self.cli("term", "ls")["tabs"]
        return next(tab for tab in tabs if tab["id"] == terminal["id"])

    def persisted_cwd(self, terminal):
        with contextlib.closing(sqlite3.connect(self.db_uri, uri=True, timeout=1.0)) as db:
            row = db.execute("SELECT last_local_cwd FROM pty_sessions WHERE id = ?",
                             (terminal["pty_session_id"],)).fetchone()
        return row[0] if row else None

    def tab_when(self, terminal, check, description):
        def matching():
            tab = self.tab(terminal)
            return tab if check(tab) else None

        tab = await_result(description, matching, timeout=20)
        self.event(description, **tab)
        return tab

    @contextlib.contextmanager
    def attach(self, terminal, name):
        log_path = self.root / f"attach-{name}.log"
        proc = subprocess.Popen([self.binary, "--no-auto-start", "term", "attach", terminal["id"]],
                                cwd=self.cwd, env=self.env, stdin=subprocess.PIPE,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        try:
            yield Attachment(proc, log_path)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait(timeout=3)
            proc.stdin.close()
            proc.stdout.close()


def exercise(rig, candidate):
    # The live shell and long jobs all record their real PID and argv on each launch.
    (rig.cwd / "live.sh").write_text("""printf '%s\\n' "$$" >> live-starts
printf 'PROGRESS:before\\n'
exec /bin/sh -i
""")
    (rig.cwd / "job.sh").write_text("""printf '%s|%s\\n' "$$" "$2" >> "$1"
if [ "$1" = exit-starts ]; then
    while [ ! -f exit-gate ]; do sleep 0.05; done
    exit 7
fi
while :; do sleep 0.1; done
""")
    fake = rig.root / "tools" / "codex"
    fake.write_text("""#!/bin/sh
printf '%s|%s\\n' "$1" "${2-}" >> "$HOME/native-starts"
while :; do sleep 0.1; done
""")
    fake.chmod(0o700)

    first = rig.start_daemon()
    shell = rig.run()
    started = rig.tab(shell)
    fields(started, pty_session_id=shell["pty_session_id"], provider="shell", terminal_status="running")
    require(not get_json(rig.socket, "/v1/tasks").get("tasks"), "Opening a Shell created a collaboration task")
    rig.event("ordinary-shell", **started)
    live = rig.run("/bin/sh", "live.sh")
    exit_job = rig.run("/bin/sh", "job.sh", "exit-starts", "argument with spaces")
    holder = rig.holder_identity()
    fields(rig.health(), pty_holder_pid=holder["pid"])
    rig.event("holder-start", **holder)
    pid_file = rig.cwd / "live-starts"
    live_pid = await_result("live shell PID", lambda: pid_file.read_text().strip() if pid_file.exists() else "")
    with rig.attach(live, "before") as viewer:
        viewer.expect(b"PROGRESS:before\r\n")
        viewer.send(b"SWARX_E2E_PRIVATE=only-in-this-shell; printf 'LOCAL:%s\\n' \"$SWARX_E2E_PRIVATE\"\n")
        viewer.expect(b"LOCAL:only-in-this-shell\r\n")
        half = b"printf 'HALF:%s\\n' \"$SWARX_E2E"
        viewer.send(half)
        viewer.expect(half)
        viewer.detach()

    rig.stop_daemon(signal.SIGTERM)
    second = rig.start_daemon(candidate)
    require(second["pid"] != first["pid"], "Planned restart reused the daemon PID")
    fields(rig.holder_identity(), **holder)
    fields(rig.tab(live), pty_session_id=live["pty_session_id"], terminal_status="running")
    with rig.attach(live, "planned-restart") as viewer:
        viewer.expect(b"PROGRESS:before\r\n")
        viewer.send(b"_PRIVATE\"; printf 'once\\n' >> half-lines\n")
        viewer.expect(b"HALF:only-in-this-shell\r\n")
        viewer.send(b"(while [ ! -f live-gate ]; do sleep 0.05; done; printf '\\nPROGRESS:offline\\n'; : > live-continued) &\n")
        viewer.send(b"printf 'BACKGROUND-STARTED\\n'\n")
        viewer.expect(b"BACKGROUND-STARTED\r\n")
        viewer.detach()
    require((rig.cwd / "half-lines").read_text().splitlines() == ["once"], "Pending input executed more than once")

    rig.stop_daemon(signal.SIGKILL)
    (rig.cwd / "live-gate").touch()
    (rig.cwd / "exit-gate").touch()
    await_result("background output while daemon is down", (rig.cwd / "live-continued").exists)
    exit_pid, exact_arg = (rig.cwd / "exit-starts").read_text().strip().split("|", 1)
    require(exact_arg == "argument with spaces", "CLI changed the program's argv")
    await_result("process exit while daemon is down", lambda: not process_exists(int(exit_pid)))
    third = rig.start_daemon()
    require(third["pid"] not in {first["pid"], second["pid"]}, "Forced restart reused a daemon PID")
    fields(rig.holder_identity(), **holder)
    rig.tab_when(exit_job, lambda tab: tab.get("exit_code") == 7, "offline exit code 7")
    fields(rig.tab(exit_job), pty_session_id=exit_job["pty_session_id"], terminal_status="exited", exit_code=7)
    with rig.attach(live, "forced-restart") as viewer, rig.attach(live, "second-viewer") as neighbor_view:
        viewer.expect(b"PROGRESS:offline\r\n")
        neighbor_view.expect(b"PROGRESS:offline\r\n")
        viewer.send(b"printf 'PROGRESS:after:%s:%s\\n' \"$$\" \"$SWARX_E2E_PRIVATE\"\n")
        marker = f"PROGRESS:after:{live_pid}:only-in-this-shell\r\n".encode()
        for attached in (viewer, neighbor_view):
            attached.expect(marker)
            points = [attached.output.find(x) for x in (b"PROGRESS:before\r\n", b"PROGRESS:offline\r\n", marker)]
            require(points == sorted(points) and min(points) >= 0, "PTY output markers were out of order")
            require(all(attached.output.count(x) == 1 for x in (b"PROGRESS:before\r\n", b"PROGRESS:offline\r\n", marker)),
                    "PTY output markers were duplicated")
            attached.detach()
    require(pid_file.read_text().splitlines() == [live_pid], "Live shell started more than once")
    fields(rig.tab(live), pty_session_id=live["pty_session_id"], terminal_status="running")

    job = rig.run("/bin/sh", "job.sh", "job-starts", "original")
    ended = rig.run("/bin/sh", "job.sh", "ended-starts", "original")
    ended_starts = rig.cwd / "ended-starts"
    ended_launch = await_result("explicit-end process PID", lambda: ended_starts.read_text().strip() if ended_starts.exists() else "")
    ended_pid = int(ended_launch.split("|", 1)[0])
    require(process_exists(ended_pid), "The explicit-end fixture already stopped")

    missing_dir = rig.cwd / "missing"
    missing_dir.mkdir()
    missing = rig.run(cwd=missing_dir)
    native = rig.run("codex", "initial")
    rig.cli("session", "hook", "codex", "--tab", native["id"], "--pty", native["pty_session_id"], json_output=False,
            stdin=json.dumps({"session_id": FIXTURE_SESSION, "cwd": str(rig.cwd)}))
    fields(rig.tab(native), external_session_id=FIXTURE_SESSION, resume_argv=["codex", "resume", FIXTURE_SESSION])
    fields(rig.cli("term", "end", ended["id"]), pty_session_id=ended["pty_session_id"], terminal_status="exited")
    await_result("explicitly ended process to exit", lambda: not process_exists(ended_pid))
    rig.event("explicit-end", id=ended["id"], pty_session_id=ended["pty_session_id"], pid=ended_pid)
    with rig.attach(live, "natural-exit") as viewer:
        viewer.expect(b"PROGRESS:offline\r\n")
        viewer.send(b"exit 0\n")
        viewer.finish()
    rig.tab_when(live, lambda tab: tab.get("exit_code") == 0, "natural exit")
    fields(rig.tab(job), terminal_status="running", pty_session_id=job["pty_session_id"])

    moved_dir = rig.cwd / "moved"
    moved_dir.mkdir()
    with rig.attach(shell, "neighbor-after-exit") as viewer:
        viewer.send(b"cd moved && printf 'NEIGHBOR:%s\\n' \"$PWD\"\n")
        viewer.expect(f"NEIGHBOR:{moved_dir}\r\n".encode())
        viewer.detach()
    await_result("daemon to record the local Shell directory", lambda: rig.persisted_cwd(shell) == str(moved_dir))
    rig.event("local-cwd-recorded", id=shell["id"], pty_session_id=shell["pty_session_id"], cwd=str(moved_dir))

    rig.stop_daemon(signal.SIGTERM)
    missing_dir.rmdir()
    rig.stop_holder(holder)
    rig.start_daemon()

    def replacement(tab, description):
        return rig.tab_when(tab, lambda state: state["terminal_status"] == "running" and
                            state["pty_session_id"] != tab["pty_session_id"], description)

    restored_shell = replacement(shell, "cold recovery of default Shell")
    restored_job = replacement(job, "cold recovery of arbitrary command as Shell")
    restored_native = replacement(native, "cold recovery of verified native session")
    for tab, exit_code in ((ended, None), (live, 0), (exit_job, 7)):
        status = rig.tab(tab)
        fields(status, pty_session_id=tab["pty_session_id"], terminal_status="exited")
        if exit_code is not None:
            fields(status, exit_code=exit_code)
        rig.event("still-exited-after-loss", **status)
    replacement_holder = rig.holder_identity()
    require(replacement_holder["id"] != holder["id"] and replacement_holder["pid"] != holder["pid"], "Expected a replacement holder")
    rig.event("replacement-holder", **replacement_holder)
    failed = rig.tab_when(missing, lambda tab: tab["terminal_status"] == "lost" and tab.get("recovery_error"),
                          "cold recovery reports missing directory")
    fields(failed, pty_session_id=missing["pty_session_id"])
    require(str(missing_dir) in failed["recovery_error"], f"Recovery error omitted missing directory: {failed}")
    missing_dir.mkdir()
    rig.cli("term", "retry", missing["id"])
    retried = replacement(missing, "retry after recreating directory")
    require(not retried.get("recovery_error"), f"Recovery error remained after retry: {retried}")

    for tab, name, cwd in ((restored_shell, "cold-shell", moved_dir), (restored_job, "cold-job", rig.cwd),
                           (retried, "retried-shell", missing_dir)):
        with rig.attach(tab, name) as viewer:
            viewer.send(f"printf '{name}:%s\\n' \"$PWD\"\n".encode())
            viewer.expect(f"{name}:{cwd}\r\n".encode())
            viewer.detach()
    native_starts = rig.root / "home" / "native-starts"
    await_result("fake native resume", lambda: "resume|" + FIXTURE_SESSION in native_starts.read_text())
    require(native_starts.read_text().splitlines() == ["initial|", f"resume|{FIXTURE_SESSION}"], "Fake CLI ran unexpected argv or launched again")
    fields(rig.tab(native), pty_session_id=restored_native["pty_session_id"], terminal_status="running")
    for name in ("job", "ended", "exit"):
        starts = (rig.cwd / f"{name}-starts").read_text().splitlines()
        require(len(starts) == 1, f"The {name} command was replayed: {starts}")
    help_text = rig.cli("term", "--help", json_output=False)
    require("term keep" not in help_text and "--keep" not in help_text, "Terminal help still exposes a recovery switch")
    rig.event("passed", live_pid=int(live_pid), offline_exit=7,
              old_instance=job["pty_session_id"], replacement_instance=restored_job["pty_session_id"])


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("binary", type=Path, help="Built baseline swarx executable")
    parser.add_argument("--candidate", type=Path, help="Built candidate swarx executable for the planned restart")
    parser.add_argument("--ghostty", type=Path, default=os.environ.get("MYGO_GHOSTTY_VT"), help="Ghostty VT library for both CLI builds")
    args = parser.parse_args()
    binary = args.binary.resolve(strict=True)
    candidate = args.candidate.resolve(strict=True) if args.candidate else binary
    ghostty = args.ghostty.resolve(strict=True) if args.ghostty else None
    with Rig(binary, ghostty) as rig:
        before, after = (hashlib.sha256(item.read_bytes()).hexdigest() for item in (binary, candidate))
        rig.event("builds", baseline=str(binary), baseline_sha256=before, candidate=str(candidate), candidate_sha256=after)
        exercise(rig, candidate)
        print(f"Terminal retention passed ({'same build' if before == after else 'two builds'}). See {rig.root / 'trace.jsonl'}")


def terminate(signum, _frame):
    raise SystemExit(128 + signum)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, terminate)
    main()
