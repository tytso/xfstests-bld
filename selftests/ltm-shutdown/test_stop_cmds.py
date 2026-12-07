#!/usr/bin/env python3
"""Offline self-test suite for `gce-xfstests stop-ltm` and `stop-kcs`.

Exercises:
- POST /shutdown drain and --abort payloads and printed messages
- --wait polling until xfstests-ltm and xfstests-kcs (or xfstests-kcs) vanish
- Instance not running (exit 0 without contacting server or falling back)
- Missing .ltm_instance / .kcs_instance file (exit 1, no fallback, manual hint)
- One-shot re-login on expired session cookie
- HTTP 404 and 405 fallback to legacy gcloud deletion commands
- Unreachable server (exit 1, no fallback, manual hint)
- --no-action and CLI option validation
- Direct curl, gce-gcs-curl + gce-gcs-relay, and gce-ssh-curl transports
"""

import http.server
import json
import os
import shlex
import shutil
import socket
import socketserver
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
CURL_RELAY_DIR = REPO_ROOT / "selftests" / "curl-relay"
GCS_RELAY = REPO_ROOT / "test-appliance" / "files" / "usr" / "local" / "lib" / "gce-gcs-relay"
SSH_CURL = RUN_FSTESTS / "util" / "gce-ssh-curl"


def make_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


def clean_proxy_env() -> dict[str, str]:
    env = dict(os.environ)
    for k in list(env):
        if k.lower().endswith("_proxy") or k.lower() == "no_proxy":
            env.pop(k, None)
    return env


def reserve_loopback_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_for(pred, timeout: float = 10.0, what: str = "condition") -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if pred():
            return
        time.sleep(0.05)
    raise TimeoutError(f"timed out waiting for {what}")


def generate_self_signed_cert(tmp: Path, project: str) -> tuple[Path, Path]:
    cert = tmp / f".gce_xfstests_cert_{project}.pem"
    key = tmp / "server.key"
    san = f"DNS:*.{project.replace(':', '-')}.gce-xfstests"
    res = subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-nodes",
            "-days",
            "2",
            "-subj",
            f"/CN=*.{project.replace(':', '-')}.gce-xfstests",
            "-addext",
            f"subjectAltName={san}",
            "-keyout",
            str(key),
            "-out",
            str(cert),
        ],
        capture_output=True,
        text=True,
    )
    if res.returncode != 0:
        raise RuntimeError(f"openssl failed: {res.stderr}")
    return cert, key


class ShutdownMockHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        pass

    def _send_bytes(self, code: int, body: bytes, content_type: str = "application/json", extra_headers=None):
        self.send_response(code)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.close_connection = True
        if extra_headers:
            for k, v in extra_headers:
                self.send_header(k, v)
        self.end_headers()
        if body:
            self.wfile.write(body)

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length) if length > 0 else b""
        cookie = self.headers.get("Cookie", "")
        self.server.requests.append(
            {
                "path": self.path,
                "cookie": cookie,
                "body": raw.decode("utf-8", errors="replace"),
            }
        )

        if self.path == "/login":
            payload = json.loads(raw.decode("utf-8"))
            if payload.get("password") != self.server.password:
                self._send_bytes(403, json.dumps({"status": False, "msg": "Wrong password"}).encode())
                return
            self._send_bytes(
                200,
                json.dumps({"status": True, "msg": "login succeeded"}).encode(),
                extra_headers=[
                    ("Set-Cookie", f"single-session={self.server.valid_cookie}; Path=/; Secure; HttpOnly; SameSite=Strict")
                ],
            )
            return

        if self.path == "/shutdown":
            if self.server.shutdown_mode in (404, 405):
                if self.server.shutdown_mode == 404:
                    self._send_bytes(404, b"404 page not found\n", content_type="text/plain; charset=utf-8")
                else:
                    self._send_bytes(405, b"", content_type="text/plain; charset=utf-8")
                return

            if f"single-session={self.server.valid_cookie}" not in cookie:
                self._send_bytes(403, json.dumps({"status": False, "msg": "Login failed"}).encode())
                return

            body = json.loads(raw.decode("utf-8")) if raw else {}
            abort = bool(body.get("abort", False))
            if self.server.on_shutdown:
                self.server.on_shutdown(abort)
            msg = self.server.abort_msg if abort else self.server.drain_msg
            resp = {
                "status": True,
                "msg": msg,
                "shutdown": {
                    "mode": "abort" if abort else "drain",
                    "since": "2026-12-07T21:00:00Z",
                    "waiting": {"tests": 0, "bisections": 0, "builds": 0},
                },
            }
            self._send_bytes(200, json.dumps(resp).encode())
            return

        self._send_bytes(404, b"404 page not found\n", content_type="text/plain; charset=utf-8")


class ShutdownMockServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, port: int, cert: Path, key: Path):
        super().__init__(("127.0.0.1", port), ShutdownMockHandler)
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(str(cert), str(key))
        self.socket = ctx.wrap_socket(self.socket, server_side=True)
        self.password = "secret-pass"
        self.valid_cookie = "valid-session-tok"
        self.shutdown_mode = 200
        self.drain_msg = "LTM is draining: stopped 1 watcher (w1); waiting for 2 tests"
        self.abort_msg = "LTM is shutting down (abort): aborting 2 tests"
        self.on_shutdown = None
        self.requests: list[dict] = []
        self._thread = threading.Thread(target=self.serve_forever, kwargs={"poll_interval": 0.05}, daemon=True)

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> None:
        self.shutdown()
        self.server_close()
        self._thread.join(timeout=5)


class StopCmdHarness:
    def __init__(self, tmp: Path, port: int, project: str = "testproj", role: str = "ltm"):
        self.tmp = tmp
        self.port = port
        self.project = project
        self.role = role
        self.rundir = tmp / "run-fstests"
        shutil.copytree(
            RUN_FSTESTS,
            self.rundir,
            symlinks=True,
            ignore=shutil.ignore_patterns(
                "disks",
                "logs",
                ".ltm_*",
                ".kcs_*",
                ".gce_xfstests_cert_*",
                ".machtype*",
            ),
        )
        self.home = tmp / "home"
        self.home.mkdir()
        (self.home / ".config").mkdir()
        self.bin_dir = tmp / "bin"
        self.bin_dir.mkdir()
        self.state_file = tmp / "gcloud_state.json"
        self.gcloud_log = tmp / "gcloud.log"
        self.cert, self.key = generate_self_signed_cert(self.rundir, project)

        (self.home / ".config" / "gce-xfstests").write_text(
            f"GCE_PROJECT={project}\n"
            f"GCE_ZONE=us-central1-c\n"
            f"GS_BUCKET=test-bucket\n"
            f"GCE_NO_NETWORK_PROBES=1\n",
            encoding="utf-8",
        )

        self.write_instance_file(role)
        self.set_gcloud_state({"instances": {"xfstests-ltm": 1, "xfstests-kcs": 1}})

        # Wrap real curl so https://<host>/... hits 127.0.0.1:<port>.
        real_curl = shutil.which("curl")
        make_executable(
            self.bin_dir / "curl",
            f"""#!/usr/bin/env python3
import os, sys
argv = sys.argv[1:]
out = []
i = 0
while i < len(argv):
    a = argv[i]
    if a == "--resolve" and i + 1 < len(argv):
        val = argv[i + 1].replace(":443:", ":{port}:")
        out.extend(["--resolve", val])
        i += 2
        continue
    if a.startswith("https://") and ":443" not in a:
        parts = a.split("/", 3)
        if len(parts) >= 4:
            a = f"https://{{parts[2]}}:{port}/{{parts[3]}}"
    out.append(a)
    i += 1
os.execv({real_curl!r}, [{real_curl!r}] + out)
""",
        )

        # Fake gcloud tracking instances, describe countdowns, metadata, delete, and storage cp.
        make_executable(
            self.bin_dir / "gcloud",
            f"""#!/usr/bin/env python3
import json, os, sys
from pathlib import Path

state_path = Path({str(self.state_file)!r})
log_path = Path({str(self.gcloud_log)!r})
argv = sys.argv[1:]
with log_path.open("a", encoding="utf-8") as f:
    f.write(json.dumps(argv) + "\\n")

state = json.loads(state_path.read_text(encoding="utf-8"))
insts = state.setdefault("instances", {{}})
uploads = state.setdefault("uploads", {{}})

def save():
    state_path.write_text(json.dumps(state), encoding="utf-8")

# Filter out global flags like --project, -q, --zone
if "storage" in argv and "cp" in argv:
    idx = argv.index("cp")
    src = argv[idx + 1]
    dst = argv[idx + 2]
    uploads[dst] = Path(src).read_text(encoding="utf-8") if Path(src).exists() else ""
    save()
    sys.exit(0)

if "compute" in argv and "instances" in argv:
    idx = argv.index("instances")
    act = argv[idx + 1]
    if act == "list":
        for name, rem in insts.items():
            if rem != 0:
                print(f"{{name}} us-central1-c")
        sys.exit(0)
    # Find instance positional arg after act.
    pos = []
    i = idx + 2
    while i < len(argv):
        a = argv[i]
        if a in ("--zone", "--project", "--format", "--metadata", "--delete-disks"):
            i += 2
            continue
        if a.startswith("--") or a == "-q":
            i += 1
            continue
        pos.append(a)
        i += 1
    name = pos[0] if pos else ""
    if act == "describe":
        rem = insts.get(name, 0)
        if rem == 0:
            sys.stderr.write(f"ERROR: (gcloud.compute.instances.describe) The resource '{{name}}' was not found\\n")
            sys.exit(1)
        if rem > 0:
            # Negative means stay forever; positive counts down on each describe.
            if state.get("countdown_active"):
                insts[name] = rem - 1
                save()
        print("RUNNING")
        sys.exit(0)
    if act == "add-metadata":
        sys.exit(0)
    if act == "delete":
        insts[name] = 0
        save()
        sys.exit(0)

sys.exit(0)
""",
        )

        self.env = clean_proxy_env()
        self.env["HOME"] = str(self.home)
        self.env["PATH"] = f"{self.bin_dir}:{self.rundir}:{self.env.get('PATH', '')}"
        self.env["GCE_STOP_WAIT_INTERVAL"] = "0.05"

    def write_instance_file(self, role: str) -> Path:
        if role == "ltm":
            p = self.rundir / f".ltm_instance_{self.project}"
            p.write_text(
                f"GCE_LTM_SERVER_CERT={self.cert}\n"
                f"GCE_LTM_NAME=xfstests-ltm\n"
                f"GCE_LTM_EXT_IP=127.0.0.1\n"
                f"GCE_LTM_PWD=secret-pass\n",
                encoding="utf-8",
            )
        else:
            p = self.rundir / f".kcs_instance_{self.project}"
            p.write_text(
                f"GCE_KCS_SERVER_CERT={self.cert}\n"
                f"GCE_KCS_NAME=xfstests-kcs\n"
                f"GCE_KCS_EXT_IP=127.0.0.1\n"
                f"GCE_KCS_PWD=secret-pass\n",
                encoding="utf-8",
            )
        return p

    def set_gcloud_state(self, state: dict) -> None:
        self.state_file.write_text(json.dumps(state), encoding="utf-8")

    def read_gcloud_state(self) -> dict:
        return json.loads(self.state_file.read_text(encoding="utf-8"))

    def gcloud_calls(self) -> list[list[str]]:
        if not self.gcloud_log.exists():
            return []
        return [json.loads(line) for line in self.gcloud_log.read_text(encoding="utf-8").splitlines() if line]

    def run_cli(self, args: list[str], extra_env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        env = dict(self.env)
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            [str(self.rundir / "gce-xfstests"), *args],
            env=env,
            capture_output=True,
            text=True,
            timeout=30,
        )


