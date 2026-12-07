#!/usr/bin/env python3
"""Offline tests for cpp preprocessing of config .list and exclude files."""

import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import unittest


REPO_ROOT = Path(__file__).resolve().parents[2]
FILES_ROOT = REPO_ROOT / "test-appliance" / "files"
RUNTESTS_UTILS = FILES_ROOT / "root" / "runtests_utils"
RUNTESTS_SH = FILES_ROOT / "root" / "runtests.sh"
GCE_RECORD_SETUP_ERROR = FILES_ROOT / "usr" / "local" / "lib" / "gce-record-setup-error"
BIN_DIR = FILES_ROOT / "usr" / "local" / "bin"
PY_DIST = FILES_ROOT / "usr" / "lib" / "python3" / "dist-packages"
FS_ROOT = FILES_ROOT / "root" / "fs"


def make_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def write_uname_stub(stub_bin: Path, uname_r: str, uname_m: str) -> None:
    make_executable(
        stub_bin / "uname",
        "#!/bin/bash\n"
        'case "$1" in\n'
        f'    -r) echo "{uname_r}" ;;\n'
        f'    -m) echo "{uname_m}" ;;\n'
        f'    *)  echo "Linux test-vm {uname_r} #1 SMP {uname_m}" ;;\n'
        "esac\n",
    )


def build_fake_fs(fs_dir: Path) -> None:
    cfg_dir = fs_dir / "demo" / "cfg"
    cfg_dir.mkdir(parents=True)
    (fs_dir / "demo" / "config").write_text(
        'DEFAULT_MKFS_OPTIONS=""\n'
        "function format_filesystem() { return 0; }\n"
        "function check_filesystem() { return 0; }\n"
        "function get_mkfs_opts() { echo; }\n"
        "function reset_vars() { :; }\n"
        "function test_name_alias() {\n"
        '    case "$1" in\n'
        '        default) echo "4k" ;;\n'
        '        *) echo "$1" ;;\n'
        "    esac\n"
        "}\n",
        encoding="utf-8",
    )
    for name in ("4k", "64k", "arm64_only", "i386_only", "riscv_only", "extra"):
        (cfg_dir / name).write_text(
            f'SIZE=small\nTESTNAME="demo {name}"\n',
            encoding="utf-8",
        )
    (cfg_dir / "common.inc").write_text("4k\n", encoding="utf-8")
    (cfg_dir / "all.list").write_text(
        "// Base config via include\n"
        '#include "common.inc"\n'
        "/* Multi-line\n"
        "   block comment */\n"
        "#if LINUX_VERSION_CODE >= KERNEL_VERSION(6,19,0) && BITS_PER_LONG == 64\n"
        "  64k // inline comment\n"
        "#endif\n"
        "#ifdef ARCH_ARM64\n"
        "arm64_only\n"
        "#elif defined(ARCH_I386)\n"
        "i386_only\n"
        "#elif defined(ARCH_RISCV64)\n"
        "riscv_only\n"
        "#endif\n",
        encoding="utf-8",
    )


