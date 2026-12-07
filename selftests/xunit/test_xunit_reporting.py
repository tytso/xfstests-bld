#!/usr/bin/env python3
"""Offline self-test suite for issue #78 xUnit/config/shutdown reporting.

Exercises:
- add_error_xunit (--message, --type, --skipped, --empty, metadata defaults)
- gen_results_summary.py (setup error/skip, aborted, None-safety, Totals)
- get_error_count and results_no_reboots
- runtests_utils (get_one_fs_config return codes, FS_PREFIX list expansion)
- runtests.sh (all config failure paths, REQUIRE_FEATURE skip, BTRFS pool,
  ./check missing result.xml, empty tests-to-run, --run-once idempotency,
  pre-loop unsupported primary FS, exit-code hardening)
- gce-shutdown (abort skip, manual stop / powerbtn partial result.xml, Timeout)
"""

import base64
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
import xml.etree.ElementTree as ET

REPO_ROOT = Path(__file__).resolve().parents[2]
FILES_ROOT = REPO_ROOT / "test-appliance" / "files"
BIN_DIR = FILES_ROOT / "usr" / "local" / "bin"
PY_DIST = FILES_ROOT / "usr" / "lib" / "python3" / "dist-packages"
PY_JUNIT = PY_DIST / "junitparser"
RUNTESTS_SH = FILES_ROOT / "root" / "runtests.sh"
RUNTESTS_UTILS = FILES_ROOT / "root" / "runtests_utils"
GCE_SHUTDOWN = FILES_ROOT / "usr" / "local" / "sbin" / "gce-shutdown"
GCE_RECORD_SETUP_ERROR = FILES_ROOT / "usr" / "local" / "lib" / "gce-record-setup-error"
FS_SRC = FILES_ROOT / "root" / "fs"
CHECK_RESULTS = REPO_ROOT / "selftests" / "util" / "check_results.py"

sys.path.insert(0, str(PY_DIST))
sys.path.insert(0, str(PY_JUNIT))

import gen_results_summary as grs  # noqa: E402
from junitparser import JUnitXml, TestSuite  # noqa: E402


def py_env(extra=None):
    env = os.environ.copy()
    py_path = f"{PY_DIST}:{PY_JUNIT}"
    if env.get("PYTHONPATH"):
        py_path = f"{py_path}:{env['PYTHONPATH']}"
    env["PYTHONPATH"] = py_path
    if extra:
        env.update(extra)
    return env


def make_executable(path: Path, content: str):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