class TestStopLtmAndStopKcs(unittest.TestCase):
    def test_stop_ltm_drain_abort_and_wait(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="ltm")
            srv = ShutdownMockServer(port, h.cert, h.key)
            srv.start()
            try:
                # Drain (default) returns immediately and prints server msg.
                res = h.run_cli(["stop-ltm"])
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertIn("LTM is draining: stopped 1 watcher (w1); waiting for 2 tests", res.stdout)
                self.assertEqual([r["path"] for r in srv.requests], ["/login", "/shutdown"])
                self.assertEqual(json.loads(srv.requests[-1]["body"]), {"abort": False})

                # --abort --wait sends abort=true and polls until both LTM and KCS vanish.
                srv.requests.clear()
                h.set_gcloud_state({"instances": {"xfstests-ltm": 2, "xfstests-kcs": 3}, "countdown_active": False})

                def trigger_countdown(abort):
                    st = h.read_gcloud_state()
                    st["countdown_active"] = True
                    h.set_gcloud_state(st)

                srv.on_shutdown = trigger_countdown
                res = h.run_cli(["stop-ltm", "--abort", "--wait"])
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual([r["path"] for r in srv.requests], ["/shutdown"])
                self.assertEqual(json.loads(srv.requests[0]["body"]), {"abort": True})
                self.assertIn("LTM is shutting down (abort): aborting 2 tests", res.stdout)
                self.assertIn("Waiting for xfstests-ltm and xfstests-kcs to be deleted...", res.stdout)
                self.assertIn("Done.", res.stdout)
                final_state = h.read_gcloud_state()["instances"]
                self.assertEqual(final_state["xfstests-ltm"], 0)
                self.assertEqual(final_state["xfstests-kcs"], 0)
            finally:
                srv.stop()

    def test_stop_kcs_drain_abort_and_wait(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="kcs")
            srv = ShutdownMockServer(port, h.cert, h.key)
            srv.drain_msg = "KCS is draining: waiting for 1 build"
            srv.abort_msg = "KCS is aborting 1 build"
            srv.start()
            try:
                res = h.run_cli(["stop-kcs"])
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertIn("KCS is draining: waiting for 1 build", res.stdout)
                self.assertEqual(json.loads(srv.requests[-1]["body"]), {"abort": False})

                srv.requests.clear()
                h.set_gcloud_state({"instances": {"xfstests-ltm": 99, "xfstests-kcs": 2}, "countdown_active": False})

                def trigger_countdown(abort):
                    st = h.read_gcloud_state()
                    st["countdown_active"] = True
                    h.set_gcloud_state(st)

                srv.on_shutdown = trigger_countdown
                res = h.run_cli(["stop-kcs", "--abort", "--wait"])
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual(json.loads(srv.requests[0]["body"]), {"abort": True})
                self.assertIn("Waiting for xfstests-kcs to be deleted...", res.stdout)
                self.assertIn("Done.", res.stdout)
                # stop-kcs --wait must not wait for or touch xfstests-ltm.
                self.assertEqual(h.read_gcloud_state()["instances"]["xfstests-ltm"], 99)
            finally:
                srv.stop()

    def test_instance_not_running_exits_zero(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="ltm")
            h.set_gcloud_state({"instances": {"xfstests-ltm": 0, "xfstests-kcs": 0}})

            res_ltm = h.run_cli(["stop-ltm"])
            self.assertEqual(res_ltm.returncode, 0, res_ltm.stderr)
            self.assertIn("not running", res_ltm.stdout)

            res_kcs = h.run_cli(["stop-kcs"])
            self.assertEqual(res_kcs.returncode, 0, res_kcs.stderr)
            self.assertIn("not running", res_kcs.stdout)

    def test_missing_instance_file_errors_without_fallback(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="ltm")
            (h.rundir / f".ltm_instance_{h.project}").unlink()

            res_ltm = h.run_cli(["stop-ltm"])
            self.assertNotEqual(res_ltm.returncode, 0)
            self.assertIn("gce-xfstests abort xfstests-ltm", res_ltm.stderr)
            self.assertEqual(h.read_gcloud_state().get("uploads", {}), {})
            self.assertEqual(h.read_gcloud_state()["instances"]["xfstests-ltm"], 1)

            res_kcs = h.run_cli(["stop-kcs"])
            self.assertNotEqual(res_kcs.returncode, 0)
            self.assertIn("gce-xfstests rm xfstests-kcs", res_kcs.stderr)
            self.assertEqual(h.read_gcloud_state()["instances"]["xfstests-kcs"], 1)

    def test_relogin_on_expired_session_cookie(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="ltm")
            cookie_file = h.rundir / f".ltm_cookie_{h.project}"
            cookie_file.write_text(
                f"a.{h.project}.gce-xfstests\tFALSE\t/\tTRUE\t0\tsingle-session\tstale-tok\n",
                encoding="utf-8",
            )
            srv = ShutdownMockServer(port, h.cert, h.key)
            srv.start()
            try:
                res = h.run_cli(["stop-ltm"])
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual([r["path"] for r in srv.requests], ["/shutdown", "/login", "/shutdown"])
                self.assertIn("LTM is draining", res.stdout)
            finally:
                srv.stop()

    def test_404_and_405_fallback_ltm_and_kcs(self):
        for code in (404, 405):
            with self.subTest(role="ltm", status=code), tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                port = reserve_loopback_port()
                h = StopCmdHarness(tmp, port, role="ltm")
                srv = ShutdownMockServer(port, h.cert, h.key)
                srv.shutdown_mode = code
                srv.start()
                try:
                    res = h.run_cli(["stop-ltm", "--wait"])
                    self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
                    self.assertIn(f"HTTP {code}", res.stderr)
                    self.assertIn("leaves any running test VMs running", res.stderr)
                    st = h.read_gcloud_state()
                    self.assertEqual(
                        st["uploads"].get(f"gs://test-bucket/ltm-batch/{h.project}/stop-ltm"),
                        "poweroff -f\n",
                    )
                    self.assertEqual(st["instances"]["xfstests-ltm"], 0)
                    calls = h.gcloud_calls()
                    self.assertTrue(
                        any("delete" in c and "xfstests-ltm" in c and "--delete-disks" in c for c in calls),
                        f"expected legacy abort delete in {calls}",
                    )
                finally:
                    srv.stop()

            with self.subTest(role="kcs", status=code), tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                port = reserve_loopback_port()
                h = StopCmdHarness(tmp, port, role="kcs")
                srv = ShutdownMockServer(port, h.cert, h.key)
                srv.shutdown_mode = code
                srv.start()
                try:
                    res = h.run_cli(["stop-kcs", "--wait"])
                    self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
                    self.assertIn(f"HTTP {code}", res.stderr)
                    self.assertEqual(h.read_gcloud_state()["instances"]["xfstests-kcs"], 0)
                    calls = h.gcloud_calls()
                    self.assertTrue(
                        any("delete" in c and "xfstests-kcs" in c and "--delete-disks" not in c for c in calls),
                        f"expected legacy rm delete without --delete-disks in {calls}",
                    )
                finally:
                    srv.stop()

    def test_unreachable_server_errors_without_fallback(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()  # nothing listening
            h = StopCmdHarness(tmp, port, role="ltm")
            res = h.run_cli(["stop-ltm"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "0"})
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("gce-xfstests abort xfstests-ltm", res.stderr)
            st = h.read_gcloud_state()
            self.assertEqual(st.get("uploads", {}), {})
            self.assertEqual(st["instances"]["xfstests-ltm"], 1)

    def test_no_action_help_and_bad_options(self):
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="ltm")

            res = h.run_cli(["--no-action", "stop-ltm", "--abort", "--wait"])
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn('{"abort":true}', res.stdout)
            self.assertIn("xfstests-ltm and xfstests-kcs", res.stdout)
            self.assertEqual(h.gcloud_calls(), [])

            res = h.run_cli(["--no-action", "stop-kcs"])
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn('{"abort":false}', res.stdout)
            self.assertEqual(h.gcloud_calls(), [])

            for cmd in ("stop-ltm", "stop-kcs"):
                r_help = h.run_cli([cmd, "--help"])
                self.assertEqual(r_help.returncode, 0)
                self.assertIn(f"Usage: gce-xfstests {cmd}", r_help.stdout)
                r_bad = h.run_cli([cmd, "--bogus"])
                self.assertNotEqual(r_bad.returncode, 0)
                self.assertIn("unknown option: --bogus", r_bad.stderr)

    def test_gcs_relay_and_ssh_curl_200_and_404_fallback(self):
        # (a) gce-gcs-curl + gce-gcs-relay
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="ltm")
            srv = ShutdownMockServer(port, h.cert, h.key)
            srv.start()

            gcp_env = clean_proxy_env()
            portfile = tmp / "gcp.port"
            gcp_log = open(tmp / "gcp.log", "w")
            gcp_proc = subprocess.Popen(
                [sys.executable, str(CURL_RELAY_DIR / "fake_gcp.py"), "--project", "testproj", "--portfile", str(portfile)],
                env=gcp_env,
                stdin=subprocess.DEVNULL,
                stdout=gcp_log,
                stderr=gcp_log,
            )
            relay_proc = None
            relay_log = None
            try:
                wait_for(lambda: portfile.exists() and portfile.stat().st_size > 0, what="fake_gcp")
                gcp_url = f"http://127.0.0.1:{int(portfile.read_text().strip())}"

                # Hybrid gcloud: storage -> fake_gcp via fake_gcloud.py, compute -> state file.
                make_executable(
                    h.bin_dir / "gcloud",
                    f"""#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
argv = sys.argv[1:]
if "storage" in argv or "pubsub" in argv:
    os.execv({sys.executable!r}, [{sys.executable!r}, {str(CURL_RELAY_DIR / "fake_gcloud.py")!r}] + argv)
state_path = Path({str(h.state_file)!r})
state = json.loads(state_path.read_text(encoding="utf-8"))
insts = state.setdefault("instances", {{}})
if "compute" in argv and "instances" in argv:
    idx = argv.index("instances")
    act = argv[idx + 1]
    if act == "list":
        for name, rem in insts.items():
            if rem != 0:
                print(f"{{name}} us-central1-c")
        sys.exit(0)
    if act == "describe":
        print("RUNNING")
        sys.exit(0)
    if act == "delete":
        insts["xfstests-ltm"] = 0
        state_path.write_text(json.dumps(state), encoding="utf-8")
        sys.exit(0)
sys.exit(0)
""",
                )

                relay_log = open(tmp / "relay.log", "w")
                relay_proc = subprocess.Popen(
                    [
                        sys.executable,
                        str(GCS_RELAY),
                        "--bucket",
                        "test-bucket",
                        "--instance",
                        "xfstests-ltm",
                        "--project",
                        "testproj",
                        "--server-url",
                        f"https://127.0.0.1:{port}",
                        "--metadata-url",
                        f"{gcp_url}/computeMetadata/v1.xfstests-ltm@testproj",
                        "--storage-url",
                        gcp_url,
                        "--pubsub-url",
                        gcp_url,
                        "--rescan-interval",
                        "0.2",
                        "--pull-timeout",
                        "1",
                        "--debug",
                    ],
                    env=gcp_env,
                    stdin=subprocess.DEVNULL,
                    stdout=relay_log,
                    stderr=relay_log,
                )
                wait_for(
                    lambda: (tmp / "relay.log").exists()
                    and "relaying requests" in (tmp / "relay.log").read_text(errors="replace"),
                    what="gce-gcs-relay",
                )

                relay_env = {
                    "GCE_CURL": "gce-gcs-curl",
                    "FAKE_GCP_URL": gcp_url,
                    "FAKE_GCLOUD_DELAY": "0.02",
                    "GCE_GCS_CURL_TIMEOUT": "10",
                }
                res200 = h.run_cli(["stop-ltm"], extra_env=relay_env)
                self.assertEqual(res200.returncode, 0, res200.stderr)
                self.assertIn("LTM is draining", res200.stdout)

                srv.shutdown_mode = 404
                res404 = h.run_cli(["stop-ltm", "--wait"], extra_env=relay_env)
                self.assertEqual(res404.returncode, 0, f"out={res404.stdout!r} err={res404.stderr!r}")
                self.assertIn("HTTP 404", res404.stderr)
                self.assertEqual(h.read_gcloud_state()["instances"]["xfstests-ltm"], 0)
            finally:
                if relay_proc:
                    relay_proc.terminate()
                    relay_proc.wait(timeout=5)
                if relay_log:
                    relay_log.close()
                gcp_proc.terminate()
                gcp_proc.wait(timeout=5)
                gcp_log.close()
                srv.stop()

        # (b) gce-ssh-curl + fake_ssh.py
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            port = reserve_loopback_port()
            h = StopCmdHarness(tmp, port, role="ltm")
            srv = ShutdownMockServer(port, h.cert, h.key)
            srv.start()
            ssh_dir = tmp / "sshdir"
            ssh_dir.mkdir(mode=0o700)
            ssh_env = {
                "GCE_CURL": "gce-ssh-curl",
                "SSH_CURL_DIR": str(ssh_dir),
                "SSH_CURL_IDLE": "0",
                "SSH_CURL_CURL": shutil.which("curl"),
                "SSH_CURL_SSH": f"{sys.executable} {CURL_RELAY_DIR / 'fake_ssh.py'} {{instance}}",
                "FAKE_SSH_PORT": str(port),
                "GCE_CURL_RETRY_TIMEOUT": "10",
            }
            try:
                res200 = h.run_cli(["stop-ltm", "--abort"], extra_env=ssh_env)
                self.assertEqual(res200.returncode, 0, res200.stderr)
                self.assertIn("LTM is shutting down (abort)", res200.stdout)

                srv.shutdown_mode = 404
                res404 = h.run_cli(["stop-ltm", "--wait"], extra_env=ssh_env)
                self.assertEqual(res404.returncode, 0, f"out={res404.stdout!r} err={res404.stderr!r}")
                self.assertIn("HTTP 404", res404.stderr)
                self.assertEqual(h.read_gcloud_state()["instances"]["xfstests-ltm"], 0)
            finally:
                subprocess.run(
                    [str(SSH_CURL), "--tunnel-stop"],
                    env={**h.env, **ssh_env},
                    capture_output=True,
                )
                srv.stop()


if __name__ == "__main__":
    unittest.main()
