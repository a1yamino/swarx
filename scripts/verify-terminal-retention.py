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

    def cli(self, *args, json_output=True, stdin=None):
        flags = ["--no-auto-start"] + (["--json"] if json_output else [])
        cmd = subprocess.run([self.binary, *flags, *args], cwd=self.cwd, env=self.env,
                             input=stdin, capture_output=True, text=True, timeout=15)
        require(cmd.returncode == 0, f"{cmd.args} exited {cmd.returncode}: {cmd.stdout} {cmd.stderr}")
        if json_output:
            payload = json.loads(cmd.stdout)
            require(payload["ok"], f"{cmd.args} failed: {payload}")
            return payload["data"]

    def run(self, *argv):
        tab = self.cli("term", "run", "--detach", "--", *argv)
        self.event("terminal-start", **tab)
        return tab

    def tab(self, terminal):
        tabs = self.cli("term", "ls")["tabs"]
        return next(tab for tab in tabs if tab["id"] == terminal["id"])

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

    drafts = [rig.run("/bin/sh", "job.sh", f"{name}-starts", "original") for name in ("keep", "off", "ended")]
    kept, disabled, ended = drafts
    native = rig.run("codex", "initial")
    rig.cli("session", "hook", "codex", "--tab", native["id"], "--pty", native["pty_session_id"], json_output=False,
            stdin=json.dumps({"session_id": FIXTURE_SESSION, "cwd": str(rig.cwd)}))
    fields(rig.tab(native), external_session_id=FIXTURE_SESSION, resume_argv=["codex", "resume", FIXTURE_SESSION])
    for tab in [*drafts, native, live]:
        fields(rig.cli("term", "keep", tab["id"]), keep_after_loss=True, pty_session_id=tab["pty_session_id"])
    fields(rig.cli("term", "keep", disabled["id"], "--off"), keep_after_loss=False)
    fields(rig.cli("term", "end", ended["id"]), terminal_status="exited")
    fields(rig.tab(kept), terminal_status="running", pty_session_id=kept["pty_session_id"])
    with rig.attach(live, "natural-exit") as viewer:
        viewer.expect(b"PROGRESS:offline\r\n")
        viewer.send(b"exit 0\n")
        viewer.finish()
    rig.tab_when(live, lambda tab: tab.get("exit_code") == 0, "natural exit with keep")
    fields(rig.tab(kept), terminal_status="running", pty_session_id=kept["pty_session_id"])

    rig.stop_daemon(signal.SIGTERM)
    rig.stop_holder(holder)
    rig.start_daemon()
    recovered = []
    for tab in (kept, native):
        def is_replacement(state):
            return state.get("pty_session_id") != tab["pty_session_id"] and state.get("terminal_status") == "running"

        recovered.append(rig.tab_when(tab, is_replacement, f"cold recovery of {tab['id']}"))
    fields(rig.tab(disabled), pty_session_id=disabled["pty_session_id"], terminal_status="lost", keep_after_loss=False)
    fields(rig.tab(ended), pty_session_id=ended["pty_session_id"], terminal_status="exited")
    fields(rig.tab(live), pty_session_id=live["pty_session_id"], terminal_status="exited", exit_code=0)
    replacement_holder = rig.holder_identity()
    require(replacement_holder["id"] != holder["id"] and replacement_holder["pid"] != holder["pid"], "Expected a replacement holder")
    rig.event("replacement-holder", **replacement_holder)
    with rig.attach(recovered[0], "cold-shell") as viewer:
        viewer.send(b"printf 'COLD:%s\\n' \"$PWD\"\n")
        viewer.expect(f"COLD:{rig.cwd}\r\n".encode())
        viewer.detach()
    native_starts = rig.root / "home" / "native-starts"
    await_result("fake native resume", lambda: "resume|" + FIXTURE_SESSION in native_starts.read_text())
    require(native_starts.read_text().splitlines() == ["initial|", f"resume|{FIXTURE_SESSION}"], "Fake CLI ran unexpected argv or launched again")
    for name in ("keep", "off", "ended", "exit"):
        starts = (rig.cwd / f"{name}-starts").read_text().splitlines()
        require(len(starts) == 1, f"The {name} command was replayed: {starts}")
    rig.event("passed", live_pid=int(live_pid), offline_exit=7,
              old_instance=kept["pty_session_id"], replacement_instance=recovered[0]["pty_session_id"])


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
