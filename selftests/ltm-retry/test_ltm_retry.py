#!/usr/bin/env python3
"""Offline self-tests for LTM/KCS curl retry, re-login, and launch --wait.

Covers:
- run_gce_curl_retry transport retry rules (safe vs once), backoff,
  shared deadlines, timeout validation, stdout/stderr handling, signal
  cleanup, and GCE instance-state early-stop checks
- End-to-end LTM retry across direct curl, GCS relay (gce-gcs-curl +
  gce-gcs-relay), and SSH tunnel (gce-ssh-curl + fake_ssh.py)
"""

import http.server
import json
import os
import re
import shlex
import shutil
import signal
import socket
import socketserver
import ssl
import stat
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
GET_CONFIG = RUN_FSTESTS / "util" / "get-config"
CURL_RELAY_DIR = REPO_ROOT / "selftests" / "curl-relay"
GCS_RELAY = REPO_ROOT / "test-appliance" / "files" / "usr" / "local" / "lib" / "gce-gcs-relay"
SSH_CURL = RUN_FSTESTS / "util" / "gce-ssh-curl"


def make_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


FAKE_CURL_SEQ = """#!/usr/bin/env python3
import json
import os
import sys
from pathlib import Path

spec_path = Path(os.environ["FAKE_CURL_SPEC"])
log_path = Path(os.environ["FAKE_CURL_LOG"])
state_path = Path(os.environ["FAKE_CURL_STATE"])

idx = 0
if state_path.exists():
    idx = int(state_path.read_text(encoding="utf-8").strip() or "0")
state_path.write_text(str(idx + 1), encoding="utf-8")

with log_path.open("a", encoding="utf-8") as f:
    f.write(json.dumps({
        "attempt": idx,
        "instance": os.environ.get("GCE_INSTANCE", ""),
        "argv": sys.argv[1:],
    }) + "\\n")

seq = json.loads(spec_path.read_text(encoding="utf-8"))
entry = seq[idx] if idx < len(seq) else seq[-1]
if entry.get("stderr"):
    sys.stderr.write(entry["stderr"])
if entry.get("stdout"):
    sys.stdout.write(entry["stdout"])
sys.exit(entry.get("rc", 0))
"""

FAKE_GCLOUD_DESCRIBE = """#!/usr/bin/env python3
import json
import os
import sys
import time
from pathlib import Path

log_path = Path(os.environ["FAKE_GCLOUD_LOG"])
with log_path.open("a", encoding="utf-8") as f:
    f.write(json.dumps({"argv": sys.argv[1:]}) + "\\n")

spec = json.loads(Path(os.environ["FAKE_GCLOUD_SPEC"]).read_text(encoding="utf-8"))
if spec.get("delay"):
    time.sleep(float(spec["delay"]))
if spec.get("stdout"):
    sys.stdout.write(spec["stdout"])
if spec.get("stderr"):
    sys.stderr.write(spec["stderr"])
sys.exit(spec.get("rc", 0))
"""


class RetryUnitHarness:
    """Runs run_gce_curl_retry extracted from get-config with scripted fakes."""

    def __init__(self, tmp: Path, fake_sleep: bool = True):
        self.tmp = tmp
        self.fake_sleep = fake_sleep
        self.curl_spec = tmp / "curl_spec.json"
        self.curl_log = tmp / "curl_log.jsonl"
        self.curl_state = tmp / "curl_state"
        self.gcloud_spec = tmp / "gcloud_spec.json"
        self.gcloud_log = tmp / "gcloud_log.jsonl"
        self.sleep_log = tmp / "sleep_log.txt"
        self.tmpdir = tmp / "worktmp"
        self.tmpdir.mkdir()

        self.fake_curl = tmp / "fake-curl"
        make_executable(self.fake_curl, FAKE_CURL_SEQ)
        self.fake_gcloud = tmp / "fake-gcloud"
        make_executable(self.fake_gcloud, FAKE_GCLOUD_DESCRIBE)

        self.set_curl([{"rc": 0, "stdout": '{"status":true}\n'}])
        self.set_gcloud(rc=0, stdout="RUNNING\n")

    def set_curl(self, seq: list[dict]) -> None:
        self.curl_spec.write_text(json.dumps(seq), encoding="utf-8")
        if self.curl_state.exists():
            self.curl_state.unlink()
        if self.curl_log.exists():
            self.curl_log.unlink()

    def set_gcloud(
        self, rc: int = 0, stdout: str = "", stderr: str = "", delay: float = 0.0
    ) -> None:
        self.gcloud_spec.write_text(
            json.dumps({"rc": rc, "stdout": stdout, "stderr": stderr, "delay": delay}),
            encoding="utf-8",
        )
        if self.gcloud_log.exists():
            self.gcloud_log.unlink()

    def curl_calls(self) -> list[dict]:
        if not self.curl_log.exists():
            return []
        return [
            json.loads(line)
            for line in self.curl_log.read_text(encoding="utf-8").splitlines()
            if line.strip()
        ]

    def gcloud_calls(self) -> list[dict]:
        if not self.gcloud_log.exists():
            return []
        return [
            json.loads(line)
            for line in self.gcloud_log.read_text(encoding="utf-8").splitlines()
            if line.strip()
        ]

    def sleeps(self) -> list[int]:
        if not self.sleep_log.exists():
            return []
        return [
            int(line)
            for line in self.sleep_log.read_text(encoding="utf-8").splitlines()
            if line.strip()
        ]

    def build_script(self, body: str, use_set_e: bool = False) -> str:
        sleep_fn = ""
        if self.fake_sleep:
            sleep_fn = (
                f'sleep() {{ echo "$1" >> {shlex.quote(str(self.sleep_log))}; '
                f'SECONDS=$(( SECONDS + $1 )); }}\n'
            )
        gcloud_fn = (
            f'run_gcloud_always() {{ '
            f'{shlex.quote(str(self.fake_gcloud))} --project "$GCE_PROJECT" "$@"; }}\n'
        )
        return (
            ("set -e\n" if use_set_e else "")
            + f"DIR={shlex.quote(str(RUN_FSTESTS))}\n"
            + "GCE_PROJECT=testproj\n"
            + "GCE_ZONE=us-central1-c\n"
            + "GS_BUCKET=test-bucket\n"
            + "GCE_ACCOUNT=\n"
            + f"GCE_CURL={shlex.quote(str(self.fake_curl))}\n"
            + f'eval "$(sed -n \'/^    function run_gce_curl ()/,/^    }}/p\' {shlex.quote(str(GET_CONFIG))})"\n'
            + f'eval "$(sed -n \'/^    function run_gce_curl_retry ()/,/^    }}/p\' {shlex.quote(str(GET_CONFIG))})"\n'
            + gcloud_fn
            + sleep_fn
            + body
        )

    def run(
        self,
        body: str,
        extra_env: dict[str, str] | None = None,
        use_set_e: bool = False,
    ) -> subprocess.CompletedProcess:
        if self.sleep_log.exists():
            self.sleep_log.unlink()
        env = os.environ.copy()
        env.update(
            {
                "FAKE_CURL_SPEC": str(self.curl_spec),
                "FAKE_CURL_LOG": str(self.curl_log),
                "FAKE_CURL_STATE": str(self.curl_state),
                "FAKE_GCLOUD_SPEC": str(self.gcloud_spec),
                "FAKE_GCLOUD_LOG": str(self.gcloud_log),
                "TMPDIR": str(self.tmpdir),
            }
        )
        env.pop("GCE_CURL_RETRY_TIMEOUT", None)
        env.pop("GCE_CURL_CONNECT_TIMEOUT", None)
        if extra_env:
            env.update(extra_env)
        script = self.build_script(body, use_set_e=use_set_e)
        return subprocess.run(
            ["bash", "-c", script], env=env, capture_output=True, text=True
        )


