#!/usr/bin/env python3
"""Offline tests for XFS LTS mkfs config packaging, wrapper, and selection."""

import os
from pathlib import Path
import shutil
import stat
import subprocess
import tarfile
import tempfile
import unittest


REPO_ROOT = Path(__file__).resolve().parents[2]
GEN_TARBALL = REPO_ROOT / "fstests-bld" / "gen-tarball"
FILES_ROOT = REPO_ROOT / "test-appliance" / "files"
RUNTESTS_UTILS = FILES_ROOT / "root" / "runtests_utils"
RUNTESTS_SH = FILES_ROOT / "root" / "runtests.sh"
FS_ROOT = FILES_ROOT / "root" / "fs"
WRAPPER_DIR = FILES_ROOT / "usr" / "local" / "lib" / "xfs-mkfs-defaults"
WRAPPER = WRAPPER_DIR / "mkfs.xfs"


def make_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


class TestGenTarballXfsprogsChecks(unittest.TestCase):
    def _run_gen_tarball(
        self,
        *,
        version_file: tuple[int, int] | None = (7, 3),
        ver_line: str | None = "xfsprogs\tv7.3.0 (Thu, 12 Nov 2026 11:55:46 +0100)\n",
        mkfs_version: str = "7.3.0",
        mkfs_supports_defaults: bool = True,
        cross_compile: bool = False,
        include_lts_confs: bool = True,
    ):
        with tempfile.TemporaryDirectory(prefix="xfs-tarball-") as td:
            root = Path(td)
            fbld = root / "fstests-bld"
            fbld.mkdir()
            shutil.copy2(GEN_TARBALL, fbld / "gen-tarball")
            (fbld / "config").write_text(
                'CROSS_COMPILE="aarch64-linux-gnu"\n' if cross_compile else "",
                encoding="utf-8",
            )
            # Minimal stubs so `gen-tarball --fast` runs end to end offline.
            (fbld / "bld" / "bin").mkdir(parents=True)
            (fbld / "bld" / "sbin").mkdir(parents=True)
            (fbld / "bld" / "lib").mkdir(parents=True)
            (fbld / "bld" / "bin" / "dummy").write_text("x", encoding="utf-8")
            (fbld / "bld" / "lib" / "client.txt").write_text("x", encoding="utf-8")
            (fbld / "xfstests-dev" / "ltp").mkdir(parents=True)
            (fbld / "xfstests-dev" / "src").mkdir(parents=True)
            (fbld / "blktests").mkdir(parents=True)

            if cross_compile:
                # Non-runnable payload containing (or omitting) the literal token.
                payload = "#!/bin/sh\nexit 126\n"
                if mkfs_supports_defaults:
                    payload += "# [-c options=path,makecfg=path,defaults=path]\n"
                make_executable(fbld / "bld" / "sbin" / "mkfs.xfs", payload)
                # Provide a no-op cross strip in PATH.
                stub_bin = root / "stub-bin"
                make_executable(stub_bin / "aarch64-linux-gnu-strip", "#!/bin/sh\nexit 0\n")
            else:
                usage = (
                    "/* config file */ [-c options=path,makecfg=path,defaults=path]"
                    if mkfs_supports_defaults
                    else "/* config file */ [-c options=path]"
                )
                make_executable(
                    fbld / "bld" / "sbin" / "mkfs.xfs",
                    "#!/bin/bash\n"
                    'if test "$1" = "-V" ; then\n'
                    f'    echo "mkfs.xfs version {mkfs_version}"\n'
                    "    exit 0\n"
                    "fi\n"
                    f'echo "{usage}" >&2\n'
                    "exit 1\n",
                )
                stub_bin = None

            if version_file is not None:
                (fbld / "xfsprogs-dev").mkdir(parents=True)
                (fbld / "xfsprogs-dev" / "VERSION").write_text(
                    f"PKG_MAJOR={version_file[0]}\nPKG_MINOR={version_file[1]}\nPKG_REVISION=0\n",
                    encoding="utf-8",
                )
            if ver_line is not None:
                (fbld / "xfsprogs.ver").write_text(ver_line, encoding="utf-8")

            if include_lts_confs:
                mkfs_dir = fbld / "bld" / "share" / "xfsprogs" / "mkfs"
                mkfs_dir.mkdir(parents=True)
                (mkfs_dir / "lts_6.6.conf").write_text("[metadata]\nmetadir=0\n", encoding="utf-8")
                (mkfs_dir / "lts_6.12.conf").write_text("[metadata]\nmetadir=0\n", encoding="utf-8")

            # Initialize a tiny git repo so gen-tarball's git describe/log succeed.
            git_env = {
                **os.environ,
                "GIT_AUTHOR_NAME": "Test",
                "GIT_AUTHOR_EMAIL": "test@example.com",
                "GIT_COMMITTER_NAME": "Test",
                "GIT_COMMITTER_EMAIL": "test@example.com",
            }
            subprocess.run(["git", "init", "-q"], cwd=root, env=git_env, check=True)
            (root / "README").write_text("test\n", encoding="utf-8")
            subprocess.run(["git", "add", "README"], cwd=root, env=git_env, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "init"], cwd=root, env=git_env, check=True)

            env = dict(os.environ)
            env["SOURCE_DATE_EPOCH"] = "1700000000"
            if stub_bin is not None:
                env["PATH"] = f"{stub_bin}:{env.get('PATH', '')}"

            res = subprocess.run(
                ["bash", "./gen-tarball", "--fast"],
                cwd=fbld,
                env=env,
                capture_output=True,
                text=True,
            )
            members: list[str] = []
            tar_path = fbld / "xfstests.tar.gz"
            if res.returncode == 0 and tar_path.is_file():
                with tarfile.open(tar_path, "r:gz") as tf:
                    members = tf.getnames()
            return res, members

    def test_ships_xfsprogs_mkfs_configs(self):
        res, members = self._run_gen_tarball()
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("xfstests/share/xfsprogs/mkfs/lts_6.6.conf", members)
        self.assertIn("xfstests/share/xfsprogs/mkfs/lts_6.12.conf", members)

    def test_cross_compile_check_and_packaging(self):
        res, members = self._run_gen_tarball(cross_compile=True)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("xfstests/share/xfsprogs/mkfs/lts_6.12.conf", members)

    def test_rejects_old_xfsprogs_version_file(self):
        res, _ = self._run_gen_tarball(version_file=(6, 19), mkfs_version="6.19.0")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("xfsprogs 6.19 is too old", res.stderr)
        self.assertIn(">= v7.2.0", res.stderr)

    def test_rejects_old_xfsprogs_from_ver_file_when_no_version_file(self):
        res, _ = self._run_gen_tarball(
            version_file=None,
            ver_line="xfsprogs\tv7.1.1 (Fri, 17 Jul 2026 10:00:00 +0000)\n",
            mkfs_version="7.1.1",
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("xfsprogs 7.1 is too old", res.stderr)

    def test_rejects_mkfs_without_defaults_support(self):
        res, _ = self._run_gen_tarball(mkfs_supports_defaults=False)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("does not support -c defaults=", res.stderr)

    def test_rejects_cross_mkfs_without_defaults_support(self):
        res, _ = self._run_gen_tarball(cross_compile=True, mkfs_supports_defaults=False)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("does not support -c defaults=", res.stderr)

    def test_rejects_missing_lts_confs(self):
        res, _ = self._run_gen_tarball(include_lts_confs=False)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("lts_*.conf not found", res.stderr)


class TestMkfsXfsWrapper(unittest.TestCase):
    def _run_wrapper(self, args: list[str], defaults_file: str | None = None, exit_code: int = 0):
        with tempfile.TemporaryDirectory(prefix="xfs-wrap-") as td:
            t = Path(td)
            log = t / "args.log"
            fake_real = t / "fake-mkfs.xfs"
            make_executable(
                fake_real,
                "#!/bin/bash\n"
                f'if test $# -gt 0 ; then printf "%s\\n" "$@" > "{log}" ; fi\n'
                'for a ; do\n'
                '    case "$a" in\n'
                '        *defaults=*)\n'
                '            echo "Parameters parsed from defaults config file ${a#*defaults=} successfully"\n'
                '            ;;\n'
                '    esac\n'
                'done\n'
                'echo "meta-data=/dev/fake isize=512"\n'
                'echo "stderr-line" >&2\n'
                f"exit {exit_code}\n",
            )
            env = {
                "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
                "XFS_MKFS_REAL": str(fake_real),
            }
            if defaults_file is not None:
                env["XFS_MKFS_DEFAULTS_FILE"] = defaults_file
            res = subprocess.run([str(WRAPPER), *args], env=env, capture_output=True, text=True)
            recorded = log.read_text(encoding="utf-8").splitlines() if log.exists() else []
            return res, recorded

    def test_injects_defaults_and_strips_banner(self):
        res, recorded = self._run_wrapper(["-f", "/dev/vdd"], defaults_file="/cfg/lts_6.12.conf")
        self.assertEqual(res.returncode, 0)
        self.assertEqual(recorded, ["-c", "defaults=/cfg/lts_6.12.conf", "-f", "/dev/vdd"])
        self.assertEqual(res.stdout, "meta-data=/dev/fake isize=512\n")
        self.assertEqual(res.stderr, "stderr-line\n")

    def test_preserves_nonzero_exit_status(self):
        res, recorded = self._run_wrapper(
            ["-f", "/dev/vdd"], defaults_file="/cfg/lts_6.12.conf", exit_code=1
        )
        self.assertEqual(res.returncode, 1)
        self.assertEqual(recorded, ["-c", "defaults=/cfg/lts_6.12.conf", "-f", "/dev/vdd"])
        self.assertNotIn("Parameters parsed from defaults config file", res.stdout)
        self.assertEqual(res.stderr, "stderr-line\n")

    def test_passthrough_when_env_unset(self):
        res, recorded = self._run_wrapper(["-f", "/dev/vdd"], defaults_file=None)
        self.assertEqual(res.returncode, 0)
        self.assertEqual(recorded, ["-f", "/dev/vdd"])

    def test_passthrough_on_no_args_version_and_help(self):
        for args in ([], ["-V"], ["-h"], ["--help"]):
            with self.subTest(args=args):
                res, recorded = self._run_wrapper(args, defaults_file="/cfg/lts_6.12.conf")
                self.assertEqual(res.returncode, 0)
                self.assertEqual(recorded, args)

    def test_passthrough_when_caller_passes_defaults(self):
        for args in (
            ["-c", "defaults=/other.conf", "/dev/vdd"],
            ["-cdefaults=/other.conf", "/dev/vdd"],
            ["-c", "options=/a.conf,defaults=/other.conf", "/dev/vdd"],
        ):
            with self.subTest(args=args):
                res, recorded = self._run_wrapper(args, defaults_file="/cfg/lts_6.12.conf")
                self.assertEqual(res.returncode, 0)
                self.assertEqual(recorded, args)
                # Caller explicitly requested defaults=, so banner is NOT stripped.
                self.assertIn("Parameters parsed from defaults config file", res.stdout)

    def test_does_not_skip_on_label_matching_defaults(self):
        res, recorded = self._run_wrapper(
            ["-L", "defaults=1", "/dev/vdd"], defaults_file="/cfg/lts_6.12.conf"
        )
        self.assertEqual(res.returncode, 0)
        self.assertEqual(
            recorded, ["-c", "defaults=/cfg/lts_6.12.conf", "-L", "defaults=1", "/dev/vdd"]
        )

    def test_binary_grep_compat_tokens_present(self):
        text = WRAPPER.read_text(encoding="utf-8")
        self.assertIn("metadir=", text)
        self.assertIn("SOURCE_DATE_EPOCH", text)


class TestXfsConfigActivation(unittest.TestCase):
    def _make_fake_xfstests(
        self,
        root: Path,
        *,
        mkfs_version: str = "7.3.0",
        mkfs_supports_defaults: bool = True,
        lts_files: tuple[str, ...] = ("lts_6.6", "lts_6.12", "lts_6.18"),
    ) -> Path:
        xfstests_dir = root / "xfstests"
        bin_dir = xfstests_dir / "bin"
        mkfs_cfg_dir = xfstests_dir / "share" / "xfsprogs" / "mkfs"
        bin_dir.mkdir(parents=True)
        mkfs_cfg_dir.mkdir(parents=True)
        usage = (
            "/* config file */ [-c options=path,makecfg=path,defaults=path]"
            if mkfs_supports_defaults
            else "/* config file */ [-c options=path]"
        )
        make_executable(
            bin_dir / "mkfs.xfs",
            "#!/bin/bash\n"
            'if test "$1" = "-V" ; then\n'
            f'    echo "mkfs.xfs version {mkfs_version}"\n'
            "    exit 0\n"
            "fi\n"
            f'echo "{usage}" >&2\n'
            "exit 1\n",
        )
        for name in lts_files:
            (mkfs_cfg_dir / f"{name}.conf").write_text(
                f"# {name}\n[metadata]\nmetadir=0\n", encoding="utf-8"
            )
        return xfstests_dir

    def test_path_and_env_activated_and_restored_across_configs(self):
        with tempfile.TemporaryDirectory(prefix="xfs-act-") as td:
            t = Path(td)
            xfstests_dir = self._make_fake_xfstests(t)
            base_path = f"{xfstests_dir / 'bin'}:/usr/bin:/bin"
            script = (
                f'export PATH="{base_path}"\n'
                f'export XFSTESTS_DIR="{xfstests_dir}"\n'
                f'export XFS_MKFS_WRAPPER_DIR="{WRAPPER_DIR}"\n'
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=ext4\n'
                'MKFS_CONFIG=lts_6.12\n'
                'FSTESTCFG="ext4/4k xfs/4k ext4/1k"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc1=$?\n'
                'echo "S1 rc=$rc1 def=$XFS_MKFS_DEFAULTS_FILE path=$PATH"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc2=$?\n'
                'echo "S2 rc=$rc2 def=$XFS_MKFS_DEFAULTS_FILE opts=$XFS_MKFS_OPTIONS path=$PATH"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc3=$?\n'
                'echo "S3 rc=$rc3 def=$XFS_MKFS_DEFAULTS_FILE path=$PATH"\n'
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True, check=True)
            lines = res.stdout.splitlines()
            expected_cfg = str(xfstests_dir / "share" / "xfsprogs" / "mkfs" / "lts_6.12.conf")
            self.assertEqual(lines[0], f"S1 rc=0 def= path={base_path}")
            self.assertEqual(
                lines[1],
                f"S2 rc=0 def={expected_cfg} opts=-bsize=4096 path={WRAPPER_DIR}:{base_path}",
            )
            self.assertEqual(lines[2], f"S3 rc=0 def= path={base_path}")

    def test_local_mkfs_cfg_overrides_xfsprogs_copy(self):
        with tempfile.TemporaryDirectory(prefix="xfs-ovr-") as td:
            t = Path(td)
            xfstests_dir = self._make_fake_xfstests(t)
            fs_copy = t / "fs"
            shutil.copytree(FS_ROOT, fs_copy)
            local_cfg = fs_copy / "xfs" / "mkfs_cfg" / "lts_6.12.conf"
            local_cfg.parent.mkdir(parents=True, exist_ok=True)
            local_cfg.write_text("# local override\n", encoding="utf-8")
            script = (
                f'export XFSTESTS_DIR="{xfstests_dir}"\n'
                f'export XFS_MKFS_WRAPPER_DIR="{WRAPPER_DIR}"\n'
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=ext4\n'
                'MKFS_CONFIG=lts_6.12\n'
                'FSTESTCFG="xfs/4k"\n'
                f'get_one_fs_config "{fs_copy}"\n'
                'echo "DEF=$XFS_MKFS_DEFAULTS_FILE"\n'
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True, check=True)
            self.assertEqual(res.stdout.strip(), f"DEF={local_cfg}")

    def test_overlay_and_nfs_with_xfs_activate_wrapper(self):
        with tempfile.TemporaryDirectory(prefix="xfs-stack-") as td:
            t = Path(td)
            xfstests_dir = self._make_fake_xfstests(t)
            base_path = f"{xfstests_dir / 'bin'}:/usr/bin:/bin"
            expected_cfg = str(xfstests_dir / "share" / "xfsprogs" / "mkfs" / "lts_6.6.conf")
            script = (
                f'export PATH="{base_path}"\n'
                f'export XFSTESTS_DIR="{xfstests_dir}"\n'
                f'export XFS_MKFS_WRAPPER_DIR="{WRAPPER_DIR}"\n'
                f'. "{RUNTESTS_UTILS}"\n'
                'MKFS_CONFIG=lts_6.6\n'
                'FSTESTTYP=ext4\n'
                'FSTESTCFG="xfs:overlay/small ext4:overlay/small"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc1=$?\n'
                'echo "OVL_XFS rc=$rc1 def=$XFS_MKFS_DEFAULTS_FILE path=$PATH"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc2=$?\n'
                'echo "OVL_EXT4 rc=$rc2 def=$XFS_MKFS_DEFAULTS_FILE path=$PATH"\n'
                'FSTESTTYP=xfs\n'
                'FSTESTCFG="nfs/loopback"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc3=$?\n'
                'echo "NFS_XFS rc=$rc3 def=$XFS_MKFS_DEFAULTS_FILE path=$PATH"\n'
                'FSTESTTYP=ext4\n'
                'FSTESTCFG="nfs/loopback"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc4=$?\n'
                'echo "NFS_EXT4 rc=$rc4 def=$XFS_MKFS_DEFAULTS_FILE path=$PATH"\n'
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True, check=True)
            lines = res.stdout.splitlines()
            self.assertEqual(lines[0], f"OVL_XFS rc=0 def={expected_cfg} path={WRAPPER_DIR}:{base_path}")
            self.assertEqual(lines[1], f"OVL_EXT4 rc=0 def= path={base_path}")
            self.assertEqual(lines[2], f"NFS_XFS rc=0 def={expected_cfg} path={WRAPPER_DIR}:{base_path}")
            self.assertEqual(lines[3], f"NFS_EXT4 rc=0 def= path={base_path}")

    def test_old_mkfs_xfs_without_defaults_returns_config_error(self):
        with tempfile.TemporaryDirectory(prefix="xfs-old-") as td:
            t = Path(td)
            xfstests_dir = self._make_fake_xfstests(
                t, mkfs_version="6.19.0", mkfs_supports_defaults=False
            )
            script = (
                f'export XFSTESTS_DIR="{xfstests_dir}"\n'
                f'export XFS_MKFS_WRAPPER_DIR="{WRAPPER_DIR}"\n'
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=ext4\n'
                'MKFS_CONFIG=lts_6.12\n'
                'FSTESTCFG="ext4/4k xfs/4k"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc1=$?\n'
                'echo "EXT4 rc=$rc1"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc2=$?\n'
                'echo "XFS rc=$rc2 err=$CONFIG_ERR_REASON"\n'
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True, check=True)
            self.assertIn("EXT4 rc=0", res.stdout)
            self.assertIn("XFS rc=1 err=", res.stdout)
            self.assertIn("does not support -c defaults=", res.stdout)

    def test_missing_xfs_lts_config_returns_config_error(self):
        with tempfile.TemporaryDirectory(prefix="xfs-miss-") as td:
            t = Path(td)
            xfstests_dir = self._make_fake_xfstests(t, lts_files=())
            script = (
                f'export XFSTESTS_DIR="{xfstests_dir}"\n'
                f'export XFS_MKFS_WRAPPER_DIR="{WRAPPER_DIR}"\n'
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=ext4\n'
                'MKFS_CONFIG=lts_6.12\n'
                'FSTESTCFG="xfs/4k"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc=$?\n'
                'echo "XFS rc=$rc err=$CONFIG_ERR_REASON"\n'
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True, check=True)
            self.assertIn("XFS rc=1 err=", res.stdout)
            self.assertIn("lts_6.12.conf not found", res.stdout)


if __name__ == "__main__":
    unittest.main()
