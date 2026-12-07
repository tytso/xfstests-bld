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


class TestXfsLtsSelection(unittest.TestCase):
    ALL_LTS = (
        "lts_4.19",
        "lts_5.4",
        "lts_5.10",
        "lts_5.15",
        "lts_6.1",
        "lts_6.6",
        "lts_6.12",
        "lts_6.18",
        "lts_7.3",
    )

    def _run_select(
        self,
        kernel: tuple[int, int],
        *,
        xfsprogs_ver: str = "7.3.0",
        mkfs_supports_defaults: bool = True,
        lts_files: tuple[str, ...] = ALL_LTS,
        mkfs_config: str = "",
        cfg_list: str = "xfs/4k",
    ):
        with tempfile.TemporaryDirectory(prefix="xfs-sel-") as td:
            t = Path(td)
            run_dir = t / "run"
            run_dir.mkdir()
            (run_dir / "version_info.sh").write_text(
                f"LINUX_VERSION_MAJOR={kernel[0]}\nLINUX_VERSION_MINOR={kernel[1]}\nLINUX_VERSION_SUBLEVEL=0\n",
                encoding="utf-8",
            )
            xfstests_dir = t / "xfstests"
            (xfstests_dir / "bin").mkdir(parents=True)
            mkfs_cfg_dir = xfstests_dir / "share" / "xfsprogs" / "mkfs"
            mkfs_cfg_dir.mkdir(parents=True)
            usage = (
                "/* config file */ [-c options=path,makecfg=path,defaults=path]"
                if mkfs_supports_defaults
                else "/* config file */ [-c options=path]"
            )
            make_executable(
                xfstests_dir / "bin" / "mkfs.xfs",
                "#!/bin/bash\n"
                'if test "$1" = "-V" ; then\n'
                f'    echo "mkfs.xfs version {xfsprogs_ver}"\n'
                "    exit 0\n"
                "fi\n"
                f'echo "{usage}" >&2\n'
                "exit 1\n",
            )
            for name in lts_files:
                (mkfs_cfg_dir / f"{name}.conf").write_text(
                    f"# {name}\n[metadata]\nmetadir=0\n", encoding="utf-8"
                )
            script = (
                f'export RUN_DIR="{run_dir}"\n'
                f'export XFSTESTS_DIR="{xfstests_dir}"\n'
                f'export XFS_MKFS_WRAPPER_DIR="{WRAPPER_DIR}"\n'
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=ext4\n'
                f'MKFS_CONFIG="{mkfs_config}"\n'
                f'FSTESTCFG="{cfg_list}"\n'
                'while test -n "$FSTESTCFG" ; do\n'
                f'    get_one_fs_config "{FS_ROOT}" ; rc=$?\n'
                '    echo "ITEM fs=$FS tc=$TC rc=$rc name=$MKFS_CONFIG_NAME def=$XFS_MKFS_DEFAULTS_FILE mke2fs=$MKE2FS_CONFIG err=$CONFIG_ERR_REASON"\n'
                'done\n'
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True, check=True)
            items = [line for line in res.stdout.splitlines() if line.startswith("ITEM ")]
            return items

    def test_kernel_version_selection_matrix(self):
        matrix = [
            ((4, 19), "7.3.0", "lts_4.19"),
            ((5, 4), "7.3.0", "lts_5.4"),
            ((5, 10), "7.3.0", "lts_5.10"),
            ((5, 14), "7.3.0", "lts_5.15"),
            ((5, 15), "7.3.0", "lts_5.15"),
            ((6, 1), "7.3.0", "lts_6.1"),
            ((6, 6), "7.3.0", "lts_6.6"),
            ((6, 9), "7.3.0", "lts_6.6"),
            ((6, 12), "7.3.0", "lts_6.12"),
            ((6, 15), "7.3.0", "lts_6.12"),
            ((6, 18), "7.3.0", "lts_6.18"),
            ((7, 1), "7.3.0", "lts_6.18"),
            ((7, 3), "7.3.0", ""),
            ((7, 4), "7.3.0", ""),
            ((7, 3), "7.4.0", "lts_7.3"),
        ]
        for kver, xver, expected in matrix:
            with self.subTest(kernel=kver, xfsprogs=xver):
                items = self._run_select(kver, xfsprogs_ver=xver)
                self.assertEqual(len(items), 1)
                self.assertIn("rc=0 ", items[0])
                self.assertIn(f"name={expected} ", items[0])
                if expected:
                    self.assertIn(f"def=", items[0])
                    self.assertIn(f"/{expected}.conf ", items[0])
                else:
                    self.assertIn("def= ", items[0])

    def test_kernel_older_than_oldest_lts_errors_only_on_xfs(self):
        items = self._run_select((4, 14), cfg_list="ext4/4k xfs/4k")
        self.assertEqual(len(items), 2)
        self.assertIn("fs=ext4 tc=4k rc=0 ", items[0])
        self.assertIn("fs=xfs tc=4k rc=1 ", items[1])
        self.assertIn("oldest available: lts_4.19", items[1])

    def test_mkfs_config_none_opts_out_of_lts_selection(self):
        for kver in ((6, 12), (4, 14)):
            with self.subTest(kernel=kver):
                items = self._run_select(kver, mkfs_config="none")
                self.assertEqual(len(items), 1)
                self.assertIn("rc=0 name= def= ", items[0])

    def test_explicit_mkfs_config_overrides_auto_selection(self):
        items = self._run_select((7, 4), mkfs_config="lts_6.6")
        self.assertIn("rc=0 name=lts_6.6 ", items[0])
        self.assertIn("/lts_6.6.conf ", items[0])
        items_old = self._run_select((4, 14), mkfs_config="lts_4.19")
        self.assertIn("rc=0 name=lts_4.19 ", items_old[0])

    def test_mixed_fs_prod_dc_falls_back_to_auto_lts_for_xfs(self):
        items = self._run_select((6, 12), mkfs_config="prod-dc", cfg_list="ext4/4k xfs/4k")
        self.assertEqual(len(items), 2)
        self.assertIn("fs=ext4 tc=4k rc=0 name=prod-dc ", items[0])
        self.assertIn("prod-dc.conf", items[0])
        self.assertIn("fs=xfs tc=4k rc=0 name=lts_6.12 ", items[1])
        self.assertIn("/lts_6.12.conf ", items[1])

        items_new = self._run_select((7, 4), mkfs_config="prod-dc", cfg_list="ext4/4k xfs/4k")
        self.assertIn("fs=ext4 tc=4k rc=0 name=prod-dc ", items_new[0])
        self.assertIn("fs=xfs tc=4k rc=0 name= def= ", items_new[1])

    def test_old_xfsprogs_errors_even_without_lts_files(self):
        items = self._run_select(
            (6, 12),
            xfsprogs_ver="6.19.0",
            mkfs_supports_defaults=False,
            lts_files=(),
            cfg_list="ext4/4k xfs/4k",
        )
        self.assertIn("fs=ext4 tc=4k rc=0 ", items[0])
        self.assertIn("fs=xfs tc=4k rc=1 ", items[1])
        self.assertIn("requires xfsprogs >= v7.2.0", items[1])

    def test_missing_lts_directory_reports_clear_error_for_xfs_only(self):
        items = self._run_select((6, 12), lts_files=(), cfg_list="ext4/4k xfs/4k")
        self.assertIn("fs=ext4 tc=4k rc=0 ", items[0])
        self.assertIn("fs=xfs tc=4k rc=1 ", items[1])
        self.assertIn("No XFS lts_*.conf files found", items[1])

    def test_xfs_metadir_config_layers_on_lts_6_18_and_not_in_all_list(self):
        all_list = (FS_ROOT / "xfs" / "cfg" / "all.list").read_text(encoding="utf-8").splitlines()
        self.assertNotIn("metadir", [line.strip() for line in all_list])
        items = self._run_select((6, 18), cfg_list="xfs/metadir")
        self.assertEqual(len(items), 1)
        self.assertIn("fs=xfs tc=metadir rc=0 name=lts_6.18 ", items[0])
        self.assertIn("/lts_6.18.conf ", items[0])