class TestXunitToolsAndSummary(unittest.TestCase):
    def test_add_error_xunit_metadata_and_modes(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            err_xml = t / "err.xml"
            res = subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--message",
                    "mkfs failed <bad & 'quoted'>\nline2",
                    "--type",
                    "ConfigError",
                    str(err_xml),
                    "setup",
                    "xfstests.global",
                ],
                env=py_env(),
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertEqual(res.returncode, 0)
            ts = JUnitXml.fromfile(str(err_xml))
            self.assertEqual(ts.name, "xfstests")
            self.assertTrue(ts.hostname)
            self.assertTrue(ts.timestamp)
            self.assertEqual(ts.tests, 1)
            self.assertEqual(ts.errors, 1)
            self.assertEqual(ts.failures, 0)
            self.assertEqual(ts.skipped, 0)
            self.assertEqual(
                grs.get_result_message(ts, grs.SETUP, grs.Error),
                "mkfs failed <bad & 'quoted'> line2",
            )

            skip_xml = t / "skip.xml"
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--skipped",
                    "--message",
                    "Kernel does not support encryption",
                    str(skip_xml),
                    "setup",
                    "xfstests.global",
                ],
                env=py_env(),
                check=True,
            )
            ts_skip = JUnitXml.fromfile(str(skip_xml))
            self.assertEqual(ts_skip.tests, 1)
            self.assertEqual(ts_skip.skipped, 1)
            self.assertEqual(ts_skip.errors, 0)
            self.assertEqual(
                grs.get_result_message(ts_skip, grs.SETUP, grs.Skipped),
                "Kernel does not support encryption",
            )

            empty_xml = t / "empty.xml"
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--empty",
                    str(empty_xml),
                ],
                env=py_env(),
                check=True,
            )
            ts_empty = JUnitXml.fromfile(str(empty_xml))
            self.assertEqual(ts_empty.tests, 0)
            self.assertEqual(ts_empty.errors, 0)
            self.assertTrue(ts_empty.hostname)
            self.assertTrue(ts_empty.timestamp)

    def test_gen_results_summary_setup_skip_error_aborted_and_none_safety(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            # 1. Legacy XML missing hostname and timestamp (None-safety check)
            legacy = t / "ext4" / "results-legacy" / "results.xml"
            legacy.parent.mkdir(parents=True)
            legacy.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests">\n'
                '  <properties><property name="TESTCFG" value="ext4/legacy"/></properties>\n'
                '  <testcase classname="xfstests.global" name="generic/001" time="2"/>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )
            # 2. Setup error
            setup_err = t / "xfs" / "results-4k" / "results.xml"
            setup_err.parent.mkdir(parents=True)
            setup_err.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="vm-ab" timestamp="2026-11-27T20:00:00+0000" tests="1" errors="1" failures="0" skipped="0" time="0">\n'
                '  <properties><property name="TESTCFG" value="xfs/4k"/></properties>\n'
                '  <testcase classname="xfstests.global" name="setup" time="0">'
                '<error message="Failed to format /dev/vdd" type="ConfigError"/></testcase>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )
            # 3. Setup skip (Policy #2)
            setup_skip = t / "ext4" / "results-encrypt" / "results.xml"
            setup_skip.parent.mkdir(parents=True)
            setup_skip.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="vm-ac" timestamp="2026-11-27T20:00:01+0000" tests="1" errors="0" failures="0" skipped="1" time="0">\n'
                '  <properties><property name="TESTCFG" value="ext4/encrypt"/></properties>\n'
                '  <testcase classname="xfstests.global" name="setup" time="0">'
                '<skipped message="Kernel does not support encryption"/></testcase>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )
            # 4. Aborted config with partial passing test
            aborted = t / "btrfs" / "results-4k" / "results.xml"
            aborted.parent.mkdir(parents=True)
            aborted.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="vm-ad" timestamp="2026-11-27T20:00:02+0000" tests="2" errors="1" failures="0" skipped="0" time="5">\n'
                '  <properties><property name="TESTCFG" value="btrfs/4k"/></properties>\n'
                '  <testcase classname="xfstests.global" name="generic/001" time="5"/>\n'
                '  <testcase classname="xfstests.global" name="aborted" time="0">'
                '<error message="manual stop" type="Aborted"/></testcase>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )

            # Test both non-LTM (timestamp sort) and LTM (hostname sort), verbose & non-verbose
            for ltm_mode in (False, True):
                ltm_stats = t / "ltm-run-stats"
                if ltm_mode:
                    ltm_stats.write_text("TESTRUNID: ltm-123\nCMDLINE: smoke\n", encoding="utf-8")
                elif ltm_stats.exists():
                    ltm_stats.unlink()

                for verbose in (False, True):
                    report = t / f"report_{ltm_mode}_{verbose}"
                    fail_fn = t / f"report_{ltm_mode}_{verbose}.failed"
                    merged = t / f"merged_{ltm_mode}_{verbose}.xml"
                    nr = grs.gen_results_summary(
                        str(t),
                        output_fn=str(report),
                        merge_fn=str(merged),
                        verbose=verbose,
                        verbosity_threshold=0 if not verbose else 100,
                        fail_fn=str(fail_fn),
                    )
                    self.assertEqual(nr, 4)
                    self.assertTrue(fail_fn.exists())
                    text = report.read_text(encoding="utf-8")
                    self.assertIn("xfs/4k: config did not run: Failed to format /dev/vdd", text)
                    self.assertIn("ext4/encrypt: skipped (Kernel does not support encryption)", text)
                    self.assertIn("** Test VM aborted (manual stop)! **", text)
                    self.assertNotIn("Errors: setup", text)
                    self.assertNotIn("Errors: aborted", text)
                    self.assertNotIn("  setup ", text)
                    self.assertNotIn("  aborted ", text)
                    # Totals: 1 (legacy) + 0 (setup err) + 0 (setup skip) + 2 (btrfs w/ aborted) = 3 tests, 0 skipped, 0 failures, 2 errors
                    self.assertIn("0 skipped, 0 failures, 2 errors", text)

            self.assertTrue(grs.tests_have_errors(str(t)))

    def test_require_feature_skip_only_does_not_fail(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            xml_path = t / "ext4" / "results-encrypt" / "results.xml"
            xml_path.parent.mkdir(parents=True)
            xml_path.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="vm-aa" timestamp="2026-11-27T20:00:00+0000" tests="1" errors="0" failures="0" skipped="1" time="0">\n'
                '  <properties><property name="TESTCFG" value="ext4/encrypt"/></properties>\n'
                '  <testcase classname="xfstests.global" name="setup" time="0">'
                '<skipped message="Kernel does not support encryption"/></testcase>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )
            report = t / "report"
            fail_fn = t / "report.failed"
            merged = t / "merged.xml"
            nr = grs.gen_results_summary(str(t), str(report), str(merged), fail_fn=str(fail_fn))
            self.assertEqual(nr, 1)
            self.assertFalse(fail_fn.exists())
            self.assertFalse(grs.tests_have_errors(str(t)))
            text = report.read_text(encoding="utf-8")
            self.assertIn("ext4/encrypt: skipped (Kernel does not support encryption)", text)
            self.assertIn("Totals: 0 tests, 0 skipped, 0 failures, 0 errors, 0s", text)

            ec = subprocess.run(
                [sys.executable, str(BIN_DIR / "get_error_count"), str(merged)],
                env=py_env(),
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertEqual(ec.stdout.strip(), "0")

    def test_add_error_xunit_time_option_and_validation(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)

            # Default --time is 0 (integer attribute "0").
            default_xml = t / "default.xml"
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    str(default_xml),
                    "generic/005",
                    "xfstests.global",
                ],
                env=py_env(),
                check=True,
            )
            root = ET.parse(default_xml).getroot()
            tc_elem = root.find("testcase")
            self.assertEqual(tc_elem.attrib["time"], "0")

            # Integer --time writes clean integer attribute and updates suite time.
            int_xml = t / "int.xml"
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--time",
                    "612",
                    str(int_xml),
                    "selftest/006",
                    "xfstests.global",
                ],
                env=py_env(),
                check=True,
            )
            root = ET.parse(int_xml).getroot()
            self.assertEqual(root.find("testcase").attrib["time"], "612")
            ts = JUnitXml.fromfile(str(int_xml))
            self.assertEqual(ts.time, 612.0)

            # Float --time and -0.0 normalization.
            float_xml = t / "float.xml"
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--time",
                    "12.5",
                    str(float_xml),
                    "generic/010",
                    "xfstests.global",
                ],
                env=py_env(),
                check=True,
            )
            self.assertEqual(ET.parse(float_xml).getroot().find("testcase").attrib["time"], "12.5")

            neg_zero_xml = t / "negzero.xml"
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--time=-0.0",
                    str(neg_zero_xml),
                    "generic/011",
                    "xfstests.global",
                ],
                env=py_env(),
                check=True,
            )
            self.assertEqual(ET.parse(neg_zero_xml).getroot().find("testcase").attrib["time"], "0")

            # --empty ignores --time cleanly.
            empty_xml = t / "empty_time.xml"
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--empty",
                    "--time",
                    "99",
                    str(empty_xml),
                ],
                env=py_env(),
                check=True,
            )
            ts_empty = JUnitXml.fromfile(str(empty_xml))
            self.assertEqual(ts_empty.tests, 0)
            self.assertEqual(ts_empty.time, 0.0)

            # Appending to an incremental xfstests result.xml with time="" sums all times.
            inc_xml = t / "incremental.xml"
            inc_xml.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="vm-aa" timestamp="2026-12-01T10:00:00+0000" tests="1" failures="0" skipped="0" time="">\n'
                '  <properties><property name="TESTCFG" value="ext4/4k"/></properties>\n'
                '  <testcase classname="xfstests.global" name="generic/001" time="3"/>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )
            subprocess.run(
                [
                    sys.executable,
                    str(BIN_DIR / "add_error_xunit"),
                    "--time",
                    "612",
                    str(inc_xml),
                    "selftest/006",
                    "xfstests.global",
                ],
                env=py_env(),
                check=True,
            )
            ts_inc = JUnitXml.fromfile(str(inc_xml))
            self.assertEqual(ts_inc.tests, 2)
            self.assertEqual(ts_inc.errors, 1)
            self.assertEqual(ts_inc.time, 615.0)

            # Invalid --time values must fail without clobbering an existing file.
            orig_bytes = int_xml.read_bytes()
            for bad_val in ("-1", "-0.5", "nan", "inf", "-inf", "abc"):
                with self.subTest(bad_time=bad_val):
                    res = subprocess.run(
                        [
                            sys.executable,
                            str(BIN_DIR / "add_error_xunit"),
                            f"--time={bad_val}",
                            str(int_xml),
                            "generic/099",
                            "xfstests.global",
                        ],
                        env=py_env(),
                        capture_output=True,
                        text=True,
                    )
                    self.assertNotEqual(res.returncode, 0)
                    self.assertEqual(int_xml.read_bytes(), orig_bytes)

    def test_check_results_min_time(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            xml_path = t / "ext4" / "results-4k" / "results.xml"
            xml_path.parent.mkdir(parents=True)
            xml_path.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="vm-aa" timestamp="2026-12-01T10:00:00+0000" tests="4" errors="4" failures="0" skipped="0" time="155">\n'
                '  <properties><property name="TESTCFG" value="ext4/4k"/></properties>\n'
                '  <testcase classname="xfstests.global" name="selftest/005" time="75"><error message="reboot" type="TestFail"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="selftest/005" time="80"><error message="reboot" type="TestFail"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="selftest/006" time="615"><error message="timeout" type="TestFail"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="selftest/006" time="0"><error message="timeout" type="TestFail"/></testcase>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )
            # Both occurrences of selftest/005 have time >= 1 -> pass.
            res_ok = subprocess.run(
                [
                    sys.executable,
                    str(CHECK_RESULTS),
                    "--fail", "0", "--skip", "0", "--error", "2", "--total", "2",
                    "--min-time", "1",
                    str(t), "ext4/4k", "selftest/005",
                ],
                env=py_env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res_ok.returncode, 0, res_ok.stdout + res_ok.stderr)

            # Higher threshold fails on the 75s occurrence.
            res_low = subprocess.run(
                [
                    sys.executable,
                    str(CHECK_RESULTS),
                    "--fail", "0", "--skip", "0", "--error", "2", "--total", "2",
                    "--min-time", "78",
                    str(t), "ext4/4k", "selftest/005",
                ],
                env=py_env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res_low.returncode, 1)
            self.assertIn("occurrence 1 had 75.0s", res_low.stdout)

            # Second occurrence of selftest/006 has time=0 -> fail.
            res_zero = subprocess.run(
                [
                    sys.executable,
                    str(CHECK_RESULTS),
                    "--fail", "0", "--skip", "0", "--error", "2", "--total", "2",
                    "--min-time", "1",
                    str(t), "ext4/4k", "selftest/006",
                ],
                env=py_env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res_zero.returncode, 1)
            self.assertIn("occurrence 2 had 0s", res_zero.stdout)

    def test_check_results_missing_results_config_and_test_diagnostics(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            # 1. Empty directory -> no results found, no traceback.
            empty_dir = t / "empty"
            empty_dir.mkdir()
            res_empty = subprocess.run(
                [sys.executable, str(CHECK_RESULTS), "--fail", "0", str(empty_dir), "ext4/4k", "selftest/005"],
                env=py_env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res_empty.returncode, 1)
            self.assertIn("no valid test results found", res_empty.stdout)
            self.assertNotIn("Traceback", res_empty.stderr)

            # 2. Setup-only error for ext4/4k (missing selftest/005) and missing ext4/1k config.
            res_dir = t / "setup-err"
            xml_path = res_dir / "ext4" / "results-4k" / "results.xml"
            xml_path.parent.mkdir(parents=True)
            xml_path.write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="vm-ab" timestamp="2026-12-05T18:32:35-0500" tests="1" errors="1" failures="0" skipped="0" time="0.0">\n'
                '  <properties><property name="TESTCFG" value="ext4/4k"/></properties>\n'
                '  <testcase classname="xfstests.global" name="setup" time="0">\n'
                '    <error message="Failed to create scratch disk vm-ab-scratch (pd-ssd, 100): Quota \'SSD_TOTAL_GB\' exceeded." type="ConfigError"/>\n'
                '  </testcase>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )

            res_missing_test = subprocess.run(
                [
                    sys.executable,
                    str(CHECK_RESULTS),
                    "--fail", "0", "--error", "1", "--total", "1",
                    str(res_dir), "ext4/4k", "selftest/005",
                ],
                env=py_env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res_missing_test.returncode, 1)
            self.assertNotIn("Traceback", res_missing_test.stderr)
            self.assertNotIn("KeyError", res_missing_test.stderr)
            self.assertIn("test not found in ext4/4k results (recorded: setup)", res_missing_test.stdout)
            self.assertIn("Quota 'SSD_TOTAL_GB' exceeded", res_missing_test.stdout)

            res_missing_cfg = subprocess.run(
                [sys.executable, str(CHECK_RESULTS), "--fail", "0", str(res_dir), "ext4/1k", "selftest/005"],
                env=py_env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res_missing_cfg.returncode, 1)
            self.assertNotIn("Traceback", res_missing_cfg.stderr)
            self.assertIn("config ext4/1k not found", res_missing_cfg.stdout)
            self.assertIn("available configs: ext4/4k", res_missing_cfg.stdout)


class TestApplianceScriptsOffline(unittest.TestCase):
    def _build_sandbox(self, tmp: Path):
        stub_bin = tmp / "bin"
        stub_bin.mkdir()
        results_dir = tmp / "results"
        results_dir.mkdir()
        run_dir = tmp / "run"
        run_dir.mkdir()
        ret_dir = tmp / "retdir"
        ret_dir.mkdir()
        xfstests_dir = tmp / "xfstests"
        (xfstests_dir / "bin").mkdir(parents=True)
        (xfstests_dir / "git-versions").write_text("xfstests\tv1.0\n", encoding="utf-8")
        sysfs_dir = tmp / "sys"
        (sysfs_dir / "fs" / "ext4" / "features").mkdir(parents=True)

        # Copy fs configs and override /sbin/mke2fs, /sbin/e2fsck, mkfs.btrfs, btrfs to PATH stubs
        fs_dir = tmp / "fs"
        for fs_name in ("ext4", "xfs", "btrfs", "nfs", "overlay"):
            shutil.copytree(FS_SRC / fs_name, fs_dir / fs_name)
        for cfg_file in fs_dir.glob("*/config"):
            txt = cfg_file.read_text(encoding="utf-8")
            txt = txt.replace("/sbin/mke2fs", "mke2fs").replace("/sbin/e2fsck", "e2fsck")
            cfg_file.write_text(txt, encoding="utf-8")

        # Symlink real xUnit binaries into stub_bin so PATH/BIN_DIR works cleanly
        for tool in ("add_error_xunit", "update_properties_xunit", "merge_xunit", "gen_results_summary", "get_error_count", "results_no_reboots", "test-dir-debris"):
            os.symlink(BIN_DIR / tool, stub_bin / tool)

        # Stub system commands
        make_executable(stub_bin / "truncate-test-files", "#!/bin/bash\nexit 0\n")
        make_executable(stub_bin / "logger", "#!/bin/bash\nexit 0\n")
        make_executable(stub_bin / "gce-logger", "#!/bin/bash\nexit 0\n")
        make_executable(stub_bin / "umount", "#!/bin/bash\nexit 0\n")
        make_executable(stub_bin / "blkid", "#!/bin/bash\necho ext4\n")
        make_executable(stub_bin / "e2fsck", "#!/bin/bash\nexit 0\n")
        make_executable(stub_bin / "btrfs", "#!/bin/bash\nexit 0\n")
        make_executable(
            stub_bin / "mke2fs",
            '#!/bin/bash\nexit "${STUB_MKFS_EXIT:-0}"\n',
        )
        make_executable(
            stub_bin / "mkfs.btrfs",
            '#!/bin/bash\nexit "${STUB_MKFS_EXIT:-0}"\n',
        )
        make_executable(
            stub_bin / "losetup",
            '#!/bin/bash\n'
            'if test "$1" = "-d" -o "$1" = "--list"; then exit 0; fi\n'
            'if test -n "$STUB_LOSETUP_FAIL"; then exit 1; fi\n'
            'echo /dev/null\n',
        )
        make_executable(xfstests_dir / "bin" / "syncfs", "#!/bin/bash\nexit 0\n")

        # Stub ./check supporting --help, -n, and running tests
        make_executable(
            xfstests_dir / "check",
            '#!/bin/bash\n'
            'if test "$1" = "--help"; then\n'
            '    echo "xunit-quiet"\n'
            '    echo "-L <n>"\n'
            '    exit 0\n'
            'fi\n'
            'if test "$1" = "-n"; then\n'
            '    shift\n'
            '    if echo "$*" | grep -q "bogus"; then\n'
            '        if test -n "$STUB_CHECK_FATAL_HEADERS"; then\n'
            '            echo "SECTION       -- default"\n'
            '            echo "FSTYP         -- ext4"\n'
            '        fi\n'
            '        if test -n "$STUB_CHECK_FATAL_STDOUT"; then\n'
            '            echo "Group \\"bogus\\" is empty or not defined?"\n'
            '            if test -n "$STUB_CHECK_STDERR_NOISE"; then\n'
            '                echo "$STUB_CHECK_STDERR_NOISE" >&2\n'
            '            fi\n'
            '        else\n'
            '            echo "Group \\"bogus\\" is empty or not defined?" >&2\n'
            '        fi\n'
            '        exit 1\n'
            '    fi\n'
            '    echo "SECTION       -- default"\n'
            '    echo ""\n'
            '    pad="${STUB_CHECK_N_PAD:-12}"\n'
            '    for t in ${STUB_CHECK_N_TESTS:-generic/001}; do\n'
            '        if test "$pad" -gt 0; then\n'
            '            printf "%-*s\\n" "$pad" "$t"\n'
            '        else\n'
            '            echo "$t"\n'
            '        fi\n'
            '    done\n'
            '    exit "${STUB_CHECK_N_EXIT:-0}"\n'
            'fi\n'
            'if test -n "$STUB_CHECK_NO_XML"; then\n'
            '    echo "mount failed" >&2\n'
            '    exit "${STUB_CHECK_RUN_EXIT:-1}"\n'
            'fi\n'
            'if test -n "$STUB_CHECK_USE_ARGS"; then\n'
            '    t_dur="${STUB_CHECK_TEST_TIME:-1}"\n'
            '    tests=()\n'
            '    for arg in "$@"; do\n'
            '        case "$arg" in\n'
            '            */*) tests+=("$arg") ;;\n'
            '        esac\n'
            '    done\n'
            '    total_time=$(( ${#tests[@]} * t_dur ))\n'
            '    {\n'
            '        echo \'<?xml version="1.0" encoding="UTF-8"?>\'\n'
            '        echo "<testsuite name=\\"xfstests\\" hostname=\\"test-vm\\" timestamp=\\"2026-11-27T20:00:00+0000\\" tests=\\"${#tests[@]}\\" failures=\\"0\\" skipped=\\"0\\" time=\\"$total_time\\">"\n'
            '        echo "  <properties/>"\n'
            '        for tname in "${tests[@]}"; do\n'
            '            echo "  <testcase classname=\\"xfstests.global\\" name=\\"$tname\\" time=\\"$t_dur\\"/>"\n'
            '        done\n'
            '        echo "</testsuite>"\n'
            '    } > "$RESULT_BASE/result.xml"\n'
            '    exit "${STUB_CHECK_RUN_EXIT:-0}"\n'
            'fi\n'
            'cat > "$RESULT_BASE/result.xml" <<EOF\n'
            '<?xml version="1.0" encoding="UTF-8"?>\n'
            '<testsuite name="xfstests" hostname="test-vm" timestamp="2026-11-27T20:00:00+0000" tests="1" failures="0" skipped="0" time="1">\n'
            '  <properties/>\n'
            '  <testcase classname="xfstests.global" name="generic/001" time="1"/>\n'
            '</testsuite>\n'
            'EOF\n'
            'exit "${STUB_CHECK_RUN_EXIT:-0}"\n',
        )

        test_config = tmp / "test-config"
        test_config.write_text(
            'export PRI_TST_DEV=/dev/zero\n'
            'export SM_SCR_DEV=/dev/null\n'
            'export SM_TST_DEV=/dev/null\n'
            'export LG_TST_DEV=/dev/null\n'
            'export LG_SCR_DEV=/dev/null\n'
            'export TINY_TST_DEV=/dev/null\n'
            'export TINY_SCR_DEV=/dev/null\n'
            'export PRI_TST_MNT=/vdb\n'
            'export SM_SCR_MNT=/vdc\n'
            'export SM_TST_MNT=/vdd\n'
            'export LG_TST_MNT=/vde\n'
            'export LG_SCR_MNT=/vdf\n'
            'export TINY_TST_MNT=/vdi\n'
            'export TINY_SCR_MNT=/vdj\n'
            'export XFSTESTS_FLAVOR=kvm\n',
            encoding="utf-8",
        )

        env = py_env({
            "PATH": f"{stub_bin}:{os.environ['PATH']}",
            "RESULTS": str(results_dir),
            "RUN_DIR": str(run_dir),
            "RETDIR": str(ret_dir),
            "MERGED_XML": str(tmp / "merged.xml"),
            "FS_CFG_ROOT": str(fs_dir),
            "XFSTESTS_DIR": str(xfstests_dir),
            "SYSFS_ROOT": str(sysfs_dir),
            "BIN_DIR": str(stub_bin),
            "GCE_FUNCS": str(tmp / "no-gce-funcs"),
            "TEST_CONFIG": str(test_config),
            "RUNTESTS_UTILS": str(RUNTESTS_UTILS),
            "GCE_LOGGER": str(stub_bin / "gce-logger"),
            "FSTESTAPI": "1 5",
            "FSTESTTYP": "ext4",
            "FSTESTSET": "generic/001",
            "FSTESTOPT": "",
            "ORIG_CMDLINE": base64.b64encode(b"kvm-xfstests -c ext4/4k generic/001").decode(),
        })
        return {
            "tmp": tmp,
            "stub_bin": stub_bin,
            "results": results_dir,
            "run_dir": run_dir,
            "ret_dir": ret_dir,
            "sysfs": sysfs_dir,
            "fs_dir": fs_dir,
            "test_config": test_config,
            "env": env,
        }

    def test_get_one_fs_config_list_expansion_and_errors(self):
        with tempfile.TemporaryDirectory() as tmp:
            sb = self._build_sandbox(Path(tmp))
            script = (
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=ext4\n'
                'FSTESTCFG="ext4:overlay/all bogusfs/4k ext4/doesnotexist"\n'
                f'get_one_fs_config "{sb["fs_dir"]}" ; rc1=$?\n'
                'echo "RC1=$rc1 CFG1=$FSTESTCFG"\n'
                f'get_one_fs_config "{sb["fs_dir"]}" ; rc2=$?\n'
                'echo "RC2=$rc2 FS2=$FS_PREFIX$FS/$TC"\n'
                f'get_one_fs_config "{sb["fs_dir"]}" ; rc3=$?\n'
                'echo "RC3=$rc3 FS3=$FS_PREFIX$FS/$TC"\n'
                f'get_one_fs_config "{sb["fs_dir"]}" ; rc4=$?\n'
                'echo "RC4=$rc4 ERR4=$CONFIG_ERR_REASON"\n'
                f'get_one_fs_config "{sb["fs_dir"]}" ; rc5=$?\n'
                'echo "RC5=$rc5 ERR5=$CONFIG_ERR_REASON"\n'
            )
            res = subprocess.run(["bash", "-c", script], env=sb["env"], capture_output=True, text=True, check=True)
            out = res.stdout
            self.assertIn("RC1=3 CFG1=ext4:overlay/small ext4:overlay/large bogusfs/4k ext4/doesnotexist", out)
            self.assertIn("RC2=0 FS2=ext4:overlay/small", out)
            self.assertIn("RC3=0 FS3=ext4:overlay/large", out)
            self.assertIn("RC4=1 ERR4=Unknown file system type bogusfs", out)
            self.assertIn("RC5=1 ERR5=Unknown configuration ext4/doesnotexist", out)

    def test_runtests_bogus_group_and_unknown_config(self):
        cases = (
            ("stderr", {}),
            ("stdout", {"STUB_CHECK_FATAL_STDOUT": "1"}),
            (
                "stdout_with_stderr_noise",
                {
                    "STUB_CHECK_FATAL_STDOUT": "1",
                    "STUB_CHECK_STDERR_NOISE": "tput: No value for $TERM and no -T specified",
                },
            ),
            ("headers_with_stderr", {"STUB_CHECK_FATAL_HEADERS": "1"}),
        )
        for stream_mode, extra_env in cases:
            with self.subTest(stream=stream_mode), tempfile.TemporaryDirectory() as tmp:
                sb = self._build_sandbox(Path(tmp))
                sb["env"]["FSTESTCFG"] = "ext4/4k"
                sb["env"]["FSTESTSET"] = "-g bogus"
                sb["env"].update(extra_env)
                res = subprocess.run(["bash", str(RUNTESTS_SH)], env=sb["env"], capture_output=True, text=True)
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "1")
                self.assertTrue((sb["results"] / "report.failed").exists())
                rep = (sb["results"] / "report").read_text()
                self.assertIn(
                    'ext4/4k: config did not run: ./check -n -g bogus failed (exit status 1): '
                    'Group "bogus" is empty or not defined?',
                    rep,
                )
                self.assertTrue((sb["results"] / "ext4" / "results-4k" / "tests-to-run.debug").exists())

    def test_runtests_device_mkfs_filestore_and_check_no_xml_errors(self):
        cases = [
            ("unknown_cfg", {"FSTESTCFG": "ext4/nonexistent"}, "Unknown configuration ext4/nonexistent"),
            ("filestore_kvm", {"FSTESTCFG": "nfs/client", "FILESTORE_NAME": "nfstest"}, "only supported on gce-xfstests"),
            ("missing_pmem", {"FSTESTCFG": "ext4/dax"}, "Test device /dev/pmem0 does not exist"),
            ("mkfs_fail", {"FSTESTCFG": "ext4/1k", "STUB_MKFS_EXIT": "1"}, "Failed to format /dev/null (exit status 1)"),
            ("check_no_xml", {"FSTESTCFG": "ext4/4k", "STUB_CHECK_NO_XML": "1", "STUB_CHECK_RUN_EXIT": "1"}, "./check exited (status 1) without producing valid results.xml"),
            ("unsupported_primary_fs", {"FSTESTTYP": "nosuchfs", "FSTESTCFG": "ext4/4k"}, "Unsupported primary file system type nosuchfs"),
        ]
        for name, overrides, expected_msg in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                sb = self._build_sandbox(Path(tmp))
                sb["env"].update(overrides)
                res = subprocess.run(["bash", str(RUNTESTS_SH)], env=sb["env"], capture_output=True, text=True)
                self.assertEqual(res.returncode, 0, f"{name}: {res.stderr}")
                self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "1", f"{name}: expected exit_code=1")
                self.assertTrue((sb["results"] / "report.failed").exists(), f"{name}: expected report.failed")
                rep = (sb["results"] / "report").read_text()
                self.assertIn(expected_msg, rep, f"{name}: report=\n{rep}")

    def test_runtests_missing_logdev(self):
        with tempfile.TemporaryDirectory() as tmp:
            sb = self._build_sandbox(Path(tmp))
            # Clear TINY_SCR_DEV in test-config
            cfg = sb["test_config"].read_text().replace("export TINY_SCR_DEV=/dev/null", "export TINY_SCR_DEV=")
            sb["test_config"].write_text(cfg)
            sb["env"]["FSTESTCFG"] = "ext4/logdev"
            subprocess.run(["bash", str(RUNTESTS_SH)], env=sb["env"], check=True, capture_output=True)
            self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "1")
            self.assertIn("No TINY_SCR_DEV set for SCRATCH_LOGDEV", (sb["results"] / "report").read_text())

    def test_runtests_require_feature_skip_btrfs_pool_and_empty_tests(self):
        # 1. REQUIRE_FEATURE missing -> Policy #2 skip, exit_code=0, no report.failed
        with tempfile.TemporaryDirectory() as tmp:
            sb = self._build_sandbox(Path(tmp))
            sb["env"]["FSTESTCFG"] = "ext4/encrypt"
            subprocess.run(["bash", str(RUNTESTS_SH)], env=sb["env"], check=True, capture_output=True)
            self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "0")
            self.assertFalse((sb["results"] / "report.failed").exists())
            rep = (sb["results"] / "report").read_text()
            self.assertIn("ext4/encrypt: skipped (Kernel does not support encryption)", rep)

        # 2. BTRFS SCRATCH_DEV_POOL must NOT trigger false missing SCRATCH_DEV
        with tempfile.TemporaryDirectory() as tmp:
            sb = self._build_sandbox(Path(tmp))
            sb["env"]["FSTESTCFG"] = "btrfs/4k"
            subprocess.run(["bash", str(RUNTESTS_SH)], env=sb["env"], check=True, capture_output=True)
            self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "0")
            self.assertFalse((sb["results"] / "report.failed").exists())
            self.assertIn("btrfs/4k: 1 tests,", (sb["results"] / "report").read_text())

        # 3. Empty tests-to-run (e.g., ext4/4k asked to run btrfs/001) -> valid 0-test results.xml
        with tempfile.TemporaryDirectory() as tmp:
            sb = self._build_sandbox(Path(tmp))
            sb["env"]["FSTESTCFG"] = "ext4/4k"
            sb["env"]["FSTESTSET"] = "btrfs/001"
            sb["env"]["STUB_CHECK_N_TESTS"] = "btrfs/001"
            subprocess.run(["bash", str(RUNTESTS_SH)], env=sb["env"], check=True, capture_output=True)
            self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "0")
            self.assertTrue((sb["results"] / "ext4" / "results-4k" / "results.xml").exists())
            self.assertIn("ext4/4k: 0 tests,", (sb["results"] / "report").read_text())

    def test_runtests_multi_config_isolation_and_run_once_idempotency(self):
        with tempfile.TemporaryDirectory() as tmp:
            sb = self._build_sandbox(Path(tmp))
            stub_gce_funcs = sb["tmp"] / "gce-funcs"
            stub_gce_funcs.write_text(
                'GS_BUCKET=test-bucket\n'
                'ZONE=us-central1-f\n'
                'GCE_ID=12345\n'
                'TESTRUNID=ltm-idemp-aa\n'
                'instance=xfstests-ltm-idemp-aa\n'
                'function gce_attribute() { :; }\n'
                'function get_metadata_value_with_retries() { echo test-val; }\n'
                'function run_hooks() { :; }\n'
                'function gcs_cp() { :; }\n',
                encoding="utf-8",
            )
            make_executable(sb["stub_bin"] / "gcloud", "#!/bin/bash\necho proj/xfstests-img\n")
            make_executable(sb["stub_bin"] / "sudo", "#!/bin/bash\nexit 1\n")
            sb["env"].update({
                "RUN_ON_GCE": "yes",
                "GCE_FUNCS": str(stub_gce_funcs),
                "GCE_LOCAL_CONFIG": str(FILES_ROOT / "usr" / "local" / "lib" / "gce-local.config"),
                "FSTESTCFG": "ext4/nonexistent ext4/encrypt ext4/4k",
            })
            subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], check=True, capture_output=True)
            self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "1")
            rep = (sb["results"] / "report").read_text()
            self.assertIn("ext4/nonexistent: config did not run: Unknown configuration ext4/nonexistent", rep)
            self.assertIn("ext4/encrypt: skipped (Kernel does not support encryption)", rep)
            self.assertIn("ext4/4k: 1 tests,", rep)

            # Re-running with --run-once (simulating reboot/preemption resume on GCE)
            # must preserve existing results and must not duplicate setup error/skip testcases.
            subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], check=True, capture_output=True)
            bad_ts = JUnitXml.fromfile(str(sb["results"] / "ext4" / "results-nonexistent" / "results.xml"))
            self.assertEqual(bad_ts.tests, 1)
            self.assertEqual(bad_ts.errors, 1)
            skip_ts = JUnitXml.fromfile(str(sb["results"] / "ext4" / "results-encrypt" / "results.xml"))
            self.assertEqual(skip_ts.tests, 1)
            self.assertEqual(skip_ts.skipped, 1)
            pass_ts = JUnitXml.fromfile(str(sb["results"] / "ext4" / "results-4k" / "results.xml"))
            self.assertEqual(pass_ts.tests, 1)
            self.assertEqual(pass_ts.errors, 0)

    def test_runtests_exit_code_hardening_missing_get_error_count(self):
        with tempfile.TemporaryDirectory() as tmp:
            sb = self._build_sandbox(Path(tmp))
            (sb["stub_bin"] / "get_error_count").unlink()
            sb["env"]["FSTESTCFG"] = "ext4/4k"
            subprocess.run(["bash", str(RUNTESTS_SH)], env=sb["env"], check=True, capture_output=True)
            self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "1")

    def test_gce_shutdown_abort_manual_stop_and_timeout(self):
        for mode in ("abort", "manual_stop", "powerbtn_empty", "timeout"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as tmp:
                sb = self._build_sandbox(Path(tmp))
                uploads = sb["tmp"] / "uploads.log"
                stub_gce_funcs = sb["tmp"] / "gce-funcs"
                reason_val = {
                    "abort": "abort",
                    "manual_stop": "manual stop",
                    "powerbtn_empty": "",
                    "timeout": "",
                }[mode]
                stub_gce_funcs.write_text(
                    f'GS_BUCKET=test-bucket\n'
                    f'BUCKET_SUBDIR=results\n'
                    f'TESTRUNID=ltm-test-aa\n'
                    f'ZONE=us-central1-f\n'
                    f'instance=xfstests-ltm-test-aa\n'
                    f'SEND_MAIL_INI=/nonexistent\n'
                    f'function gce_attribute() {{\n'
                    f'  if test "$1" = "shutdown_reason"; then echo "{reason_val}"; fi\n'
                    f'}}\n'
                    f'function run_hooks() {{ :; }}\n'
                    f'function gcs_cp() {{ echo "$1 -> $2" >> "{uploads}"; }}\n',
                    encoding="utf-8",
                )
                make_executable(sb["stub_bin"] / "systemctl", "#!/bin/bash\nexit 0\n")
                make_executable(sb["stub_bin"] / "gcloud", "#!/bin/bash\nexit 0\n")

                # Prepare in-progress test state (partial result.xml from ./check SIGTERM trap!)
                (sb["results"] / "runtests.log").write_text("BEGIN TEST 4k\n", encoding="utf-8")
                (sb["results"] / "run-stats").write_text(
                    'TESTRUNID: ltm-test-aa\nKERNEL: 6.14.0\nCMDLINE: "-c ext4/4k -g quick"\n',
                    encoding="utf-8",
                )
                (sb["results"] / "fstest-completed").write_text("", encoding="utf-8")
                res_base = sb["results"] / "ext4" / "results-4k"
                res_base.mkdir(parents=True)
                (res_base / "completed").write_text("generic/001\ngeneric/475\n", encoding="utf-8")
                (res_base / "result.xml").write_text(
                    '<?xml version="1.0" encoding="UTF-8"?>\n'
                    '<testsuite name="xfstests" hostname="xfstests-ltm-test-aa" timestamp="2026-11-27T20:00:00+0000" tests="1" failures="0" skipped="0" time="3">\n'
                    '  <properties/>\n'
                    '  <testcase classname="xfstests.global" name="generic/001" time="3"/>\n'
                    '</testsuite>\n',
                    encoding="utf-8",
                )
                (sb["run_dir"] / "result-base").write_text(str(res_base) + "\n", encoding="utf-8")
                (sb["run_dir"] / "fstest-config").write_text("ext4/4k\n", encoding="utf-8")

                if mode in ("abort", "manual_stop", "powerbtn_empty"):
                    (sb["run_dir"] / "powerbtn").write_text("", encoding="utf-8")
                if mode == "timeout":
                    (sb["results"] / "shutdown_reason").write_text("Timeout\n", encoding="utf-8")

                env = sb["env"].copy()
                env.update({
                    "GCE_FUNCS": str(stub_gce_funcs),
                    "GET_CHECK_FAILURES_SED": str(FILES_ROOT / "usr" / "local" / "lib" / "get-check-failures.sed"),
                    "RESULTS_TAR": str(sb["tmp"] / "results.tar.xz"),
                    "GCE_SHUTDOWN_SLEEP": "0",
                    "SHUTDOWN_CMD": "true",
                })
                res = subprocess.run(["bash", str(GCE_SHUTDOWN)], env=env, capture_output=True, text=True)
                self.assertEqual(res.returncode, 0, f"{mode}: {res.stderr}")

                if mode == "abort":
                    self.assertFalse(uploads.exists(), "abort must not upload results tarball")
                    continue

                self.assertTrue(uploads.exists(), f"{mode}: expected GCS uploads")
                up_text = uploads.read_text()
                self.assertIn(".tar.xz", up_text)
                self.assertIn(".xml", up_text)
                self.assertTrue((sb["results"] / "report.failed").exists(), f"{mode}: expected report.failed")

                ts = JUnitXml.fromfile(str(res_base / "results.xml"))
                names = [tc.name for tc in ts]
                self.assertIn("generic/001", names)
                self.assertIn("generic/475", names)
                rep = (sb["results"] / "report").read_text()
                if mode == "timeout":
                    self.assertIn("timeout", names)
                    self.assertIn("** Test VM timed out! **", rep)
                else:
                    self.assertIn("aborted", names)
                    self.assertIn("** Test VM aborted (manual stop)! **", rep)
                    self.assertEqual((sb["results"] / "shutdown_reason").read_text().strip(), "manual stop")

    def test_boot_time_and_elapsed_helpers(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            res_base = sb["results"] / "ext4" / "results-4k"
            res_base.mkdir(parents=True)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("cpu  1 2 3 4\nbtime 1700000700\nprocesses 42\n", encoding="utf-8")

            script = (
                f'. "{RUNTESTS_UTILS}"\n'
                f'PROC_STAT="{proc_stat}"\n'
                f'RESULT_BASE="{res_base}"\n'
                'echo "BTIME=$(get_boot_time)"\n'
                'echo "MISSING=$(get_test_elapsed_time generic/005 1700000700)"\n'
                'printf "generic/005 1700000100\\n" > "$RESULT_BASE/last-test-start"\n'
                'echo "NORMAL=$(get_test_elapsed_time generic/005 1700000700)"\n'
                'echo "MISMATCH=$(get_test_elapsed_time generic/006 1700000700)"\n'
                'echo "CLAMP=$(get_test_elapsed_time generic/005 1700000050)"\n'
                'printf "generic/005 notanumber\\n" > "$RESULT_BASE/last-test-start"\n'
                'echo "BADTS=$(get_test_elapsed_time generic/005 1700000700)"\n'
                'printf "generic/005 1700000100 extra\\n" > "$RESULT_BASE/last-test-start"\n'
                'echo "EXTRA=$(get_test_elapsed_time generic/005 1700000700)"\n'
                f'PROC_STAT="{t / "nonexistent"}"\n'
                'echo "FALLBACK=$(get_boot_time)"\n'
            )
            before = int(time.time())
            res = subprocess.run(["bash", "-c", script], env=sb["env"], capture_output=True, text=True, check=True)
            after = int(time.time())
            kv = dict(line.split("=", 1) for line in res.stdout.strip().splitlines())
            self.assertEqual(kv["BTIME"], "1700000700")
            self.assertEqual(kv["MISSING"], "0")
            self.assertEqual(kv["NORMAL"], "600")
            self.assertEqual(kv["MISMATCH"], "0")
            self.assertEqual(kv["CLAMP"], "0")
            self.assertEqual(kv["BADTS"], "0")
            self.assertEqual(kv["EXTRA"], "0")
            self.assertGreaterEqual(int(kv["FALLBACK"]), before)
            self.assertLessEqual(int(kv["FALLBACK"]), after + 1)

    def _enable_gce_run_once(self, sb):
        stub_gce_funcs = sb["tmp"] / "gce-funcs"
        stub_gce_funcs.write_text(
            'GS_BUCKET=test-bucket\n'
            'ZONE=us-central1-f\n'
            'GCE_ID=12345\n'
            'TESTRUNID=ltm-resume-aa\n'
            'instance=xfstests-ltm-resume-aa\n'
            'function gce_attribute() { :; }\n'
            'function get_metadata_value_with_retries() { echo test-val; }\n'
            'function run_hooks() { :; }\n'
            'function gcs_cp() { return 1; }\n',
            encoding="utf-8",
        )
        make_executable(sb["stub_bin"] / "gcloud", "#!/bin/bash\necho proj/xfstests-img\n")
        make_executable(sb["stub_bin"] / "sudo", "#!/bin/bash\nexit 1\n")
        sb["env"].update({
            "RUN_ON_GCE": "yes",
            "GCE_FUNCS": str(stub_gce_funcs),
            "GCE_LOCAL_CONFIG": str(FILES_ROOT / "usr" / "local" / "lib" / "gce-local.config"),
            "STUB_CHECK_USE_ARGS": "1",
        })

    def test_runtests_crash_resume_and_preemption_timing(self):
        # 1. First test crashes (no results.xml yet), remaining test runs after resume.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            self._enable_gce_run_once(sb)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("btime 1700000620\n", encoding="utf-8")
            res_base = sb["results"] / "ext4" / "results-4k"
            res_base.mkdir(parents=True)
            (res_base / "tests-to-run").write_text("generic/001\ngeneric/002\n", encoding="utf-8")
            (res_base / "completed").write_text("generic/001\n", encoding="utf-8")
            (res_base / "last-test-start").write_text("generic/001 1700000000\n", encoding="utf-8")
            sb["env"].update({
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "generic/001 generic/002",
                "PROC_STAT": str(proc_stat),
                "STUB_CHECK_TEST_TIME": "4",
            })
            res = subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual((sb["ret_dir"] / "exit_code").read_text().strip(), "1")
            ts = JUnitXml.fromfile(str(res_base / "results.xml"))
            by_name = {tc.name: tc for tc in ts}
            self.assertEqual(by_name["generic/001"].time, 620.0)
            self.assertEqual(by_name["generic/002"].time, 4.0)
            self.assertEqual(ts.time, 624.0)
            self.assertFalse((res_base / "last-test-start").exists())
            self.assertFalse((res_base / "completed").exists())
            # Crashed test must never be written to check.time.
            check_time = res_base / "check.time"
            if check_time.exists():
                self.assertNotIn("generic/001", check_time.read_text(encoding="utf-8"))
            rep = (sb["results"] / "report").read_text(encoding="utf-8")
            self.assertIn("generic/001  Error    620s", rep)
            self.assertIn("generic/002  Pass     4s", rep)
            self.assertIn("Totals: 2 tests, 0 skipped, 0 failures, 1 errors, 624s", rep)

        # 2. Second test crashes after incremental result.xml with time="" from ./check.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            self._enable_gce_run_once(sb)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("btime 1700000080\n", encoding="utf-8")
            res_base = sb["results"] / "ext4" / "results-4k"
            res_base.mkdir(parents=True)
            (res_base / "tests-to-run").write_text("generic/001\ngeneric/005\ngeneric/006\n", encoding="utf-8")
            (res_base / "completed").write_text("generic/001\ngeneric/005\n", encoding="utf-8")
            (res_base / "last-test-start").write_text("generic/005 1700000000\n", encoding="utf-8")
            (res_base / "result.xml").write_text(
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="test-vm" timestamp="2026-12-01T10:00:00+0000" tests="1" failures="0" skipped="0" time="">\n'
                '  <properties/>\n'
                '  <testcase classname="xfstests.global" name="generic/001" time="5"/>\n'
                '</testsuite>\n',
                encoding="utf-8",
            )
            sb["env"].update({
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "generic/001 generic/005 generic/006",
                "PROC_STAT": str(proc_stat),
                "STUB_CHECK_TEST_TIME": "1",
            })
            res = subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            ts = JUnitXml.fromfile(str(res_base / "results.xml"))
            by_name = {tc.name: tc for tc in ts}
            self.assertEqual(by_name["generic/001"].time, 5.0)
            self.assertEqual(by_name["generic/005"].time, 80.0)
            self.assertEqual(by_name["generic/006"].time, 1.0)
            self.assertEqual(ts.time, 86.0)

        # 3. Multi-repeat (-C 2): crash on repeat 1 cleans up last-test-start before repeat 2.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            self._enable_gce_run_once(sb)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("btime 1700000075\n", encoding="utf-8")
            res_base = sb["results"] / "ext4" / "results-4k"
            res_base.mkdir(parents=True)
            (res_base / "rpt_status").write_text("1/2\n", encoding="utf-8")
            (res_base / "tests-to-run").write_text("generic/005\n", encoding="utf-8")
            (res_base / "completed").write_text("generic/005\n", encoding="utf-8")
            (res_base / "last-test-start").write_text("generic/005 1700000000\n", encoding="utf-8")
            sb["env"].update({
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "generic/005",
                "FSTESTOPT": "count 2",
                "PROC_STAT": str(proc_stat),
                "STUB_CHECK_TEST_TIME": "2",
            })
            res = subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            ts = JUnitXml.fromfile(str(res_base / "results.xml"))
            cases = list(ts)
            self.assertEqual(len(cases), 2)
            self.assertEqual(cases[0].name, "generic/005")
            self.assertEqual(cases[0].time, 75.0)
            self.assertEqual(len(cases[0].result), 1)
            self.assertEqual(cases[1].name, "generic/005")
            self.assertEqual(cases[1].time, 2.0)
            self.assertEqual(cases[1].result, [])
            self.assertEqual(ts.time, 77.0)
            self.assertFalse((res_base / "last-test-start").exists())

        # 4. Preemption skips elapsed time (time=0), cleans last-test-start, and re-runs tests.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            self._enable_gce_run_once(sb)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("btime 1700009999\n", encoding="utf-8")
            res_base = sb["results"] / "ext4" / "results-4k"
            res_base.mkdir(parents=True)
            (sb["results"] / "preempted").write_text("", encoding="utf-8")
            (res_base / "tests-to-run").write_text("generic/001\ngeneric/002\ngeneric/003\n", encoding="utf-8")
            (res_base / "completed").write_text("generic/001\ngeneric/002\ngeneric/003\n", encoding="utf-8")
            (res_base / "last-test-start").write_text("generic/003 1700000000\n", encoding="utf-8")
            sb["env"].update({
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "generic/001 generic/002 generic/003",
                "PROC_STAT": str(proc_stat),
                "STUB_CHECK_TEST_TIME": "3",
            })
            res = subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            ts = JUnitXml.fromfile(str(res_base / "results.xml"))
            by_name = {tc.name: tc for tc in ts}
            self.assertIn("preempted", by_name)
            self.assertEqual(by_name["preempted"].time, 0.0)
            # head -n -2 backs up generic/002 and generic/003 so both re-run (3s each).
            self.assertEqual(by_name["generic/002"].time, 3.0)
            self.assertEqual(by_name["generic/003"].time, 3.0)
            self.assertEqual(ts.time, 6.0)
            self.assertFalse((res_base / "last-test-start").exists())

        # 5. Legacy crash resume without last-test-start falls back cleanly to time=0.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            self._enable_gce_run_once(sb)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("btime 1700000620\n", encoding="utf-8")
            res_base = sb["results"] / "ext4" / "results-4k"
            res_base.mkdir(parents=True)
            (res_base / "tests-to-run").write_text("generic/005\n", encoding="utf-8")
            (res_base / "completed").write_text("generic/005\n", encoding="utf-8")
            sb["env"].update({
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "generic/005",
                "PROC_STAT": str(proc_stat),
            })
            res = subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            ts = JUnitXml.fromfile(str(res_base / "results.xml"))
            by_name = {tc.name: tc for tc in ts}
            self.assertEqual(by_name["generic/005"].time, 0.0)

        # 6. Padded ./check -n output (matching real xfstests max_test_namelen=12)
        # must have trailing spaces stripped in tests-to-run so --run-once skips
        # completed and crashed short-named tests on resume instead of looping.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            self._enable_gce_run_once(sb)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("btime 1700000100\n", encoding="utf-8")
            res_base = sb["results"] / "ext4" / "results-4k"

            # First boot: generate tests-to-run from padded ./check -n, simulate
            # generic/001 passing and ext4/001 crashing before finishing.
            sb["env"].update({
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "ext4/001 ext4/002 generic/001",
                "STUB_CHECK_N_TESTS": "ext4/001 ext4/002 generic/001",
                "STUB_CHECK_N_PAD": "12",
                "STUB_CHECK_NO_XML": "1",
                "STUB_CHECK_RUN_EXIT": "1",
                "PROC_STAT": str(proc_stat),
            })
            # Pre-seed a crashed run: run ./check -n via runtests.sh once, then
            # reset completed/result.xml as if the VM rebooted mid-ext4/001.
            subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            ttr_lines = (res_base / "tests-to-run").read_text(encoding="utf-8").splitlines()
            self.assertEqual(ttr_lines, ["ext4/001", "ext4/002", "generic/001"])

            # Simulate crash right after ext4/001 started (removing fstest-completed
            # and results.xml from the aborted setup pass).
            (sb["results"] / "fstest-completed").write_text("", encoding="utf-8")
            for p in (res_base / "results.xml", res_base / "result.xml"):
                if p.exists():
                    p.unlink()
            (res_base / "completed").write_text("generic/001\next4/001\n", encoding="utf-8")
            (res_base / "last-test-start").write_text("ext4/001 1700000040\n", encoding="utf-8")
            sb["env"].pop("STUB_CHECK_NO_XML", None)
            sb["env"].pop("STUB_CHECK_RUN_EXIT", None)
            sb["env"]["STUB_CHECK_TEST_TIME"] = "3"
            res = subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            ts = JUnitXml.fromfile(str(res_base / "results.xml"))
            by_name = {tc.name: tc for tc in ts}
            # Only ext4/001 (error) and ext4/002 (remaining pass) should be present;
            # generic/001 must NOT have been re-run.
            self.assertEqual(sorted(by_name.keys()), ["ext4/001", "ext4/002"])
            self.assertEqual(len(by_name["ext4/001"].result), 1)
            self.assertEqual(by_name["ext4/001"].time, 60.0)
            self.assertEqual(by_name["ext4/002"].result, [])
            self.assertEqual(by_name["ext4/002"].time, 3.0)

        # 7. Defensive resume: pre-existing space-padded tests-to-run (e.g. from an
        # older image) and duplicate/padded entries in completed (e.g. -L fail-loop)
        # must still skip completed tests cleanly.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            sb = self._build_sandbox(t)
            self._enable_gce_run_once(sb)
            proc_stat = t / "proc_stat"
            proc_stat.write_text("btime 1700000090\n", encoding="utf-8")
            res_base = sb["results"] / "ext4" / "results-4k"
            res_base.mkdir(parents=True)
            (res_base / "tests-to-run").write_text(
                "ext4/001    \next4/002    \ngeneric/001 \n", encoding="utf-8"
            )
            (res_base / "completed").write_text(
                "generic/001 \ngeneric/001\next4/001   \n", encoding="utf-8"
            )
            (res_base / "last-test-start").write_text("ext4/001 1700000030\n", encoding="utf-8")
            sb["env"].update({
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "ext4/001 ext4/002 generic/001",
                "PROC_STAT": str(proc_stat),
                "STUB_CHECK_TEST_TIME": "2",
            })
            res = subprocess.run(["bash", str(RUNTESTS_SH), "--run-once"], env=sb["env"], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            ts = JUnitXml.fromfile(str(res_base / "results.xml"))
            by_name = {tc.name: tc for tc in ts}
            self.assertEqual(sorted(by_name.keys()), ["ext4/001", "ext4/002"])
            self.assertEqual(len(by_name["ext4/001"].result), 1)
            self.assertEqual(by_name["ext4/001"].time, 60.0)
            self.assertEqual(by_name["ext4/002"].result, [])
            self.assertEqual(by_name["ext4/002"].time, 2.0)

    def test_gce_shutdown_interrupted_test_elapsed_time(self):
        for mode in ("manual_stop", "timeout"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as tmp:
                sb = self._build_sandbox(Path(tmp))
                uploads = sb["tmp"] / "uploads.log"
                stub_gce_funcs = sb["tmp"] / "gce-funcs"
                reason_val = "manual stop" if mode == "manual_stop" else ""
                stub_gce_funcs.write_text(
                    f'GS_BUCKET=test-bucket\n'
                    f'BUCKET_SUBDIR=results\n'
                    f'TESTRUNID=ltm-test-aa\n'
                    f'ZONE=us-central1-f\n'
                    f'instance=xfstests-ltm-test-aa\n'
                    f'SEND_MAIL_INI=/nonexistent\n'
                    f'function gce_attribute() {{\n'
                    f'  if test "$1" = "shutdown_reason"; then echo "{reason_val}"; fi\n'
                    f'}}\n'
                    f'function run_hooks() {{ :; }}\n'
                    f'function gcs_cp() {{ echo "$1 -> $2" >> "{uploads}"; }}\n',
                    encoding="utf-8",
                )
                make_executable(sb["stub_bin"] / "systemctl", "#!/bin/bash\nexit 0\n")
                make_executable(sb["stub_bin"] / "gcloud", "#!/bin/bash\nexit 0\n")

                (sb["results"] / "runtests.log").write_text("BEGIN TEST 4k\n", encoding="utf-8")
                (sb["results"] / "run-stats").write_text(
                    'TESTRUNID: ltm-test-aa\nKERNEL: 6.14.0\nCMDLINE: "-c ext4/4k -g quick"\n',
                    encoding="utf-8",
                )
                (sb["results"] / "fstest-completed").write_text("", encoding="utf-8")
                res_base = sb["results"] / "ext4" / "results-4k"
                res_base.mkdir(parents=True)
                (res_base / "completed").write_text("generic/001\ngeneric/475\n", encoding="utf-8")
                start_ts = int(time.time()) - 125
                (res_base / "last-test-start").write_text(f"generic/475 {start_ts}\n", encoding="utf-8")
                (res_base / "result.xml").write_text(
                    '<?xml version="1.0" encoding="UTF-8"?>\n'
                    '<testsuite name="xfstests" hostname="xfstests-ltm-test-aa" timestamp="2026-11-27T20:00:00+0000" tests="1" failures="0" skipped="0" time="3">\n'
                    '  <properties/>\n'
                    '  <testcase classname="xfstests.global" name="generic/001" time="3"/>\n'
                    '</testsuite>\n',
                    encoding="utf-8",
                )
                (sb["run_dir"] / "result-base").write_text(str(res_base) + "\n", encoding="utf-8")
                (sb["run_dir"] / "fstest-config").write_text("ext4/4k\n", encoding="utf-8")

                if mode == "manual_stop":
                    (sb["run_dir"] / "powerbtn").write_text("", encoding="utf-8")
                else:
                    (sb["results"] / "shutdown_reason").write_text("Timeout\n", encoding="utf-8")

                env = sb["env"].copy()
                env.update({
                    "GCE_FUNCS": str(stub_gce_funcs),
                    "GET_CHECK_FAILURES_SED": str(FILES_ROOT / "usr" / "local" / "lib" / "get-check-failures.sed"),
                    "RESULTS_TAR": str(sb["tmp"] / "results.tar.xz"),
                    "GCE_SHUTDOWN_SLEEP": "0",
                    "SHUTDOWN_CMD": "true",
                })
                res = subprocess.run(["bash", str(GCE_SHUTDOWN)], env=env, capture_output=True, text=True)
                self.assertEqual(res.returncode, 0, f"{mode}: {res.stderr}")

                ts = JUnitXml.fromfile(str(res_base / "results.xml"))
                by_name = {tc.name: tc for tc in ts}
                self.assertEqual(by_name["generic/001"].time, 3.0)
                self.assertGreaterEqual(by_name["generic/475"].time, 120.0)
                self.assertLess(by_name["generic/475"].time, 200.0)
                pseudo_name = "timeout" if mode == "timeout" else "aborted"
                self.assertEqual(by_name[pseudo_name].time, 0.0)
                self.assertEqual(ts.time, 3.0 + by_name["generic/475"].time)


class TestTestDirUsageAndSummaryWarnings(unittest.TestCase):
    def _write_suite(
        self,
        res_dir: Path,
        cfg: str,
        hostname: str = "xfstests-host",
        testcases_xml: str = "",
        tests: int = 1,
        skipped: int = 0,
        failures: int = 0,
        test_dir: str = "/xt-vdb",
        test_dev: str = "/dev/mapper/xt-vdb",
        scratch_mnt: str = "/xt-vdc",
    ) -> None:
        res_dir.mkdir(parents=True, exist_ok=True)
        (res_dir / "config").write_text(
            f"FS: {cfg.split('/')[0]}\n"
            f"TEST_DEV: {test_dev}\n"
            f"TEST_DIR: {test_dir}\n"
            f"SCRATCH_MNT: {scratch_mnt}\n",
            encoding="utf-8",
        )
        (res_dir / "results.xml").write_text(
            '<?xml version="1.0" encoding="UTF-8"?>\n'
            f'<testsuite name="xfstests" hostname="{hostname}" '
            f'timestamp="2026-12-01T12:00:00+0000" tests="{tests}" '
            f'failures="{failures}" errors="0" skipped="{skipped}" time="10">\n'
            "  <properties>\n"
            f'    <property name="TESTCFG" value="{cfg}"/>\n'
            '    <property name="KERNEL" value="6.14.0"/>\n'
            "  </properties>\n"
            f"{testcases_xml}"
            "</testsuite>\n",
            encoding="utf-8",
        )

    def test_parse_growth_attribution_and_debris_cli(self):
        import test_dir_usage as tdu

        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            self.assertIsNone(tdu.parse_test_dir_usage(str(t / "missing")))
            empty = t / "empty"
            empty.write_text("bad line\n", encoding="utf-8")
            self.assertIsNone(tdu.parse_test_dir_usage(str(empty)))

            usage = t / "test-dir-usage"
            usage.write_text(
                "1000 generic/001 ok total=8192000 used=200000 avail=7580000\n"
                "1010 generic/002 ok total=8192000 used=900000 avail=6880000\n"
                "1020 generic/003 unmounted total=- used=- avail=-\n"
                "1030 generic/004 unmounted total=- used=- avail=-\n"
                "1040 generic/005 ok total=8192000 used=2100000 avail=5680000\n"
                "1050 generic/006 ok total=8192000 used=1800000 avail=5980000\n"
                "1060 generic/007 enospc total=8192000 used=8100000 avail=0\n"
                "1070 generic/008 eio total=- used=- avail=-\n",
                encoding="utf-8",
            )
            s = tdu.parse_test_dir_usage(str(usage))
            self.assertIsNotNone(s)
            self.assertEqual(s.samples, 6)
            self.assertEqual(s.unmounted, 2)
            self.assertEqual(s.total_kb, 8192000)
            self.assertEqual(s.peak_used_kb, 8100000)
            self.assertEqual(s.min_avail_kb, 0)
            self.assertEqual(s.min_avail_before, "generic/007")
            self.assertEqual(
                [(hf.state, hf.test_name) for hf in s.hard_failures],
                [("enospc", "generic/007"), ("eio", "generic/008")],
            )
            # Positive growth deltas sorted descending:
            # generic/006 (before generic/007): +6300000 KiB;
            # generic/002..generic/004 (before generic/005): +1200000 KiB;
            # generic/001 (before generic/002): +700000 KiB. Negative delta (generic/005) ignored.
            self.assertEqual(len(s.top_growth), 3)
            self.assertEqual(s.top_growth[0].first_test, "generic/006")
            self.assertEqual(s.top_growth[0].last_test, "generic/006")
            self.assertEqual(s.top_growth[0].observed_before, "generic/007")
            self.assertEqual(s.top_growth[0].delta_kb, 6300000)
            self.assertEqual(s.top_growth[1].first_test, "generic/002")
            self.assertEqual(s.top_growth[1].last_test, "generic/004")
            self.assertEqual(s.top_growth[1].observed_before, "generic/005")
            self.assertEqual(s.top_growth[1].delta_kb, 1200000)
            self.assertEqual(
                s.top_growth[1].format_short(),
                "generic/002..generic/004 (+1171 MiB)",
            )
            self.assertEqual(s.top_growth[2].first_test, "generic/001")
            self.assertEqual(s.top_growth[2].last_test, "generic/001")
            self.assertEqual(s.top_growth[2].observed_before, "generic/002")
            self.assertEqual(s.top_growth[2].delta_kb, 700000)

            debris_bin = BIN_DIR / "test-dir-debris"
            env = py_env()
            res = subprocess.run(
                [sys.executable, str(debris_bin), str(usage)],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("Mounted samples: 6 (unmounted: 2)", res.stdout)
            self.assertIn("Peak used:       7910 MiB (8100000 KiB) (after generic/006, before generic/007)", res.stdout)
            self.assertIn("Probe failures:  2 (enospc/eio; first before generic/007)", res.stdout)
            self.assertIn("during generic/002..generic/004 (observed before generic/005)", res.stdout)
            self.assertIn("during generic/001 (observed before generic/002)", res.stdout)

            res_bad = subprocess.run(
                [sys.executable, str(debris_bin), str(t / "missing")],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res_bad.returncode, 0)

    def test_space_skip_matching_dax_suppression_and_overlay_prefix(self):
        import test_dir_usage as tdu

        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            # Overlay config: config has TEST_DIR=/xt-vdd, skip message cites /xt-vdd/ovl-mnt.
            ovl_dir = t / "ovl"
            self._write_suite(
                ovl_dir,
                "xfs:overlay/small",
                test_dir="/xt-vdd",
                test_dev="/dev/mapper/xt-vdd",
                tests=5,
                skipped=5,
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                    '<skipped message="This test requires at least 5GB free on /xt-vdd/ovl-mnt to run"/></testcase>\n'
                    '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                    '<skipped message="This test requires at least 5GB free on /xt-vdd/ovl-mnt to run"/></testcase>\n'
                    '  <testcase classname="xfstests.global" name="generic/038" time="0">'
                    '<skipped message="This test requires at least 10GB free on /xt-vdc/ovl-mnt to run"/></testcase>\n'
                    '  <testcase classname="xfstests.global" name="generic/694" time="0">'
                    '<skipped message="This test requires at least 4GB free on /xt-vdd2 to run"/></testcase>\n'
                    '  <testcase classname="xfstests.global" name="xfs/144" time="0">'
                    '<skipped message="This test requires at least 3GB free on /xt-vdd to run"/></testcase>\n'
                ),
            )
            ts = JUnitXml.fromfile(str(ovl_dir / "results.xml"))
            # With 8 GiB total_kb, 5GB and 3GB skips on /xt-vdd* are reported (deduped),
            # /xt-vdc and /xt-vdd2 are ignored.
            self.assertEqual(
                tdu.find_test_dir_space_skips(ts, str(ovl_dir), total_kb=8192000),
                [("generic/701", 5), ("xfs/144", 3)],
            )
            # With 4 GiB total_kb, 5GB is suppressed (>= total_kb) while 3GB stays.
            self.assertEqual(
                tdu.find_test_dir_space_skips(ts, str(ovl_dir), total_kb=4062912),
                [("xfs/144", 3)],
            )

            # DAX config (/dev/pmem0 is now 11 GiB): without test-dir-usage,
            # skips are reported just like /dev/vdb; suppression is driven by
            # measured total_kb (legacy 4 GiB suppressed, 11 GiB reported).
            dax_dir = t / "dax"
            self._write_suite(
                dax_dir,
                "ext4/dax",
                test_dir="/xt-vdd",
                test_dev="/dev/pmem0",
                tests=2,
                skipped=2,
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="generic/694" time="0">'
                    '<skipped message="This test requires at least 4GB free on /xt-vdd to run"/></testcase>\n'
                    '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                    '<skipped message="This test requires at least 5GB free on /xt-vdd to run"/></testcase>\n'
                ),
            )
            dax_ts = JUnitXml.fromfile(str(dax_dir / "results.xml"))
            self.assertEqual(
                tdu.find_test_dir_space_skips(dax_ts, str(dax_dir), total_kb=None),
                [("generic/694", 4), ("generic/701", 5)],
            )
            self.assertEqual(
                tdu.find_test_dir_space_skips(dax_ts, str(dax_dir), total_kb=4062912),
                [],
            )
            self.assertEqual(
                tdu.find_test_dir_space_skips(dax_ts, str(dax_dir), total_kb=11200000),
                [("generic/694", 4), ("generic/701", 5)],
            )

            # KVM 5 GiB config without test-dir-usage: /dev/vdb skips ARE reported.
            kvm_dir = t / "kvm"
            self._write_suite(
                kvm_dir,
                "ext4/4k",
                test_dir="/vdb",
                test_dev="/dev/vdb",
                tests=1,
                skipped=1,
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                    '<skipped message="This test requires at least 5GB free on /vdb to run"/></testcase>\n'
                ),
            )
            kvm_ts = JUnitXml.fromfile(str(kvm_dir / "results.xml"))
            self.assertEqual(
                tdu.find_test_dir_space_skips(kvm_ts, str(kvm_dir), total_kb=None),
                [("generic/701", 5)],
            )

    def test_gen_results_summary_direct_and_ltm_banners_and_no_false_fail(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)

            # 1) Clean direct run: no warning or alert lines.
            clean_dir = t / "clean"
            res_clean = clean_dir / "ext4" / "results-4k"
            self._write_suite(
                res_clean,
                "ext4/4k",
                tests=1,
                testcases_xml='  <testcase classname="xfstests.global" name="generic/001" time="5"/>\n',
            )
            (res_clean / "test-dir-usage").write_text(
                "1000 generic/001 ok total=8192000 used=228000 avail=7553000\n",
                encoding="utf-8",
            )
            clean_rep = clean_dir / "report"
            clean_xml = clean_dir / "merged.xml"
            clean_fail = clean_dir / "report.failed"
            grs.gen_results_summary(
                str(clean_dir), str(clean_rep), str(clean_xml), fail_fn=str(clean_fail)
            )
            clean_text = clean_rep.read_text(encoding="utf-8")
            self.assertNotIn("WARNING:", clean_text)
            self.assertNotIn("TEST_DIR alerts:", clean_text)
            self.assertFalse(clean_fail.exists())
            self.assertNotIn("TEST_DIR_", clean_xml.read_text(encoding="utf-8"))

            # 2) Direct run with hard probe failure but passing tests: banner printed,
            #    report.failed NOT created (D8), no extra XML properties (P2).
            direct_dir = t / "direct"
            res_dir = direct_dir / "xfs" / "results-v4"
            self._write_suite(
                res_dir,
                "xfs/v4",
                tests=2,
                test_dir="/xt-vdd",
                test_dev="/dev/mapper/xt-vdd",
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="generic/476" time="5"/>\n'
                    '  <testcase classname="xfstests.global" name="xfs/525" time="5"/>\n'
                ),
            )
            (res_dir / "test-dir-usage").write_text(
                "1000 generic/476 ok total=8192000 used=200000 avail=7992000\n"
                "1010 xfs/525 enospc total=8192000 used=8192000 avail=0\n",
                encoding="utf-8",
            )
            direct_rep = direct_dir / "report"
            direct_xml = direct_dir / "merged.xml"
            direct_fail = direct_dir / "report.failed"
            grs.gen_results_summary(
                str(direct_dir), str(direct_rep), str(direct_xml), fail_fn=str(direct_fail)
            )
            direct_text = direct_rep.read_text(encoding="utf-8")
            self.assertIn(
                "** WARNING: TEST_DIR health probe failed: enospc (1 test, first before xfs/525; min avail 0 MiB, peak used 8000/8000 MiB) **",
                direct_text,
            )
            self.assertIn(
                "**   Top TEST_DIR growth: generic/476 (+7804 MiB) **",
                direct_text,
            )
            self.assertIn(
                "** TEST_DIR alerts: 1 config (xfs/v4: enospc before xfs/525) **",
                direct_text,
            )
            self.assertFalse(direct_fail.exists(), "probe warning alone must not touch report.failed")
            self.assertNotIn("TEST_DIR_", direct_xml.read_text(encoding="utf-8"))

            # 3) LTM multi-shard run: space skip + hard failure + suppressed DAX + ignored scratch skip.
            ltm_dir = t / "ltm"
            ltm_dir.mkdir()
            (ltm_dir / "ltm-run-stats").write_text(
                'TESTRUNID: ltm-20261201\nCMDLINE: "-c ext4/all -g auto"\n',
                encoding="utf-8",
            )
            # Shard aa: ext4/64k skipped generic/701 (5GB) with debris growth
            s_aa = ltm_dir / "aa" / "ext4" / "results-64k"
            self._write_suite(
                s_aa,
                "ext4/64k",
                hostname="xfstests-ltm-aa",
                tests=2,
                skipped=1,
                test_dir="/xt-vdd",
                test_dev="/dev/mapper/xt-vdd",
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="ext4/045" time="5"/>\n'
                    '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                    '<skipped message="This test requires at least 5GB free on /xt-vdd to run"/></testcase>\n'
                ),
            )
            (s_aa / "test-dir-usage").write_text(
                "1000 ext4/043 ok total=8192000 used=300000 avail=7480000\n"
                "1010 ext4/045 unmounted total=- used=- avail=-\n"
                "1020 generic/701 ok total=8192000 used=3100000 avail=4680000\n",
                encoding="utf-8",
            )
            # Shard ab: xfs/v4 enospc
            s_ab = ltm_dir / "ab" / "xfs" / "results-v4"
            self._write_suite(
                s_ab,
                "xfs/v4",
                hostname="xfstests-ltm-ab",
                tests=1,
                failures=1,
                test_dir="/xt-vdd",
                test_dev="/dev/mapper/xt-vdd",
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="xfs/525" time="2">'
                    '<failure message="output mismatch"/></testcase>\n'
                ),
            )
            (s_ab / "test-dir-usage").write_text(
                "1000 xfs/525 enospc total=8192000 used=8192000 avail=0\n",
                encoding="utf-8",
            )
            # Shard ac: legacy 4 GiB ext4/dax /dev/pmem0 skips (suppressed via total_kb)
            s_ac = ltm_dir / "ac" / "ext4" / "results-dax"
            self._write_suite(
                s_ac,
                "ext4/dax",
                hostname="xfstests-ltm-ac",
                tests=2,
                skipped=2,
                test_dir="/xt-vdd",
                test_dev="/dev/pmem0",
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="generic/694" time="0">'
                    '<skipped message="This test requires at least 4GB free on /xt-vdd to run"/></testcase>\n'
                    '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                    '<skipped message="This test requires at least 5GB free on /xt-vdd to run"/></testcase>\n'
                ),
            )
            (s_ac / "test-dir-usage").write_text(
                "1000 generic/694 ok total=4062912 used=200000 avail=3660000\n",
                encoding="utf-8",
            )
            # Shard ad: ext4/4k scratch skip on /xt-vdc (must be ignored)
            s_ad = ltm_dir / "ad" / "ext4" / "results-4k"
            self._write_suite(
                s_ad,
                "ext4/4k",
                hostname="xfstests-ltm-ad",
                tests=1,
                skipped=1,
                test_dir="/xt-vdb",
                test_dev="/dev/mapper/xt-vdb",
                scratch_mnt="/xt-vdc",
                testcases_xml=(
                    '  <testcase classname="xfstests.global" name="generic/038" time="0">'
                    '<skipped message="This test requires at least 10GB free on /xt-vdc to run"/></testcase>\n'
                ),
            )

            ltm_rep = ltm_dir / "report"
            ltm_fail = ltm_dir / "report.failed"
            grs.gen_results_summary(str(ltm_dir), str(ltm_rep), fail_fn=str(ltm_fail))
            ltm_text = ltm_rep.read_text(encoding="utf-8")
            self.assertIn(
                "** WARNING: skipped for lack of space on TEST_DIR: generic/701 (needs 5GB) **",
                ltm_text,
            )
            self.assertIn(
                "**   Top TEST_DIR growth: ext4/043..ext4/045 (+2734 MiB) **",
                ltm_text,
            )
            self.assertIn(
                "** WARNING: TEST_DIR health probe failed: enospc (1 test, first before xfs/525;",
                ltm_text,
            )
            self.assertIn(
                "** TEST_DIR alerts: 2 configs (ext4/64k: skipped generic/701 [5GB]; xfs/v4: enospc before xfs/525) **",
                ltm_text,
            )
            self.assertNotIn("ext4/dax:", ltm_text.split("TEST_DIR alerts:")[1])
            self.assertNotIn("ext4/4k:", ltm_text.split("TEST_DIR alerts:")[1])
            self.assertTrue(ltm_fail.exists(), "xfs/525 failure must still create report.failed")

    def test_runtests_writes_test_dir_usage_summary_when_present(self):
        with tempfile.TemporaryDirectory() as tmp:
            sb = TestApplianceScriptsOffline()._build_sandbox(Path(tmp))
            # Make stub ./check emit a test-dir-usage log alongside result.xml.
            check_sh = Path(sb["env"]["XFSTESTS_DIR"]) / "check"
            check_src = check_sh.read_text(encoding="utf-8")
            inject = (
                'cat > "$RESULT_BASE/test-dir-usage" <<\'TDUEOF\'\n'
                '1000 generic/001 ok total=8192000 used=200000 avail=7580000\n'
                '1010 generic/002 ok total=8192000 used=400000 avail=7380000\n'
                'TDUEOF\n'
            )
            check_sh.write_text(
                check_src.replace('cat > "$RESULT_BASE/result.xml"', inject + 'cat > "$RESULT_BASE/result.xml"', 1),
                encoding="utf-8",
            )
            env = sb["env"].copy()
            env.update({"FSTESTCFG": "ext4/4k", "FSTESTSET": "generic/001"})
            res = subprocess.run(
                ["bash", str(RUNTESTS_SH)], env=env, capture_output=True, text=True
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            summary_file = sb["results"] / "ext4" / "results-4k" / "test-dir-usage.summary"
            self.assertTrue(summary_file.is_file(), "runtests.sh did not generate test-dir-usage.summary")
            summary_txt = summary_file.read_text(encoding="utf-8")
            self.assertIn("Mounted samples: 2 (unmounted: 0)", summary_txt)
            self.assertIn("generic/001", summary_txt)

    def test_gce_record_setup_error_produces_xunit_report_and_clean_shutdown(self):
        with tempfile.TemporaryDirectory() as tmp:
            sb = TestApplianceScriptsOffline()._build_sandbox(Path(tmp))
            uploads = sb["tmp"] / "uploads.log"
            stub_gce_funcs = sb["tmp"] / "gce-funcs"
            stub_gce_funcs.write_text(
                f'GS_BUCKET=test-bucket\n'
                f'BUCKET_SUBDIR=results\n'
                f'TESTRUNID=ltm-test-ab\n'
                f'GCE_ID=12345\n'
                f'ZONE=us-west8-c\n'
                f'instance=xfstests-ltm-test-ab\n'
                f'SEND_MAIL_INI=/nonexistent\n'
                f'function gce_attribute() {{ :; }}\n'
                f'function get_metadata_value_with_retries() {{\n'
                f'  case "$1" in\n'
                f'    project-id) echo "gce-xfstests" ;;\n'
                f'    machine-type) echo "zones/us-west8-c/machineTypes/e2-standard-2" ;;\n'
                f'  esac\n'
                f'}}\n'
                f'function run_hooks() {{ :; }}\n'
                f'function gcs_cp() {{ echo "$1 -> $2" >> "{uploads}"; }}\n',
                encoding="utf-8",
            )
            make_executable(sb["stub_bin"] / "systemctl", "#!/bin/bash\nexit 0\n")
            make_executable(
                sb["stub_bin"] / "gcloud",
                "#!/bin/bash\n"
                'if test "$1" = "compute" -a "$2" = "disks" -a "$3" = "describe"; then\n'
                '  echo "https://www.googleapis.com/compute/v1/projects/gce-xfstests/global/images/xfstests-amd64-test"\n'
                'fi\n'
                "exit 0\n",
            )
            make_executable(sb["stub_bin"] / "sudo", "#!/bin/bash\nexit 1\n")
            results_tar = sb["tmp"] / "results.tar.xz"
            env = sb["env"].copy()
            env.update(
                {
                    "GCE_FUNCS": str(stub_gce_funcs),
                    "GCE_LOCAL_CONFIG": str(sb["tmp"] / "no-local-config"),
                    "RESULTS_TAR": str(results_tar),
                    "FSTESTCFG": "ext4/4k ext4/1k",
                    "FSTESTSET": "selftest/005",
                    "RUN_ON_GCE": "yes",
                }
            )
            setup_err = (
                "Failed to create scratch disk xfstests-ltm-ab-scratch (pd-ssd, 100): "
                "Quota 'SSD_TOTAL_GB' exceeded. Limit: 500.0 in region us-west8."
            )
            runtests_log = sb["results"] / "runtests.log"
            res = subprocess.run(
                ["bash", str(GCE_RECORD_SETUP_ERROR), setup_err],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            runtests_log.write_text(res.stdout + res.stderr, encoding="utf-8")

            # Both configs get ConfigError setup XML and fstest-completed entries.
            for cfg_name, tc_name in (("ext4/4k", "4k"), ("ext4/1k", "1k")):
                xml_path = sb["results"] / "ext4" / f"results-{tc_name}" / "results.xml"
                self.assertTrue(xml_path.is_file(), f"missing {xml_path}\nstdout:\n{res.stdout}\nstderr:\n{res.stderr}")
                root = ET.parse(xml_path).getroot()
                tcs = root.findall("testcase")
                self.assertEqual([tc.attrib["name"] for tc in tcs], ["setup"])
                err_el = tcs[0].find("error")
                self.assertIsNotNone(err_el)
                self.assertEqual(err_el.attrib.get("type"), "ConfigError")
                self.assertIn("Quota 'SSD_TOTAL_GB' exceeded", err_el.attrib.get("message", ""))

            completed = (sb["results"] / "fstest-completed").read_text(encoding="utf-8").splitlines()
            self.assertEqual(completed, ["ext4/4k", "ext4/1k"])

            report = (sb["results"] / "report").read_text(encoding="utf-8")
            self.assertIn("ext4/4k: config did not run: Failed to create scratch disk", report)
            self.assertIn("ext4/1k: config did not run: Failed to create scratch disk", report)
            self.assertTrue((sb["results"] / "report.failed").exists())
            self.assertTrue(Path(env["MERGED_XML"]).is_file())

            # check_results.py must report the exact setup error cleanly instead of KeyError.
            chk = subprocess.run(
                [sys.executable, str(CHECK_RESULTS), "--fail", "0", str(sb["results"]), "ext4/4k", "selftest/005"],
                env=py_env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(chk.returncode, 1)
            self.assertNotIn("Traceback", chk.stderr)
            self.assertIn("Quota 'SSD_TOTAL_GB' exceeded", chk.stdout)

            # gce-shutdown must upload results tarball + XML without injecting a bogus 'aborted' testcase.
            env["GCE_SHUTDOWN_SLEEP"] = "0"
            sh_res = subprocess.run(
                ["bash", str(GCE_SHUTDOWN)],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(sh_res.returncode, 0, sh_res.stderr)
            self.assertTrue(results_tar.is_file())
            upload_txt = uploads.read_text(encoding="utf-8")
            self.assertIn(".tar.xz", upload_txt)
            self.assertIn(".xml", upload_txt)
            for tc_name in ("4k", "1k"):
                root = ET.parse(sb["results"] / "ext4" / f"results-{tc_name}" / "results.xml").getroot()
                self.assertEqual([tc.attrib["name"] for tc in root.findall("testcase")], ["setup"])


if __name__ == "__main__":
    unittest.main()
