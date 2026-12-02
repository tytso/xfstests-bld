#!/usr/bin/env python3
"""Offline tests for gce-setup-scratch disk sizing and LV minimum enforcement."""

import os
from pathlib import Path
import re
import stat
import subprocess
import tempfile
import unittest


REPO_ROOT = Path(__file__).resolve().parents[2]
FILES_ROOT = REPO_ROOT / "test-appliance" / "files"
GCE_SETUP = FILES_ROOT / "usr" / "local" / "lib" / "gce-setup"
GCE_SETUP_SCRATCH = FILES_ROOT / "usr" / "local" / "lib" / "gce-setup-scratch"
RUNTESTS_UTILS = FILES_ROOT / "root" / "runtests_utils"
FS_ROOT = FILES_ROOT / "root" / "fs"


def make_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def compute_lv_min_from_gce_setup() -> int:
    """Derive LV_MIN_SCRATCH_SIZE from the compute_partition_sizes call in gce-setup."""
    src = GCE_SETUP.read_text(encoding="utf-8")
    m = re.search(r'compute_partition_sizes\s+"[^"]+"\s+([0-9 ]+)', src)
    if not m:
        raise AssertionError("could not find compute_partition_sizes call in gce-setup")
    args = m.group(1).strip()
    res = subprocess.run(
        [
            "bash",
            "-c",
            f'. "{RUNTESTS_UTILS}" && '
            f'compute_partition_sizes "{FS_ROOT}" {args} && '
            'echo $(( REQUIRED_PARTITION_SIZE["TOTAL_SIZE"] + 1 ))',
        ],
        capture_output=True,
        text=True,
        check=True,
    )
    return int(res.stdout.strip())