class TestVersionAndArchMacros(unittest.TestCase):
    def _run_gen_version_files(self, uname_r: str, uname_m: str, fs: str = "", tc: str = ""):
        with tempfile.TemporaryDirectory(prefix="cfg-ver-") as td:
            t = Path(td)
            stub_bin = t / "bin"
            run_dir = t / "run"
            write_uname_stub(stub_bin, uname_r, uname_m)
            env = {
                "PATH": f"{stub_bin}:/usr/bin:/bin",
                "RUN_DIR": str(run_dir),
            }
            script = (
                f'. "{RUNTESTS_UTILS}"\n'
                f'FS="{fs}"\n'
                f'TC="{tc}"\n'
                "gen_version_files\n"
            )
            bash_bin = shutil.which("bash") or "/bin/bash"
            res = subprocess.run([bash_bin, "-c", script], env=env, capture_output=True, text=True, check=True)
            return (
                (run_dir / "version_info.cpp").read_text(encoding="utf-8"),
                (run_dir / "version_info.sh").read_text(encoding="utf-8"),
                res,
            )

    def test_version_parsing_and_sublevel_clamping(self):
        cases = [
            ("6.18.4-xfstests", "x86_64", 6, 18, 4, 6 * 65536 + 18 * 256 + 4),
            ("6.19.0", "x86_64", 6, 19, 0, 6 * 65536 + 19 * 256),
            ("6.19.0-rc1-00005-gabcdef", "x86_64", 6, 19, 0, 6 * 65536 + 19 * 256),
            ("6.19-rc1", "x86_64", 6, 19, 0, 6 * 65536 + 19 * 256),
            ("7.0", "x86_64", 7, 0, 0, 7 * 65536),
            ("6.1.300-lts", "x86_64", 6, 1, 300, 6 * 65536 + 1 * 256 + 255),
            ("6.08.09-custom", "x86_64", 6, 8, 9, 6 * 65536 + 8 * 256 + 9),
        ]
        for uname_r, uname_m, maj, minor, sub, code in cases:
            with self.subTest(uname_r=uname_r):
                vi_cpp, vi_sh, _ = self._run_gen_version_files(uname_r, uname_m, fs="ext4", tc="dax")
                self.assertIn(f"#define LINUX_VERSION_MAJOR {maj}\n", vi_cpp)
                self.assertIn(f"#define LINUX_VERSION_PATCHLEVEL {minor}\n", vi_cpp)
                self.assertIn(f"#define LINUX_VERSION_SUBLEVEL {sub}\n", vi_cpp)
                self.assertIn(f"#define LINUX_VERSION_CODE {code}\n", vi_cpp)
                self.assertIn("#define ARCH_AMD64 1\n", vi_cpp)
                self.assertIn("#define BITS_PER_LONG 64\n", vi_cpp)
                self.assertIn("#define FC ext4\n", vi_cpp)
                self.assertIn("#define TC dax\n", vi_cpp)
                self.assertIn("#define IS_DAX_CONFIG\n", vi_cpp)
                self.assertIn(f"LINUX_VERSION_MAJOR={maj}\n", vi_sh)
                self.assertIn(f"LINUX_VERSION_MINOR={minor}\n", vi_sh)
                # version_info.sh preserves the unclamped sublevel.
                self.assertIn(f"LINUX_VERSION_SUBLEVEL={sub}\n", vi_sh)
                self.assertIn("KERNEL_ARCH=amd64\n", vi_sh)

    def test_architecture_canonicalization_macros(self):
        cases = [
            ("x86_64", "amd64", "ARCH_AMD64", 64),
            ("X86_64", "amd64", "ARCH_AMD64", 64),
            ("x86-64", "amd64", "ARCH_AMD64", 64),
            ("amd64", "amd64", "ARCH_AMD64", 64),
            ("aarch64", "arm64", "ARCH_ARM64", 64),
            ("arm64", "arm64", "ARCH_ARM64", 64),
            ("i386", "i386", "ARCH_I386", 32),
            ("i686", "i386", "ARCH_I386", 32),
            ("riscv64", "riscv64", "ARCH_RISCV64", 64),
            ("ppc64le", "ppc64el", "ARCH_PPC64EL", 64),
            ("ppc64el", "ppc64el", "ARCH_PPC64EL", 64),
            ("ppc64", "ppc64", "ARCH_PPC64", 64),
            ("s390x", "s390x", "ARCH_S390X", 64),
            ("armv7l", "arm", "ARCH_ARM", 32),
            ("riscv32", "riscv32", "ARCH_RISCV32", 32),
        ]
        for raw, canon, macro, bits in cases:
            with self.subTest(arch=raw):
                vi_cpp, vi_sh, _ = self._run_gen_version_files("6.19.0", raw)
                self.assertIn(f"#define {macro} 1\n", vi_cpp)
                self.assertIn(f"#define BITS_PER_LONG {bits}\n", vi_cpp)
                self.assertIn(f"KERNEL_ARCH={canon}\n", vi_sh)

    def test_unknown_architecture_leaves_arch_macros_undefined(self):
        for raw in ("x86", "mips", ""):
            with self.subTest(arch=raw):
                vi_cpp, vi_sh, _ = self._run_gen_version_files("6.19.0", raw)
                self.assertNotIn("#define ARCH_", vi_cpp)
                self.assertNotIn("#define BITS_PER_LONG", vi_cpp)
                self.assertNotIn("KERNEL_ARCH=", vi_sh)

    def test_emit_kernel_cpp_defs_fallback_and_partial_version_info(self):
        with tempfile.TemporaryDirectory(prefix="cfg-emit-") as td:
            t = Path(td)
            stub_bin = t / "bin"
            run_dir = t / "run"
            write_uname_stub(stub_bin, "6.19.2", "aarch64")
            env = {"PATH": f"{stub_bin}:/usr/bin:/bin", "RUN_DIR": str(run_dir)}

            # Without version_info.sh, falls back to uname without creating RUN_DIR.
            res = subprocess.run(
                ["bash", "-c", f'. "{RUNTESTS_UTILS}" && emit_kernel_cpp_defs'],
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertFalse(run_dir.exists())
            self.assertIn("#define LINUX_VERSION_MAJOR 6\n", res.stdout)
            self.assertIn("#define LINUX_VERSION_PATCHLEVEL 19\n", res.stdout)
            self.assertIn("#define LINUX_VERSION_SUBLEVEL 2\n", res.stdout)
            self.assertIn("#define ARCH_ARM64 1\n", res.stdout)
            self.assertIn("#define BITS_PER_LONG 64\n", res.stdout)

            # With partial version_info.sh (no KERNEL_ARCH, no SUBLEVEL), uses
            # version from file and falls back to uname -m for arch.
            run_dir.mkdir()
            (run_dir / "version_info.sh").write_text(
                "LINUX_VERSION_MAJOR=6\nLINUX_VERSION_MINOR=12\n",
                encoding="utf-8",
            )
            res2 = subprocess.run(
                ["bash", "-c", f'. "{RUNTESTS_UTILS}" && emit_kernel_cpp_defs'],
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertIn("#define LINUX_VERSION_MAJOR 6\n", res2.stdout)
            self.assertIn("#define LINUX_VERSION_PATCHLEVEL 12\n", res2.stdout)
            self.assertIn("#define LINUX_VERSION_SUBLEVEL 0\n", res2.stdout)
            self.assertIn("#define ARCH_ARM64 1\n", res2.stdout)


class TestGetOneFsConfigListExpansion(unittest.TestCase):
    def _expand_all(self, fs_dir: Path, uname_r: str, uname_m: str, fstestcfg: str = "demo/all"):
        with tempfile.TemporaryDirectory(prefix="cfg-exp-") as td:
            t = Path(td)
            stub_bin = t / "bin"
            write_uname_stub(stub_bin, uname_r, uname_m)
            env = {
                "PATH": f"{stub_bin}:/usr/bin:/bin",
                "RUN_DIR": str(t / "run"),
            }
            script = (
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=demo\n'
                f'FSTESTCFG="{fstestcfg}"\n'
                f'get_one_fs_config "{fs_dir}" ; rc=$?\n'
                'echo "RC=$rc"\n'
                'echo "CFG=$FSTESTCFG"\n'
                'echo "ERR=$CONFIG_ERR_REASON"\n'
            )
            bash_bin = shutil.which("bash") or "/bin/bash"
            res = subprocess.run([bash_bin, "-c", script], env=env, capture_output=True, text=True, check=True)
            parsed = {}
            for line in res.stdout.splitlines():
                if "=" in line:
                    k, v = line.split("=", 1)
                    parsed[k] = v
            return parsed

    def test_version_and_arch_matrix(self):
        with tempfile.TemporaryDirectory(prefix="cfg-fs-") as td:
            fs_dir = Path(td) / "fs"
            build_fake_fs(fs_dir)
            cases = [
                ("6.18.9", "x86_64", "demo/4k"),
                ("6.19.0", "x86_64", "demo/4k demo/64k"),
                ("6.19.0-rc1", "x86_64", "demo/4k demo/64k"),
                ("6.19-rc1", "aarch64", "demo/4k demo/64k demo/arm64_only"),
                ("7.0", "riscv64", "demo/4k demo/64k demo/riscv_only"),
                ("6.19.0", "i686", "demo/4k demo/i386_only"),
                ("6.18.0", "i686", "demo/4k demo/i386_only"),
                ("6.1.300", "aarch64", "demo/4k demo/arm64_only"),
            ]
            for uname_r, uname_m, expected in cases:
                with self.subTest(uname_r=uname_r, uname_m=uname_m):
                    out = self._expand_all(fs_dir, uname_r, uname_m)
                    self.assertEqual(out["RC"], "3")
                    self.assertEqual(out["CFG"], expected)

    def test_fs_prefix_and_no_trailing_newline(self):
        with tempfile.TemporaryDirectory(prefix="cfg-pref-") as td:
            fs_dir = Path(td) / "fs"
            build_fake_fs(fs_dir)
            (fs_dir / "demo" / "cfg" / "nonl.list").write_bytes(b"4k\n64k")
            out = self._expand_all(fs_dir, "6.19.0", "x86_64", fstestcfg="ext4:demo/nonl demo/extra")
            self.assertEqual(out["RC"], "3")
            self.assertEqual(out["CFG"], "ext4:demo/4k ext4:demo/64k demo/extra")

    def test_undef_prevents_builtin_macro_expansion(self):
        with tempfile.TemporaryDirectory(prefix="cfg-undef-") as td:
            fs_dir = Path(td) / "fs"
            build_fake_fs(fs_dir)
            # Without -undef, cpp expands `linux` to `1` and `unix` to `1`.
            (fs_dir / "demo" / "cfg" / "names.list").write_text("linux\nunix\ni386\n", encoding="utf-8")
            out = self._expand_all(fs_dir, "6.19.0", "x86_64", fstestcfg="demo/names")
            self.assertEqual(out["RC"], "3")
            self.assertEqual(out["CFG"], "demo/linux demo/unix demo/i386")

    def test_errors_on_invalid_directive_unclosed_if_and_empty(self):
        with tempfile.TemporaryDirectory(prefix="cfg-err-") as td:
            fs_dir = Path(td) / "fs"
            build_fake_fs(fs_dir)
            cfg_dir = fs_dir / "demo" / "cfg"
            (cfg_dir / "hashcomment.list").write_text("# shell comment\n4k\n", encoding="utf-8")
            (cfg_dir / "unclosed.list").write_text("#if 1\n4k\n", encoding="utf-8")
            (cfg_dir / "condempty.list").write_text(
                "#if LINUX_VERSION_CODE >= KERNEL_VERSION(99,0,0)\n4k\n#endif\n",
                encoding="utf-8",
            )

            out = self._expand_all(fs_dir, "6.19.0", "x86_64", fstestcfg="demo/hashcomment")
            self.assertEqual(out["RC"], "1")
            self.assertIn("Failed to preprocess demo/hashcomment.list", out["ERR"])

            out = self._expand_all(fs_dir, "6.19.0", "x86_64", fstestcfg="demo/unclosed")
            self.assertEqual(out["RC"], "1")
            self.assertIn("Failed to preprocess demo/unclosed.list", out["ERR"])

            out = self._expand_all(fs_dir, "6.19.0", "x86_64", fstestcfg="demo/condempty")
            self.assertEqual(out["RC"], "1")
            self.assertIn("Configuration list demo/condempty.list is empty", out["ERR"])

    def test_missing_cpp_returns_clear_error(self):
        with tempfile.TemporaryDirectory(prefix="cfg-nocpp-") as td:
            t = Path(td)
            fs_dir = t / "fs"
            build_fake_fs(fs_dir)
            # Build a PATH containing only essential shell tools, excluding cpp.
            min_bin = t / "minbin"
            min_bin.mkdir()
            for tool in ("cat", "sed", "mktemp", "rm", "uname", "tr", "head"):
                src = shutil.which(tool)
                if src:
                    os.symlink(src, min_bin / tool)
            env = {"PATH": str(min_bin), "RUN_DIR": str(t / "run")}
            script = (
                f'. "{RUNTESTS_UTILS}"\n'
                'FSTESTTYP=demo\n'
                'FSTESTCFG="demo/all"\n'
                f'get_one_fs_config "{fs_dir}" ; rc=$?\n'
                'echo "RC=$rc"\n'
                'echo "ERR=$CONFIG_ERR_REASON"\n'
            )
            bash_bin = shutil.which("bash") or "/bin/bash"
            res = subprocess.run([bash_bin, "-c", script], env=env, capture_output=True, text=True, check=True)
            self.assertIn("RC=1", res.stdout)
            self.assertIn("ERR=cpp not found while expanding demo/all.list", res.stdout)


class TestRuntestsAndSetupErrorIntegration(unittest.TestCase):
    def _build_runtests_env(self, t: Path, uname_r: str, uname_m: str):
        results = t / "results"
        run_dir = t / "run"
        ret_dir = t / "ret"
        xfstests_dir = t / "xfstests"
        stub_bin = t / "stub-bin"
        fs_dir = t / "fs"
        for d in (results, run_dir, ret_dir, xfstests_dir / "bin", stub_bin):
            d.mkdir(parents=True)
        build_fake_fs(fs_dir)

        # Exclude file exercising ARCH_* and BITS_PER_LONG macros.
        (fs_dir / "demo" / "exclude").write_text(
            "#ifdef ARCH_I386\n"
            "generic/002\n"
            "#endif\n"
            "#if BITS_PER_LONG == 64\n"
            "generic/003\n"
            "#endif\n"
            "// Verify -undef keeps 'linux' intact\n"
            "linux/001\n",
            encoding="utf-8",
        )

        write_uname_stub(stub_bin, uname_r, uname_m)
        for noop in ("umount", "dmesg", "logger", "gce-logger", "truncate-test-files"):
            make_executable(stub_bin / noop, "#!/bin/bash\nexit 0\n")
        make_executable(stub_bin / "blkid", "#!/bin/bash\necho demo\n")
        make_executable(stub_bin / "free", "#!/bin/bash\necho Mem: 4096\n")
        make_executable(xfstests_dir / "bin" / "syncfs", "#!/bin/bash\nexit 0\n")
        (xfstests_dir / "git-versions").write_text("xfstests\tv1.0\n", encoding="utf-8")

        make_executable(
            xfstests_dir / "check",
            "#!/bin/bash\n"
            'if test "$1" = "--help" ; then echo "xunit-quiet" ; exit 0 ; fi\n'
            'if test "$1" = "-n" ; then\n'
            '    shift\n'
            '    echo "FSTYP -- $FSTYP"\n'
            '    echo ""\n'
            '    for arg in "$@" ; do echo "$arg" ; done\n'
            "    exit 0\n"
            "fi\n"
            'mkdir -p "$RESULT_BASE"\n'
            'cat > "$RESULT_BASE/result.xml" <<EOF\n'
            '<?xml version="1.0" encoding="UTF-8"?>\n'
            '<testsuite name="xfstests" tests="1" failures="0" errors="0" skipped="0" time="1">\n'
            '  <properties/>\n'
            '  <testcase classname="xfstests.global" name="generic/001" time="1"/>\n'
            '</testsuite>\n'
            'EOF\n'
            "exit 0\n",
        )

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
            f'PATH="{stub_bin}:{BIN_DIR}:/usr/bin:/bin"\n',
            encoding="utf-8",
        )

        env = {
            "PATH": f"{stub_bin}:{BIN_DIR}:/usr/bin:/bin",
            "PYTHONPATH": str(PY_DIST),
            "RESULTS": str(results),
            "RUN_DIR": str(run_dir),
            "RETDIR": str(ret_dir),
            "MERGED_XML": str(t / "merged.xml"),
            "FS_CFG_ROOT": str(fs_dir),
            "XFSTESTS_DIR": str(xfstests_dir),
            "BIN_DIR": str(BIN_DIR),
            "TEST_CONFIG": str(test_config),
            "RUNTESTS_UTILS": str(RUNTESTS_UTILS),
            "GCE_FUNCS": str(t / "nonexistent-gce-funcs"),
            "GCE_LOGGER": str(stub_bin / "gce-logger"),
            "FSTESTAPI": "1 5",
            "FSTESTTYP": "demo",
            "FSTESTCFG": "demo/all",
            "FSTESTSET": "generic/001",
            "FSTESTOPT": "aex",
            "ORIG_CMDLINE": "dGVzdA==",
        }
        return env, results, ret_dir, fs_dir

    def test_runtests_list_and_exclude_arch_conditionals(self):
        with tempfile.TemporaryDirectory(prefix="cfg-rt64-") as td:
            env, results, ret_dir, _ = self._build_runtests_env(Path(td), "6.19.0", "x86_64")
            res = subprocess.run(["bash", str(RUNTESTS_SH)], env=env, capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual((ret_dir / "exit_code").read_text().strip(), "0")
            self.assertTrue((results / "demo" / "results-4k" / "results.xml").exists())
            self.assertTrue((results / "demo" / "results-64k" / "results.xml").exists())
            self.assertFalse((results / "demo" / "results-i386_only").exists())
            excl = (results / "demo" / "results-4k" / "exclude").read_text(encoding="utf-8").splitlines()
            self.assertIn("generic/003", excl)
            self.assertIn("linux/001", excl)
            self.assertNotIn("generic/002", excl)

        with tempfile.TemporaryDirectory(prefix="cfg-rt32-") as td:
            env, results, ret_dir, _ = self._build_runtests_env(Path(td), "6.19.0", "i686")
            res = subprocess.run(["bash", str(RUNTESTS_SH)], env=env, capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual((ret_dir / "exit_code").read_text().strip(), "0")
            self.assertTrue((results / "demo" / "results-4k" / "results.xml").exists())
            self.assertTrue((results / "demo" / "results-i386_only" / "results.xml").exists())
            self.assertFalse((results / "demo" / "results-64k").exists())
            excl = (results / "demo" / "results-4k" / "exclude").read_text(encoding="utf-8").splitlines()
            self.assertIn("generic/002", excl)
            self.assertIn("linux/001", excl)
            self.assertNotIn("generic/003", excl)

    def test_runtests_records_error_on_bad_list(self):
        with tempfile.TemporaryDirectory(prefix="cfg-rtbad-") as td:
            env, results, ret_dir, fs_dir = self._build_runtests_env(Path(td), "6.19.0", "x86_64")
            (fs_dir / "demo" / "cfg" / "bad.list").write_text("# invalid directive\n4k\n", encoding="utf-8")
            env["FSTESTCFG"] = "demo/bad"
            res = subprocess.run(["bash", str(RUNTESTS_SH)], env=env, capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual((ret_dir / "exit_code").read_text().strip(), "1")
            report = (results / "report").read_text(encoding="utf-8")
            self.assertIn("Failed to preprocess demo/bad.list", report)

    def test_gce_record_setup_error_expands_conditional_list(self):
        with tempfile.TemporaryDirectory(prefix="cfg-setuperr-") as td:
            env, results, _, _ = self._build_runtests_env(Path(td), "6.19.0", "aarch64")
            env["RUNSTATS"] = str(Path(td) / "runstats")
            res = subprocess.run(
                ["bash", str(GCE_RECORD_SETUP_ERROR), "Disk quota exceeded"],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            report = (results / "report").read_text(encoding="utf-8")
            for cfg in ("demo/4k", "demo/64k", "demo/arm64_only"):
                self.assertIn(cfg, report)
            self.assertNotIn("demo/i386_only", report)
            self.assertIn("Disk quota exceeded", report)


class TestShippedListsAndExt464k(unittest.TestCase):
    def _expand_shipped(self, fs: str, list_name: str, uname_r: str, uname_m: str) -> list[str]:
        with tempfile.TemporaryDirectory(prefix="cfg-ship-") as td:
            t = Path(td)
            stub_bin = t / "bin"
            write_uname_stub(stub_bin, uname_r, uname_m)
            env = {
                "PATH": f"{stub_bin}:/usr/bin:/bin",
                "RUN_DIR": str(t / "run"),
            }
            script = (
                f'. "{RUNTESTS_UTILS}"\n'
                f'FSTESTTYP="{fs}"\n'
                f'FSTESTCFG="{fs}/{list_name}"\n'
                f'get_one_fs_config "{FS_ROOT}" ; rc=$?\n'
                'echo "RC=$rc"\n'
                'echo "CFG=$FSTESTCFG"\n'
                'echo "ERR=$CONFIG_ERR_REASON"\n'
            )
            bash_bin = shutil.which("bash") or "/bin/bash"
            res = subprocess.run([bash_bin, "-c", script], env=env, capture_output=True, text=True, check=True)
            parsed = {}
            for line in res.stdout.splitlines():
                if "=" in line:
                    k, v = line.split("=", 1)
                    parsed[k] = v
            self.assertEqual(parsed.get("RC"), "3", f"{fs}/{list_name} ({uname_r}, {uname_m}): {res.stdout}")
            return parsed["CFG"].split()

    def test_all_shipped_lists_preprocess_cleanly(self):
        list_files = sorted(FS_ROOT.glob("*/cfg/*.list"))
        self.assertGreaterEqual(len(list_files), 20)
        matrix = [
            ("6.12.0", "x86_64"),
            ("6.18.9", "x86_64"),
            ("6.19.0", "x86_64"),
            ("6.19.0-rc1", "aarch64"),
            ("6.19.0", "i686"),
            ("7.0.0", "riscv64"),
        ]
        for lf in list_files:
            fs = lf.parents[1].name
            list_name = lf.stem
            for uname_r, uname_m in matrix:
                with self.subTest(list=f"{fs}/{list_name}", uname_r=uname_r, uname_m=uname_m):
                    entries = self._expand_shipped(fs, list_name, uname_r, uname_m)
                    self.assertTrue(entries)
                    for item in entries:
                        self.assertTrue(item.startswith(f"{fs}/"), item)

    def test_ext4_all_list_includes_64k_only_on_64bit_6_19_plus(self):
        cases = [
            ("6.12.7", "x86_64", False),
            ("6.18.99", "x86_64", False),
            ("6.18.0", "aarch64", False),
            ("6.19.0", "i686", False),
            ("6.19.0", "armv7l", False),
            ("6.19.0", "x86_64", True),
            ("6.19.0-rc1", "x86_64", True),
            ("6.19-rc1", "aarch64", True),
            ("7.0.0", "riscv64", True),
        ]
        for uname_r, uname_m, want_64k in cases:
            with self.subTest(uname_r=uname_r, uname_m=uname_m):
                entries = self._expand_shipped("ext4", "all", uname_r, uname_m)
                if want_64k:
                    self.assertIn("ext4/64k", entries)
                else:
                    self.assertNotIn("ext4/64k", entries)
                self.assertIn("ext4/4k", entries)
                self.assertIn("ext4/dax", entries)

    def test_ext4_64k_require_feature_guard(self):
        cases = [
            # (page_size, has_sysfs_feature, expect_skip)
            (4096, False, True),
            (4096, True, False),
            (16384, False, True),
            (65536, False, False),
        ]
        for page_size, has_feature, expect_skip in cases:
            with self.subTest(page_size=page_size, has_feature=has_feature), \
                 tempfile.TemporaryDirectory(prefix="cfg-64k-") as td:
                t = Path(td)
                results = t / "results"
                run_dir = t / "run"
                ret_dir = t / "ret"
                sysfs = t / "sys"
                xfstests_dir = t / "xfstests"
                stub_bin = t / "stub-bin"
                for d in (results, run_dir, ret_dir, sysfs / "fs" / "ext4" / "features", xfstests_dir / "bin", stub_bin):
                    d.mkdir(parents=True)
                if has_feature:
                    (sysfs / "fs" / "ext4" / "features" / "blocksize_gt_pagesize").write_text("supported\n", encoding="utf-8")

                fs_copy = t / "fs"
                shutil.copytree(FS_ROOT / "ext4", fs_copy / "ext4")
                ext4_cfg = fs_copy / "ext4" / "config"
                ext4_cfg.write_text(
                    ext4_cfg.read_text(encoding="utf-8")
                    .replace("/sbin/e2fsck", "e2fsck")
                    .replace("/sbin/mke2fs", "mke2fs"),
                    encoding="utf-8",
                )

                write_uname_stub(stub_bin, "6.19.0", "x86_64")
                make_executable(
                    stub_bin / "getconf",
                    f'#!/bin/bash\nif test "$1" = "PAGE_SIZE" -o "$1" = "PAGESIZE"; then echo "{page_size}"; exit 0; fi\nexec /usr/bin/getconf "$@"\n',
                )
                for noop in ("umount", "dmesg", "logger", "gce-logger", "truncate-test-files", "e2fsck", "mke2fs"):
                    make_executable(stub_bin / noop, "#!/bin/bash\nexit 0\n")
                make_executable(stub_bin / "blkid", "#!/bin/bash\necho ext4\n")
                make_executable(stub_bin / "free", "#!/bin/bash\necho Mem: 4096\n")
                make_executable(xfstests_dir / "bin" / "syncfs", "#!/bin/bash\nexit 0\n")
                (xfstests_dir / "git-versions").write_text("xfstests\tv1.0\n", encoding="utf-8")
                make_executable(
                    xfstests_dir / "check",
                    "#!/bin/bash\n"
                    'if test "$1" = "--help" ; then echo "xunit-quiet" ; exit 0 ; fi\n'
                    'if test "$1" = "-n" ; then echo "FSTYP -- ext4" ; echo "" ; echo "generic/001" ; exit 0 ; fi\n'
                    'mkdir -p "$RESULT_BASE"\n'
                    'cat > "$RESULT_BASE/result.xml" <<EOF\n'
                    '<?xml version="1.0" encoding="UTF-8"?>\n'
                    '<testsuite name="xfstests" tests="1" failures="0" errors="0" skipped="0" time="1">\n'
                    '  <properties/>\n'
                    '  <testcase classname="xfstests.global" name="generic/001" time="1"/>\n'
                    '</testsuite>\n'
                    'EOF\n'
                    "exit 0\n",
                )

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
                    f'PATH="{stub_bin}:{BIN_DIR}:/usr/bin:/bin"\n',
                    encoding="utf-8",
                )
                env = {
                    "PATH": f"{stub_bin}:{BIN_DIR}:/usr/bin:/bin",
                    "PYTHONPATH": str(PY_DIST),
                    "RESULTS": str(results),
                    "RUN_DIR": str(run_dir),
                    "RETDIR": str(ret_dir),
                    "SYSFS_ROOT": str(sysfs),
                    "MERGED_XML": str(t / "merged.xml"),
                    "FS_CFG_ROOT": str(fs_copy),
                    "XFSTESTS_DIR": str(xfstests_dir),
                    "BIN_DIR": str(BIN_DIR),
                    "TEST_CONFIG": str(test_config),
                    "RUNTESTS_UTILS": str(RUNTESTS_UTILS),
                    "GCE_FUNCS": str(t / "nonexistent-gce-funcs"),
                    "GCE_LOGGER": str(stub_bin / "gce-logger"),
                    "FSTESTAPI": "1 5",
                    "FSTESTTYP": "ext4",
                    "FSTESTCFG": "ext4/64k",
                    "FSTESTSET": "generic/001",
                    "FSTESTOPT": "",
                    "ORIG_CMDLINE": "dGVzdA==",
                }
                res = subprocess.run(["bash", str(RUNTESTS_SH)], env=env, capture_output=True, text=True)
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual((ret_dir / "exit_code").read_text().strip(), "0")
                report = (results / "report").read_text(encoding="utf-8")
                if expect_skip:
                    self.assertIn("CONFIG SKIPPED (ext4/64k): Kernel does not support blocksize_gt_pagesize", res.stdout)
                    self.assertIn("Kernel does not support blocksize_gt_pagesize", report)
                else:
                    self.assertNotIn("CONFIG SKIPPED", res.stdout)
                    self.assertIn("ext4/64k: 1 tests", report)


if __name__ == "__main__":
    unittest.main()
