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
        for tool in ("add_error_xunit", "update_properties_xunit", "merge_xunit", "gen_results_summary", "get_error_count", "results_no_reboots"):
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
            '    for t in ${STUB_CHECK_N_TESTS:-generic/001}; do\n'
            '        echo "$t"\n'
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


if __name__ == "__main__":
    unittest.main()