class TestGceSetupScratch(unittest.TestCase):
    def _run_scratch_setup(
        self,
        disk_spec: str = "",
        scratch_size: str = "100",
        lv_min: int | None = None,
        skip_lv_create: set[str] | None = None,
    ):
        if lv_min is None:
            lv_min = compute_lv_min_from_gce_setup()
        skip_set = skip_lv_create or set()

        with tempfile.TemporaryDirectory(prefix="gce-scr-") as td:
            t = Path(td)
            stub_bin = t / "bin"
            disk_by_id = t / "by-id"
            dev_mapper = t / "mapper"
            run_dir = t / "run"
            for d in (stub_bin, disk_by_id, dev_mapper, run_dir):
                d.mkdir(parents=True, exist_ok=True)

            gcloud_log = t / "gcloud.log"
            logger_log = t / "logger.log"
            lv_log = t / "lv.log"

            make_executable(
                stub_bin / "gcloud",
                "#!/bin/bash\n"
                f'printf "%s\\n" "$*" >> "{gcloud_log}"\n'
                'case "$*" in\n'
                '  *"instances attach-disk"*)\n'
                f'    : > "{disk_by_id}/google-scratch"\n'
                '    ;;\n'
                'esac\n'
                "exit 0\n",
            )
            make_executable(
                stub_bin / "logger",
                "#!/bin/bash\n"
                f'printf "%s\\n" "$*" >> "{logger_log}"\n',
            )
            make_executable(stub_bin / "vgs", "#!/bin/bash\nexit 1\n")
            make_executable(stub_bin / "pvcreate", "#!/bin/bash\nexit 0\n")
            make_executable(stub_bin / "vgcreate", "#!/bin/bash\nexit 0\n")
            make_executable(stub_bin / "mke2fs", "#!/bin/bash\nexit 0\n")

            skip_case = "|".join(sorted(skip_set)) if skip_set else "__never__"
            make_executable(
                stub_bin / "lvcreate",
                "#!/bin/bash\n"
                f'printf "%s\\n" "$*" >> "{lv_log}"\n'
                'name=""\n'
                'while test $# -gt 0 ; do\n'
                '  if test "$1" = "-n" ; then name="$2"; shift 2; continue; fi\n'
                '  shift\n'
                'done\n'
                f'case "$name" in {skip_case}) exit 1 ;; esac\n'
                f'test -n "$name" && : > "{dev_mapper}/xt-$name"\n'
                "exit 0\n",
            )

            gce_funcs = t / "gce-funcs"
            gce_funcs.write_text(
                "instance=xfstests-test\nZONE=us-central1-f\nREGION=us-central1\n",
                encoding="utf-8",
            )
            test_config = t / "test-config"
            test_config.write_text("", encoding="utf-8")
            test_env = t / "test-env"
            test_env.write_text(f'DISK_SPEC="{disk_spec}"\n', encoding="utf-8")

            env = os.environ.copy()
            env.update(
                {
                    "PATH": f"{stub_bin}:{os.environ['PATH']}",
                    "GCE_FUNCS": str(gce_funcs),
                    "TEST_CONFIG": str(test_config),
                    "TEST_ENV": str(test_env),
                    "RUN_DIR": str(run_dir),
                    "DISK_BY_ID_DIR": str(disk_by_id),
                    "DEV_MAPPER_DIR": str(dev_mapper),
                    "SCRATCH_SIZE": str(scratch_size),
                    "LV_MIN_SCRATCH_SIZE": str(lv_min),
                }
            )
            res = subprocess.run(
                ["bash", str(GCE_SETUP_SCRATCH)],
                env=env,
                capture_output=True,
                text=True,
            )
            gcloud_lines = (
                gcloud_log.read_text(encoding="utf-8").splitlines()
                if gcloud_log.exists()
                else []
            )
            logger_lines = (
                logger_log.read_text(encoding="utf-8").splitlines()
                if logger_log.exists()
                else []
            )
            return res, gcloud_lines, logger_lines, lv_min

    def _created_size(self, gcloud_lines: list[str]) -> str:
        for line in gcloud_lines:
            if "disks create" in line:
                m = re.search(r"--size\s+(\S+)", line)
                self.assertIsNotNone(m, f"no --size in: {line}")
                return m.group(1)
        self.fail(f"no disks create invocation in {gcloud_lines}")

    def test_default_is_100gb_and_gce_min_scr_size_above_100_is_honored(self):
        res, gcloud_lines, logger_lines, _ = self._run_scratch_setup(
            disk_spec="", scratch_size="100"
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(self._created_size(gcloud_lines), "100")
        self.assertFalse(any("too small" in l for l in logger_lines))

        res, gcloud_lines, logger_lines, _ = self._run_scratch_setup(
            disk_spec="", scratch_size="150"
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(self._created_size(gcloud_lines), "150")
        self.assertFalse(any("too small" in l for l in logger_lines))

    def test_explicit_disk_spec_above_lv_min_is_preserved(self):
        res, gcloud_lines, logger_lines, _ = self._run_scratch_setup(
            disk_spec="pd-ssd/80", scratch_size="100"
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(self._created_size(gcloud_lines), "80")
        self.assertFalse(any("too small" in l for l in logger_lines))

        res, gcloud_lines, logger_lines, _ = self._run_scratch_setup(
            disk_spec="pd-ssd/1TB", scratch_size="100"
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(self._created_size(gcloud_lines), "1TB")
        self.assertFalse(any("too small" in l for l in logger_lines))

    def test_explicit_disk_spec_below_lv_min_clamped_with_warning(self):
        for spec in ("pd-ssd/50", "pd-ssd/50GB"):
            with self.subTest(spec=spec):
                res, gcloud_lines, logger_lines, lv_min = self._run_scratch_setup(
                    disk_spec=spec, scratch_size="100"
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual(self._created_size(gcloud_lines), str(lv_min))
                self.assertTrue(
                    any("too small" in l and f"using {lv_min}GB" in l for l in logger_lines),
                    f"expected clamp warning in {logger_lines}",
                )

    def test_missing_lv_device_is_logged(self):
        res, _, logger_lines, _ = self._run_scratch_setup(
            disk_spec="", scratch_size="100", skip_lv_create={"vdd"}
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertTrue(
            any("Failed to create logical volume" in l and "xt-vdd" in l for l in logger_lines),
            f"expected missing LV log in {logger_lines}",
        )

    def test_gce_setup_validates_gce_min_scr_size_250_inclusive(self):
        src = GCE_SETUP.read_text(encoding="utf-8")
        self.assertIn("LV_MIN_SCRATCH_SIZE=$SCRATCH_SIZE", src)
        self.assertIn("[[ $GCE_MIN_SCR_SIZE =~ ^[0-9]+$ ]]", src)
        self.assertIn("(( GCE_MIN_SCR_SIZE <= 250 ))", src)


if __name__ == "__main__":
    unittest.main()
