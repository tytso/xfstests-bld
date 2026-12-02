#!/usr/bin/env python3
"""Offline tests for run-fstests/util/kvm-do-setup and kvm-xfstests 8 GiB hint."""

import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import unittest


REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
KVM_DO_SETUP = RUN_FSTESTS / "util" / "kvm-do-setup"
KVM_XFSTESTS = RUN_FSTESTS / "kvm-xfstests"

GIB = 1024 ** 3
FIVE_GIB = 5 * GIB
EIGHT_GIB = 8 * GIB


def find_sbin_prog(name: str) -> str | None:
    found = shutil.which(name)
    if found:
        return found
    for d in ("/sbin", "/usr/sbin"):
        p = Path(d) / name
        if p.is_file() and os.access(p, os.X_OK):
            return str(p)
    return None


def make_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def ext4_block_count(img: Path) -> int:
    dumpe2fs = find_sbin_prog("dumpe2fs")
    if not dumpe2fs:
        raise unittest.SkipTest("dumpe2fs not installed")
    res = subprocess.run(
        [dumpe2fs, "-h", str(img)],
        capture_output=True,
        text=True,
        check=True,
    )
    m = re.search(r"^Block count:\s+(\d+)$", res.stdout, re.MULTILINE)
    if not m:
        raise AssertionError(f"Block count not found in dumpe2fs output:\n{res.stdout}")
    return int(m.group(1))