class TestRunGceCurlRetry(unittest.TestCase):
    def test_safe_and_once_retry_matrix(self):
        safe_retryable = (7, 28, 35, 52, 55, 56)
        once_retryable = (7, 35)
        never_retryable = (1, 2, 22, 60)

        for mode, retryable in (("safe", safe_retryable), ("once", once_retryable)):
            for code in safe_retryable + never_retryable:
                with self.subTest(mode=mode, rc=code), tempfile.TemporaryDirectory() as tmp:
                    h = RetryUnitHarness(Path(tmp))
                    h.set_curl(
                        [
                            {"rc": code, "stderr": f"curl: ({code}) boom\n"},
                            {"rc": 0, "stdout": '{"status":true}\n'},
                        ]
                    )
                    res = h.run(
                        f'run_gce_curl_retry {mode} xfstests-ltm https://a.testproj.gce-xfstests/login\n'
                    )
                    if code in retryable:
                        self.assertEqual(res.returncode, 0, res.stderr)
                        self.assertEqual(res.stdout, '{"status":true}\n')
                        self.assertEqual(len(h.curl_calls()), 2)
                        self.assertIn("is not answering yet", res.stderr)
                        self.assertIn("answered after", res.stderr)
                        self.assertEqual(len(h.gcloud_calls()), 1)
                    else:
                        self.assertEqual(res.returncode, code)
                        self.assertEqual(res.stdout, "")
                        self.assertEqual(len(h.curl_calls()), 1)
                        self.assertNotIn("is not answering yet", res.stderr)
                        self.assertEqual(len(h.gcloud_calls()), 0)

    def test_connect_timeout_passed_and_overridable(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp))
            res = h.run(
                'run_gce_curl_retry safe xfstests-ltm -X POST https://a.testproj.gce-xfstests/login\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            argv = h.curl_calls()[0]["argv"]
            self.assertEqual(argv[:2], ["--connect-timeout", "10"])

            h.set_curl([{"rc": 0, "stdout": "{}\n"}])
            res2 = h.run(
                'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n',
                extra_env={"GCE_CURL_CONNECT_TIMEOUT": "25"},
            )
            self.assertEqual(res2.returncode, 0, res2.stderr)
            self.assertEqual(h.curl_calls()[0]["argv"][:2], ["--connect-timeout", "25"])

    def test_zero_timeout_disables_retry_without_gcloud_describe(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp))
            h.set_curl([{"rc": 7, "stderr": "curl: (7) refused\n"}])
            res = h.run(
                'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n',
                extra_env={"GCE_CURL_RETRY_TIMEOUT": "0"},
            )
            self.assertEqual(res.returncode, 7)
            self.assertEqual(res.stdout, "")
            self.assertEqual(res.stderr, "curl: (7) refused\n")
            self.assertEqual(len(h.curl_calls()), 1)
            self.assertEqual(len(h.gcloud_calls()), 0)
            self.assertEqual(h.sleeps(), [])

    def test_empty_and_leading_zero_retry_timeout(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp))
            h.set_curl(
                [
                    {"rc": 7, "stderr": "curl: (7) refused\n"},
                    {"rc": 0, "stdout": "ok\n"},
                ]
            )
            # Empty string falls back to 300s default instead of syntax error.
            res = h.run(
                'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n',
                extra_env={"GCE_CURL_RETRY_TIMEOUT": ""},
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stdout, "ok\n")
            self.assertRegex(res.stderr, r"up to (29[5-9]|300) seconds")

            # Leading zero (08) must not trigger bash octal error.
            h.set_curl(
                [
                    {"rc": 7, "stderr": "curl: (7) refused\n"},
                    {"rc": 0, "stdout": "ok\n"},
                ]
            )
            res2 = h.run(
                'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n',
                extra_env={"GCE_CURL_RETRY_TIMEOUT": "08"},
            )
            self.assertEqual(res2.returncode, 0, res2.stderr)
            self.assertRegex(res2.stderr, r"up to [6-8] seconds")

    def test_invalid_mode_and_timeout_values_rejected(self):
        bad_cases = [
            ("bad_mode", 'run_gce_curl_retry bogus xfstests-ltm https://x/\n', {}),
            ("neg_retry", 'run_gce_curl_retry safe xfstests-ltm https://x/\n', {"GCE_CURL_RETRY_TIMEOUT": "-1"}),
            ("alpha_retry", 'run_gce_curl_retry safe xfstests-ltm https://x/\n', {"GCE_CURL_RETRY_TIMEOUT": "5m"}),
            ("expr_retry", 'run_gce_curl_retry safe xfstests-ltm https://x/\n', {"GCE_CURL_RETRY_TIMEOUT": "1+1"}),
            ("zero_conn", 'run_gce_curl_retry safe xfstests-ltm https://x/\n', {"GCE_CURL_CONNECT_TIMEOUT": "0"}),
            ("octal_conn", 'run_gce_curl_retry safe xfstests-ltm https://x/\n', {"GCE_CURL_CONNECT_TIMEOUT": "08"}),
            ("alpha_conn", 'run_gce_curl_retry safe xfstests-ltm https://x/\n', {"GCE_CURL_CONNECT_TIMEOUT": "abc"}),
        ]
        for name, body, extra in bad_cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                h = RetryUnitHarness(Path(tmp))
                res = h.run(body, extra_env=extra)
                self.assertEqual(res.returncode, 2)
                self.assertEqual(res.stdout, "")
                self.assertIn("Invalid", res.stderr)
                self.assertEqual(h.curl_calls(), [])

    def test_backoff_progression_and_clamped_final_sleep(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp))
            h.set_curl([{"rc": 7, "stderr": "curl: (7) refused\n"}])
            # 2 + 3 + 4 + 6 + 9 + 13 + 15 + 15 = 67; timeout=72 leaves <=5s for
            # the clamped final sleep even across a 1-second wall-clock tick.
            res = h.run(
                'SECONDS=0\n'
                'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n',
                extra_env={"GCE_CURL_RETRY_TIMEOUT": "72"},
            )
            self.assertEqual(res.returncode, 7)
            sleeps = h.sleeps()
            self.assertEqual(sleeps[:-1], [2, 3, 4, 6, 9, 13, 15, 15])
            self.assertGreaterEqual(sleeps[-1], 1)
            self.assertLessEqual(sleeps[-1], 5)
            self.assertEqual(len(h.curl_calls()), len(sleeps) + 1)
            # Only describe once, and only emit one "not answering yet" banner.
            self.assertEqual(len(h.gcloud_calls()), 1)
            self.assertEqual(res.stderr.count("is not answering yet"), 1)
            self.assertEqual(res.stderr.count("curl: (7) refused"), 2)  # 1 in banner + 1 final

    def test_shared_deadline_and_slow_gcloud_recomputes_remaining(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp))
            h.set_curl(
                [
                    {"rc": 7, "stderr": "curl: (7) a\n"},
                    {"rc": 0, "stdout": "one\n"},
                    {"rc": 7, "stderr": "curl: (7) b\n"},
                    {"rc": 7, "stderr": "curl: (7) c\n"},
                ]
            )
            # Fake sleep only advances SECONDS inside the subshell, so advance
            # SECONDS in the parent between calls to mirror 2s of elapsed wall time.
            # _gce_curl_deadline=10 leaves 8s for the second call (2 + 3 + <=3 < 4),
            # far below the 300s GCE_CURL_RETRY_TIMEOUT.
            res = h.run(
                'SECONDS=0\n'
                '_gce_curl_deadline=10\n'
                'run_gce_curl_retry safe xfstests-ltm https://x/login\n'
                'SECONDS=2\n'
                'run_gce_curl_retry once xfstests-ltm https://x/gce-xfstests\n',
                extra_env={"GCE_CURL_RETRY_TIMEOUT": "300"},
            )
            self.assertEqual(res.returncode, 7)
            self.assertEqual(res.stdout, "one\n")
            sleeps = h.sleeps()
            self.assertEqual(sleeps[:3], [2, 2, 3])
            self.assertEqual(len(sleeps), 4)
            self.assertGreaterEqual(sleeps[3], 1)
            self.assertLessEqual(sleeps[3], 3)

            # If gcloud describe consumes the entire remaining budget, stop without sleeping.
            h.set_curl([{"rc": 7, "stderr": "curl: (7) refused\n"}])
            h.set_gcloud(rc=0, stdout="RUNNING\n", delay=2.1)
            res2 = h.run(
                'SECONDS=0\n'
                'run_gce_curl_retry safe xfstests-ltm https://x/login\n',
                extra_env={"GCE_CURL_RETRY_TIMEOUT": "1"},
            )
            self.assertEqual(res2.returncode, 7)
            self.assertEqual(h.sleeps(), [])
            self.assertNotIn("is not answering yet", res2.stderr)

    def test_partial_stdout_discarded_and_last_stderr_line_quoted(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp))
            h.set_curl(
                [
                    {
                        "rc": 56,
                        "stdout": '{"partial',
                        "stderr": (
                            "gce-ssh-curl: setting up an ssh tunnel to xfstests-ltm\n"
                            "curl: (56) Recv failure: Connection reset by peer\n\n"
                        ),
                    },
                    {
                        "rc": 0,
                        "stdout": '{"status":true}\n',
                        "stderr": "gce-ssh-curl: using the existing ssh tunnel\n",
                    },
                ]
            )
            res = h.run(
                'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/status\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stdout, '{"status":true}\n')
            self.assertNotIn("partial", res.stdout)
            self.assertIn(
                "xfstests-ltm is not answering yet "
                "(curl: (56) Recv failure: Connection reset by peer)",
                res.stderr,
            )
            self.assertIn("xfstests-ltm answered after", res.stderr)
            self.assertIn("gce-ssh-curl: using the existing ssh tunnel", res.stderr)

    def test_instance_state_outcomes(self):
        retry_states = [
            ("RUNNING", 0, "RUNNING\n", ""),
            ("PROVISIONING", 0, "PROVISIONING\n", ""),
            ("STAGING", 0, "STAGING\n", ""),
            ("REPAIRING", 0, "REPAIRING\n", ""),
            (
                "permission_denied",
                1,
                "",
                "ERROR: (gcloud.compute.instances.describe) Required 'compute.instances.get' permission\n",
            ),
            (
                "gcloud_missing_127",
                127,
                "",
                "bash: gcloud: command not found\n",
            ),
            (
                "command_not_found_rc1",
                1,
                "",
                "gcloud: command not found\n",
            ),
        ]
        stop_states = [
            ("TERMINATED", 0, "TERMINATED\n", ""),
            ("STOPPING", 0, "STOPPING\n", ""),
            ("STOPPED", 0, "STOPPED\n", ""),
            ("SUSPENDING", 0, "SUSPENDING\n", ""),
            ("SUSPENDED", 0, "SUSPENDED\n", ""),
            (
                "gce_404",
                1,
                "",
                "ERROR: (gcloud.compute.instances.describe) Could not fetch resource:\n"
                " - The resource 'projects/p/zones/z/instances/xfstests-ltm' was not found\n",
            ),
            (
                "short_not_found",
                1,
                "",
                "ERROR: (gcloud.compute.instances.describe) not found\n",
            ),
        ]

        for label, g_rc, g_out, g_err in retry_states:
            with self.subTest(retry_state=label), tempfile.TemporaryDirectory() as tmp:
                h = RetryUnitHarness(Path(tmp))
                h.set_gcloud(rc=g_rc, stdout=g_out, stderr=g_err)
                h.set_curl(
                    [
                        {"rc": 7, "stderr": "curl: (7) refused\n"},
                        {"rc": 0, "stdout": "ok\n"},
                    ]
                )
                res = h.run(
                    'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n'
                )
                self.assertEqual(res.returncode, 0, f"{label}: {res.stderr}")
                self.assertEqual(len(h.curl_calls()), 2)
                self.assertIn("--zone", h.gcloud_calls()[0]["argv"])

        for label, g_rc, g_out, g_err in stop_states:
            with self.subTest(stop_state=label), tempfile.TemporaryDirectory() as tmp:
                h = RetryUnitHarness(Path(tmp))
                h.set_gcloud(rc=g_rc, stdout=g_out, stderr=g_err)
                h.set_curl(
                    [
                        {"rc": 7, "stderr": "curl: (7) refused\n"},
                        {"rc": 0, "stdout": "ok\n"},
                    ]
                )
                res = h.run(
                    'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n'
                )
                self.assertEqual(res.returncode, 7, f"{label}: {res.stderr}")
                self.assertEqual(len(h.curl_calls()), 1)
                self.assertEqual(h.sleeps(), [])
                self.assertNotIn("is not answering yet", res.stderr)

    def test_works_under_set_e_and_empty_zone(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp))
            h.set_curl(
                [
                    {"rc": 7, "stderr": "curl: (7) refused\n"},
                    {"rc": 0, "stdout": '{"status":true}\n'},
                ]
            )
            res = h.run(
                'GCE_ZONE=\n'
                'out=$(run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login)\n'
                'printf "%s\\n" "$out"\n',
                use_set_e=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stdout, '{"status":true}\n')
            self.assertNotIn("--zone", h.gcloud_calls()[0]["argv"])

    def test_sigint_cleans_tempfiles_and_preserves_caller_trap(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = RetryUnitHarness(Path(tmp), fake_sleep=False)
            h.set_curl([{"rc": 7, "stderr": "curl: (7) refused\n"}])
            marker = Path(tmp) / "caller_trap_ran"
            script = h.build_script(
                f'trap \'touch {shlex.quote(str(marker))}\' EXIT\n'
                'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n'
            )
            env = os.environ.copy()
            env.update(
                {
                    "FAKE_CURL_SPEC": str(h.curl_spec),
                    "FAKE_CURL_LOG": str(h.curl_log),
                    "FAKE_CURL_STATE": str(h.curl_state),
                    "FAKE_GCLOUD_SPEC": str(h.gcloud_spec),
                    "FAKE_GCLOUD_LOG": str(h.gcloud_log),
                    "TMPDIR": str(h.tmpdir),
                    "GCE_CURL_RETRY_TIMEOUT": "30",
                }
            )
            proc = subprocess.Popen(
                ["bash", "-c", script],
                env=env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                start_new_session=True,
            )
            try:
                deadline = time.monotonic() + 5.0
                while time.monotonic() < deadline and not h.curl_calls():
                    time.sleep(0.05)
                # Let the retry loop enter sleep.
                time.sleep(0.4)
                os.killpg(proc.pid, signal.SIGINT)
                _, err = proc.communicate(timeout=5)
            finally:
                if proc.poll() is None:
                    os.killpg(proc.pid, signal.SIGKILL)
                    proc.wait(timeout=5)
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(list(h.tmpdir.iterdir()), [], f"leaked tempfiles: {err}")

            # Verify caller's EXIT trap is preserved on normal completion.
            with tempfile.TemporaryDirectory() as tmp2:
                h2 = RetryUnitHarness(Path(tmp2))
                marker2 = Path(tmp2) / "caller_trap_normal"
                res = h2.run(
                    f'trap \'touch {shlex.quote(str(marker2))}\' EXIT\n'
                    'run_gce_curl_retry safe xfstests-ltm https://a.testproj.gce-xfstests/login\n'
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertTrue(marker2.exists(), "caller EXIT trap was clobbered")
                self.assertEqual(list(h2.tmpdir.iterdir()), [])


def reserve_loopback_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def generate_test_cert(cert_path: Path, key_path: Path, dns_name: str) -> None:
    res = subprocess.run(
        [
            "openssl",
            "req",
            "-x509",
            "-newkey",
            "rsa:2048",
            "-keyout",
            str(key_path),
            "-nodes",
            "-out",
            str(cert_path),
            "-days",
            "1",
            "-subj",
            f"/CN={dns_name}",
            "-addext",
            f"subjectAltName=DNS:{dns_name}",
        ],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    if res.returncode != 0:
        raise RuntimeError(f"openssl failed: {res.stderr}")


def clean_proxy_env(base: dict[str, str] | None = None) -> dict[str, str]:
    src = dict(os.environ if base is None else base)
    for k in list(src):
        if k.lower() in ("http_proxy", "https_proxy", "no_proxy", "all_proxy"):
            del src[k]
    src["PYTHONDONTWRITEBYTECODE"] = "1"
    return src


def wait_for(predicate, timeout: float = 10.0, what: str = "condition") -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.05)
    raise AssertionError(f"timed out waiting for {what}")


class MockJsonHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        pass

    def _reply_json(self, status: int, obj: dict, extra_headers=()):
        data = json.dumps(obj).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        for k, v in extra_headers:
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(data)

    def _has_valid_cookie(self) -> bool:
        cookie = self.headers.get("Cookie", "")
        expected = f"single-session={self.server.token}"
        return any(part.strip() == expected for part in cookie.split(";"))

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        rec = {
            "path": self.path,
            "method": self.command,
            "body": body.decode("utf-8", "replace"),
            "cookie": self.headers.get("Cookie", ""),
        }
        with self.server.req_lock:
            self.server.requests.append(rec)
            cfg = self.server.config

        if self.path == "/login":
            try:
                req = json.loads(body.decode("utf-8"))
            except ValueError:
                self._reply_json(400, {"status": False, "testID": "", "msg": "Failed to parse json request"})
                return
            if req.get("password") != self.server.password:
                self._reply_json(403, {"status": False, "testID": "", "msg": "Wrong password"})
                return
            cookie = f"single-session={self.server.token}; Path=/; HttpOnly; Secure; SameSite=Strict"
            self._reply_json(
                200,
                {"status": True, "testID": "", "msg": "login succeeded"},
                extra_headers=[("Set-Cookie", cookie)],
            )
            return

        if self.path in ("/status", "/gce-xfstests"):
            if cfg.get("always_reject_session") or not self._has_valid_cookie():
                err_msg = cfg.get("session_error_msg", "Login failed")
                status_code = 500 if err_msg == "Failed to retrieve user session" else 403
                self._reply_json(status_code, {"status": False, "testID": "", "msg": err_msg})
                return
            if self.path == "/gce-xfstests":
                if cfg.get("close_after_request"):
                    # Drop the connection after reading the request to yield curl exit 56.
                    self.close_connection = True
                    try:
                        self.connection.shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass
                    return
                if cfg.get("delay_s"):
                    time.sleep(float(cfg["delay_s"]))
                if cfg.get("reject_msg"):
                    self._reply_json(400, {"status": False, "testID": "", "msg": cfg["reject_msg"]})
                    return
                self._reply_json(
                    200,
                    {
                        "status": True,
                        "testID": cfg.get("test_id", "20261204120000"),
                        "msg": cfg.get("ok_msg", "Launching tests"),
                    },
                )
                return
            self._reply_json(200, {"sharders": [], "watchers": [], "bisectors": []})
            return

        self._reply_json(404, {"status": False, "testID": "", "msg": "not found"})


class MockJsonServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, port: int, cert_path: Path, key_path: Path, password: str = "sekrit-pw",
                 token: str = "VALIDTOKEN123", config: dict | None = None):
        self.password = password
        self.token = token
        self.config = dict(config or {})
        self.req_lock = threading.Lock()
        self.requests: list[dict] = []
        super().__init__(("127.0.0.1", port), MockJsonHandler)
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(str(cert_path), str(key_path))
        self.socket = ctx.wrap_socket(self.socket, server_side=True)
        self._thread = threading.Thread(target=self.serve_forever, daemon=True)

    def handle_error(self, request, client_address):
        # Ignore expected TLS/connection-drop errors during negative tests
        # (e.g., wrong certificate or forced close_after_request).
        pass

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> None:
        self.shutdown()
        self.server_close()
        self._thread.join(timeout=5)


class DirectLtmHarness:
    """Runs real gce-xfstests + real curl against a loopback HTTPS server."""

    def __init__(self, tmp: Path, port: int, describe_rc: int = 0,
                 describe_out: str = "RUNNING\n", describe_err: str = ""):
        self.tmp = tmp
        self.port = port
        self.fake_root = tmp / "repo"
        self.fake_run = self.fake_root / "run-fstests"
        self.fake_run.mkdir(parents=True)
        (self.fake_root / "test-appliance").symlink_to(REPO_ROOT / "test-appliance")
        for entry in RUN_FSTESTS.iterdir():
            if (
                entry.name.startswith(".")
                or entry.name in ("disks", "logs")
                or entry.name.endswith("~")
            ):
                continue
            (self.fake_run / entry.name).symlink_to(entry)

        self.pki = tmp / "pki"
        self.pki.mkdir(mode=0o700)
        self.cert = self.pki / "cert.pem"
        self.key = self.pki / "key.pem"
        generate_test_cert(self.cert, self.key, "*.testproj.gce-xfstests")

        self.wrong_cert = self.pki / "wrong.pem"
        generate_test_cert(self.wrong_cert, self.pki / "wrong.key", "*.testproj.gce-xfstests")

        self.ltm_inst = self.fake_run / ".ltm_instance_testproj"
        self.write_ltm_instance(self.cert)
        self.kcs_inst = self.fake_run / ".kcs_instance_testproj"
        self.write_kcs_instance(self.cert)

        self.bin_dir = tmp / "bin"
        self.bin_dir.mkdir()
        real_curl = shutil.which("curl")
        assert real_curl is not None, "curl binary not found"
        make_executable(
            self.bin_dir / "curl",
            f'#!/bin/sh\nexec {shlex.quote(real_curl)} --connect-to "::127.0.0.1:{port}" "$@"\n',
        )
        make_executable(
            self.bin_dir / "git",
            """#!/bin/bash
if test "${1:-}" = "ls-remote"; then
    printf '0123456789abcdef0123456789abcdef01234567\\trefs/heads/master\\n'
    printf '2222222222222222222222222222222222222222\\trefs/tags/v6.12\\n'
    exit 0
fi
exit 1
""",
        )

        self.gcloud_spec = tmp / "gcloud_spec.json"
        self.gcloud_log = tmp / "gcloud_log.jsonl"
        self.set_describe(describe_rc, describe_out, describe_err)
        make_executable(
            self.bin_dir / "gcloud",
            f"""#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
with Path({str(self.gcloud_log)!r}).open("a", encoding="utf-8") as f:
    f.write(json.dumps({{"argv": sys.argv[1:]}}) + "\\n")
if "build_config" in " ".join(sys.argv[1:]):
    print("gs://test-bucket/build_config")
    sys.exit(0)
spec = json.loads(Path({str(self.gcloud_spec)!r}).read_text(encoding="utf-8"))
if spec.get("stdout"):
    sys.stdout.write(spec["stdout"])
if spec.get("stderr"):
    sys.stderr.write(spec["stderr"])
sys.exit(spec.get("rc", 0))
""",
        )

        self.fake_home = tmp / "home"
        cfg_dir = self.fake_home / ".config"
        cfg_dir.mkdir(parents=True)
        (cfg_dir / "gce-xfstests").write_text(
            "GS_BUCKET=test-bucket\n"
            "GCE_PROJECT=testproj\n"
            "GCE_ZONE=us-central1-c\n"
            "GCE_KERNEL=gs://test-bucket/bzImage\n"
            "GIT_REPO=https://example.com/linux.git\n",
            encoding="utf-8",
        )

        self.env = clean_proxy_env()
        self.env.update(
            {
                "HOME": str(self.fake_home),
                "GCE_XFSTESTS_DIR": str(self.fake_run),
                "SKIP_GS_CONFIG_UPDATE": "yes",
                "GCE_NO_NETWORK_PROBES": "yes",
                "PATH": f"{self.bin_dir}:{self.env.get('PATH', '')}",
            }
        )
        self.env.pop("XFSTESTS_CONFIG", None)
        self.env.pop("SUBMIT_FORMAT", None)
        self.env.pop("GCE_CURL", None)
        self.env.pop("GCE_CURL_RETRY_TIMEOUT", None)
        self.env.pop("GCE_CURL_CONNECT_TIMEOUT", None)

    @property
    def ltm_cookie(self) -> Path:
        return self.fake_run / ".ltm_cookie_testproj"

    @property
    def kcs_cookie(self) -> Path:
        return self.fake_run / ".kcs_cookie_testproj"

    def write_ltm_instance(self, cert_path: Path) -> None:
        self.ltm_inst.write_text(
            f"GCE_LTM_SERVER_CERT={cert_path}\n"
            "GCE_LTM_NAME=xfstests-ltm\n"
            "GCE_LTM_EXT_IP=127.0.0.1\n"
            "GCE_LTM_PWD=sekrit-pw\n",
            encoding="utf-8",
        )

    def write_kcs_instance(self, cert_path: Path) -> None:
        self.kcs_inst.write_text(
            f"GCE_KCS_SERVER_CERT={cert_path}\n"
            "GCE_KCS_NAME=xfstests-kcs\n"
            "GCE_KCS_EXT_IP=127.0.0.1\n"
            "GCE_KCS_PWD=sekrit-pw\n",
            encoding="utf-8",
        )

    def write_valid_cookie(self, token: str = "VALIDTOKEN123") -> None:
        self.ltm_cookie.write_text(
            f"a.testproj.gce-xfstests\tFALSE\t/\tTRUE\t0\tsingle-session\t{token}\n",
            encoding="utf-8",
        )

    def write_valid_kcs_cookie(self, token: str = "VALIDTOKEN123") -> None:
        self.kcs_cookie.write_text(
            f"a.testproj.gce-xfstests\tFALSE\t/\tTRUE\t0\tsingle-session\t{token}\n",
            encoding="utf-8",
        )

    def set_describe(self, rc: int = 0, stdout: str = "RUNNING\n", stderr: str = "") -> None:
        self.gcloud_spec.write_text(
            json.dumps({"rc": rc, "stdout": stdout, "stderr": stderr}),
            encoding="utf-8",
        )

    def run_cli(self, args: list[str], extra_env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        env = dict(self.env)
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            [str(self.fake_run / "gce-xfstests"), *args],
            env=env,
            capture_output=True,
            text=True,
        )


LTM_CLI_ARGS = [
    "--skip-kernel-arch-probe",
    "--kernel",
    "gs://test-bucket/bzImage",
    "-c",
    "ext4/4k",
    "smoke",
]


class TestLtmDirectRetry(unittest.TestCase):
    def test_delayed_server_start_succeeds_summary_and_raw(self):
        for raw in (False, True):
            with self.subTest(raw=raw), tempfile.TemporaryDirectory() as tmp:
                port = reserve_loopback_port()
                h = DirectLtmHarness(Path(tmp), port)
                srv_holder: list[MockJsonServer] = []

                def delayed_start():
                    time.sleep(1.2)
                    srv = MockJsonServer(port, h.cert, h.key)
                    srv.start()
                    srv_holder.append(srv)

                t = threading.Thread(target=delayed_start, daemon=True)
                t.start()
                try:
                    cmd = ["ltm", "--raw", *LTM_CLI_ARGS] if raw else ["ltm", *LTM_CLI_ARGS]
                    res = h.run_cli(cmd, extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
                finally:
                    t.join(timeout=5)
                    for srv in srv_holder:
                        srv.stop()

                self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
                self.assertIn("xfstests-ltm is not answering yet", res.stderr)
                self.assertIn("xfstests-ltm answered after", res.stderr)
                if raw:
                    reply = json.loads(res.stdout)
                    self.assertEqual(reply["msg"], "Launching tests")
                    self.assertEqual(reply["testID"], "20261204120000")
                else:
                    self.assertEqual(res.stdout, "Launching tests (test ID 20261204120000)\n")
                self.assertEqual([r["path"] for r in srv_holder[0].requests], ["/login", "/gce-xfstests"])

    def test_ltm_info_raw_while_server_starts(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            srv_holder: list[MockJsonServer] = []

            def delayed_start():
                time.sleep(1.2)
                srv = MockJsonServer(port, h.cert, h.key)
                srv.start()
                srv_holder.append(srv)

            t = threading.Thread(target=delayed_start, daemon=True)
            t.start()
            try:
                res = h.run_cli(["ltm-info", "--raw"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
            finally:
                t.join(timeout=5)
                for srv in srv_holder:
                    srv.stop()

            self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
            self.assertEqual(json.loads(res.stdout), {"sharders": [], "watchers": [], "bisectors": []})
            self.assertIn("xfstests-ltm is not answering yet", res.stderr)

    def test_server_never_starts_times_out_cleanly(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            t0 = time.monotonic()
            res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "3"})
            elapsed = time.monotonic() - t0
            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertGreaterEqual(elapsed, 2.5)
            self.assertLess(elapsed, 10.0)
            self.assertIn("xfstests-ltm is not answering yet", res.stderr)
            self.assertIn("Login failed.", res.stderr)
            self.assertIn("launch-ltm", res.stderr)

    def test_retries_disabled_and_missing_instance_fail_immediately(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            t0 = time.monotonic()
            res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "0"})
            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertLess(time.monotonic() - t0, 3.0)
            self.assertNotIn("is not answering yet", res.stderr)

            h.set_describe(
                rc=1,
                stdout="",
                stderr="ERROR: (gcloud.compute.instances.describe) Could not fetch resource:\n"
                       " - The resource 'projects/testproj/zones/us-central1-c/instances/xfstests-ltm' was not found\n",
            )
            t0 = time.monotonic()
            res2 = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "30"})
            self.assertEqual(res2.returncode, 1)
            self.assertEqual(res2.stdout, "")
            self.assertLess(time.monotonic() - t0, 3.0)
            self.assertNotIn("is not answering yet", res2.stderr)
            self.assertIn("doesn't seem to be running", res2.stderr)

    def test_invalid_timeout_fails_without_post_failed_hint(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "bad"})
            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertIn("Invalid GCE_CURL_RETRY_TIMEOUT", res.stderr)
            self.assertNotIn("launch-ltm", res.stderr)

            res2 = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_CONNECT_TIMEOUT": "0"})
            self.assertEqual(res2.returncode, 1)
            self.assertEqual(res2.stdout, "")
            self.assertIn("Invalid GCE_CURL_CONNECT_TIMEOUT", res2.stderr)
            self.assertNotIn("launch-ltm", res2.stderr)

    def test_server_rejection_and_wrong_cert_not_retried(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            srv = MockJsonServer(port, h.cert, h.key, config={"reject_msg": "unknown group"})
            srv.start()
            try:
                res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
                self.assertEqual(res.returncode, 1)
                self.assertEqual(res.stdout, "")
                self.assertIn("LTM rejected the request: unknown group", res.stderr)
                self.assertNotIn("is not answering yet", res.stderr)
                self.assertEqual([r["path"] for r in srv.requests], ["/login", "/gce-xfstests"])

                # Wrong certificate (exit 60): never retried.
                h.write_ltm_instance(h.wrong_cert)
                h.ltm_cookie.unlink()
                t0 = time.monotonic()
                res2 = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "30"})
                self.assertEqual(res2.returncode, 1)
                self.assertLess(time.monotonic() - t0, 3.0)
                self.assertNotIn("is not answering yet", res2.stderr)
            finally:
                srv.stop()

    def test_cookie_present_close_after_request_not_retried_but_refused_is_retried(self):
        # Close after request -> curl exit 56 -> once mode MUST NOT resend.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            h.write_valid_cookie()
            srv = MockJsonServer(port, h.cert, h.key, config={"close_after_request": True})
            srv.start()
            try:
                t0 = time.monotonic()
                res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
                self.assertEqual(res.returncode, 1)
                self.assertEqual(res.stdout, "")
                self.assertLess(time.monotonic() - t0, 4.0)
                self.assertNotIn("is not answering yet", res.stderr)
                self.assertEqual([r["path"] for r in srv.requests], ["/gce-xfstests"])
            finally:
                srv.stop()

        # Refused (exit 7) then server accepts -> once mode resends and succeeds once.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            h.write_valid_cookie()
            srv_holder: list[MockJsonServer] = []

            def delayed_start():
                time.sleep(1.2)
                srv = MockJsonServer(port, h.cert, h.key)
                srv.start()
                srv_holder.append(srv)

            t = threading.Thread(target=delayed_start, daemon=True)
            t.start()
            try:
                res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
            finally:
                t.join(timeout=5)
                for srv in srv_holder:
                    srv.stop()

            self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
            self.assertEqual(res.stdout, "Launching tests (test ID 20261204120000)\n")
            self.assertIn("xfstests-ltm is not answering yet", res.stderr)
            self.assertEqual([r["path"] for r in srv_holder[0].requests], ["/gce-xfstests"])


