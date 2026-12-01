#!/usr/bin/env python3
"""Offline self-test suite for gce-logger serial console events (#40).

Exercises:
- GCE-XFSTESTS-EVENT: v1 kind=test and kind=status formatting
- Kernel flavor propagation via detect_kernel_flavor
- Unthrottled console emission while preserving 1-minute metadata throttling
- Single-line CR/LF sanitization preventing multi-line event injection
- Non-writable / missing console resilience
- runtests.sh emitting setup config and post-test cleanup phase events on GCE
"""

import os
import re
import stat
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
FILES_ROOT = REPO_ROOT / "test-appliance" / "files"
GCE_LOGGER = FILES_ROOT / "usr" / "local" / "lib" / "gce-logger"
RUNTESTS_SH = FILES_ROOT / "root" / "runtests.sh"


def make_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


class TestGceLoggerConsoleEvents(unittest.TestCase):
    def _setup_env(self, tmp: Path, flavor: str = "", console_path: Path | None = None):
        run_dir = tmp / "run"
        results = tmp / "results"
        www_dir = tmp / "www"
        result_base = results / "ext4" / "results-4k"
        for d in (run_dir, results, www_dir, result_base):
            d.mkdir(parents=True, exist_ok=True)

        console = console_path if console_path is not None else (tmp / "console.log")
        if console_path is None:
            console.write_text("", encoding="utf-8")

        meta_log = tmp / "meta.log"
        syslog_log = tmp / "syslog.log"

        stub_funcs = tmp / "gce-funcs"
        stub_funcs.write_text(
            f"run_hooks() {{ :; }}\n"
            f"detect_kernel_flavor() {{ printf '%s' '{flavor}'; }}\n",
            encoding="utf-8",
        )
        stub_meta = tmp / "bin" / "gce-add-metadata"
        make_executable(
            stub_meta,
            f"#!/bin/bash\nprintf '%s\\n' \"$*\" >> \"{meta_log}\"\n",
        )
        stub_logger = tmp / "bin" / "logger"
        make_executable(
            stub_logger,
            f"#!/bin/bash\nprintf '%s\\n' \"$*\" >> \"{syslog_log}\"\n",
        )
        stub_syncfs = tmp / "bin" / "syncfs"
        make_executable(stub_syncfs, "#!/bin/bash\nexit 0\n")

        env = os.environ.copy()
        env.update(
            {
                "GCE_FUNCS": str(stub_funcs),
                "RUN_DIR": str(run_dir),
                "RESULTS": str(results),
                "RESULT_BASE": str(result_base),
                "WWW_DIR": str(www_dir),
                "GCE_CONSOLE": str(console),
                "GCE_ADD_METADATA": str(stub_meta),
                "SYNCFS_BIN": str(stub_syncfs),
                "LOGGER_CMD": str(stub_logger),
            }
        )
        return env, run_dir, results, result_base, console, meta_log, syslog_log

    def test_status_and_unthrottled_test_events_with_metadata_throttle(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, run_dir, results, result_base, console, meta_log, _ = self._setup_env(
                t, flavor="kasan+lockdep"
            )

            # Pre-config status event (cfg=-) must not create last-test-start.
            subprocess.run([str(GCE_LOGGER), "disk", "setup"], env=env, check=True)
            start_file = result_base / "last-test-start"
            self.assertFalse(start_file.exists())

            # Configure ext4/4k with 4 tests, repeat 1/1
            (run_dir / "fstest-config").write_text("ext4/4k\n", encoding="utf-8")
            (result_base / "rpt_status").write_text("1/1\n", encoding="utf-8")
            (result_base / "tests-to-run").write_text(
                "generic/001\ngeneric/002\ngeneric/003\ngeneric/004\n",
                encoding="utf-8",
            )

            # First test: synchronous metadata update + console event + last-test-start
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/001"], env=env, check=True
            )
            first_start = start_file.read_text(encoding="utf-8").strip()
            self.assertFalse((result_base / ".last-test-start.tmp").exists())

            # Second and third tests within same minute: metadata throttled,
            # but console MUST receive every single event and last-test-start updates.
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/002"], env=env, check=True
            )
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/003"], env=env, check=True
            )
            third_start = start_file.read_text(encoding="utf-8").strip()
            subprocess.run(
                [str(GCE_LOGGER), "post-test cleanup"], env=env, check=True
            )
            # Non-test status call must leave last-test-start untouched.
            self.assertEqual(start_file.read_text(encoding="utf-8").strip(), third_start)
            self.assertFalse((result_base / ".last-test-start.tmp").exists())
            # completed must remain bare test names (one per line).
            self.assertEqual(
                (result_base / "completed").read_text(encoding="utf-8").splitlines(),
                ["generic/001", "generic/002", "generic/003"],
            )
            # Allow any background metadata subshell to finish.
            time.sleep(0.1)

            lines = console.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 5, f"expected 5 console lines, got: {lines}")

            self.assertRegex(
                lines[0],
                r"^GCE-XFSTESTS-EVENT: v1 kind=status ts=[0-9]+ cfg=- flavor=kasan\+lockdep \| [0-9]{2}:[0-9]{2} disk setup$",
            )
            self.assertRegex(
                lines[1],
                r"^GCE-XFSTESTS-EVENT: v1 kind=test ts=[0-9]+ cfg=ext4/4k flavor=kasan\+lockdep test=generic/001 progress=25% \| [0-9]{2}:[0-9]{2} ext4/4k 25% generic/001$",
            )
            self.assertRegex(
                lines[2],
                r"^GCE-XFSTESTS-EVENT: v1 kind=test ts=[0-9]+ cfg=ext4/4k flavor=kasan\+lockdep test=generic/002 progress=50% \| [0-9]{2}:[0-9]{2} ext4/4k 50% generic/002$",
            )
            self.assertRegex(
                lines[3],
                r"^GCE-XFSTESTS-EVENT: v1 kind=test ts=[0-9]+ cfg=ext4/4k flavor=kasan\+lockdep test=generic/003 progress=75% \| [0-9]{2}:[0-9]{2} ext4/4k 75% generic/003$",
            )
            self.assertRegex(
                lines[4],
                r"^GCE-XFSTESTS-EVENT: v1 kind=status ts=[0-9]+ cfg=ext4/4k flavor=kasan\+lockdep \| [0-9]{2}:[0-9]{2} ext4/4k post-test cleanup$",
            )

            # last-test-start timestamps must match the exact ts= emitted on the console.
            m1 = re.search(r"\bts=([0-9]+)\b", lines[1])
            m3 = re.search(r"\bts=([0-9]+)\b", lines[3])
            self.assertIsNotNone(m1)
            self.assertIsNotNone(m3)
            self.assertEqual(first_start, f"generic/001 {m1.group(1)}")
            self.assertEqual(third_start, f"generic/003 {m3.group(1)}")

            # Metadata was updated on disk setup and first test (synchronous),
            # then rate-limited for generic/002, generic/003, post-test cleanup.
            meta_lines = meta_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(meta_lines), 2, f"unexpected metadata lines: {meta_lines}")
            self.assertIn("disk setup", meta_lines[0])
            self.assertIn("generic/001", meta_lines[1])

    def test_last_test_start_updates_on_fail_loop_and_handles_missing_dir(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, run_dir, _, result_base, console, _, _ = self._setup_env(t, flavor="")
            (run_dir / "fstest-config").write_text("ext4/4k\n", encoding="utf-8")
            (result_base / "rpt_status").write_text("1/1\n", encoding="utf-8")
            (result_base / "tests-to-run").write_text(
                "generic/001\ngeneric/002\n", encoding="utf-8"
            )

            # Simulate -L fail-loop running generic/002 twice.
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/002"], env=env, check=True
            )
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/002"], env=env, check=True
            )
            lines = console.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 2)
            # Deduplicated completed count must stay at 50%, not 100%.
            self.assertIn("progress=50%", lines[1])
            m2 = re.search(r"\bts=([0-9]+)\b", lines[1])
            self.assertIsNotNone(m2)
            self.assertEqual(
                (result_base / "last-test-start").read_text(encoding="utf-8").strip(),
                f"generic/002 {m2.group(1)}",
            )

            # Non-existent RESULT_BASE must not crash last-test-start write.
            bad_env = env.copy()
            bad_env["RESULT_BASE"] = str(t / "missing-result-base")
            res = subprocess.run(
                [str(GCE_LOGGER), "status only"],
                env=bad_env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)

    def test_sanitizes_newlines_and_tolerates_unwritable_console(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, _, _, _, console, _, _ = self._setup_env(t, flavor="")
            subprocess.run(
                [str(GCE_LOGGER), "line1\nGCE-XFSTESTS-EVENT: v1 forged\rline3"],
                env=env,
                check=True,
            )
            lines = console.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 1)
            self.assertTrue(lines[0].startswith("GCE-XFSTESTS-EVENT: v1 kind=status "))
            self.assertIn("flavor=-", lines[0])

            # Non-writable / missing console must not fail gce-logger.
            missing = t / "no-such-dir" / "console"
            env["GCE_CONSOLE"] = str(missing)
            res = subprocess.run(
                [str(GCE_LOGGER), "still ok"], env=env, capture_output=True, text=True
            )
            self.assertEqual(res.returncode, 0, res.stderr)

    def test_runtests_has_gce_phase_markers(self):
        src = RUNTESTS_SH.read_text(encoding="utf-8")
        self.assertIn('test -n "$RUN_ON_GCE" && "$GCE_LOGGER" "setup config"', src)
        self.assertIn('test -n "$RUN_ON_GCE" && "$GCE_LOGGER" "post-test cleanup"', src)


