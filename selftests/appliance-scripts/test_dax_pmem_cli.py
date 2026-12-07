#!/usr/bin/env python3
"""Offline CLI tests for DAX persistent memory (memmap=) and RAM/CPU sizing."""

import os
from pathlib import Path
import subprocess
import tempfile
import unittest


REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
KVM_XFSTESTS = RUN_FSTESTS / "kvm-xfstests"
GCE_XFSTESTS = RUN_FSTESTS / "gce-xfstests"


class TestDaxPmemCli(unittest.TestCase):
    def _run_kvm(self, extra_args: list[str]) -> subprocess.CompletedProcess:
        with tempfile.TemporaryDirectory(prefix="kvm-dax-cli-") as td:
            t = Path(td)
            home = t / "home"
            home.mkdir()
            dummy_kernel = t / "bzImage"
            dummy_kernel.write_bytes(b"kernel")
            dummy_rootfs = t / "root_fs.img"
            dummy_rootfs.write_bytes(b"rootfs")
            cfg = t / "kvm.conf"
            cfg.write_text(
                f"KERNEL={dummy_kernel}\n"
                f"ROOT_FS={dummy_rootfs}\n"
                f"VDB={t / 'vdb'}\n"
                f"VDD={t / 'vdd'}\n",
                encoding="utf-8",
            )
            env = os.environ.copy()
            env["HOME"] = str(home)
            env["XFSTESTS_CONFIG"] = str(cfg)
            env["KVM_XFSTESTS_DIR"] = str(RUN_FSTESTS)
            cmd = [
                str(KVM_XFSTESTS),
                "--no-action",
                "--kernel",
                str(dummy_kernel),
                "--skip-kernel-arch-probe",
                "-I",
                str(dummy_rootfs),
                *extra_args,
            ]
            return subprocess.run(cmd, env=env, capture_output=True, text=True)

    def _run_gce(self, extra_args: list[str]) -> subprocess.CompletedProcess:
        with tempfile.TemporaryDirectory(prefix="gce-dax-cli-") as td:
            t = Path(td)
            home = t / "home"
            cfg_dir = home / ".config"
            cache_dir = home / ".cache" / "gce-xfstests"
            cfg_dir.mkdir(parents=True)
            cache_dir.mkdir(parents=True)
            (cfg_dir / "gce-xfstests").write_text(
                "GS_BUCKET=test-bucket\n"
                "GCE_PROJECT=test-proj\n"
                "GCE_ZONE=us-east1-b\n"
                "GCE_MIN_SCR_SIZE=100\n"
                "SKIP_GS_CONFIG_UPDATE=yes\n",
                encoding="utf-8",
            )
            (cache_dir / "machtype_file").write_text(
                "e2-standard-2 us-east1-b 2 8192\n"
                "e2-highmem-4 us-east1-b 4 32768\n"
                "n1-highmem-4 us-east1-b 4 26624\n"
                "n1-standard-8 us-east1-b 8 30720\n"
                "t2a-standard-8 us-central1-a 8 32768\n",
                encoding="utf-8",
            )
            env = os.environ.copy()
            env["HOME"] = str(home)
            env["GCE_XFSTESTS_DIR"] = str(RUN_FSTESTS)
            env.pop("XFSTESTS_CONFIG", None)
            cmd = [
                str(GCE_XFSTESTS),
                "--no-action",
                "--kernel",
                "gs://test-bucket/bzImage",
                "--skip-kernel-arch-probe",
                *extra_args,
            ]
            return subprocess.run(cmd, env=env, capture_output=True, text=True)

    def test_kvm_dax_defaults_and_config_variants(self):
        for cfg in ("ext4/dax", "xfs/dax", "ext4/4k,ext4/dax"):
            with self.subTest(cfg=cfg):
                res = self._run_kvm(["-c", cfg, "generic/001"])
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertIn("memmap=11G!4G memmap=11G!16G", res.stdout)
                self.assertIn("-m 30720", res.stdout)
                self.assertIn("-smp 4", res.stdout)

    def test_kvm_dax_ram_floor_and_explicit_cpu_preserved(self):
        res_low = self._run_kvm(["-r", "16g", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_low.returncode, 0, res_low.stderr)
        self.assertIn("-m 28672", res_low.stdout)
        self.assertIn("memmap=11G!4G memmap=11G!16G", res_low.stdout)

        res_28g = self._run_kvm(["-r", "28g", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_28g.returncode, 0, res_28g.stderr)
        self.assertIn("-m 28672", res_28g.stdout)

        res_32g = self._run_kvm(["-r", "32g", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_32g.returncode, 0, res_32g.stderr)
        self.assertIn("-m 32768", res_32g.stdout)

        res_cpu = self._run_kvm(["-n", "2", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_cpu.returncode, 0, res_cpu.stderr)
        self.assertIn("-smp 2", res_cpu.stdout)
        self.assertIn("-m 30720", res_cpu.stdout)

    def test_kvm_dax_appends_to_extra_kernel_options(self):
        res = self._run_kvm(["-o", "foo=bar", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("foo=bar memmap=11G!4G memmap=11G!16G", res.stdout)

    def test_gce_dax_kopt_machine_type_and_floor(self):
        res = self._run_gce(["-c", "ext4/dax", "generic/001"])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("--machine-type e2-highmem-4", res.stdout)
        self.assertIn("kopt=memmap=11G!4G:memmap=11G!16G", res.stdout)
        self.assertIn("mem=30720", res.stdout)

        res_lssd = self._run_gce(["--local-ssd", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_lssd.returncode, 0, res_lssd.stderr)
        self.assertIn("--machine-type n1-standard-8", res_lssd.stdout)
        self.assertIn("kopt=memmap=11G!4G:memmap=11G!16G", res_lssd.stdout)
        self.assertNotIn("mem=", res_lssd.stdout)

        res_pmem = self._run_gce(["--pmem-device", "-c", "ext4/4k", "generic/001"])
        self.assertEqual(res_pmem.returncode, 0, res_pmem.stderr)
        self.assertIn("--machine-type e2-highmem-4", res_pmem.stdout)
        self.assertIn("kopt=memmap=11G!4G:memmap=11G!16G", res_pmem.stdout)

        res_extra = self._run_gce(["-o", "foo=bar", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_extra.returncode, 0, res_extra.stderr)
        self.assertIn("kopt=foo=bar:memmap=11G!4G:memmap=11G!16G", res_extra.stdout)

        res_low = self._run_gce(["-r", "16g", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_low.returncode, 0, res_low.stderr)
        self.assertIn("--machine-type e2-highmem-4", res_low.stdout)
        self.assertIn("mem=28672", res_low.stdout)

        res_mt = self._run_gce(["--machtype", "e2-highmem-4", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_mt.returncode, 0, res_mt.stderr)
        self.assertIn("--machine-type e2-highmem-4", res_mt.stdout)
        self.assertNotIn("mem=", res_mt.stdout)

        res_cpu = self._run_gce(["-n", "2", "-c", "ext4/dax", "generic/001"])
        self.assertEqual(res_cpu.returncode, 0, res_cpu.stderr)
        self.assertIn("--machine-type e2-highmem-4", res_cpu.stdout)
        self.assertIn("nr_cpus=2", res_cpu.stdout)


if __name__ == "__main__":
    unittest.main()