class TestRuntestsXfsMkfsEndToEnd(unittest.TestCase):
    def _run_runtests(
        self,
        *,
        uname_r: str,
        fstestcfg: str,
        fstestopt: str = "",
        xfsprogs_ver: str = "7.3.0",
        mkfs_supports_defaults: bool = True,
    ):
        with tempfile.TemporaryDirectory(prefix="xfs-rt-") as td:
            t = Path(td)
            results = t / "results"
            run_dir = t / "run"
            ret_dir = t / "ret"
            xfstests_dir = t / "xfstests"
            stub_bin = t / "stub-bin"
            for d in (results, run_dir, ret_dir, xfstests_dir / "bin", stub_bin):
                d.mkdir(parents=True)

            mkfs_cfg_dir = xfstests_dir / "share" / "xfsprogs" / "mkfs"
            mkfs_cfg_dir.mkdir(parents=True)
            for name in ("lts_4.19", "lts_6.6", "lts_6.12", "lts_6.18", "lts_7.3"):
                (mkfs_cfg_dir / f"{name}.conf").write_text(
                    f"# {name}\n[metadata]\nmetadir=0\n", encoding="utf-8"
                )

            mkfs_log = t / "mkfs.log"
            usage = (
                "/* config file */ [-c options=path,makecfg=path,defaults=path]"
                if mkfs_supports_defaults
                else "/* config file */ [-c options=path]"
            )
            make_executable(
                xfstests_dir / "bin" / "mkfs.xfs",
                "#!/bin/bash\n"
                'if test "$1" = "-V" ; then\n'
                f'    echo "mkfs.xfs version {xfsprogs_ver}"\n'
                "    exit 0\n"
                "fi\n"
                'if test $# -eq 0 ; then\n'
                f'    echo "{usage}" >&2\n'
                "    exit 1\n"
                "fi\n"
                f'echo "MKFS $*" >> "{mkfs_log}"\n'
                'echo "Parameters parsed from defaults config file fake successfully"\n'
                'echo "meta-data=/dev/fake isize=512"\n'
                "exit 0\n",
            )
            make_executable(
                xfstests_dir / "check",
                "#!/bin/bash\n"
                'if test "$1" = "--help" ; then echo "xunit-quiet" ; exit 0 ; fi\n'
                'if test "$1" = "-n" ; then echo "FSTYP -- $FSTYP" ; echo "" ; echo "generic/001" ; exit 0 ; fi\n'
                'mkdir -p "$RESULT_BASE"\n'
                'if test "$FSTYP" = "xfs" ; then\n'
                '    mkfs.xfs -f /dev/fake-scratch >/dev/null\n'
                'fi\n'
                'cat > "$RESULT_BASE/result.xml" <<EOF\n'
                '<?xml version="1.0" encoding="UTF-8"?>\n'
                '<testsuite name="xfstests" tests="1" failures="0" errors="0" skipped="0" time="1">\n'
                '  <properties/>\n'
                '  <testcase classname="xfstests.global" name="generic/001" time="1"/>\n'
                '</testsuite>\n'
                'EOF\n'
                "exit 0\n",
            )
            make_executable(
                stub_bin / "uname",
                "#!/bin/bash\n"
                'if test "$1" = "-r" ; then\n'
                f'    echo "{uname_r}"\n'
                "else\n"
                f'    echo "{uname_r} #1 SMP x86_64"\n'
                "fi\n",
            )
            for noop in ("umount", "dmesg", "logger", "xfs_repair", "e2fsck", "mke2fs"):
                make_executable(stub_bin / noop, "#!/bin/bash\nexit 0\n")
            make_executable(stub_bin / "blkid", "#!/bin/bash\necho ext4\n")
            make_executable(stub_bin / "free", "#!/bin/bash\necho Mem: 4096\n")

            bin_dir = FILES_ROOT / "usr" / "local" / "bin"
            # Use /dev/null (char device) so `[ -b ... -o -c ... ]` succeeds without root.
            test_config = t / "test-config"
            test_config.write_text(
                "export PRI_TST_DEV=/dev/null\n"
                "export PRI_TST_MNT=/mnt/pri\n"
                "export SM_TST_DEV=/dev/zero\n"
                "export SM_TST_MNT=/mnt/sm\n"
                "export SM_SCR_DEV=/dev/null\n"
                "export SM_SCR_MNT=/mnt/scr\n"
                "export LG_TST_DEV=/dev/null\n"
                "export LG_TST_MNT=/mnt/lg\n"
                "export LG_SCR_DEV=/dev/null\n"
                "export LG_SCR_MNT=/mnt/lgscr\n"
                "export XFSTESTS_FLAVOR=kvm\n"
                f'PATH="{stub_bin}:{bin_dir}:{xfstests_dir / "bin"}:/usr/bin:/bin"\n',
                encoding="utf-8",
            )

            # Copy fs configs with a stubbed ext4 format/check so no root /sbin/mke2fs is needed.
            fs_copy = t / "fs"
            shutil.copytree(FS_ROOT, fs_copy)
            ext4_cfg = fs_copy / "ext4" / "config"
            ext4_cfg.write_text(
                ext4_cfg.read_text(encoding="utf-8")
                .replace("/sbin/e2fsck", "e2fsck")
                .replace("/sbin/mke2fs", "mke2fs"),
                encoding="utf-8",
            )

            env = {
                "PATH": f"{stub_bin}:{bin_dir}:{xfstests_dir / 'bin'}:/usr/bin:/bin",
                "PYTHONPATH": str(FILES_ROOT / "usr" / "lib" / "python3" / "dist-packages"),
                "RESULTS": str(results),
                "RUN_DIR": str(run_dir),
                "RETDIR": str(ret_dir),
                "MERGED_XML": str(t / "merged.xml"),
                "FS_CFG_ROOT": str(fs_copy),
                "XFSTESTS_DIR": str(xfstests_dir),
                "BIN_DIR": str(bin_dir),
                "TEST_CONFIG": str(test_config),
                "RUNTESTS_UTILS": str(RUNTESTS_UTILS),
                "GCE_FUNCS": str(t / "nonexistent-gce-funcs"),
                "XFS_MKFS_WRAPPER_DIR": str(WRAPPER_DIR),
                "FSTESTAPI": "1 5",
                "FSTESTTYP": "ext4",
                "FSTESTCFG": fstestcfg,
                "FSTESTSET": "generic/001",
                "FSTESTOPT": fstestopt,
                "ORIG_CMDLINE": "dGVzdA==",
            }
            res = subprocess.run(["bash", str(RUNTESTS_SH)], env=env, capture_output=True, text=True)
            mkfs_calls = mkfs_log.read_text(encoding="utf-8").splitlines() if mkfs_log.exists() else []
            report = (results / "report").read_text(encoding="utf-8") if (results / "report").exists() else ""
            xfs_cfg_file = results / "xfs" / "results-4k" / "config"
            xfs_cfg_text = xfs_cfg_file.read_text(encoding="utf-8") if xfs_cfg_file.exists() else ""
            ext4_cfg_file = results / "ext4" / "results-4k" / "config"
            ext4_cfg_text = ext4_cfg_file.read_text(encoding="utf-8") if ext4_cfg_file.exists() else ""
            xfs_defaults_copy = results / "xfs" / "results-4k" / "mkfs-defaults.conf"
            xfs_defaults_text = xfs_defaults_copy.read_text(encoding="utf-8") if xfs_defaults_copy.exists() else None
            exit_code = (ret_dir / "exit_code").read_text(encoding="utf-8").strip() if (ret_dir / "exit_code").exists() else ""
            return {
                "res": res,
                "mkfs_calls": mkfs_calls,
                "report": report,
                "xfs_cfg": xfs_cfg_text,
                "ext4_cfg": ext4_cfg_text,
                "xfs_defaults": xfs_defaults_text,
                "exit_code": exit_code,
            }

    def test_runtests_xfs_6_12_uses_wrapper_and_records_provenance(self):
        out = self._run_runtests(uname_r="6.12.121-rc1-xfstests", fstestcfg="xfs/4k")
        self.assertEqual(out["res"].returncode, 0, out["res"].stderr)
        self.assertEqual(out["exit_code"], "0", out["report"])
        # Both TEST_DEV format and check's direct mkfs.xfs call went through wrapper.
        self.assertEqual(len(out["mkfs_calls"]), 2, out["mkfs_calls"])
        for call in out["mkfs_calls"]:
            self.assertIn("-c defaults=", call)
            self.assertIn("/lts_6.12.conf ", call)
        self.assertIn("MKFS_CONFIG: lts_6.12", out["xfs_cfg"])
        self.assertIn("XFS_MKFS_OPTIONS: -bsize=4096", out["xfs_cfg"])
        self.assertIsNotNone(out["xfs_defaults"])
        self.assertIn("# lts_6.12", out["xfs_defaults"])

    def test_runtests_mkfs_config_none_bypasses_wrapper_without_warning(self):
        out = self._run_runtests(
            uname_r="6.12.121-rc1-xfstests", fstestcfg="xfs/4k", fstestopt="mkfs_config none"
        )
        self.assertEqual(out["exit_code"], "0", out["report"])
        self.assertNotIn("does not exist", out["res"].stdout)
        self.assertEqual(len(out["mkfs_calls"]), 2)
        for call in out["mkfs_calls"]:
            self.assertNotIn("defaults=", call)
        self.assertIn("MKFS_CONFIG: none", out["xfs_cfg"])
        self.assertIsNone(out["xfs_defaults"])

    def test_runtests_nonexistent_mkfs_config_fails_all_configs(self):
        out = self._run_runtests(
            uname_r="6.12.121-rc1-xfstests",
            fstestcfg="ext4/4k xfs/4k",
            fstestopt="mkfs_config bogus",
        )
        self.assertEqual(out["exit_code"], "1")
        self.assertIn("ext4/4k: config did not run: mkfs_config bogus does not exist", out["report"])
        self.assertIn("xfs/4k: config did not run: mkfs_config bogus does not exist", out["report"])
        self.assertEqual(out["mkfs_calls"], [])

    def test_runtests_4_14_kernel_fails_xfs_only_and_runs_ext4(self):
        out = self._run_runtests(uname_r="4.14.300", fstestcfg="ext4/4k xfs/4k")
        self.assertEqual(out["exit_code"], "1")
        self.assertIn("ext4/4k: 1 tests", out["report"])
        self.assertIn("xfs/4k: config did not run: No XFS LTS mkfs config for kernel 4.14", out["report"])
        self.assertEqual(out["mkfs_calls"], [])

    def test_runtests_ext4_and_xfs_on_6_18_keeps_ext4_clean_and_wraps_xfs(self):
        out = self._run_runtests(uname_r="6.18.67-rc1-xfstests", fstestcfg="ext4/4k xfs/4k")
        self.assertEqual(out["exit_code"], "0", out["report"])
        self.assertNotIn("MKFS_CONFIG:", out["ext4_cfg"])
        self.assertIn("MKFS_CONFIG: lts_6.18", out["xfs_cfg"])
        self.assertEqual(len(out["mkfs_calls"]), 2)
        for call in out["mkfs_calls"]:
            self.assertIn("/lts_6.18.conf ", call)


if __name__ == "__main__":
    unittest.main()