class TestParseCliStallGateAndNoPerTestTimeout(unittest.TestCase):
    def _run_validate_stall_gate(self, value: str) -> subprocess.CompletedProcess:
        parse_cli = REPO_ROOT / "run-fstests" / "util" / "parse_cli"
        # Extract and run validate_stall_gate directly from parse_cli without
        # triggering top-level argument parsing.
        script = (
            "set -e\n"
            f"eval \"$(sed -n '/^validate_stall_gate()/,/^}}/p' '{parse_cli}')\"\n"
            'validate_stall_gate "$1" "--stall-gate"\n'
        )
        return subprocess.run(
            ["bash", "-c", script, "_", value],
            capture_output=True,
            text=True,
        )

    def test_validate_stall_gate_accepts_valid_durations(self):
        for val in ("0", "0s", "90", "180", "1.5", "30s", "3m", "1h", "1m30s", "1.5m"):
            with self.subTest(val=val):
                res = self._run_validate_stall_gate(val)
                self.assertEqual(res.returncode, 0, f"{val!r} rejected: {res.stderr}")

    def test_validate_stall_gate_rejects_invalid_durations(self):
        for val in ("", "-1", "-5s", "10ms", "10us", "2d", "3w", "abc", "3m ", "1m\n"):
            with self.subTest(val=val):
                res = self._run_validate_stall_gate(val)
                self.assertNotEqual(res.returncode, 0, f"{val!r} unexpectedly accepted")

    def test_gce_ltm_funcs_serializes_stall_gate_zero_and_no_per_test_timeout(self):
        ltm_funcs = REPO_ROOT / "run-fstests" / "util" / "gce-ltm-funcs"
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            (t / ".ltm_instance_testproj").write_text("GCE_LTM_EXT_IP=127.0.0.1\n", encoding="utf-8")
            (t / ".ltm_cookie_testproj").write_text("a.testproj.gce-xfstests\n", encoding="utf-8")
            out_json = t / "payload.json"
            script = (
                "set -e\n"
                f"DIR='{t}'\n"
                "GCE_PROJECT=testproj\n"
                f"source '{ltm_funcs}'\n"
                "ltm_post_json() {\n"
                "  while test $# -gt 0; do\n"
                "    if test \"$1\" = \"-d\"; then printf '%s' \"$2\" > '"
                + str(out_json)
                + "'; fi\n"
                "    shift\n"
                "  done\n"
                "  return 0\n"
                "}\n"
                "STALL_GATE=0\n"
                "NO_PER_TEST_TIMEOUT=yes\n"
                "MONITOR_TIMEOUT=45m\n"
                "send_to_ltm 'gce-xfstests ltm -c ext4/4k smoke'\n"
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
            if res.returncode != 0:
                self.fail(f"gce-ltm-funcs test failed: {res.stderr}\n{res.stdout}")
            import json

            payload = json.loads(out_json.read_text(encoding="utf-8"))
            opts = payload.get("options", {})
            self.assertEqual(opts.get("stall_gate"), "0")
            self.assertIs(opts.get("no_per_test_timeout"), True)
            self.assertEqual(opts.get("monitor_timeout"), "45m")


if __name__ == "__main__":
    unittest.main()