class TestKvmDoSetup(unittest.TestCase):
    def setUp(self):
        if not shutil.which("qemu-img"):
            self.skipTest("qemu-img not installed")
        if not find_sbin_prog("mke2fs"):
            self.skipTest("mke2fs not installed")

    def _base_env(self, workdir: Path) -> dict[str, str]:
        env = os.environ.copy()
        env["KVM_XFSTESTS_DIR"] = str(workdir)
        for k in ("VDB", "VDC", "VDD", "VDE", "VDF", "VDG", "VDI", "VDJ"):
            env.pop(k, None)
        return env

    def test_fresh_setup_creates_8gib_test_disks(self):
        with tempfile.TemporaryDirectory(prefix="kvm-setup-") as td:
            t = Path(td)
            res = subprocess.run(
                ["sh", str(KVM_DO_SETUP)],
                env=self._base_env(t),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            expected = {
                "vdb": EIGHT_GIB,
                "vdc": FIVE_GIB,
                "vdd": EIGHT_GIB,
                "vde": 20 * GIB,
                "vdf": 20 * GIB,
                "vdg": FIVE_GIB,
                "vdi": 1 * GIB,
                "vdj": 1 * GIB,
            }
            for name, size in expected.items():
                p = t / "disks" / name
                self.assertTrue(p.is_file(), f"missing {p}")
                self.assertEqual(p.stat().st_size, size, f"{name} size mismatch")
            # 8 GiB with 4 KiB blocks = 2097152 blocks.
            self.assertEqual(ext4_block_count(t / "disks" / "vdb"), EIGHT_GIB // 4096)

    def test_existing_5gib_ext4_vdb_and_vdd_grow_cleanly(self):
        if not (find_sbin_prog("e2fsck") and find_sbin_prog("resize2fs") and find_sbin_prog("blkid")):
            self.skipTest("e2fsck/resize2fs/blkid required")
        with tempfile.TemporaryDirectory(prefix="kvm-grow-") as td:
            t = Path(td)
            disks = t / "disks"
            disks.mkdir()
            mke2fs = find_sbin_prog("mke2fs")
            # Seed legacy 5 GiB vdb (ext4) and vdd.
            subprocess.run(["qemu-img", "create", "-q", "-f", "raw", str(disks / "vdb"), "5g"], check=True)
            subprocess.run([mke2fs, "-q", "-t", "ext4", "-F", str(disks / "vdb")], check=True)
            subprocess.run(["qemu-img", "create", "-q", "-f", "raw", str(disks / "vdd"), "5g"], check=True)
            self.assertEqual(ext4_block_count(disks / "vdb"), FIVE_GIB // 4096)

            res = subprocess.run(
                ["sh", str(KVM_DO_SETUP)],
                env=self._base_env(t),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual((disks / "vdb").stat().st_size, EIGHT_GIB)
            self.assertEqual((disks / "vdd").stat().st_size, EIGHT_GIB)
            self.assertEqual(ext4_block_count(disks / "vdb"), EIGHT_GIB // 4096)
            e2fsck = find_sbin_prog("e2fsck")
            chk = subprocess.run([e2fsck, "-fn", str(disks / "vdb")], capture_output=True, text=True)
            self.assertEqual(chk.returncode, 0, chk.stdout + chk.stderr)

    def test_non_regular_vdb_is_never_created_formatted_or_resized(self):
        with tempfile.TemporaryDirectory(prefix="kvm-nonreg-") as td:
            t = Path(td)
            fifo = t / "vdb-blockdev-standin"
            os.mkfifo(fifo)

            stub_bin = t / "bin"
            qemu_log = t / "qemu.log"
            mke2fs_log = t / "mke2fs.log"
            real_qemu = shutil.which("qemu-img")
            real_mke2fs = find_sbin_prog("mke2fs")
            make_executable(
                stub_bin / "qemu-img",
                f'#!/bin/sh\nprintf "%s\\n" "$*" >> "{qemu_log}"\nexec "{real_qemu}" "$@"\n',
            )
            make_executable(
                stub_bin / "mke2fs",
                f'#!/bin/sh\nprintf "%s\\n" "$*" >> "{mke2fs_log}"\nexec "{real_mke2fs}" "$@"\n',
            )
            env = self._base_env(t)
            env["PATH"] = f"{stub_bin}:{env['PATH']}"
            env["VDB"] = str(fifo)

            res = subprocess.run(
                ["sh", str(KVM_DO_SETUP)],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertTrue(stat.S_ISFIFO(os.lstat(fifo).st_mode), "FIFO was clobbered")
            self.assertNotIn(str(fifo), qemu_log.read_text(encoding="utf-8"))
            self.assertNotIn(str(fifo), mke2fs_log.read_text(encoding="utf-8"))

    def test_failed_qemu_img_resize_leaves_fs_untouched(self):
        with tempfile.TemporaryDirectory(prefix="kvm-busy-") as td:
            t = Path(td)
            disks = t / "disks"
            disks.mkdir()
            mke2fs = find_sbin_prog("mke2fs")
            subprocess.run(["qemu-img", "create", "-q", "-f", "raw", str(disks / "vdb"), "5g"], check=True)
            subprocess.run([mke2fs, "-q", "-t", "ext4", "-F", str(disks / "vdb")], check=True)

            stub_bin = t / "bin"
            fsck_marker = t / "fsck-called"
            real_qemu = shutil.which("qemu-img")
            make_executable(
                stub_bin / "qemu-img",
                "#!/bin/sh\n"
                'if test "$1" = "resize" ; then\n'
                '  echo "qemu-img: Failed to get write lock" >&2\n'
                "  exit 1\n"
                "fi\n"
                f'exec "{real_qemu}" "$@"\n',
            )
            make_executable(
                stub_bin / "e2fsck",
                f'#!/bin/sh\n: > "{fsck_marker}"\nexit 0\n',
            )
            env = self._base_env(t)
            env["PATH"] = f"{stub_bin}:{env['PATH']}"

            res = subprocess.run(
                ["sh", str(KVM_DO_SETUP)],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("failed to resize", res.stderr)
            self.assertFalse(fsck_marker.exists(), "e2fsck ran after failed resize")
            self.assertEqual((disks / "vdb").stat().st_size, FIVE_GIB)
            self.assertEqual(ext4_block_count(disks / "vdb"), FIVE_GIB // 4096)

    def test_failed_e2fsck_warns_and_exits_zero(self):
        if not find_sbin_prog("blkid"):
            self.skipTest("blkid required")
        with tempfile.TemporaryDirectory(prefix="kvm-fsckfail-") as td:
            t = Path(td)
            disks = t / "disks"
            disks.mkdir()
            mke2fs = find_sbin_prog("mke2fs")
            subprocess.run(["qemu-img", "create", "-q", "-f", "raw", str(disks / "vdb"), "5g"], check=True)
            subprocess.run([mke2fs, "-q", "-t", "ext4", "-F", str(disks / "vdb")], check=True)

            stub_bin = t / "bin"
            resize_marker = t / "resize2fs-called"
            make_executable(stub_bin / "e2fsck", "#!/bin/sh\nexit 8\n")
            make_executable(
                stub_bin / "resize2fs",
                f'#!/bin/sh\n: > "{resize_marker}"\nexit 0\n',
            )
            env = self._base_env(t)
            env["PATH"] = f"{stub_bin}:{env['PATH']}"

            res = subprocess.run(
                ["sh", str(KVM_DO_SETUP)],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("e2fsck failed", res.stderr)
            self.assertFalse(resize_marker.exists(), "resize2fs ran after e2fsck failure")
            self.assertEqual((disks / "vdb").stat().st_size, EIGHT_GIB)
            self.assertEqual(ext4_block_count(disks / "vdb"), FIVE_GIB // 4096)

    def test_kvm_xfstests_hint_on_small_disks_and_quiet_at_8gib(self):
        with tempfile.TemporaryDirectory(prefix="kvm-hint-") as td:
            t = Path(td)
            disks = t / "disks"
            disks.mkdir()
            dummy_kernel = t / "bzImage"
            dummy_kernel.write_bytes(b"kernel")
            dummy_rootfs = t / "root_fs.img"
            dummy_rootfs.write_bytes(b"rootfs")
            subprocess.run(["qemu-img", "create", "-q", "-f", "raw", str(disks / "vdb"), "5g"], check=True)
            subprocess.run(["qemu-img", "create", "-q", "-f", "raw", str(disks / "vdd"), "5g"], check=True)

            cfg = t / "kvm.conf"
            cfg.write_text(
                f"KERNEL={dummy_kernel}\n"
                f"ROOT_FS={dummy_rootfs}\n"
                f"VDB={disks / 'vdb'}\n"
                f"VDD={disks / 'vdd'}\n",
                encoding="utf-8",
            )
            env = os.environ.copy()
            env["HOME"] = str(t / "home")
            (t / "home").mkdir()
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
                "-c",
                "ext4/4k",
                "generic/001",
            ]
            res_small = subprocess.run(cmd, env=env, capture_output=True, text=True)
            self.assertEqual(res_small.returncode, 0, res_small.stderr)
            self.assertEqual(res_small.stderr.count("smaller than 8 GiB"), 1, res_small.stderr)
            self.assertIn("kvm-xfstests setup", res_small.stderr)

            # Grow both to 8 GiB -> hint disappears.
            subprocess.run(["qemu-img", "resize", "-q", "-f", "raw", str(disks / "vdb"), "8g"], check=True)
            subprocess.run(["qemu-img", "resize", "-q", "-f", "raw", str(disks / "vdd"), "8g"], check=True)
            res_8g = subprocess.run(cmd, env=env, capture_output=True, text=True)
            self.assertEqual(res_8g.returncode, 0, res_8g.stderr)
            self.assertNotIn("smaller than 8 GiB", res_8g.stderr)

    def test_kvm_xfstests_hint_sleeps_and_repeats_after_run(self):
        with tempfile.TemporaryDirectory(prefix="kvm-hint-run-") as td:
            t = Path(td)
            disks = t / "disks"
            disks.mkdir()
            dummy_kernel = t / "bzImage"
            dummy_kernel.write_bytes(b"kernel")
            dummy_rootfs = t / "root_fs.img"
            dummy_rootfs.write_bytes(b"rootfs")
            for name, sz in (
                ("vdb", "5g"),
                ("vdc", "5g"),
                ("vdd", "5g"),
                ("vde", "20g"),
                ("vdf", "20g"),
                ("vdg", "5g"),
                ("vdi", "1g"),
                ("vdj", "1g"),
            ):
                subprocess.run(
                    ["qemu-img", "create", "-q", "-f", "raw", str(disks / name), sz],
                    check=True,
                )

            stub_bin = t / "bin"
            qemu_stub = (
                "#!/bin/sh\n"
                'echo "STUB_QEMU" >&2\n'
                'vdh=""\n'
                'for arg in "$@" ; do\n'
                '  case "$arg" in\n'
                '    file=*/kvm-vdh,*) vdh="${arg#file=}"; vdh="${vdh%%,*}" ;;\n'
                '  esac\n'
                'done\n'
                'if test -n "$vdh" ; then\n'
                '  d=$(mktemp -d)\n'
                '  echo 42 > "$d/exit_code"\n'
                '  tar -C "$d" -cf "$vdh" .\n'
                '  rm -rf "$d"\n'
                'fi\n'
                'exit 0\n'
            )
            for qbin in ("qemu-system-x86_64", "qemu-system-aarch64"):
                make_executable(stub_bin / qbin, qemu_stub)
            make_executable(
                stub_bin / "sleep",
                '#!/bin/sh\necho "STUB_SLEEP:$*" >&2\nexit 0\n',
            )

            cfg = t / "kvm.conf"
            cfg.write_text(
                f"KERNEL={dummy_kernel}\n"
                f"ROOT_FS={dummy_rootfs}\n"
                f"VIRTFS_PATH={t / 'virtfs'}\n"
                + "".join(f"{n.upper()}={disks / n}\n" for n in ("vdb", "vdc", "vdd", "vde", "vdf", "vdg", "vdi", "vdj")),
                encoding="utf-8",
            )
            env = os.environ.copy()
            env["HOME"] = str(t / "home")
            (t / "home").mkdir()
            env["PATH"] = f"{stub_bin}:{env['PATH']}"
            env["XFSTESTS_CONFIG"] = str(cfg)
            env["KVM_XFSTESTS_DIR"] = str(RUN_FSTESTS)

            cmd = [
                str(KVM_XFSTESTS),
                "--no-log",
                "--kernel",
                str(dummy_kernel),
                "--skip-kernel-arch-probe",
                "-I",
                str(dummy_rootfs),
                "-c",
                "ext4/4k",
                "generic/001",
            ]
            res_small = subprocess.run(cmd, env=env, capture_output=True, text=True)
            self.assertEqual(res_small.returncode, 42, res_small.stderr)
            lines = [ln for ln in res_small.stderr.splitlines() if ln]
            warn = "Note: test disk(s) smaller than 8 GiB; run 'kvm-xfstests setup' to grow them."
            self.assertEqual(lines, [warn, "STUB_SLEEP:1", "STUB_QEMU", warn])

            # At 8 GiB, neither warning nor sleep occurs.
            subprocess.run(["qemu-img", "resize", "-q", "-f", "raw", str(disks / "vdb"), "8g"], check=True)
            subprocess.run(["qemu-img", "resize", "-q", "-f", "raw", str(disks / "vdd"), "8g"], check=True)
            res_8g = subprocess.run(cmd, env=env, capture_output=True, text=True)
            self.assertEqual(res_8g.returncode, 42, res_8g.stderr)
            self.assertEqual([ln for ln in res_8g.stderr.splitlines() if ln], ["STUB_QEMU"])


if __name__ == "__main__":
    unittest.main()
