#!/usr/bin/env python3
"""Offline self-tests for LTM/KCS curl retry, re-login, and launch --wait.

Covers:
- run_gce_curl_retry transport retry rules (safe vs once), backoff,
  shared deadlines, timeout validation, stdout/stderr handling, signal
  cleanup, and GCE instance-state early-stop checks
"""

import json
import os
import re
import shlex
import signal
import stat
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
GET_CONFIG = RUN_FSTESTS / "util" / "get-config"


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


if __name__ == "__main__":
    unittest.main()
