#!/usr/bin/env python3
"""Offline self-test suite for per-config flavor-aware EWMA test-times (#10).

Exercises:
- update_test_times to-check-time (rounding, malformed input, sorting)
- update_test_times merge-ewma (alpha=0.25 EWMA, new tests, untouched seeded
  tests preserved via --results-xml, failed/skipped/pseudo tests excluded,
  multi-pass -C N runs, standalone mode)
- detect_kernel_flavor in gce-funcs (/proc/config.gz, /boot/config-*,
  sysfs/procfs/uname fallbacks, /run/kernel-flavor caching)
- fetch_config_test_times and upload_config_test_times in runtests_utils
  (legacy check-time.tar.gz migration for standard kernels only, KASAN/lockdep
  isolation, CAS --if-generation-match retries on HTTP 412, soak/stress guard)
"""

import gzip
import io
import os
import stat
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
FILES_ROOT = REPO_ROOT / "test-appliance" / "files"
UPDATE_TEST_TIMES = FILES_ROOT / "usr" / "local" / "bin" / "update_test_times"
GCE_FUNCS = FILES_ROOT / "usr" / "local" / "lib" / "gce-funcs"
RUNTESTS_UTILS = FILES_ROOT / "root" / "runtests_utils"
BIN_DIR = FILES_ROOT / "usr" / "local" / "bin"


def extract_bash_func(path: Path, name: str) -> str:
    """Extract a single 'function <name> () { ... }' block from a bash script."""
    lines = path.read_text(encoding="utf-8").splitlines(keepends=True)
    out: list[str] = []
    in_func = False
    for line in lines:
        if not in_func:
            if line.startswith(f"function {name}"):
                in_func = True
                out.append(line)
        else:
            out.append(line)
            if line.rstrip() == "}":
                break
    if not out:
        raise AssertionError(f"function {name} not found in {path}")
    return "".join(out)


def write_results_xml(path: Path, body: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<testsuite name="xfstests" tests="1">\n'
        f"{body}\n"
        "</testsuite>\n",
        encoding="utf-8",
    )


def make_legacy_tar_gz(path: Path, members: dict[str, str]) -> None:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        for name, content in members.items():
            data = content.encode("utf-8")
            info = tarfile.TarInfo(name=name)
            info.size = len(data)
            tf.addfile(info, io.BytesIO(data))
    path.write_bytes(buf.getvalue())


