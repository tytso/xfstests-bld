#!/usr/bin/env python3
"""Offline self-test suite for custom test sets, continuation files, and FSTESTEXC."""

import base64
import json
import os
import stat
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
APPLIANCE_ROOT = REPO_ROOT / "test-appliance" / "files" / "root"
GCE_LIB_ROOT = REPO_ROOT / "test-appliance" / "files" / "usr" / "local" / "lib"
BOOT_UTILS = APPLIANCE_ROOT / "boot_utils"
KVM_BOOT = APPLIANCE_ROOT / "kvm-xfstests.boot"
GCE_LOAD_KERNEL = GCE_LIB_ROOT / "gce-load-kernel"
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


class BootUtilsTests(unittest.TestCase):
    """Verify boot_utils parsing and test-args continuation file handling."""

    def _run_boot_utils(self, script: str, extra_env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        env = os.environ.copy()
        if extra_env:
            env.update(extra_env)
        full = f'set -e\n. "{BOOT_UTILS}"\n{script}\n'
        return subprocess.run(["bash", "-c", full], env=env, capture_output=True, text=True)

    def test_parse_from_cmdline_under_set_e(self):
        with tempfile.TemporaryDirectory() as tmp:
            cmdline = Path(tmp) / "cmdline"
            cmdline.write_text(
                "root=/dev/sda1 fstestcfg=ext4/4k fstestset=generic/001,generic/002 "
                "fstestexc= fstestset=ext4/001 orig_cmdline=Zm9v\n",
                encoding="utf-8",
            )
            res = self._run_boot_utils(
                f'BOOT_PROC_CMDLINE="{cmdline}"\n'
                'echo "CFG=$(parse fstestcfg)"\n'
                'echo "SET=$(parse fstestset)"\n'
                'echo "EXC=$(parse fstestexc)"\n'
                'echo "MISS=$(parse nonexistent)"\n'
                'echo "ORIG=$(parse orig_cmdline)"\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            kv = dict(line.split("=", 1) for line in res.stdout.splitlines())
            self.assertEqual(kv["CFG"], "ext4/4k")
            self.assertEqual(kv["SET"], "ext4/001")
            self.assertEqual(kv["EXC"], "")
            self.assertEqual(kv["MISS"], "")
            self.assertEqual(kv["ORIG"], "Zm9v")

    def test_parse_does_not_glob_expand(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            (t / "match-file").write_text("x", encoding="utf-8")
            cmdline = t / "cmdline"
            cmdline.write_text("fstestset=generic/*\n", encoding="utf-8")
            res = self._run_boot_utils(
                f'cd "{t}"\n'
                f'BOOT_PROC_CMDLINE="{cmdline}"\n'
                'printf "SET=%s\\n" "$(parse fstestset)"\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stdout.strip(), "SET=generic/*")

    def test_marker_and_file_overrides_and_rewrites_test_env(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            cmdline = t / "cmdline"
            args_file = t / "sub" / "test-args"
            env_file = t / "test-env"
            cmdline.write_text(
                "root=/dev/sda1 fstestcfg=ext4/4k fstestargs=file "
                "fstestset=-g,needs-newer-appliance fstestexc=stale/001 "
                "orig_cmdline=c3RhbGU=\n",
                encoding="utf-8",
            )
            res = self._run_boot_utils(
                f'BOOT_PROC_CMDLINE="{cmdline}"\n'
                f'write_test_args_file "{args_file}" "generic/001,generic/002" "" "bmV3"\n'
                'FSTESTCFG=$(parse fstestcfg | sed -e "s/,/ /g")\n'
                'FSTESTSET=$(parse fstestset | sed -e "s/,/ /g")\n'
                'FSTESTEXC=$(parse fstestexc | sed -e "s/,/ /g")\n'
                'ORIG_CMDLINE=$(parse orig_cmdline)\n'
                'FSTESTARGS=$(parse fstestargs)\n'
                f'write_test_env "{env_file}"\n'
                f'load_test_args_file "{args_file}"\n'
                f'write_test_env "{env_file}"\n'
                'printf "SET=%s\\nEXC=%s\\nORIG=%s\\n" "$FSTESTSET" "$FSTESTEXC" "$ORIG_CMDLINE"\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            kv = dict(line.split("=", 1) for line in res.stdout.splitlines())
            self.assertEqual(kv["SET"], "generic/001 generic/002")
            self.assertEqual(kv["EXC"], "")
            self.assertEqual(kv["ORIG"], "bmV3")
            env_text = env_file.read_text(encoding="utf-8")
            self.assertIn('FSTESTSET="generic/001 generic/002"', env_text)
            self.assertIn('FSTESTEXC=""', env_text)
            self.assertIn('ORIG_CMDLINE="bmV3"', env_text)

    def test_marker_without_file_keeps_placeholder(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            cmdline = t / "cmdline"
            cmdline.write_text(
                "root=/dev/sda1 fstestcfg=ext4/4k fstestargs=file "
                "fstestset=-g,needs-newer-appliance\n",
                encoding="utf-8",
            )
            res = self._run_boot_utils(
                f'BOOT_PROC_CMDLINE="{cmdline}"\n'
                'FSTESTSET=$(parse fstestset | sed -e "s/,/ /g")\n'
                'FSTESTARGS=$(parse fstestargs)\n'
                f'if load_test_args_file "{t / "missing"}" ; then echo LOADED=1; else echo LOADED=0; fi\n'
                'printf "SET=%s\\n" "$FSTESTSET"\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            kv = dict(line.split("=", 1) for line in res.stdout.splitlines())
            self.assertEqual(kv["LOADED"], "0")
            self.assertEqual(kv["SET"], "-g needs-newer-appliance")

    def test_file_without_marker_is_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            cmdline = t / "cmdline"
            args_file = t / "test-args"
            cmdline.write_text(
                "root=/dev/sda1 fstestcfg=ext4/4k fstestset=generic/001 orig_cmdline=b2xk\n",
                encoding="utf-8",
            )
            res = self._run_boot_utils(
                f'BOOT_PROC_CMDLINE="{cmdline}"\n'
                f'write_test_args_file "{args_file}" "ext4/999" "ext4/888" "bmV3"\n'
                'FSTESTSET=$(parse fstestset | sed -e "s/,/ /g")\n'
                'ORIG_CMDLINE=$(parse orig_cmdline)\n'
                'FSTESTARGS=$(parse fstestargs)\n'
                f'if load_test_args_file "{args_file}" ; then echo LOADED=1; else echo LOADED=0; fi\n'
                'printf "SET=%s\\nORIG=%s\\n" "$FSTESTSET" "$ORIG_CMDLINE"\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            kv = dict(line.split("=", 1) for line in res.stdout.splitlines())
            self.assertEqual(kv["LOADED"], "0")
            self.assertEqual(kv["SET"], "generic/001")
            self.assertEqual(kv["ORIG"], "b2xk")

    def test_64kib_value_round_trip(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            args_file = t / "test-args"
            # Build a ~64 KiB comma-separated test list (5041 * 13 - 1 = 65532 bytes).
            names = [f"generic/{i:04d}" for i in range(1, 5042)]
            joined = ",".join(names)
            self.assertGreater(len(joined), 65000)
            self.assertLessEqual(len(joined), 65536)
            orig = base64.b64encode((" ".join(names)).encode("ascii")).decode("ascii")
            set_input = t / "set.in"
            orig_input = t / "orig.in"
            set_input.write_text(joined, encoding="utf-8")
            orig_input.write_text(orig, encoding="utf-8")
            out_set = t / "set.out"
            out_orig = t / "orig.out"
            res = self._run_boot_utils(
                f'set_val=$(cat "{set_input}")\n'
                f'orig_val=$(cat "{orig_input}")\n'
                f'write_test_args_file "{args_file}" "$set_val" "generic/001,generic/002" "$orig_val"\n'
                'FSTESTARGS=file\n'
                f'load_test_args_file "{args_file}"\n'
                f'printf "%s" "$FSTESTSET" > "{out_set}"\n'
                f'printf "%s" "$ORIG_CMDLINE" > "{out_orig}"\n'
                'printf "EXC=%s\\n" "$FSTESTEXC"\n'
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(out_set.read_text(encoding="utf-8"), " ".join(names))
            self.assertEqual(out_orig.read_text(encoding="utf-8"), orig)
            self.assertEqual(res.stdout.strip(), "EXC=generic/001 generic/002")

    def test_kvm_boot_sources_boot_utils_and_checks_marker(self):
        src = KVM_BOOT.read_text(encoding="utf-8")
        self.assertIn(". /root/boot_utils", src)
        self.assertIn('load_test_args_file "$GCE_STATE_DIR/test-args"', src)
        self.assertIn("load_test_args_file /tmp/upload/test-args", src)
        # bash -n syntax check on both scripts.
        for path in (BOOT_UTILS, KVM_BOOT):
            chk = subprocess.run(["bash", "-n", str(path)], capture_output=True, text=True)
            self.assertEqual(chk.returncode, 0, f"{path}: {chk.stderr}")


class GceLoadKernelTests(unittest.TestCase):
    """Verify gce-load-kernel 1792-byte continuation-file threshold on kexec and .deb."""

    def _run_load_kernel(self, attrs: dict[str, str], pre_existing_args: bool = False) -> dict[str, object]:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            stub_bin = t / "bin"
            stub_bin.mkdir()
            state_dir = t / "state"
            state_dir.mkdir()
            root_dir = t / "root"
            root_dir.mkdir()
            attrs_dir = t / "attrs"
            attrs_dir.mkdir()
            for k, v in attrs.items():
                (attrs_dir / k).write_text(v, encoding="utf-8")

            test_args = state_dir / "test-args"
            if pre_existing_args:
                test_args.write_text("fstestset=stale/001\n", encoding="utf-8")

            kexec_capture = t / "kexec-args"
            logger_capture = t / "gce-logger.log"
            grub_cmd_cfg = t / "50-xfstests-cmd.cfg"
            grub_cfg = t / "grub.cfg"
            grub_cfg.write_text(
                "menuentry 'Debian' {\n}\n"
                "menuentry 'Debian, with Linux 6.18.0-test' {\n}\n",
                encoding="utf-8",
            )
            reboot_capture = t / "reboot.log"

            # Stub gce-funcs
            gce_funcs = t / "gce-funcs"
            gce_funcs.write_text(
                f'GCE_STATE_DIR="{state_dir}"\n'
                'ZONE="us-central1-c"\n'
                'gce_attribute() {\n'
                f'    if test -f "{attrs_dir}/$1" ; then\n'
                f'        cat "{attrs_dir}/$1"\n'
                '        return 0\n'
                '    fi\n'
                '    return 1\n'
                '}\n'
                'gcs_cp() { touch "$2"; return 0; }\n'
                'run_hooks() { :; }\n',
                encoding="utf-8",
            )

            # Stub gce-logger
            gce_logger = stub_bin / "gce-logger"
            make_executable(
                gce_logger,
                f'#!/bin/bash\nprintf "%s\\n" "$*" >> "{logger_capture}"\n',
            )
            make_executable(
                stub_bin / "kexec",
                f'#!/bin/bash\nprintf "%s\\n" "$@" > "{kexec_capture}"\nexit 0\n',
            )
            make_executable(
                stub_bin / "dpkg",
                '#!/bin/bash\n'
                'if test "$1" = "-c" ; then\n'
                '    echo "-rw-r--r-- root/root 0 2026-12-07 00:00 ./boot/vmlinuz-6.18.0-test"\n'
                'fi\n'
                'exit 0\n',
            )
            make_executable(
                stub_bin / "reboot",
                f'#!/bin/bash\nprintf "%s\\n" "$*" >> "{reboot_capture}"\nexit 0\n',
            )
            for name in ("gcloud", "systemctl", "sync", "fuser", "logger", "grub-reboot", "sleep"):
                rc = "1" if name == "fuser" else "0"
                make_executable(stub_bin / name, f"#!/bin/bash\nexit {rc}\n")

            env = os.environ.copy()
            env.update({
                "PATH": f"{stub_bin}:{env.get('PATH', '')}",
                "GCE_FUNCS": str(gce_funcs),
                "BOOT_UTILS": str(BOOT_UTILS),
                "GCE_LOGGER": str(gce_logger),
                "GCE_LOAD_KERNEL_ROOT": str(root_dir),
                "GCE_GRUB_CMD_CFG": str(grub_cmd_cfg),
                "GCE_GRUB_CFG": str(grub_cfg),
                "GCE_DPKG_LOCK": str(t / "dpkg.lock"),
            })
            res = subprocess.run(
                ["bash", str(GCE_LOAD_KERNEL)],
                env=env,
                capture_output=True,
                text=True,
            )

            kexec_cmdline = ""
            if kexec_capture.exists():
                for line in kexec_capture.read_text(encoding="utf-8").splitlines():
                    if line.startswith("--command-line="):
                        kexec_cmdline = line[len("--command-line="):]
            grub_text = grub_cmd_cfg.read_text(encoding="utf-8") if grub_cmd_cfg.exists() else ""
            args_text = test_args.read_text(encoding="utf-8") if test_args.exists() else None
            do_kexec_exists = (root_dir / "do_kexec").exists()
            log_text = logger_capture.read_text(encoding="utf-8") if logger_capture.exists() else ""

            # If both test-args and do_kexec exist, confirm test-args was written first.
            args_before_do_kexec = None
            if test_args.exists() and do_kexec_exists:
                args_before_do_kexec = test_args.stat().st_mtime_ns <= (root_dir / "do_kexec").stat().st_mtime_ns

            return {
                "res": res,
                "kexec_cmdline": kexec_cmdline,
                "grub_text": grub_text,
                "args_text": args_text,
                "do_kexec_exists": do_kexec_exists,
                "args_before_do_kexec": args_before_do_kexec,
                "log_text": log_text,
                "rebooted": reboot_capture.exists(),
            }

    def _base_attrs(self, kexec: str = "gs://bkt/bzImage") -> dict[str, str]:
        return {
            "kexec": kexec,
            "fstestcfg": "ext4/4k",
            "fstestset": "",
            "fstestexc": "",
            "fstestopt": "aex",
            "fstesttyp": "ext4",
            "fstestapi": "1.5",
            "fsteststr": "",
            "nfssrv": "",
            "orig_cmdline": "",
        }

    def _expected_full_cmdline(self, attrs: dict[str, str]) -> str:
        kopt = attrs.get("kopt", "").replace(":", " ")
        return (
            f"root=/dev/sda1 ro console=ttyS0,115200 earlyprintk=ttyS0,115200 "
            f"elevator=noop console=ttyS0 net.ifnames=0 biosdevname=0 {kopt} "
            f"fstestcfg={attrs['fstestcfg']} fstestset={attrs['fstestset']} "
            f"fstestexc={attrs['fstestexc']} fstestopt={attrs['fstestopt']} "
            f"fstesttyp={attrs['fstesttyp']} fstestapi={attrs['fstestapi']} "
            f"fsteststr={attrs['fsteststr']} nfssrv={attrs['nfssrv']} "
            f"orig_cmdline={attrs['orig_cmdline']}"
        )

    def test_exact_1792_bytes_stays_on_kexec_cmdline(self):
        attrs = self._base_attrs()
        empty_len = len(self._expected_full_cmdline(attrs))
        pad_len = 1792 - empty_len
        attrs["fstestset"] = "a" * pad_len
        self.assertEqual(len(self._expected_full_cmdline(attrs)), 1792)

        out = self._run_load_kernel(attrs, pre_existing_args=True)
        self.assertEqual(out["kexec_cmdline"], self._expected_full_cmdline(attrs))
        self.assertIsNone(out["args_text"], "stale test-args must be removed when line fits")
        self.assertNotIn("fstestargs=file", out["kexec_cmdline"])

    def test_1793_bytes_offloads_on_kexec_and_round_trips(self):
        attrs = self._base_attrs()
        empty_len = len(self._expected_full_cmdline(attrs))
        attrs["fstestexc"] = "generic/010,generic/020"
        attrs["orig_cmdline"] = "b3JpZ2luYWw="
        rem = 1793 - len(self._expected_full_cmdline(attrs))
        attrs["fstestset"] = "generic/001," + "b" * (rem - len("generic/001,"))
        self.assertEqual(len(self._expected_full_cmdline(attrs)), 1793)

        out = self._run_load_kernel(attrs)
        cmdline = out["kexec_cmdline"]
        self.assertIn("fstestcfg=ext4/4k", cmdline)
        self.assertIn("fstestargs=file", cmdline)
        self.assertIn("fstestset=-g,needs-newer-appliance", cmdline)
        self.assertNotIn("fstestexc=", cmdline)
        self.assertNotIn("orig_cmdline=", cmdline)
        self.assertLessEqual(len(cmdline), 1792)
        self.assertTrue(out["args_before_do_kexec"])
        self.assertIsNotNone(out["args_text"])

        # Round-trip through boot_utils reader.
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            p_cmd = t / "cmdline"
            p_args = t / "test-args"
            p_cmd.write_text(cmdline + "\n", encoding="utf-8")
            p_args.write_text(out["args_text"], encoding="utf-8")
            script = (
                f'set -e\n. "{BOOT_UTILS}"\n'
                f'BOOT_PROC_CMDLINE="{p_cmd}"\n'
                'FSTESTSET=$(parse fstestset | sed -e "s/,/ /g")\n'
                'FSTESTEXC=$(parse fstestexc | sed -e "s/,/ /g")\n'
                'ORIG_CMDLINE=$(parse orig_cmdline)\n'
                'FSTESTARGS=$(parse fstestargs)\n'
                f'load_test_args_file "{p_args}"\n'
                'printf "%s\\n%s\\n%s\\n" "$FSTESTSET" "$FSTESTEXC" "$ORIG_CMDLINE"\n'
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True, check=True)
            lines = res.stdout.splitlines()
            self.assertEqual(lines[0], attrs["fstestset"].replace(",", " "))
            self.assertEqual(lines[1], "generic/010 generic/020")
            self.assertEqual(lines[2], "b3JpZ2luYWw=")

    def test_deb_path_threshold_1792_vs_1793(self):
        # 1792 bytes -> kept in GRUB_CMDLINE_LINUX, no test-args
        attrs = self._base_attrs(kexec="gs://bkt/kernel.deb")
        pad_len = 1792 - len(self._expected_full_cmdline(attrs))
        attrs["fstestset"] = "c" * pad_len
        out_fit = self._run_load_kernel(attrs)
        self.assertTrue(out_fit["rebooted"])
        self.assertIsNone(out_fit["args_text"])
        self.assertIn(f"fstestset={attrs['fstestset']}", out_fit["grub_text"])
        self.assertNotIn("fstestargs=file", out_fit["grub_text"])

        # 1793 bytes -> offloaded to test-args, GRUB gets marker + placeholder
        attrs["fstestset"] = "c" * (pad_len + 1)
        out_over = self._run_load_kernel(attrs)
        self.assertTrue(out_over["rebooted"])
        self.assertIsNotNone(out_over["args_text"])
        self.assertIn("fstestcfg=ext4/4k", out_over["grub_text"])
        self.assertIn("fstestargs=file", out_over["grub_text"])
        self.assertIn("fstestset=-g,needs-newer-appliance", out_over["grub_text"])
        self.assertNotIn("orig_cmdline=", out_over["grub_text"])
        self.assertIn(f"fstestset={attrs['fstestset']}", out_over["args_text"])

    def test_still_over_limit_after_offload_logs_warning(self):
        attrs = self._base_attrs()
        attrs["kopt"] = "x=" + "z" * 1850
        attrs["fstestset"] = "generic/001"
        out = self._run_load_kernel(attrs)
        self.assertIsNotNone(out["args_text"])
        self.assertIn("still", out["log_text"])
        self.assertIn("after offloading test args", out["log_text"])
        self.assertIn("fstestargs=file", out["kexec_cmdline"])


def build_client_env(tmp: Path) -> dict[str, object]:
    """Create a hermetic environment with a recording gcloud stub and dummy KVM files."""
    fake_bin = tmp / "bin"
    fake_bin.mkdir(parents=True, exist_ok=True)
    capture_path = tmp / "gcloud-capture.json"
    make_executable(
        fake_bin / "gcloud",
        f'#!/usr/bin/env python3\n'
        f'import json, os, sys\n'
        f'argv = sys.argv[1:]\n'
        f'rec = {{"argv": argv, "files": {{}}}}\n'
        f'for i, a in enumerate(argv):\n'
        f'    if a == "--metadata-from-file" and i + 1 < len(argv):\n'
        f'        for entry in argv[i + 1].split(","):\n'
        f'            k, p = entry.split("=", 1)\n'
        f'            with open(p, "r", encoding="utf-8") as fh:\n'
        f'                rec["files"][k] = {{"path": p, "content": fh.read()}}\n'
        f'with open({str(capture_path)!r}, "w", encoding="utf-8") as out:\n'
        f'    json.dump(rec, out)\n'
        f'sys.exit(0)\n',
    )

    dummy_file = tmp / "dummy-file"
    dummy_file.write_text("dummy\n", encoding="utf-8")

    machtype_file = tmp / "machtype"
    machtype_file.write_text("e2-standard-2\tus-central1-c\t2\t8.00\n", encoding="utf-8")

    fake_home = tmp / "home"
    cfg_dir = fake_home / ".config"
    cfg_dir.mkdir(parents=True)
    (cfg_dir / "gce-xfstests").write_text(
        "GS_BUCKET=test-bucket\n"
        "GCE_PROJECT=testproj\n"
        "GCE_ZONE=us-central1-c\n"
        "GCE_KERNEL=gs://test-bucket/bzImage\n"
        f"GCE_MACHTYPE_FILE={machtype_file}\n",
        encoding="utf-8",
    )
    (cfg_dir / "kvm-xfstests").write_text(
        f"KERNEL={dummy_file}\n"
        f"ROOT_FS={dummy_file}\n",
        encoding="utf-8",
    )

    env = os.environ.copy()
    env.update({
        "HOME": str(fake_home),
        "PATH": f"{fake_bin}:{env.get('PATH', '')}",
        "GCE_XFSTESTS_DIR": str(RUN_FSTESTS),
        "KVM_XFSTESTS_DIR": str(RUN_FSTESTS),
        "SKIP_GS_CONFIG_UPDATE": "yes",
        "GCE_NO_NETWORK_PROBES": "yes",
    })
    env.pop("XFSTESTS_CONFIG", None)
    return {
        "env": env,
        "dummy": dummy_file,
        "capture": capture_path,
        "fake_bin": fake_bin,
        "fake_home": fake_home,
    }


class GceMetadataAndLimitsTests(unittest.TestCase):
    """Verify --metadata-from-file, duplicate orig_cmdline removal, and size limits."""

    def _parse_metadata_flag(self, argv: list[str]) -> list[tuple[str, str]]:
        idx = argv.index("--metadata")
        raw = argv[idx + 1]
        self.assertTrue(raw.startswith("^ ^"), f"unexpected --metadata format: {raw[:40]!r}")
        pairs = []
        for tok in raw[3:].split():
            k, v = tok.split("=", 1)
            pairs.append((k, v))
        return pairs

    def test_short_gce_run_keeps_inline_metadata_and_single_orig_cmdline(self):
        with tempfile.TemporaryDirectory() as tmp:
            ctx = build_client_env(Path(tmp))
            res = subprocess.run(
                [
                    str(RUN_FSTESTS / "gce-xfstests"),
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "--machtype", "e2-standard-2",
                    "-c", "ext4/4k",
                    "-X", "generic/002",
                    "generic/001",
                ],
                env=ctx["env"],
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            rec = json.loads(ctx["capture"].read_text(encoding="utf-8"))
            argv = rec["argv"]
            self.assertNotIn("--metadata-from-file", argv)
            pairs = self._parse_metadata_flag(argv)
            keys = [k for k, _ in pairs]
            self.assertEqual(keys.count("orig_cmdline"), 1, f"duplicate orig_cmdline: {keys}")
            kv = dict(pairs)
            self.assertEqual(kv["fstestset"], "generic/001")
            self.assertEqual(kv["fstestexc"], "generic/002")
            self.assertEqual(kv["fstestcfg"], "ext4/4k")

    def test_long_gce_run_uses_metadata_from_file_and_cleans_up(self):
        with tempfile.TemporaryDirectory() as tmp:
            ctx = build_client_env(Path(tmp))
            tests = [f"generic/{i:03d}" for i in range(1, 351)]
            res = subprocess.run(
                [
                    str(RUN_FSTESTS / "gce-xfstests"),
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "--machtype", "e2-standard-2",
                    "-c", "ext4/4k",
                    "-X", "generic/901",
                    "-X", "generic/902",
                    *tests,
                ],
                env=ctx["env"],
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            rec = json.loads(ctx["capture"].read_text(encoding="utf-8"))
            argv = rec["argv"]
            self.assertIn("--metadata-from-file", argv)
            pairs = self._parse_metadata_flag(argv)
            inline_keys = {k for k, _ in pairs}
            self.assertIn("fstestcfg", inline_keys)
            for moved in ("fstestset", "fstestexc", "orig_cmdline"):
                self.assertNotIn(moved, inline_keys, f"{moved} must not appear in both flags")
                self.assertIn(moved, rec["files"])

            self.assertEqual(rec["files"]["fstestset"]["content"], ",".join(tests))
            self.assertEqual(rec["files"]["fstestexc"]["content"], "generic/901,generic/902")
            decoded = base64.b64decode(rec["files"]["orig_cmdline"]["content"]).decode("utf-8")
            self.assertIn("generic/350", decoded)

            # Temporary files and directory must be cleaned up after exit.
            for moved in ("fstestset", "fstestexc", "orig_cmdline"):
                p = Path(rec["files"][moved]["path"])
                self.assertFalse(p.exists(), f"temp file leaked: {p}")
                self.assertFalse(p.parent.exists(), f"temp dir leaked: {p.parent}")

    def test_parse_cli_rejects_oversize_test_and_exclude_sets(self):
        with tempfile.TemporaryDirectory() as tmp:
            ctx = build_client_env(Path(tmp))
            # 5100 * 13 = 66300 > 65536 bytes
            too_many = [f"generic/{i:04d}" for i in range(1, 5101)]
            res_set = subprocess.run(
                [
                    str(RUN_FSTESTS / "gce-xfstests"),
                    "--no-action",
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "--machtype", "e2-standard-2",
                    "-c", "ext4/4k",
                    *too_many,
                ],
                env=ctx["env"],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res_set.returncode, 0)
            self.assertIn("Test set too long", res_set.stderr)

            exc_args = []
            for tname in too_many:
                exc_args.extend(["-X", tname])
            res_exc = subprocess.run(
                [
                    str(RUN_FSTESTS / "gce-xfstests"),
                    "--no-action",
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "--machtype", "e2-standard-2",
                    "-c", "ext4/4k",
                    *exc_args,
                    "generic/001",
                ],
                env=ctx["env"],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res_exc.returncode, 0)
            self.assertIn("Exclude test set too long", res_exc.stderr)


class TestListOptionTests(unittest.TestCase):
    """Verify --test-list parsing, validation, deduplication, and completion."""

    def _gce_no_action(self, ctx: dict[str, object], *args: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            [
                str(RUN_FSTESTS / "gce-xfstests"),
                "--no-action",
                "--skip-kernel-arch-probe",
                "--kernel", "gs://test-bucket/bzImage",
                "--machtype", "e2-standard-2",
                *args,
            ],
            env=ctx["env"],
            capture_output=True,
            text=True,
        )

    def _kvm_no_action(self, ctx: dict[str, object], *args: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            [
                str(RUN_FSTESTS / "kvm-xfstests"),
                "--no-action",
                "--kernel", str(ctx["dummy"]),
                "--skip-kernel-arch-probe",
                "-I", str(ctx["dummy"]),
                *args,
            ],
            env=ctx["env"],
            capture_output=True,
            text=True,
        )

    def test_comments_commas_duplicates_and_combining(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ctx = build_client_env(t)
            f1 = t / "list1.txt"
            f1.write_text(
                "# header comment\n"
                "\n"
                "generic/001, generic/002 # inline comment\r\n"
                "ext4/001  generic/001\n",
                encoding="utf-8",
            )
            f2 = t / "list2.txt"
            f2.write_text("ext4/001,xfs/003,\n", encoding="utf-8")

            res_gce = self._gce_no_action(
                ctx,
                "-c", "ext4/4k",
                "-g", "quick",
                "-x", "deprecated",
                "--test-list", str(f1),
                "--test-list", str(f2),
                "generic/010",
            )
            self.assertEqual(res_gce.returncode, 0, res_gce.stdout + res_gce.stderr)
            self.assertIn(
                "fstestset=-g,quick,-x,deprecated,generic/010,generic/001,generic/002,ext4/001,xfs/003",
                res_gce.stdout,
            )

            res_kvm = self._kvm_no_action(
                ctx,
                "-c", "ext4/4k",
                "--test-list", str(f1),
            )
            self.assertEqual(res_kvm.returncode, 0, res_kvm.stdout + res_kvm.stderr)
            self.assertIn("fstestset=generic/001,generic/002,ext4/001", res_kvm.stdout)

    def test_blktests_after_test_list_option(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ctx = build_client_env(t)
            bf = t / "blk.txt"
            bf.write_text("block/001 nvmeof-mp/002\n", encoding="utf-8")
            res = self._gce_no_action(ctx, "--test-list", str(bf), "--blktests")
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            self.assertIn("fstestset=block/001,nvmeof-mp/002", res.stdout)

    def test_invalid_entries_report_file_and_line(self):
        bad_cases = [
            ("generic/001\n-g\n", 2),
            ("generic/001\n\nquick\n", 3),
            ("generic/*\n", 1),
            ("xfs/???\n", 1),
            ("bogus/001\n", 1),
            ("ext4foo/001\n", 1),
            ("generic/..\n", 1),
            ("generic/001/extra\n", 1),
        ]
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ctx = build_client_env(t)
            for idx, (content, lineno) in enumerate(bad_cases):
                with self.subTest(content=content.strip()):
                    p = t / f"bad-{idx}.txt"
                    p.write_text(content, encoding="utf-8")
                    res = self._gce_no_action(ctx, "-c", "ext4/4k", "--test-list", str(p))
                    self.assertNotEqual(res.returncode, 0)
                    self.assertIn(f"{p}:{lineno}", res.stderr)

    def test_missing_empty_directory_and_oversize_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ctx = build_client_env(t)

            res_missing = self._gce_no_action(ctx, "-c", "ext4/4k", "--test-list", str(t / "nope.txt"))
            self.assertNotEqual(res_missing.returncode, 0)
            self.assertIn("not found", res_missing.stderr)

            empty = t / "empty.txt"
            empty.write_text("# only comments\n   \n", encoding="utf-8")
            res_empty = self._gce_no_action(ctx, "-c", "ext4/4k", "--test-list", str(empty))
            self.assertNotEqual(res_empty.returncode, 0)
            self.assertIn("contains no tests", res_empty.stderr)

            res_dir = self._gce_no_action(ctx, "-c", "ext4/4k", "--test-list", str(t))
            self.assertNotEqual(res_dir.returncode, 0)
            self.assertIn("directory", res_dir.stderr)

            huge = t / "huge.txt"
            huge.write_text(
                "\n".join(f"generic/{i:04d}" for i in range(1, 5101)) + "\n",
                encoding="utf-8",
            )
            res_huge = self._gce_no_action(ctx, "-c", "ext4/4k", "--test-list", str(huge))
            self.assertNotEqual(res_huge.returncode, 0)
            self.assertIn("Test list too long", res_huge.stderr)

    def test_long_test_list_triggers_gce_metadata_from_file_with_short_orig_cmdline(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ctx = build_client_env(t)
            big = t / "big.txt"
            tests = [f"generic/{i:04d}" for i in range(1, 801)]
            big.write_text("\n".join(tests) + "\n", encoding="utf-8")

            res = subprocess.run(
                [
                    str(RUN_FSTESTS / "gce-xfstests"),
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "--machtype", "e2-standard-2",
                    "-c", "ext4/4k",
                    "--test-list", str(big),
                ],
                env=ctx["env"],
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            rec = json.loads(ctx["capture"].read_text(encoding="utf-8"))
            self.assertIn("--metadata-from-file", rec["argv"])
            self.assertEqual(rec["files"]["fstestset"]["content"], ",".join(tests))
            decoded = base64.b64decode(rec["files"]["orig_cmdline"]["content"]).decode("utf-8")
            self.assertIn(f"--test-list {big}", decoded)
            self.assertNotIn("generic/0800", decoded)

    def test_bash_completion_for_test_list(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            (t / "my-tests.txt").write_text("generic/001\n", encoding="utf-8")
            bash = (
                f'cd "{t}"\n'
                f'source "{RUN_FSTESTS / "bash-completion"}"\n'
                'COMP_WORDS=(gce-xfstests --test-list my-)\n'
                'COMP_CWORD=2\n'
                'COMPREPLY=()\n'
                '_xfstests_bld_completions 2>/dev/null\n'
                'printf "%s\\n" "${COMPREPLY[@]}"\n'
            )
            res = subprocess.run(["bash", "-c", bash], capture_output=True, text=True, check=True)
            self.assertEqual(res.stdout.splitlines(), ["my-tests.txt"])


class LtmTestListRequestTests(unittest.TestCase):
    """Verify gce-xfstests ltm serializes options.test_list and enforces LTM path rules."""

    def _setup_ltm_env(self, tmp: Path) -> tuple[Path, Path, Path, dict[str, str]]:
        fake_run = tmp / "run-fstests"
        fake_run.mkdir()
        for entry in ("gce-xfstests", "config.common", "config.gce", "util"):
            os.symlink(RUN_FSTESTS / entry, fake_run / entry)
        os.symlink(REPO_ROOT / "test-appliance", tmp / "test-appliance")

        capture_file = tmp / "ltm-req.json"
        capture_meta = tmp / "ltm-meta.json"
        fake_curl = tmp / "fake-curl"
        make_executable(
            fake_curl,
            f'#!/usr/bin/env python3\n'
            f'import json, os, sys\n'
            f'argv = sys.argv[1:]\n'
            f'url = argv[-1]\n'
            f'data = ""\n'
            f'data_from_file = None\n'
            f'for i, a in enumerate(argv):\n'
            f'    if a == "-d" and i + 1 < len(argv):\n'
            f'        val = argv[i + 1]\n'
            f'        if val.startswith("@"):\n'
            f'            data_from_file = val[1:]\n'
            f'            with open(data_from_file, "r", encoding="utf-8") as fh:\n'
            f'                data = fh.read()\n'
            f'        else:\n'
            f'            data = val\n'
            f'if url.endswith("/login"):\n'
            f'    print(json.dumps({{"status": True, "msg": "ok"}}))\n'
            f'else:\n'
            f'    with open({str(capture_file)!r}, "w", encoding="utf-8") as fh:\n'
            f'        fh.write(data)\n'
            f'    with open({str(capture_meta)!r}, "w", encoding="utf-8") as fh:\n'
            f'        json.dump({{"data_from_file": data_from_file}}, fh)\n'
            f'    print(json.dumps({{"status": True, "testID": "20261207000000", "msg": "Launching tests"}}))\n',
        )

        # Fake LTM instance, cert, and cookie so login is skipped cleanly.
        cert_file = fake_run / ".gce_xfstests_cert_testproj.pem"
        cert_file.write_text("DUMMY CERT\n", encoding="utf-8")
        (fake_run / ".ltm_instance_testproj").write_text(
            'GCE_LTM_EXT_IP=127.0.0.1\n'
            f'GCE_LTM_SERVER_CERT="{cert_file}"\n',
            encoding="utf-8",
        )
        (fake_run / ".ltm_cookie_testproj").write_text(
            "a.testproj.gce-xfstests\tFALSE\t/\tTRUE\t0\tsession\tval\n",
            encoding="utf-8",
        )

        fake_bin = tmp / "bin"
        fake_bin.mkdir()
        make_executable(fake_bin / "gcloud", "#!/bin/bash\nexit 0\n")

        fake_home = tmp / "home"
        cfg_dir = fake_home / ".config"
        cfg_dir.mkdir(parents=True)
        (cfg_dir / "gce-xfstests").write_text(
            "GS_BUCKET=test-bucket\n"
            "GCE_PROJECT=testproj\n"
            "GCE_ZONE=us-central1-c\n"
            "GCE_KERNEL=gs://test-bucket/bzImage\n"
            f"GCE_CURL={fake_curl}\n",
            encoding="utf-8",
        )

        env = os.environ.copy()
        env.update({
            "HOME": str(fake_home),
            "PATH": f"{fake_bin}:{env.get('PATH', '')}",
            "GCE_XFSTESTS_DIR": str(fake_run),
            "SKIP_GS_CONFIG_UPDATE": "yes",
            "GCE_NO_NETWORK_PROBES": "yes",
        })
        env.pop("XFSTESTS_CONFIG", None)
        return fake_run, capture_file, capture_meta, env

    def test_ltm_request_includes_test_list_and_omits_when_unused(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            fake_run, capture_file, capture_meta, env = self._setup_ltm_env(t)
            tl = t / "failed.txt"
            tl.write_text("# comment\ngeneric/001, ext4/002\ngeneric/001\n", encoding="utf-8")

            res = subprocess.run(
                [
                    str(fake_run / "gce-xfstests"),
                    "ltm",
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "-c", "ext4/4k",
                    "--test-list", str(tl),
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            payload = json.loads(capture_file.read_text(encoding="utf-8"))
            self.assertEqual(payload["options"]["test_list"], ["generic/001", "ext4/002"])
            decoded = base64.b64decode(payload["orig_cmdline"]).decode("utf-8")
            self.assertIn(f"--test-list {tl}", decoded)

            # Without --test-list, options.test_list must be absent.
            capture_file.unlink()
            res2 = subprocess.run(
                [
                    str(fake_run / "gce-xfstests"),
                    "ltm",
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "-c", "ext4/4k",
                    "generic/001",
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res2.returncode, 0, res2.stdout + res2.stderr)
            payload2 = json.loads(capture_file.read_text(encoding="utf-8"))
            self.assertNotIn("test_list", payload2.get("options", {}))

    def test_ltm_rejects_whitespace_in_test_list_path(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            fake_run, _, _, env = self._setup_ltm_env(t)
            bad = t / "my failed tests.txt"
            bad.write_text("generic/001\n", encoding="utf-8")

            res = subprocess.run(
                [
                    str(fake_run / "gce-xfstests"),
                    "ltm",
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "-c", "ext4/4k",
                    "--test-list", str(bad),
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("whitespace", res.stderr)

    def test_ltm_large_test_list_uses_data_file_and_cleans_up(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            fake_run, capture_file, capture_meta, env = self._setup_ltm_env(t)
            # 5000 entries -> ~65000 bytes comma-joined, ~75000 bytes JSON array (> 65536).
            names = [f"generic/{i:04d}" for i in range(1, 5001)]
            big = t / "big.txt"
            big.write_text("\n".join(names) + "\n", encoding="utf-8")

            res = subprocess.run(
                [
                    str(fake_run / "gce-xfstests"),
                    "ltm",
                    "--skip-kernel-arch-probe",
                    "--kernel", "gs://test-bucket/bzImage",
                    "-c", "ext4/4k",
                    "--test-list", str(big),
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            meta = json.loads(capture_meta.read_text(encoding="utf-8"))
            self.assertIsNotNone(meta["data_from_file"])
            self.assertFalse(Path(meta["data_from_file"]).exists(), "payload temp file leaked")
            payload = json.loads(capture_file.read_text(encoding="utf-8"))
            self.assertEqual(payload["options"]["test_list"], names)


class ResultsSummaryShortenTests(unittest.TestCase):
    """Verify gen_results_summary shortens long FSTESTSET/FSTESTEXC in text trailers."""

    def test_short_unchanged_and_long_shortened_preserving_xml(self):
        sys.path.insert(0, str(DIST_PACKAGES))
        try:
            import gen_results_summary
            from junitparser import JUnitXml, Property, TestCase, TestSuite
        finally:
            if sys.path and sys.path[0] == str(DIST_PACKAGES):
                sys.path.pop(0)

        short_val = "generic/001 generic/002 generic/003"
        self.assertEqual(gen_results_summary.shorten_property_list(short_val), short_val)

        long_tests = [f"generic/{i:03d}" for i in range(1, 201)]
        long_val = " ".join(long_tests)
        self.assertGreater(len(long_val), gen_results_summary.MAX_PROPERTY_LINE_LEN)
        shortened = gen_results_summary.shorten_property_list(long_val)
        self.assertEqual(
            shortened,
            "generic/001 generic/002 generic/003 generic/004 generic/005 ... (195 more, 200 total)",
        )

        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            cfg_dir = t / "ext4" / "results-4k"
            cfg_dir.mkdir(parents=True)
            ts = TestSuite("xfstests")
            ts.hostname = "test-vm"
            ts.timestamp = "2026-12-07T00:00:00+0000"
            ts.add_property("TESTCFG", "ext4/4k")
            ts.add_property("FSTESTSET", long_val)
            ts.add_property("FSTESTEXC", long_val)
            tc = TestCase("generic/001", "xfstests.global", 1.0)
            ts.add_testcase(tc)
            ts.write(str(cfg_dir / "results.xml"))

            report_path = t / "report"
            merged_path = t / "merged.xml"
            gen_results_summary.gen_results_summary(
                str(t),
                output_fn=str(report_path),
                merge_fn=str(merged_path),
            )
            rep = report_path.read_text(encoding="utf-8")
            self.assertIn(f"FSTESTSET: {shortened}", rep)
            self.assertIn(f"FSTESTEXC: {shortened}", rep)
            self.assertNotIn("generic/200", rep)

            # Merged XML retains the full unshortened property.
            merged = JUnitXml.fromfile(str(merged_path))
            merged_suite = next(iter(merged))
            props = {p.name: p.value for p in merged_suite.properties()}
            self.assertEqual(props["FSTESTSET"], long_val)


class KvmUploadDiskTests(unittest.TestCase):
    """Verify kvm-xfstests /dev/vdh test-args transport and 1792-byte threshold."""

    def _setup_kvm_env(self, tmp: Path, root_dev: str = "/dev/vda") -> dict[str, object]:
        ctx = build_client_env(tmp)
        capture_path = tmp / "qemu-capture.json"
        make_executable(
            ctx["fake_bin"] / "qemu-system-x86_64",
            f'#!/usr/bin/env python3\n'
            f'import json, os, sys, tarfile, tempfile\n'
            f'argv = sys.argv[1:]\n'
            f'append_val = ""\n'
            f'vdh_path = None\n'
            f'for i, a in enumerate(argv):\n'
            f'    if a == "--append" and i + 1 < len(argv):\n'
            f'        append_val = argv[i + 1]\n'
            f'    elif a == "-drive" and i + 1 < len(argv):\n'
            f'        spec = argv[i + 1]\n'
            f'        for part in spec.split(","):\n'
            f'            if part.startswith("file="):\n'
            f'                p = part[5:]\n'
            f'                if p.endswith("/kvm-vdh"):\n'
            f'                    vdh_path = p\n'
            f'members = []\n'
            f'test_args = None\n'
            f'if vdh_path and os.path.exists(vdh_path):\n'
            f'    with tarfile.open(vdh_path, "r:") as tf:\n'
            f'        members = tf.getnames()\n'
            f'        if "test-args" in members:\n'
            f'            test_args = tf.extractfile("test-args").read().decode("utf-8")\n'
            f'    # Mimic appliance replacing /dev/vdh with /tmp/retdir tar before exit.\n'
            f'    with tempfile.TemporaryDirectory() as retdir:\n'
            f'        with open(os.path.join(retdir, "exit_code"), "w", encoding="utf-8") as ef:\n'
            f'            ef.write("0\\n")\n'
            f'        with tarfile.open(vdh_path, "w:") as out_tf:\n'
            f'            out_tf.add(retdir, arcname=".")\n'
            f'with open({str(capture_path)!r}, "w", encoding="utf-8") as out:\n'
            f'    json.dump({{"argv": argv, "append": append_val, "vdh_members": members, "test_args": test_args}}, out)\n'
            f'sys.exit(0)\n',
        )

        disks_dir = tmp / "disks"
        disks_dir.mkdir()
        disk_cfg = []
        for name in ("VDB", "VDC", "VDD", "VDE", "VDF", "VDG", "VDI", "VDJ"):
            dp = disks_dir / name.lower()
            with open(dp, "wb") as fh:
                os.ftruncate(fh.fileno(), 8 * 1024 * 1024 * 1024)
            disk_cfg.append(f"{name}={dp}")

        virtfs_dir = tmp / "virtfs"
        virtfs_dir.mkdir()
        cfg = (
            f"KERNEL={ctx['dummy']}\n"
            f"ROOT_FS={ctx['dummy']}\n"
            f"ROOT_DEV={root_dev}\n"
            f"SKIP_LOG=yes\n"
            f"VIRTFS_PATH={virtfs_dir}\n"
            + "\n".join(disk_cfg)
            + "\n"
        )
        (ctx["fake_home"] / ".config" / "kvm-xfstests").write_text(cfg, encoding="utf-8")
        ctx["qemu_capture"] = capture_path
        return ctx

    def _run_kvm(self, ctx: dict[str, object], *args: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            [
                str(RUN_FSTESTS / "kvm-xfstests"),
                "--kernel", str(ctx["dummy"]),
                "--skip-kernel-arch-probe",
                "-I", str(ctx["dummy"]),
                *args,
            ],
            env=ctx["env"],
            capture_output=True,
            text=True,
        )

    def test_short_run_unchanged_and_no_test_args_on_vdh(self):
        with tempfile.TemporaryDirectory() as tmp:
            ctx = self._setup_kvm_env(Path(tmp))
            res = self._run_kvm(ctx, "-c", "ext4/4k", "-X", "generic/002", "generic/001")
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            rec = json.loads(ctx["qemu_capture"].read_text(encoding="utf-8"))
            tokens = rec["append"].split()
            self.assertIn("fstestapi=1.5", tokens)
            self.assertIn("fstestset=generic/001", tokens)
            self.assertIn("fstestexc=generic/002", tokens)
            self.assertTrue(any(tok.startswith("orig_cmdline=") for tok in tokens))
            self.assertNotIn("fstestargs=file", tokens)
            self.assertNotIn("fstestset=-g,needs-newer-appliance", tokens)
            self.assertEqual(rec["vdh_members"], [])
            self.assertIsNone(rec["test_args"])

    def test_exact_1792_vs_1793_byte_threshold(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ctx = self._setup_kvm_env(t, root_dev="/dev/vda")
            cfg_path = ctx["fake_home"] / ".config" / "kvm-xfstests"
            orig_cfg = cfg_path.read_text(encoding="utf-8")

            res0 = self._run_kvm(ctx, "-c", "ext4/4k", "-X", "generic/002", "generic/001")
            self.assertEqual(res0.returncode, 0, res0.stdout + res0.stderr)
            base_len = len(json.loads(ctx["qemu_capture"].read_text(encoding="utf-8"))["append"].encode("utf-8"))
            self.assertLess(base_len, 1792)

            # Exactly 1792 bytes: must stay completely unchanged.
            pad_1792 = "/dev/vda" + ("x" * (1792 - base_len))
            cfg_path.write_text(orig_cfg.replace("ROOT_DEV=/dev/vda\n", f"ROOT_DEV={pad_1792}\n"), encoding="utf-8")
            res_ok = self._run_kvm(ctx, "-c", "ext4/4k", "-X", "generic/002", "generic/001")
            self.assertEqual(res_ok.returncode, 0, res_ok.stdout + res_ok.stderr)
            rec_ok = json.loads(ctx["qemu_capture"].read_text(encoding="utf-8"))
            self.assertEqual(len(rec_ok["append"].encode("utf-8")), 1792)
            self.assertIn("fstestapi=1.5", rec_ok["append"].split())
            self.assertNotIn("fstestargs=file", rec_ok["append"].split())
            self.assertEqual(rec_ok["vdh_members"], [])

            # 1793 bytes: must offload to test-args on /dev/vdh and bump fstestapi=1.6.
            pad_1793 = "/dev/vda" + ("x" * (1793 - base_len))
            cfg_path.write_text(orig_cfg.replace("ROOT_DEV=/dev/vda\n", f"ROOT_DEV={pad_1793}\n"), encoding="utf-8")
            res_over = self._run_kvm(ctx, "-c", "ext4/4k", "-X", "generic/002", "generic/001")
            self.assertEqual(res_over.returncode, 0, res_over.stdout + res_over.stderr)
            rec_over = json.loads(ctx["qemu_capture"].read_text(encoding="utf-8"))
            tokens = rec_over["append"].split()
            self.assertLessEqual(len(rec_over["append"].encode("utf-8")), 1792)
            self.assertIn("fstestapi=1.6", tokens)
            self.assertNotIn("fstestapi=1.5", tokens)
            self.assertIn("fstestcfg=ext4/4k", tokens)
            self.assertIn("fstestset=-g,needs-newer-appliance", tokens)
            self.assertIn("fstestargs=file", tokens)
            self.assertFalse(any(tok.startswith("fstestexc=") for tok in tokens))
            self.assertFalse(any(tok.startswith("orig_cmdline=") for tok in tokens))
            self.assertEqual(rec_over["vdh_members"], ["test-args"])
            self.assertIn("fstestset=generic/001\n", rec_over["test_args"])
            self.assertIn("fstestexc=generic/002\n", rec_over["test_args"])

    def test_long_test_list_round_trips_through_vdh_and_boot_utils(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ctx = self._setup_kvm_env(t)
            tests = [f"generic/{i:03d}" for i in range(1, 301)]
            tl = t / "tests.txt"
            tl.write_text("\n".join(tests) + "\n", encoding="utf-8")

            # Verify --no-action shows the rewritten --append with marker and API 1.6.
            res_dry = self._run_kvm(
                ctx, "--no-action", "-c", "ext4/4k",
                "-X", "generic/901", "-X", "generic/902",
                "--test-list", str(tl),
            )
            self.assertEqual(res_dry.returncode, 0, res_dry.stdout + res_dry.stderr)
            self.assertIn("fstestapi=1.6", res_dry.stdout)
            self.assertIn("fstestset=-g,needs-newer-appliance", res_dry.stdout)
            self.assertIn("fstestargs=file", res_dry.stdout)
            self.assertNotIn("generic/300", res_dry.stdout)

            # Verify full invocation writes test-args into /dev/vdh and round-trips via boot_utils.
            res = self._run_kvm(
                ctx, "-c", "ext4/4k",
                "-X", "generic/901", "-X", "generic/902",
                "--test-list", str(tl),
            )
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            rec = json.loads(ctx["qemu_capture"].read_text(encoding="utf-8"))
            self.assertLessEqual(len(rec["append"].encode("utf-8")), 1792)
            self.assertEqual(rec["vdh_members"], ["test-args"])
            self.assertIsNotNone(rec["test_args"])

            cmdline_file = t / "cmdline"
            cmdline_file.write_text(rec["append"] + "\n", encoding="utf-8")
            args_file = t / "test-args"
            args_file.write_text(rec["test_args"], encoding="utf-8")
            env_file = t / "test-env"
            bash = (
                "set -e\n"
                f'BOOT_PROC_CMDLINE="{cmdline_file}"\n'
                f'source "{BOOT_UTILS}"\n'
                'FSTESTCFG=$(parse fstestcfg | sed -e "s/,/ /g")\n'
                'FSTESTSET=$(parse fstestset | sed -e "s/,/ /g")\n'
                'FSTESTEXC=$(parse fstestexc | sed -e "s/,/ /g")\n'
                'FSTESTAPI=$(parse fstestapi | sed -e "s/\\./ /g")\n'
                'ORIG_CMDLINE=$(parse orig_cmdline)\n'
                'FSTESTARGS=$(parse fstestargs)\n'
                f'load_test_args_file "{args_file}"\n'
                f'write_test_env "{env_file}"\n'
            )
            rb = subprocess.run(["bash", "-c", bash], capture_output=True, text=True)
            self.assertEqual(rb.returncode, 0, rb.stdout + rb.stderr)
            env_vars = {}
            for line in env_file.read_text(encoding="utf-8").splitlines():
                k, v = line.split("=", 1)
                env_vars[k] = v.strip('"')
            self.assertEqual(env_vars["FSTESTCFG"], "ext4/4k")
            self.assertEqual(env_vars["FSTESTAPI"], "1 6")
            self.assertEqual(env_vars["FSTESTSET"], " ".join(tests))
            self.assertEqual(env_vars["FSTESTEXC"], "generic/901 generic/902")
            decoded_orig = base64.b64decode(env_vars["ORIG_CMDLINE"]).decode("utf-8")
            self.assertIn(f"--test-list {tl}", decoded_orig)

    def test_still_over_limit_after_offload_fails_before_qemu(self):
        with tempfile.TemporaryDirectory() as tmp:
            ctx = self._setup_kvm_env(Path(tmp))
            huge_extra = "foo=" + ("a" * 1800)
            res = self._run_kvm(ctx, "-c", "ext4/4k", "-o", huge_extra, "generic/001")
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("Kernel command line too long", res.stderr)
            self.assertFalse(ctx["qemu_capture"].exists(), "QEMU must not be invoked when cmdline still exceeds limit")


if __name__ == "__main__":
    unittest.main()
