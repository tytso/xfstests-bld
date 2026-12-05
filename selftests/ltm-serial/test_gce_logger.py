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

            # Simulate -L fail-loop running generic/002 twice (including trailing whitespace).
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/002   "], env=env, check=True
            )
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/002"], env=env, check=True
            )
            lines = console.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 2)
            # completed must strip any trailing whitespace and keep bare test names.
            self.assertEqual(
                (result_base / "completed").read_text(encoding="utf-8").splitlines(),
                ["generic/002", "generic/002"],
            )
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


class TestGceLoggerTestDirProbe(unittest.TestCase):
    def _setup_probe_env(
        self,
        tmp: Path,
        mounted: bool = True,
        df_vals: tuple[int, int, int] = (8192000, 500000, 7280000),
        write_error: str | None = None,
        fstyp: str = "ext4",
        cfg: str = "ext4/4k",
    ):
        base = TestGceLoggerConsoleEvents()
        env, run_dir, results, result_base, console, meta_log, syslog_log = base._setup_env(
            tmp, flavor="lockdep"
        )
        (run_dir / "fstest-config").write_text(f"{cfg}\n", encoding="utf-8")
        (result_base / "rpt_status").write_text("1/1\n", encoding="utf-8")
        (result_base / "tests-to-run").write_text(
            "generic/001\ngeneric/002\ngeneric/003\n", encoding="utf-8"
        )
        test_dir = tmp / "xt-vdb"
        test_dir.mkdir(parents=True, exist_ok=True)

        stub_mp = tmp / "bin" / "mountpoint"
        make_executable(
            stub_mp,
            f"#!/bin/bash\nexit {0 if mounted else 1}\n",
        )
        stub_df = tmp / "bin" / "df"
        total_kb, used_kb, avail_kb = df_vals
        make_executable(
            stub_df,
            "#!/bin/bash\n"
            "echo 'Filesystem 1024-blocks Used Available Capacity Mounted on'\n"
            f"echo '/dev/mapper/xt-vdb {total_kb} {used_kb} {avail_kb} 10% {test_dir}'\n",
        )
        env["TEST_DIR"] = str(test_dir)
        env["FSTYP"] = fstyp
        env["MOUNTPOINT_CMD"] = str(stub_mp)
        env["DF_CMD"] = str(stub_df)
        if write_error is not None:
            stub_write = tmp / "bin" / "probe-write"
            make_executable(
                stub_write,
                f"#!/bin/bash\nprintf '%s\\n' {write_error!r} >&2\nexit 1\n",
            )
            env["TEST_DIR_PROBE_WRITE_CMD"] = str(stub_write)
        else:
            env.pop("TEST_DIR_PROBE_WRITE_CMD", None)
        return env, run_dir, result_base, test_dir, console

    def test_ok_and_unmounted_and_no_probe_on_post_test_cleanup(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, _, result_base, test_dir, console = self._setup_probe_env(
                t, mounted=True, df_vals=(8192000, 228000, 7553000)
            )
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/001"], env=env, check=True
            )
            # Builtin write probe must leave no leftover probe files.
            self.assertEqual(list(test_dir.iterdir()), [])

            # Flip mountpoint stub to unmounted for next test.
            make_executable(t / "bin" / "mountpoint", "#!/bin/bash\nexit 1\n")
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest generic/002"], env=env, check=True
            )

            # post-test cleanup must not append a usage line.
            make_executable(t / "bin" / "mountpoint", "#!/bin/bash\nexit 0\n")
            subprocess.run(
                [str(GCE_LOGGER), "post-test cleanup"], env=env, check=True
            )

            usage_lines = (result_base / "test-dir-usage").read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(usage_lines), 2, f"unexpected usage lines: {usage_lines}")
            self.assertRegex(
                usage_lines[0],
                r"^[0-9]+ generic/001 ok total=8192000 used=228000 avail=7553000$",
            )
            self.assertRegex(
                usage_lines[1],
                r"^[0-9]+ generic/002 unmounted total=- used=- avail=-$",
            )
            # Neither ok nor unmounted may emit kind=warn.
            console_lines = console.read_text(encoding="utf-8").splitlines()
            self.assertFalse(any("kind=warn" in l for l in console_lines), console_lines)

    def test_avail_zero_classified_as_enospc_even_if_root_write_succeeds(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, _, result_base, _, console = self._setup_probe_env(
                t, mounted=True, df_vals=(8192000, 7782400, 0), write_error=None
            )
            subprocess.run(
                [str(GCE_LOGGER), "run xfstest xfs/525"], env=env, check=True
            )
            usage = (result_base / "test-dir-usage").read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(usage), 1)
            self.assertRegex(
                usage[0],
                r"^[0-9]+ xfs/525 enospc total=8192000 used=7782400 avail=0$",
            )
            warn_lines = [
                l for l in console.read_text(encoding="utf-8").splitlines()
                if "kind=warn" in l
            ]
            self.assertEqual(len(warn_lines), 1)
            self.assertRegex(
                warn_lines[0],
                r"^GCE-XFSTESTS-EVENT: v1 kind=warn ts=[0-9]+ cfg=ext4/4k flavor=lockdep test=xfs/525 reason=test_dir_enospc \| [0-9]{2}:[0-9]{2} ext4/4k TEST_DIR enospc \(avail=0KiB used=7782400KiB total=8192000KiB before xfs/525\)$",
            )

    def test_write_error_classification(self):
        cases = [
            ("bash: probe: No space left on device", "enospc"),
            ("bash: probe: Read-only file system", "erofs"),
            ("bash: probe: Input/output error", "eio"),
            ("bash: probe: Structure needs cleaning", "efsclean"),
            ("bash: probe: Permission denied", "error"),
        ]
        for err_text, expected in cases:
            with self.subTest(expected=expected), tempfile.TemporaryDirectory() as tmp:
                t = Path(tmp)
                env, _, result_base, _, console = self._setup_probe_env(
                    t, mounted=True, write_error=err_text
                )
                subprocess.run(
                    [str(GCE_LOGGER), "run xfstest generic/010"], env=env, check=True
                )
                usage = (result_base / "test-dir-usage").read_text(encoding="utf-8").splitlines()
                self.assertEqual(len(usage), 1)
                self.assertIn(f" generic/010 {expected} ", usage[0])
                warn_lines = [
                    l for l in console.read_text(encoding="utf-8").splitlines()
                    if "kind=warn" in l
                ]
                self.assertEqual(len(warn_lines), 1)
                self.assertIn(f"reason=test_dir_{expected} ", warn_lines[0])

    def test_skips_non_block_fstypes(self):
        for fstyp in ("nfs", "cifs", "9p", "virtiofs", "fuse", "tmpfs", "local"):
            with self.subTest(fstyp=fstyp), tempfile.TemporaryDirectory() as tmp:
                t = Path(tmp)
                env, _, result_base, _, console = self._setup_probe_env(
                    t, mounted=True, write_error="Input/output error", fstyp=fstyp
                )
                subprocess.run(
                    [str(GCE_LOGGER), "run xfstest generic/001"], env=env, check=True
                )
                self.assertFalse((result_base / "test-dir-usage").exists())
                self.assertFalse(
                    any("kind=warn" in l for l in console.read_text(encoding="utf-8").splitlines())
                )

    def test_single_warn_per_config_and_reset_on_setup_or_config_change(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, run_dir, result_base, _, console = self._setup_probe_env(
                t, mounted=True, write_error="No space left on device", cfg="ext4/4k"
            )
            # Two failures in ext4/4k: both logged to test-dir-usage, only one kind=warn.
            subprocess.run([str(GCE_LOGGER), "run xfstest generic/001"], env=env, check=True)
            subprocess.run([str(GCE_LOGGER), "run xfstest generic/002"], env=env, check=True)
            warns = [l for l in console.read_text(encoding="utf-8").splitlines() if "kind=warn" in l]
            self.assertEqual(len(warns), 1)
            self.assertEqual(
                len((result_base / "test-dir-usage").read_text(encoding="utf-8").splitlines()), 2
            )

            # setup config clears the gate so a subsequent failure warns again.
            subprocess.run([str(GCE_LOGGER), "setup config"], env=env, check=True)
            subprocess.run([str(GCE_LOGGER), "run xfstest generic/003"], env=env, check=True)
            warns = [l for l in console.read_text(encoding="utf-8").splitlines() if "kind=warn" in l]
            self.assertEqual(len(warns), 2)

            # Switching fstest-config without setup config also emits a fresh warn.
            (run_dir / "fstest-config").write_text("ext4/1k\n", encoding="utf-8")
            subprocess.run([str(GCE_LOGGER), "run xfstest generic/001"], env=env, check=True)
            warns = [l for l in console.read_text(encoding="utf-8").splitlines() if "kind=warn" in l]
            self.assertEqual(len(warns), 3)
            self.assertIn("cfg=ext4/1k ", warns[2])


if __name__ == "__main__":
    unittest.main()
