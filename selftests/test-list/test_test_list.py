#!/usr/bin/env python3
"""Offline self-test suite for custom test sets, continuation files, and FSTESTEXC."""

import base64
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
APPLIANCE_ROOT = REPO_ROOT / "test-appliance" / "files" / "root"
RUNTESTS_SH = APPLIANCE_ROOT / "runtests.sh"
RUNTESTS_UTILS = APPLIANCE_ROOT / "runtests_utils"
DIST_PACKAGES = REPO_ROOT / "test-appliance" / "files" / "usr" / "lib" / "python3" / "dist-packages"
BIN_DIR = REPO_ROOT / "test-appliance" / "files" / "usr" / "local" / "bin"


def make_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def py_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    env = os.environ.copy()
    existing = env.get("PYTHONPATH", "")
    env["PYTHONPATH"] = f"{DIST_PACKAGES}:{existing}" if existing else str(DIST_PACKAGES)
    if extra:
        env.update(extra)
    return env


class FstestExcSplittingTests(unittest.TestCase):
    """Verify runtests.sh splits FSTESTEXC on both commas and whitespace."""

    def _run_with_fstestexc(self, fstestexc: str) -> tuple[subprocess.CompletedProcess, str]:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            stub_bin = t / "bin"
            stub_bin.mkdir()
            results_dir = t / "results"
            results_dir.mkdir()
            run_dir = t / "run"
            run_dir.mkdir()
            ret_dir = t / "retdir"
            ret_dir.mkdir()
            fs_dir = t / "fs"
            (fs_dir / "ext4" / "cfg").mkdir(parents=True)
            (fs_dir / "ext4" / "config").write_text(
                "DEFAULT_MKFS_OPTIONS=\"\"\n"
                "function test_name_alias() { echo \"$1\"; }\n"
                "function format_filesystem() { return 0; }\n"
                "function check_filesystem() { return 0; }\n"
                "function setup_mount_opts() { :; }\n"
                "function get_mkfs_opts() { echo \"\"; }\n"
                "function show_mkfs_opts() { :; }\n"
                "function show_mount_opts() { :; }\n",
                encoding="utf-8",
            )
            (fs_dir / "ext4" / "cfg" / "4k").write_text(
                "SIZE=small\nTESTNAME=\"Ext4 4k block\"\n",
                encoding="utf-8",
            )

            captured_exclude = t / "captured-exclude"
            xfstests_dir = t / "xfstests"
            xfstests_dir.mkdir()
            make_executable(
                xfstests_dir / "check",
                '#!/bin/bash\n'
                'if test "$1" = "--help"; then\n'
                '    echo "xunit-quiet"\n'
                '    echo "-L <n>"\n'
                '    exit 0\n'
                'fi\n'
                'if test "$1" = "-n"; then\n'
                '    echo "SECTION       -- default"\n'
                '    echo ""\n'
                '    echo "generic/001"\n'
                '    exit 0\n'
                'fi\n'
                'while test $# -gt 0; do\n'
                '    if test "$1" = "-E" && test -f "$2"; then\n'
                f'        cp "$2" "{captured_exclude}"\n'
                '        shift\n'
                '    fi\n'
                '    shift\n'
                'done\n'
                'cat > "$RESULT_BASE/result.xml" <<EOF\n'
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" hostname="test-vm" timestamp="2026-12-07T00:00:00+0000" tests="1" failures="0" skipped="0" time="1">\n'
                '  <properties/>\n'
                '  <testcase classname="xfstests.global" name="generic/001" time="1"/>\n'
                '</testsuite>\n'
                'EOF\n'
                'exit 0\n',
            )

            for name in ("blkid", "dmesg", "logger", "umount", "gce-logger"):
                make_executable(stub_bin / name, "#!/bin/bash\nexit 0\n")
            for helper in ("add_error_xunit", "gen_results_summary", "get_results", "merge_xunit"):
                src = BIN_DIR / helper
                if src.exists():
                    os.symlink(src, stub_bin / helper)

            test_config = t / "test-config"
            test_config.write_text(
                "export PRI_TST_DEV=/dev/zero\n"
                "export SM_SCR_DEV=/dev/null\n"
                "export SM_TST_DEV=/dev/null\n"
                "export LG_TST_DEV=/dev/null\n"
                "export LG_SCR_DEV=/dev/null\n"
                "export TINY_TST_DEV=/dev/null\n"
                "export TINY_SCR_DEV=/dev/null\n"
                "export PRI_TST_MNT=/vdb\n"
                "export SM_SCR_MNT=/vdc\n"
                "export SM_TST_MNT=/vdd\n"
                "export LG_TST_MNT=/vde\n"
                "export LG_SCR_MNT=/vdf\n"
                "export TINY_TST_MNT=/vdi\n"
                "export TINY_SCR_MNT=/vdj\n"
                "export XFSTESTS_FLAVOR=kvm\n",
                encoding="utf-8",
            )

            env = py_env({
                "PATH": f"{stub_bin}:{os.environ['PATH']}",
                "RESULTS": str(results_dir),
                "RUN_DIR": str(run_dir),
                "RETDIR": str(ret_dir),
                "MERGED_XML": str(t / "merged.xml"),
                "FS_CFG_ROOT": str(fs_dir),
                "XFSTESTS_DIR": str(xfstests_dir),
                "SYSFS_ROOT": str(t / "sysfs"),
                "BIN_DIR": str(stub_bin),
                "GCE_FUNCS": str(t / "no-gce-funcs"),
                "TEST_CONFIG": str(test_config),
                "RUNTESTS_UTILS": str(RUNTESTS_UTILS),
                "GCE_LOGGER": str(stub_bin / "gce-logger"),
                "FSTESTAPI": "1 5",
                "FSTESTTYP": "ext4",
                "FSTESTCFG": "ext4/4k",
                "FSTESTSET": "generic/001",
                "FSTESTEXC": fstestexc,
                "FSTESTOPT": "",
                "ORIG_CMDLINE": base64.b64encode(b"kvm-xfstests -c ext4/4k generic/001").decode(),
            })
            res = subprocess.run(
                ["bash", str(RUNTESTS_SH)],
                env=env,
                capture_output=True,
                text=True,
            )
            content = captured_exclude.read_text(encoding="utf-8") if captured_exclude.exists() else ""
            return res, content

    def test_space_separated_fstestexc(self):
        res, exc = self._run_with_fstestexc("generic/001 generic/002")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertEqual(exc.splitlines(), ["generic/001", "generic/002"])

    def test_comma_and_mixed_fstestexc(self):
        res, exc = self._run_with_fstestexc("generic/001,generic/002  ext4/003,")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertEqual(exc.splitlines(), ["generic/001", "generic/002", "ext4/003"])


if __name__ == "__main__":
    unittest.main()
