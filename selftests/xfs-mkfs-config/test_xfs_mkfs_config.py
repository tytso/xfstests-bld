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


if __name__ == "__main__":
    unittest.main()