class TestLtmGcsRelayAndSshRetry(unittest.TestCase):
    def _start_subproc_server(self, cmd: list[str], env: dict[str, str], portfile: Path, logpath: Path):
        logf = open(logpath, "w")
        p = subprocess.Popen(
            cmd + ["--portfile", str(portfile)],
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=logf,
            stderr=logf,
        )
        try:
            wait_for(lambda: portfile.exists() and portfile.stat().st_size > 0, timeout=10.0, what="fake_gcp")
            return p, int(portfile.read_text().strip()), logf
        except Exception:
            p.terminate()
            p.wait(timeout=5)
            logf.close()
            raise

    def _start_relay(self, gcp_url: str, server_port: int, env: dict[str, str], logpath: Path):
        logf = open(logpath, "w")
        p = subprocess.Popen(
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
                f"https://127.0.0.1:{server_port}",
                "--metadata-url",
                f"{gcp_url}/computeMetadata/v1.xfstests-ltm@testproj",
                "--storage-url",
                gcp_url,
                "--pubsub-url",
                gcp_url,
                "--rescan-interval",
                "0.5",
                "--pull-timeout",
                "1",
                "--debug",
            ],
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=logf,
            stderr=logf,
        )
        wait_for(
            lambda: logpath.exists() and "relaying requests" in logpath.read_text(errors="replace"),
            timeout=10.0,
            what="gce-gcs-relay startup",
        )
        return p, logf

    def _setup_relay_env(self, tmp: Path, port: int):
        h = DirectLtmHarness(tmp, port)
        gcp_env = clean_proxy_env()
        gcp_proc, gcp_port, gcp_log = self._start_subproc_server(
            [sys.executable, str(CURL_RELAY_DIR / "fake_gcp.py"), "--project", "testproj"],
            gcp_env,
            tmp / "gcp.port",
            tmp / "gcp.log",
        )
        gcp_url = f"http://127.0.0.1:{gcp_port}"
        # Wrap fake_gcloud.py so `compute instances describe` returns RUNNING
        # while all GCS storage commands go to fake_gcp.py.
        make_executable(
            h.bin_dir / "gcloud",
            f"""#!/usr/bin/env python3
import os, sys
argv = sys.argv[1:]
if "compute" in argv and "instances" in argv and "describe" in argv:
    print("RUNNING")
    sys.exit(0)
os.execv({sys.executable!r}, [{sys.executable!r}, {str(CURL_RELAY_DIR / "fake_gcloud.py")!r}] + argv)
""",
        )
        relay_env = clean_proxy_env()
        h.env.update(
            {
                "GCE_CURL": "gce-gcs-curl",
                "FAKE_GCP_URL": gcp_url,
                "FAKE_GCLOUD_DELAY": "0.05",
            }
        )
        return h, gcp_proc, gcp_url, gcp_log, relay_env

    def test_gcs_relay_server_down_then_up(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h, gcp_proc, gcp_url, gcp_log, relay_env = self._setup_relay_env(Path(tmp), port)
            relay_proc, relay_log = self._start_relay(gcp_url, port, relay_env, Path(tmp) / "relay.log")
            srv_holder: list[MockJsonServer] = []

            def delayed_start():
                time.sleep(1.5)
                srv = MockJsonServer(port, h.cert, h.key)
                srv.start()
                srv_holder.append(srv)

            t = threading.Thread(target=delayed_start, daemon=True)
            t.start()
            try:
                res = h.run_cli(
                    ["ltm", *LTM_CLI_ARGS],
                    extra_env={"GCE_CURL_RETRY_TIMEOUT": "20", "GCE_GCS_CURL_TIMEOUT": "10"},
                )
            finally:
                t.join(timeout=5)
                for srv in srv_holder:
                    srv.stop()
                relay_proc.terminate()
                relay_proc.wait(timeout=5)
                relay_log.close()
                gcp_proc.terminate()
                gcp_proc.wait(timeout=5)
                gcp_log.close()

            self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
            self.assertEqual(res.stdout, "Launching tests (test ID 20261204120000)\n")
            self.assertIn("xfstests-ltm is not answering yet", res.stderr)
            self.assertEqual([r["path"] for r in srv_holder[0].requests], ["/login", "/gce-xfstests"])

    def test_gcs_relay_no_relay_then_relay_starts(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h, gcp_proc, gcp_url, gcp_log, relay_env = self._setup_relay_env(Path(tmp), port)
            srv = MockJsonServer(port, h.cert, h.key)
            srv.start()
            relay_holder: list[tuple] = []

            def delayed_relay():
                # First gce-gcs-curl login attempt times out at 3s (exit 28);
                # start the relay so the retry succeeds.
                time.sleep(4.0)
                relay_holder.append(
                    self._start_relay(gcp_url, port, relay_env, Path(tmp) / "relay.log")
                )

            t = threading.Thread(target=delayed_relay, daemon=True)
            t.start()
            try:
                res = h.run_cli(
                    ["ltm", *LTM_CLI_ARGS],
                    extra_env={"GCE_CURL_RETRY_TIMEOUT": "25", "GCE_GCS_CURL_TIMEOUT": "3"},
                )
            finally:
                t.join(timeout=10)
                for rp, rl in relay_holder:
                    rp.terminate()
                    rp.wait(timeout=5)
                    rl.close()
                srv.stop()
                gcp_proc.terminate()
                gcp_proc.wait(timeout=5)
                gcp_log.close()

            self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
            self.assertEqual(res.stdout, "Launching tests (test ID 20261204120000)\n")
            self.assertIn("xfstests-ltm is not answering yet", res.stderr)
            self.assertEqual([r["path"] for r in srv.requests], ["/login", "/gce-xfstests"])

    def test_gcs_relay_claimed_submission_timeout_not_retried(self):
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h, gcp_proc, gcp_url, gcp_log, relay_env = self._setup_relay_env(Path(tmp), port)
            h.write_valid_cookie()
            srv = MockJsonServer(port, h.cert, h.key, config={"delay_s": 5.0})
            srv.start()
            relay_proc, relay_log = self._start_relay(gcp_url, port, relay_env, Path(tmp) / "relay.log")
            try:
                res = h.run_cli(
                    ["ltm", *LTM_CLI_ARGS],
                    extra_env={"GCE_CURL_RETRY_TIMEOUT": "20", "GCE_GCS_CURL_TIMEOUT": "2"},
                )
            finally:
                relay_proc.terminate()
                relay_proc.wait(timeout=5)
                relay_log.close()
                srv.stop()
                gcp_proc.terminate()
                gcp_proc.wait(timeout=5)
                gcp_log.close()

            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertNotIn("is not answering yet", res.stderr)
            self.assertEqual([r["path"] for r in srv.requests], ["/gce-xfstests"])

    def test_ssh_curl_tunnel_failure_and_closed_port_retry(self):
        # (a) SSH tunnel fails once (exit 7), then succeeds.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            srv = MockJsonServer(port, h.cert, h.key)
            srv.start()
            ssh_dir = Path(tmp) / "sshdir"
            ssh_dir.mkdir(mode=0o700)
            flag = Path(tmp) / "fail_once"
            flag.write_text("1", encoding="utf-8")
            flaky_ssh = Path(tmp) / "flaky-ssh"
            make_executable(
                flaky_ssh,
                f"""#!/usr/bin/env python3
import os, sys
from pathlib import Path
flag = Path({str(flag)!r})
if flag.exists():
    flag.unlink()
    sys.stderr.write("ssh: connect to host xfstests-ltm port 22: Connection refused\\n")
    sys.exit(255)
os.execv({sys.executable!r}, [{sys.executable!r}, {str(CURL_RELAY_DIR / "fake_ssh.py")!r}] + sys.argv[1:])
""",
            )
            ssh_env = {
                "GCE_CURL": "gce-ssh-curl",
                "SSH_CURL_DIR": str(ssh_dir),
                "SSH_CURL_IDLE": "0",
                "SSH_CURL_CURL": shutil.which("curl"),
                "SSH_CURL_SSH": f"{flaky_ssh} {{instance}}",
                "FAKE_SSH_PORT": str(port),
                "GCE_CURL_RETRY_TIMEOUT": "15",
            }
            try:
                res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env=ssh_env)
            finally:
                subprocess.run(
                    [str(SSH_CURL), "--tunnel-stop"],
                    env={**h.env, **ssh_env},
                    capture_output=True,
                )
                srv.stop()

            self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
            self.assertEqual(res.stdout, "Launching tests (test ID 20261204120000)\n")
            self.assertIn("xfstests-ltm is not answering yet", res.stderr)
            self.assertEqual([r["path"] for r in srv.requests], ["/login", "/gce-xfstests"])

        # (b) Tunnel up, remote port refused (curl exit 35), then server opens.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            ssh_dir = Path(tmp) / "sshdir"
            ssh_dir.mkdir(mode=0o700)
            srv_holder: list[MockJsonServer] = []

            def delayed_start():
                time.sleep(1.5)
                srv = MockJsonServer(port, h.cert, h.key)
                srv.start()
                srv_holder.append(srv)

            ssh_env = {
                "GCE_CURL": "gce-ssh-curl",
                "SSH_CURL_DIR": str(ssh_dir),
                "SSH_CURL_IDLE": "30",
                "SSH_CURL_CURL": shutil.which("curl"),
                "SSH_CURL_SSH": f"{sys.executable} {CURL_RELAY_DIR / 'fake_ssh.py'} {{instance}}",
                "FAKE_SSH_PORT": str(port),
                "GCE_CURL_RETRY_TIMEOUT": "15",
            }
            t = threading.Thread(target=delayed_start, daemon=True)
            t.start()
            try:
                res = h.run_cli(["ltm", *LTM_CLI_ARGS], extra_env=ssh_env)
            finally:
                t.join(timeout=5)
                subprocess.run(
                    [str(SSH_CURL), "--tunnel-stop"],
                    env={**h.env, **ssh_env},
                    capture_output=True,
                )
                for srv in srv_holder:
                    srv.stop()

            self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
            self.assertEqual(res.stdout, "Launching tests (test ID 20261204120000)\n")
            self.assertIn("xfstests-ltm is not answering yet (curl: (35)", res.stderr)
            self.assertEqual([r["path"] for r in srv_holder[0].requests], ["/login", "/gce-xfstests"])


class TestKcsDirectRetry(unittest.TestCase):
    def test_kcs_delayed_start_summary_and_raw(self):
        for raw in (False, True):
            with self.subTest(raw=raw), tempfile.TemporaryDirectory() as tmp:
                port = reserve_loopback_port()
                h = DirectLtmHarness(Path(tmp), port)
                srv_holder: list[MockJsonServer] = []

                def delayed_start():
                    time.sleep(1.2)
                    srv = MockJsonServer(
                        port,
                        h.cert,
                        h.key,
                        config={"ok_msg": "Building kernel for user", "test_id": "20261204130000"},
                    )
                    srv.start()
                    srv_holder.append(srv)

                t = threading.Thread(target=delayed_start, daemon=True)
                t.start()
                try:
                    cmd = ["kcs", "--raw", "--commit", "v6.12"] if raw else ["kcs", "--commit", "v6.12"]
                    res = h.run_cli(cmd, extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
                finally:
                    t.join(timeout=5)
                    for srv in srv_holder:
                        srv.stop()

                self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
                self.assertIn("xfstests-kcs is not answering yet", res.stderr)
                self.assertIn("xfstests-kcs answered after", res.stderr)
                if raw:
                    reply = json.loads(res.stdout)
                    self.assertEqual(reply["msg"], "Building kernel for user")
                    self.assertEqual(reply["testID"], "20261204130000")
                else:
                    self.assertEqual(res.stdout, "Building kernel for user (test ID 20261204130000)\n")
                self.assertEqual([r["path"] for r in srv_holder[0].requests], ["/login", "/gce-xfstests"])

    def test_kcs_timeout_missing_rejection_and_once_semantics(self):
        # Timeout when server never starts.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            res = h.run_cli(["kcs", "--commit", "v6.12"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "3"})
            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertIn("xfstests-kcs is not answering yet", res.stderr)
            self.assertIn("launch-kcs", res.stderr)

            # Missing instance stops immediately.
            h.set_describe(
                rc=1,
                stdout="",
                stderr="ERROR: (gcloud.compute.instances.describe) The resource 'xfstests-kcs' was not found\n",
            )
            t0 = time.monotonic()
            res2 = h.run_cli(["kcs", "--commit", "v6.12"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "30"})
            self.assertEqual(res2.returncode, 1)
            self.assertLess(time.monotonic() - t0, 3.0)
            self.assertNotIn("is not answering yet", res2.stderr)

        # Rejection (e.g. KCS shutting down) and close-after-request are never retried.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            srv = MockJsonServer(port, h.cert, h.key, config={"reject_msg": "KCS server is shutting down"})
            srv.start()
            try:
                res = h.run_cli(["kcs", "--commit", "v6.12"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
                self.assertEqual(res.returncode, 1)
                self.assertIn("KCS rejected the request: KCS server is shutting down", res.stderr)
                self.assertNotIn("is not answering yet", res.stderr)
                self.assertEqual([r["path"] for r in srv.requests], ["/login", "/gce-xfstests"])
            finally:
                srv.stop()

        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            h.write_valid_kcs_cookie()
            srv = MockJsonServer(port, h.cert, h.key, config={"close_after_request": True})
            srv.start()
            try:
                res = h.run_cli(["kcs", "--commit", "v6.12"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
                self.assertEqual(res.returncode, 1)
                self.assertNotIn("is not answering yet", res.stderr)
                self.assertEqual([r["path"] for r in srv.requests], ["/gce-xfstests"])
            finally:
                srv.stop()

        # Cookie present + refused -> retried once and succeeds.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = DirectLtmHarness(Path(tmp), port)
            h.write_valid_kcs_cookie()
            srv_holder: list[MockJsonServer] = []

            def delayed_start():
                time.sleep(1.2)
                srv = MockJsonServer(
                    port,
                    h.cert,
                    h.key,
                    config={"ok_msg": "Building kernel for user", "test_id": "20261204130001"},
                )
                srv.start()
                srv_holder.append(srv)

            t = threading.Thread(target=delayed_start, daemon=True)
            t.start()
            try:
                res = h.run_cli(["kcs", "--commit", "v6.12"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "15"})
            finally:
                t.join(timeout=5)
                for srv in srv_holder:
                    srv.stop()
            self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
            self.assertEqual(res.stdout, "Building kernel for user (test ID 20261204130001)\n")
            self.assertEqual([r["path"] for r in srv_holder[0].requests], ["/gce-xfstests"])


class TestSessionRelogin(unittest.TestCase):
    def test_ltm_submit_relogin_on_both_session_errors_default_and_raw(self):
        for err_msg in ("Login failed", "Failed to retrieve user session"):
            for raw in (False, True):
                with self.subTest(err_msg=err_msg, raw=raw), tempfile.TemporaryDirectory() as tmp:
                    port = reserve_loopback_port()
                    h = DirectLtmHarness(Path(tmp), port)
                    h.write_valid_cookie(token="STALE_TOKEN")
                    srv = MockJsonServer(
                        port, h.cert, h.key, token="FRESH_TOKEN", config={"session_error_msg": err_msg}
                    )
                    srv.start()
                    try:
                        cmd = ["ltm", "--raw", *LTM_CLI_ARGS] if raw else ["ltm", *LTM_CLI_ARGS]
                        res = h.run_cli(cmd, extra_env={"GCE_CURL_RETRY_TIMEOUT": "10"})
                    finally:
                        srv.stop()

                    self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
                    self.assertEqual(res.stderr, "")
                    if raw:
                        reply = json.loads(res.stdout)
                        self.assertEqual(reply["msg"], "Launching tests")
                    else:
                        self.assertEqual(res.stdout, "Launching tests (test ID 20261204120000)\n")
                    self.assertEqual(
                        [r["path"] for r in srv.requests],
                        ["/gce-xfstests", "/login", "/gce-xfstests"],
                    )
                    self.assertIn("FRESH_TOKEN", h.ltm_cookie.read_text(encoding="utf-8"))

    def test_ltm_info_and_kcs_relogin_default_and_raw(self):
        for raw in (False, True):
            with self.subTest(kind="ltm-info", raw=raw), tempfile.TemporaryDirectory() as tmp:
                port = reserve_loopback_port()
                h = DirectLtmHarness(Path(tmp), port)
                h.write_valid_cookie(token="STALE_TOKEN")
                srv = MockJsonServer(port, h.cert, h.key, token="FRESH_TOKEN")
                srv.start()
                try:
                    cmd = ["ltm-info", "--raw"] if raw else ["ltm-info"]
                    res = h.run_cli(cmd, extra_env={"GCE_CURL_RETRY_TIMEOUT": "10"})
                finally:
                    srv.stop()
                self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
                self.assertEqual(res.stderr, "")
                if raw:
                    self.assertEqual(json.loads(res.stdout), {"sharders": [], "watchers": [], "bisectors": []})
                else:
                    self.assertEqual(res.stdout, "No active tests.\n")
                self.assertEqual([r["path"] for r in srv.requests], ["/status", "/login", "/status"])
                self.assertIn("FRESH_TOKEN", h.ltm_cookie.read_text(encoding="utf-8"))

            with self.subTest(kind="kcs", raw=raw), tempfile.TemporaryDirectory() as tmp:
                port = reserve_loopback_port()
                h = DirectLtmHarness(Path(tmp), port)
                h.write_valid_kcs_cookie(token="STALE_TOKEN")
                srv = MockJsonServer(
                    port,
                    h.cert,
                    h.key,
                    token="FRESH_TOKEN",
                    config={"ok_msg": "Building kernel for user", "test_id": "20261204140000"},
                )
                srv.start()
                try:
                    cmd = ["kcs", "--raw", "--commit", "v6.12"] if raw else ["kcs", "--commit", "v6.12"]
                    res = h.run_cli(cmd, extra_env={"GCE_CURL_RETRY_TIMEOUT": "10"})
                finally:
                    srv.stop()
                self.assertEqual(res.returncode, 0, f"out={res.stdout!r} err={res.stderr!r}")
                self.assertEqual(res.stderr, "")
                if raw:
                    self.assertEqual(json.loads(res.stdout)["testID"], "20261204140000")
                else:
                    self.assertEqual(res.stdout, "Building kernel for user (test ID 20261204140000)\n")
                self.assertEqual(
                    [r["path"] for r in srv.requests],
                    ["/gce-xfstests", "/login", "/gce-xfstests"],
                )
                self.assertIn("FRESH_TOKEN", h.kcs_cookie.read_text(encoding="utf-8"))

    def test_relogin_wrong_password_stops_without_resending(self):
        for kind, args in (("ltm", ["ltm", *LTM_CLI_ARGS]), ("kcs", ["kcs", "--commit", "v6.12"])):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as tmp:
                port = reserve_loopback_port()
                h = DirectLtmHarness(Path(tmp), port)
                if kind == "ltm":
                    h.write_valid_cookie(token="STALE_TOKEN")
                else:
                    h.write_valid_kcs_cookie(token="STALE_TOKEN")
                srv = MockJsonServer(port, h.cert, h.key, password="different-password")
                srv.start()
                try:
                    res = h.run_cli(args, extra_env={"GCE_CURL_RETRY_TIMEOUT": "10"})
                finally:
                    srv.stop()
                self.assertEqual(res.returncode, 1)
                self.assertEqual(res.stdout, "")
                prefix = "LTM" if kind == "ltm" else "KCS"
                self.assertEqual(res.stderr, f"{prefix} login failed: Wrong password\n")
                self.assertEqual([r["path"] for r in srv.requests], ["/gce-xfstests", "/login"])
                cookie = h.ltm_cookie if kind == "ltm" else h.kcs_cookie
                self.assertFalse(cookie.exists())

    def test_persistent_session_rejection_stops_after_one_relogin(self):
        cases = [
            ("ltm_default", ["ltm", *LTM_CLI_ARGS], True, False, "LTM", "/gce-xfstests"),
            ("ltm_raw", ["ltm", "--raw", *LTM_CLI_ARGS], True, True, "LTM", "/gce-xfstests"),
            ("ltm_info_raw", ["ltm-info", "--raw"], True, True, "LTM", "/status"),
            ("kcs_raw", ["kcs", "--raw", "--commit", "v6.12"], True, True, "KCS", "/gce-xfstests"),
            # Fresh login (no pre-existing cookie) must NOT re-login a second time.
            ("ltm_fresh_login", ["ltm", *LTM_CLI_ARGS], False, False, "LTM", "/gce-xfstests"),
        ]
        for name, args, seed_cookie, expect_raw, prefix, endpoint in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                port = reserve_loopback_port()
                h = DirectLtmHarness(Path(tmp), port)
                if seed_cookie:
                    if prefix == "LTM":
                        h.write_valid_cookie(token="STALE_TOKEN")
                    else:
                        h.write_valid_kcs_cookie(token="STALE_TOKEN")
                srv = MockJsonServer(port, h.cert, h.key, config={"always_reject_session": True})
                srv.start()
                try:
                    res = h.run_cli(args, extra_env={"GCE_CURL_RETRY_TIMEOUT": "10"})
                finally:
                    srv.stop()
                self.assertEqual(res.returncode, 1)
                self.assertEqual(res.stderr, f"{prefix} rejected the request: Login failed\n")
                if expect_raw:
                    self.assertEqual(json.loads(res.stdout)["msg"], "Login failed")
                else:
                    self.assertEqual(res.stdout, "")
                expected_paths = [endpoint, "/login", endpoint] if seed_cookie else ["/login", endpoint]
                self.assertEqual([r["path"] for r in srv.requests], expected_paths)
                cookie = h.ltm_cookie if prefix == "LTM" else h.kcs_cookie
                self.assertFalse(cookie.exists())


class LaunchWaitHarness:
    """Offline harness for gce-xfstests launch-ltm / launch-kcs --wait."""

    def __init__(self, tmp: Path, port: int):
        self.tmp = tmp
        self.port = port
        self.fake_root = tmp / "repo"
        self.fake_run = self.fake_root / "run-fstests"
        self.fake_run.mkdir(parents=True)
        (self.fake_root / "test-appliance").symlink_to(REPO_ROOT / "test-appliance")
        for entry in RUN_FSTESTS.iterdir():
            if (
                entry.name.startswith(".")
                or entry.name in ("disks", "logs")
                or entry.name.endswith("~")
            ):
                continue
            (self.fake_run / entry.name).symlink_to(entry)

        self.pki = tmp / "pki"
        self.pki.mkdir(mode=0o700)
        self.cert = self.pki / "cert.pem"
        self.key = self.pki / "key.pem"
        generate_test_cert(self.cert, self.key, "*.testproj.gce-xfstests")
        (self.fake_run / ".gce_xfstests_cert_testproj.pem").write_text(
            self.cert.read_text(encoding="utf-8"), encoding="utf-8"
        )

        self.state_path = tmp / "gcloud_state.json"
        self.set_instances({})

        self.bin_dir = tmp / "bin"
        self.bin_dir.mkdir()
        real_curl = shutil.which("curl")
        assert real_curl is not None, "curl binary not found"
        make_executable(
            self.bin_dir / "curl",
            f'#!/bin/sh\nexec {shlex.quote(real_curl)} --connect-to "::127.0.0.1:{port}" "$@"\n',
        )
        make_executable(
            self.bin_dir / "gcloud",
            f"""#!/usr/bin/env python3
import json, sys
from pathlib import Path

state_path = Path({str(self.state_path)!r})
state = json.loads(state_path.read_text(encoding="utf-8"))
argv = sys.argv[1:]

# Strip global flags and extract --format.
args = []
fmt = ""
i = 0
while i < len(argv):
    a = argv[i]
    if a in ("--project", "--account", "--zone", "--machine-type", "--network",
             "--boot-disk-size", "--maintenance-policy", "--scopes", "--metadata",
             "--tags", "--image-project", "--image-family", "--image",
             "--service-account"):
        i += 2
        continue
    if a == "--format" and i + 1 < len(argv):
        fmt = argv[i + 1]
        i += 2
        continue
    if a.startswith("--format="):
        fmt = a.split("=", 1)[1]
        i += 1
        continue
    if a.startswith("--"):
        i += 1
        continue
    args.append(a)
    i += 1

if args[:2] == ["storage", "ls"]:
    url = args[2] if len(args) > 2 else ""
    if url.endswith("/ltm-pass") or url.endswith("/gce_xfstests.config"):
        print(url)
        sys.exit(0)
    sys.stderr.write("ERROR: matched no objects\\n")
    sys.exit(1)

if args[:2] == ["storage", "cat"]:
    url = args[2] if len(args) > 2 else ""
    if url.endswith("/ltm-pass"):
        print("sekrit-pw")
        sys.exit(0)
    if url.endswith("/gce_xfstests.config"):
        print('declare -- GCE_PROJECT="testproj"')
        sys.exit(0)
    sys.exit(1)

if args[:2] == ["storage", "rm"]:
    sys.exit(0)

if args[:3] == ["compute", "instances", "create"]:
    inst = args[3]
    arch = "ARM64" if "arm64" in " ".join(argv) else "X86_64"
    state["instances"][inst] = {{"status": "RUNNING", "arch": arch, "ip": "127.0.0.1"}}
    state_path.write_text(json.dumps(state), encoding="utf-8")
    sys.exit(0)

if args[:3] == ["compute", "instances", "describe"]:
    inst = args[3]
    info = state["instances"].get(inst)
    if not info:
        sys.stderr.write(
            f"ERROR: (gcloud.compute.instances.describe) Could not fetch resource:\\n"
            f" - The resource 'projects/testproj/zones/us-central1-c/instances/{{inst}}' was not found\\n"
        )
        sys.exit(1)
    if "natIP" in fmt or "networkIP" in fmt:
        print(info.get("ip", "127.0.0.1"))
    elif "status" in fmt:
        print(info.get("status", "RUNNING"))
    else:
        print(f"name: {{inst}}\\nstatus: {{info.get('status', 'RUNNING')}}\\narchitecture: {{info.get('arch', 'X86_64')}}")
    sys.exit(0)

sys.exit(0)
""",
        )

        self.fake_home = tmp / "home"
        cfg_dir = self.fake_home / ".config"
        cfg_dir.mkdir(parents=True)
        (cfg_dir / "gce-xfstests").write_text(
            "GS_BUCKET=test-bucket\n"
            "GCE_PROJECT=testproj\n"
            "GCE_ZONE=us-central1-c\n",
            encoding="utf-8",
        )

        self.env = clean_proxy_env()
        self.env.update(
            {
                "HOME": str(self.fake_home),
                "GCE_XFSTESTS_DIR": str(self.fake_run),
                "SKIP_GS_CONFIG_UPDATE": "yes",
                "GCE_NO_NETWORK_PROBES": "yes",
                "PATH": f"{self.bin_dir}:{self.env.get('PATH', '')}",
            }
        )
        self.env.pop("XFSTESTS_CONFIG", None)
        self.env.pop("GCE_CURL", None)
        self.env.pop("GCE_CURL_RETRY_TIMEOUT", None)
        self.env.pop("GCE_CURL_CONNECT_TIMEOUT", None)

    def set_instances(self, instances: dict) -> None:
        self.state_path.write_text(json.dumps({"instances": instances}), encoding="utf-8")

    def run_cli(self, args: list[str], extra_env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        env = dict(self.env)
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            [str(self.fake_run / "gce-xfstests"), *args],
            env=env,
            capture_output=True,
            text=True,
        )


class TestLaunchWait(unittest.TestCase):
    def test_launch_ltm_and_kcs_wait_fresh_and_existing(self):
        for kind, inst in (("ltm", "xfstests-ltm"), ("kcs", "xfstests-kcs")):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as tmp:
                port = reserve_loopback_port()
                h = LaunchWaitHarness(Path(tmp), port)
                inst_file = h.fake_run / f".{kind}_instance_testproj"
                cookie_file = h.fake_run / f".{kind}_cookie_testproj"

                # 1. Fresh launch WITHOUT --wait does not contact the server.
                res0 = h.run_cli([f"launch-{kind}"])
                self.assertEqual(res0.returncode, 0, f"out={res0.stdout!r} err={res0.stderr!r}")
                self.assertTrue(inst_file.exists())
                self.assertFalse(cookie_file.exists())

                # 2. Existing instance WITHOUT --wait keeps original exit 1 behaviour.
                res1 = h.run_cli([f"launch-{kind}"])
                self.assertEqual(res1.returncode, 1)
                self.assertIn("already exists!", res1.stdout)

                # 3. Existing instance WITH --wait waits for login and exits 0.
                srv_holder: list[MockJsonServer] = []

                def delayed_start():
                    time.sleep(1.2)
                    srv = MockJsonServer(port, h.cert, h.key)
                    srv.start()
                    srv_holder.append(srv)

                t = threading.Thread(target=delayed_start, daemon=True)
                t.start()
                try:
                    # Also verify GCE_CURL_RETRY_TIMEOUT=0 is overridden by --wait.
                    res2 = h.run_cli(
                        [f"launch-{kind}", "--wait"],
                        extra_env={"GCE_CURL_RETRY_TIMEOUT": "0"},
                    )
                finally:
                    t.join(timeout=5)

                try:
                    self.assertEqual(res2.returncode, 0, f"out={res2.stdout!r} err={res2.stderr!r}")
                    self.assertIn("already exists!", res2.stdout)
                    self.assertIn("is online.", res2.stdout)
                    self.assertTrue(cookie_file.exists())
                    self.assertEqual([r["path"] for r in srv_holder[0].requests], ["/login"])

                    # 4. Existing instance WITHOUT instance file + --wait recreates file and waits.
                    inst_file.unlink()
                    cookie_file.unlink()
                    res3 = h.run_cli([f"launch-{kind}", "--wait"])
                    self.assertEqual(res3.returncode, 0, f"out={res3.stdout!r} err={res3.stderr!r}")
                    self.assertTrue(inst_file.exists())
                    self.assertTrue(cookie_file.exists())

                    # 5. Fresh launch WITH --wait creates instance, logs in, writes cookie.
                    h.set_instances({})
                    inst_file.unlink()
                    cookie_file.unlink()
                    res4 = h.run_cli([f"launch-{kind}", "--wait"])
                    self.assertEqual(res4.returncode, 0, f"out={res4.stdout!r} err={res4.stderr!r}")
                    self.assertTrue(inst_file.exists())
                    self.assertTrue(cookie_file.exists())
                    self.assertIn("is online.", res4.stdout)
                finally:
                    for srv in srv_holder:
                        srv.stop()

    def test_launch_wait_failure_modes(self):
        # (a) Existing TERMINATED instance fails fast even with --wait.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = LaunchWaitHarness(Path(tmp), port)
            h.set_instances({"xfstests-ltm": {"status": "TERMINATED", "arch": "X86_64", "ip": "127.0.0.1"}})
            (h.fake_run / ".ltm_instance_testproj").write_text(
                f"GCE_LTM_SERVER_CERT={h.cert}\n"
                "GCE_LTM_NAME=xfstests-ltm\n"
                "GCE_LTM_EXT_IP=127.0.0.1\n"
                "GCE_LTM_PWD=sekrit-pw\n",
                encoding="utf-8",
            )
            t0 = time.monotonic()
            res = h.run_cli(["launch-ltm", "--wait"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "30"})
            self.assertEqual(res.returncode, 1)
            self.assertLess(time.monotonic() - t0, 4.0)
            self.assertNotIn("is not answering yet", res.stderr)

        # (b) Existing KCS instance with wrong arch still exits 1 even with --wait.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = LaunchWaitHarness(Path(tmp), port)
            h.set_instances({"xfstests-kcs": {"status": "RUNNING", "arch": "ARM64", "ip": "127.0.0.1"}})
            res = h.run_cli(["launch-kcs", "--wait", "--arch", "amd64"])
            self.assertEqual(res.returncode, 1)
            self.assertIn("already running on ARM64", res.stdout)

        # (c) Fresh launch-ltm --wait times out cleanly when server never answers.
        with tempfile.TemporaryDirectory() as tmp:
            port = reserve_loopback_port()
            h = LaunchWaitHarness(Path(tmp), port)
            res = h.run_cli(["launch-ltm", "--wait"], extra_env={"GCE_CURL_RETRY_TIMEOUT": "2"})
            self.assertEqual(res.returncode, 1)
            self.assertIn("xfstests-ltm is not answering yet", res.stderr)
            self.assertIn("Login failed.", res.stderr)


if __name__ == "__main__":
    unittest.main()