class TestUpdateTestTimesCLI(unittest.TestCase):
    def test_to_check_time_rounds_and_filters(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            src = t / "ext4.4k"
            dst = t / "check.time"
            src.write_text(
                "# comment\n"
                "generic/003 10.50\n"
                "generic/001 3.49\n"
                "generic/002 0.00\n"
                "badline_no_value\n"
                "generic/bad NaN\n"
                "generic/neg -5.0\n"
                "ext4/001 7.75\n",
                encoding="utf-8",
            )
            subprocess.run(
                [sys.executable, str(UPDATE_TEST_TIMES), "to-check-time", str(src), str(dst)],
                check=True,
            )
            self.assertEqual(
                dst.read_text(encoding="utf-8"),
                "ext4/001 8\n"
                "generic/001 3\n"
                "generic/002 0\n"
                "generic/003 11\n",
            )

    def test_merge_ewma_subset_preserves_unrun_and_filters_failures(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            old_f = t / "old"
            check_f = t / "check.time"
            xml_f = t / "results.xml"
            out_f = t / "out"

            # old has floating-point EWMA values.
            old_f.write_text(
                "ext4/001 10.40\n"
                "generic/001 4.00\n"
                "generic/002 20.00\n"
                "generic/003 30.00\n",
                encoding="utf-8",
            )
            # check.time has rounded seeded copies of unrun tests (ext4/001 -> 10)
            # plus newly run tests.
            check_f.write_text(
                "ext4/001 10\n"
                "generic/001 8\n"
                "generic/002 20\n"
                "generic/003 30\n"
                "generic/004 12\n",
                encoding="utf-8",
            )
            # Only generic/001 (pass, 8s), generic/004 (new pass, 12s),
            # generic/002 (failed), generic/003 (skipped), and pseudo-tests ran.
            # ext4/001 did NOT run and MUST remain 10.40 (not decay to 10.30).
            write_results_xml(
                xml_f,
                '  <testcase classname="xfstests.global" name="generic/001" time="8"/>\n'
                '  <testcase classname="xfstests.global" name="generic/002" time="99">'
                '<failure message="bad"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/003" time="1">'
                '<skipped message="notrun"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/004" time="12"/>\n'
                '  <testcase classname="xfstests.global" name="generic/005" time="5">'
                '<error message="crash"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="preempted" time="0"/>\n'
                '  <testcase classname="xfstests.global" name="setup" time="0"/>\n',
            )

            subprocess.run(
                [
                    sys.executable,
                    str(UPDATE_TEST_TIMES),
                    "merge-ewma",
                    "--alpha",
                    "0.25",
                    "--results-xml",
                    str(xml_f),
                    str(old_f),
                    str(check_f),
                    str(out_f),
                ],
                check=True,
            )
            self.assertEqual(
                out_f.read_text(encoding="utf-8"),
                "ext4/001 10.40\n"
                "generic/001 5.00\n"  # 0.75 * 4.00 + 0.25 * 8 = 5.00
                "generic/002 20.00\n"
                "generic/003 30.00\n"
                "generic/004 12.00\n",
            )

    def test_merge_ewma_multi_pass_and_standalone_mode(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            old_f = t / "old"
            check_f = t / "check.time"
            xml_f = t / "results.xml"
            out_f = t / "out"

            old_f.write_text("generic/001 10.00\n", encoding="utf-8")
            check_f.write_text("generic/001 14\n", encoding="utf-8")
            write_results_xml(
                xml_f,
                '  <testcase classname="xfstests.global" name="generic/001" time="14"/>\n'
                '  <testcase classname="xfstests.global" name="generic/001" time="14"/>\n',
            )
            subprocess.run(
                [
                    sys.executable,
                    str(UPDATE_TEST_TIMES),
                    "merge-ewma",
                    "--alpha",
                    "0.25",
                    "--results-xml",
                    str(xml_f),
                    str(old_f),
                    str(check_f),
                    str(out_f),
                ],
                check=True,
            )
            # Pass 1: 0.75*10 + 0.25*14 = 11.00; Pass 2: 0.75*11 + 0.25*14 = 11.75
            self.assertEqual(out_f.read_text(encoding="utf-8"), "generic/001 11.75\n")

            # Standalone mode (no --results-xml) folds check.time directly.
            out2 = t / "out2"
            subprocess.run(
                [
                    sys.executable,
                    str(UPDATE_TEST_TIMES),
                    "merge-ewma",
                    "--alpha",
                    "0.25",
                    str(old_f),
                    str(check_f),
                    str(out2),
                ],
                check=True,
            )
            self.assertEqual(out2.read_text(encoding="utf-8"), "generic/001 11.00\n")


class TestDetectKernelFlavor(unittest.TestCase):
    def _run_detect(self, env_extra: dict[str, str]) -> str:
        fn_src = extract_bash_func(GCE_FUNCS, "detect_kernel_flavor")
        env = os.environ.copy()
        env.update(env_extra)
        res = subprocess.run(
            ["bash", "-c", fn_src + "\ndetect_kernel_flavor\n"],
            env=env,
            capture_output=True,
            text=True,
            check=True,
        )
        return res.stdout.strip()

    def test_proc_config_gz_flavors_and_cache(self):
        cases = [
            ("CONFIG_EXT4_FS=y\n", ""),
            ("CONFIG_KASAN=y\n", "kasan"),
            ("CONFIG_PROVE_LOCKING=y\n", "lockdep"),
            ("CONFIG_LOCKDEP=y\n", "lockdep"),
            ("CONFIG_PROVE_LOCKING=y\nCONFIG_KASAN=y\n", "kasan+lockdep"),
        ]
        for cfg_text, want in cases:
            with tempfile.TemporaryDirectory() as tmp:
                t = Path(tmp)
                run_dir = t / "run"
                run_dir.mkdir()
                cfg_gz = t / "config.gz"
                cfg_gz.write_bytes(gzip.compress(cfg_text.encode("utf-8")))
                got = self._run_detect(
                    {
                        "RUN_DIR": str(run_dir),
                        "PROC_CONFIG_GZ": str(cfg_gz),
                        "BOOT_CONFIG_FILE": str(t / "none"),
                        "SYS_KASAN_DIR": str(t / "none"),
                        "PROC_LOCKDEP": str(t / "none"),
                        "KERNEL_RELEASE": "6.18.0",
                    }
                )
                self.assertEqual(got, want)
                self.assertTrue((run_dir / "kernel-flavor").exists())
                # Verify cached result is reused even after removing config.gz.
                cfg_gz.unlink()
                got_cached = self._run_detect(
                    {
                        "RUN_DIR": str(run_dir),
                        "PROC_CONFIG_GZ": str(cfg_gz),
                        "BOOT_CONFIG_FILE": str(t / "none"),
                        "SYS_KASAN_DIR": str(t / "none"),
                        "PROC_LOCKDEP": str(t / "none"),
                        "KERNEL_RELEASE": "6.18.0-kasan-lockdep",
                    }
                )
                self.assertEqual(got_cached, want)

    def test_fallbacks_when_proc_config_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            run_dir = t / "run"
            run_dir.mkdir()
            boot_cfg = t / "boot.cfg"
            boot_cfg.write_text("CONFIG_KASAN=y\n", encoding="utf-8")
            got = self._run_detect(
                {
                    "RUN_DIR": str(run_dir),
                    "PROC_CONFIG_GZ": str(t / "missing.gz"),
                    "BOOT_CONFIG_FILE": str(boot_cfg),
                    "SYS_KASAN_DIR": str(t / "none"),
                    "PROC_LOCKDEP": str(t / "none"),
                    "KERNEL_RELEASE": "6.18.0",
                }
            )
            self.assertEqual(got, "kasan")

        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            run_dir = t / "run"
            run_dir.mkdir()
            (t / "lockdep").write_text("", encoding="utf-8")
            got = self._run_detect(
                {
                    "RUN_DIR": str(run_dir),
                    "PROC_CONFIG_GZ": str(t / "missing.gz"),
                    "BOOT_CONFIG_FILE": str(t / "missing.cfg"),
                    "SYS_KASAN_DIR": str(t / "none"),
                    "PROC_LOCKDEP": str(t / "lockdep"),
                    "KERNEL_RELEASE": "6.18.0-xfstests-kasan",
                }
            )
            self.assertEqual(got, "kasan+lockdep")


class TestApplianceTestTimesFlow(unittest.TestCase):
    def _run_flow(
        self,
        tmp: Path,
        flavor: str,
        fs: str,
        tc: str,
        bucket_dir: Path,
        results_xml_body: str,
        extra_env: dict[str, str] | None = None,
        fail_first_cas: bool = False,
    ) -> subprocess.CompletedProcess:
        run_dir = tmp / "run"
        run_dir.mkdir(exist_ok=True)
        (run_dir / "kernel-flavor").write_text(flavor + "\n" if flavor else "", encoding="utf-8")
        result_base = tmp / "results" / fs / f"results-{tc}"
        result_base.mkdir(parents=True, exist_ok=True)
        if results_xml_body:
            write_results_xml(result_base / "results.xml", results_xml_body)

        gen_file = tmp / "gen_state"
        cas_fail_marker = tmp / "cas_fail_once"
        if fail_first_cas:
            cas_fail_marker.write_text("1", encoding="utf-8")

        # Build a self-contained bash script with local GCS stubs that model
        # generation preconditions (--if-generation-match).
        script = f"""#!/bin/bash
set -u
export BIN_DIR="{BIN_DIR}"
export RUN_DIR="{run_dir}"
export GS_BUCKET="test-bucket"
export TEST_TIME_TMPDIR="{tmp / 'tt_tmp'}"
BUCKET_DIR="{bucket_dir}"
CAS_FAIL_MARKER="{cas_fail_marker}"

detect_kernel_flavor() {{
    cat "$RUN_DIR/kernel-flavor"
}}

_uri_to_path() {{
    local rel="${{1#gs://test-bucket/}}"
    printf '%s/%s' "$BUCKET_DIR" "$rel"
}}

gcs_object_generation() {{
    local p
    p=$(_uri_to_path "$1")
    if test -f "$p.gen" ; then
        cat "$p.gen"
    elif test -f "$p" ; then
        echo 1
    fi
}}

gcs_cp() {{
    local if_gen=""
    if [[ "${{1:-}}" == --if-generation-match=* ]] ; then
        if_gen="${{1#--if-generation-match=}}"
        shift
    fi
    local src="$1" dst="$2"
    if [[ "$src" == gs://* ]] ; then
        local p
        p=$(_uri_to_path "$src")
        test -f "$p" || return 1
        cp "$p" "$dst"
        return 0
    elif [[ "$dst" == gs://* ]] ; then
        local p cur_gen
        p=$(_uri_to_path "$dst")
        mkdir -p "$(dirname "$p")"
        cur_gen=0
        if test -f "$p.gen" ; then
            cur_gen=$(cat "$p.gen")
        elif test -f "$p" ; then
            cur_gen=1
        fi
        if test -f "$CAS_FAIL_MARKER" ; then
            rm -f "$CAS_FAIL_MARKER"
            # Simulate concurrent VM updating the same object before our write.
            printf 'generic/099 50.00\\n' > "$p"
            echo $((cur_gen + 1)) > "$p.gen"
            echo "ERROR: PreconditionFailed (412)" >&2
            return 1
        fi
        if test -n "$if_gen" -a "$if_gen" != "$cur_gen" ; then
            echo "ERROR: PreconditionFailed (412)" >&2
            return 1
        fi
        cp "$src" "$p"
        echo $((cur_gen + 1)) > "$p.gen"
        return 0
    fi
    return 1
}}

. "{RUNTESTS_UTILS}"
fetch_config_test_times "{fs}" "{tc}" "{result_base}"
cp "{result_base}/check.time" "{tmp}/seeded_check.time" 2>/dev/null || true
upload_config_test_times "{fs}" "{tc}" "{result_base}"
"""
        env = os.environ.copy()
        if extra_env:
            env.update(extra_env)
        res = subprocess.run(
            ["bash", "-c", script],
            env=env,
            capture_output=True,
            text=True,
        )
        if res.returncode != 0:
            self.fail(f"bash exited {res.returncode}\nstdout:\n{res.stdout}\nstderr:\n{res.stderr}")
        return res

    def test_legacy_migration_and_ewma_upload(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            bucket = t / "bucket"
            bucket.mkdir()
            make_legacy_tar_gz(
                bucket / "check-time.tar.gz",
                {"check.time.ext4.4k": "generic/001 4\ngeneric/002 20\n"},
            )
            self._run_flow(
                t,
                flavor="",
                fs="ext4",
                tc="4k",
                bucket_dir=bucket,
                results_xml_body='<testcase classname="xfstests.global" name="generic/001" time="8"/>',
            )
            # Seeded integer check.time came from legacy tarball.
            self.assertEqual(
                (t / "seeded_check.time").read_text(encoding="utf-8"),
                "generic/001 4\ngeneric/002 20\n",
            )
            # Uploaded test-times/ext4.4k migrated generic/002 and EWMA-merged generic/001.
            tt = bucket / "test-times" / "ext4.4k"
            self.assertTrue(tt.exists())
            self.assertEqual(
                tt.read_text(encoding="utf-8"),
                "generic/001 5.00\ngeneric/002 20.00\n",
            )

    def test_kasan_lockdep_isolated_from_legacy_tarball(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            bucket = t / "bucket"
            bucket.mkdir()
            make_legacy_tar_gz(
                bucket / "check-time.tar.gz",
                {"check.time.xfs.64k": "generic/001 4\ngeneric/002 20\n"},
            )
            self._run_flow(
                t,
                flavor="kasan+lockdep",
                fs="xfs",
                tc="64k",
                bucket_dir=bucket,
                results_xml_body='<testcase classname="xfstests.global" name="generic/001" time="25"/>',
            )
            # Must NOT seed non-KASAN timings into KASAN+lockdep run.
            self.assertFalse((t / "seeded_check.time").exists())
            tt = bucket / "test-times" / "xfs.64k.kasan+lockdep"
            self.assertTrue(tt.exists())
            self.assertEqual(tt.read_text(encoding="utf-8"), "generic/001 25.00\n")

    def test_cas_retry_preserves_concurrent_update(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            bucket = t / "bucket"
            (bucket / "test-times").mkdir(parents=True)
            (bucket / "test-times" / "ext4.4k").write_text("generic/001 10.00\n", encoding="utf-8")
            (bucket / "test-times" / "ext4.4k.gen").write_text("5\n", encoding="utf-8")

            self._run_flow(
                t,
                flavor="",
                fs="ext4",
                tc="4k",
                bucket_dir=bucket,
                results_xml_body='<testcase classname="xfstests.global" name="generic/001" time="14"/>',
                fail_first_cas=True,
            )
            # After HTTP 412 retry, re-fetched concurrent update (generic/099 50.00)
            # is preserved alongside our generic/001 measurement.
            self.assertEqual(
                (bucket / "test-times" / "ext4.4k").read_text(encoding="utf-8"),
                "generic/001 14.00\ngeneric/099 50.00\n",
            )

    def test_soak_and_stress_skip_upload(self):
        for env_key, env_val in [("SOAK_DURATION", "30m"), ("FSTESTSTR", "-c,2")]:
            with tempfile.TemporaryDirectory() as tmp:
                t = Path(tmp)
                bucket = t / "bucket"
                bucket.mkdir()
                self._run_flow(
                    t,
                    flavor="",
                    fs="ext4",
                    tc="4k",
                    bucket_dir=bucket,
                    results_xml_body='<testcase classname="xfstests.global" name="generic/001" time="1800"/>',
                    extra_env={env_key: env_val},
                )
                self.assertFalse((bucket / "test-times" / "ext4.4k").exists())


if __name__ == "__main__":
    unittest.main()
