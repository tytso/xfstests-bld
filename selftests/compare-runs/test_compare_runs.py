#!/usr/bin/env python3
"""Offline self-test suite for run-fstests/util/compare-runs."""

import gzip
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tarfile
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
COMPARE_RUNS = RUN_FSTESTS / "util" / "compare-runs"
GCE_XFSTESTS = RUN_FSTESTS / "gce-xfstests"
KVM_XFSTESTS = RUN_FSTESTS / "kvm-xfstests"


def write_text(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")


def write_gz(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(gzip.compress(content.encode("utf-8")))


def make_results_xml(
    cfg: str,
    testcases_xml: str,
    wall_time: int = 100,
    props: dict[str, str] | None = None,
    fstestver: dict[str, str] | None = None,
    hostname: str = "xfstests-host",
) -> str:
    default_props = {
        "CMDLINE": f"-c {cfg} -g auto",
        "FSTESTIMG": "gce-xfstests/xfstests-amd64-20261201",
        "KERNEL": "kernel\t7.4.0-rc4 #9 SMP PREEMPT_DYNAMIC Wed Nov 25 22:12:14 EST 2026 x86_64",
        "FSTESTCFG": cfg,
        "FSTESTSET": "-g auto",
        "FSTESTEXC": "",
        "FSTESTOPT": "aex",
        "MNTOPTS": "",
        "CPUS": "2",
        "MEM": "7680",
        "GCE ZONE": "us-central1-a",
        "MACHINE TYPE": "e2-standard-2",
        "TESTRUNID": "run-1",
        "TESTCFG": cfg,
    }
    if props:
        default_props.update(props)
    ver_map = {
        "xfstests": "v2026.09.22",
        "xfstests-bld": "gce-xfstests-243-ge4b60acc",
        "xfsprogs": "v7.2.0",
    }
    if fstestver:
        ver_map.update(fstestver)
    prop_lines = []
    for k, v in default_props.items():
        if v is None:
            continue
        esc = v.replace("&", "&amp;").replace('"', "&quot;").replace("\t", "&#9;")
        prop_lines.append(f'    <property name="{k}" value="{esc}"/>')
    for comp, ver in ver_map.items():
        esc = f"{comp}\t{ver}".replace("&", "&amp;").replace('"', "&quot;").replace("\t", "&#9;")
        prop_lines.append(f'    <property name="FSTESTVER" value="{esc}"/>')
    return (
        '<?xml version="1.0" encoding="utf-8"?>\n'
        f'<testsuite name="xfstests" tests="1" time="{wall_time}" hostname="{hostname}">\n'
        "  <properties>\n"
        + "\n".join(prop_lines)
        + "\n  </properties>\n"
        + testcases_xml
        + "</testsuite>\n"
    )


def make_fs_config(
    fs: str = "ext4",
    test_dev: str = "/dev/mapper/xt-vdd",
    test_dir: str = "/xt-vdd",
    scratch_dev: str = "/dev/mapper/xt-vdc",
    scratch_mnt: str = "/xt-vdc",
    mkfs_opts: str = "-b 4096",
    mount_opts: str = "-o block_validity",
) -> str:
    return (
        f"FS: {fs}\n"
        f"TEST_DEV: {test_dev}\n"
        f"TEST_DIR: {test_dir}\n"
        f"SCRATCH_DEV: {scratch_dev}\n"
        f"SCRATCH_MNT: {scratch_mnt}\n"
        f"EXT_MKFS_OPTIONS: {mkfs_opts}\n"
        f"EXT_MOUNT_OPTIONS: {mount_opts}\n"
    )


def make_setup_syslog(vdb="5g", vdc="5g", vdd="5g", total="58", pd_gib="100 GiB") -> str:
    return (
        "2026-12-02T00:34:02 root[1536]: "
        f"VDB: {vdb}  VDC: {vdc}  VDD: {vdd}\n"
        "2026-12-02T00:34:02 root[1537]: VDE: 20g  VDF: 20g\n"
        "2026-12-02T00:34:02 root[1538]: VDI: 1g  VDJ: 1g\n"
        f"2026-12-02T00:34:02 root[1539]: Total disk size: {total}\n"
        f"2026-12-02T00:34:09 kernel: sd 0:0:2:0: [sdb] 209715200 512-byte logical blocks: (107 GB/{pd_gib})\n"
    )


def run_cli(*args: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(COMPARE_RUNS), *args],
        capture_output=True,
        text=True,
    )


class TestCompareRunsEngine(unittest.TestCase):
    def _seed_direct_run(
        self,
        root: Path,
        cfg: str = "ext4/4k",
        testcases_xml: str = '  <testcase classname="xfstests.global" name="generic/001" time="10"/>\n',
        wall_time: int = 10,
        props: dict[str, str] | None = None,
        fstestver: dict[str, str] | None = None,
        kconfig: str | None = None,
        syslog: str | None = None,
        fs_config: str | None = None,
        test_dir_usage: str | None = None,
    ) -> Path:
        fs, tc = cfg.split("/", 1)
        cfg_dir = root / fs / f"results-{tc}"
        write_text(
            cfg_dir / "results.xml",
            make_results_xml(cfg, testcases_xml, wall_time=wall_time, props=props, fstestver=fstestver),
        )
        write_text(cfg_dir / "config", fs_config or make_fs_config(fs=fs))
        if kconfig is not None:
            write_gz(root / "config.gz", kconfig)
        if syslog is not None:
            write_text(root / "setup-syslog", syslog)
        if test_dir_usage is not None:
            write_text(cfg_dir / "test-dir-usage", test_dir_usage)
        return root

    def test_metadata_diff_cmdline_kernel_kconfig_versions_lv_and_hardware(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            kcfg_base = "CONFIG_EXT4_FS=y\nCONFIG_LOCKDEP=y\n# CONFIG_KASAN is not set\n"
            # 1) Direct GCE runs differing ONLY in --instance-name / --testrunid -> identical metadata.
            r1 = self._seed_direct_run(
                t / "id1",
                props={
                    "CMDLINE": "--instance-name xfstests-a --testrunid id1 -c ext4/4k -g auto",
                    "TESTRUNID": "id1",
                },
                kconfig=kcfg_base,
                syslog=make_setup_syslog(),
            )
            r2 = self._seed_direct_run(
                t / "id2",
                props={
                    "CMDLINE": "--instance-name xfstests-b --testrunid=id2 -c ext4/4k -g auto",
                    "TESTRUNID": "id2",
                },
                kconfig=kcfg_base,
                syslog=make_setup_syslog(),
            )
            res_same = run_cli(str(r1), str(r2))
            self.assertEqual(res_same.returncode, 0, res_same.stderr)
            self.assertIn("Metadata: identical across both runs", res_same.stdout)
            self.assertIn("Unchanged:", res_same.stdout)
            self.assertIn("KCONFIG", res_same.stdout)

            # 2) Same kernel release, different build + KCONFIG diff + LV/PD/hardware/mkfs/FSTESTVER diffs.
            kcfg_cand = (
                "CONFIG_EXT4_FS=y\n"
                "CONFIG_KASAN=y\n"
                "CONFIG_EXT4_DEBUG=y\n"
                + "".join(f"CONFIG_ZZ_OPT_{i}=y\n" for i in range(10))
            )
            r3 = self._seed_direct_run(
                t / "cand",
                props={
                    "CMDLINE": "--instance-name xfstests-c --gce-disk-spec size=150 -c ext4/4k -g auto",
                    "KERNEL": "kernel\t7.4.0-rc4 #10 SMP PREEMPT_DYNAMIC Thu Nov 26 10:00:00 EST 2026 x86_64",
                    "FSTESTIMG": "gce-xfstests/xfstests-amd64-20261202",
                    "MACHINE TYPE": "n2-standard-4",
                    "CPUS": "4",
                    "GCE ZONE": "us-east5-c",
                    "TESTRUNID": "cand",
                },
                fstestver={"xfstests-bld": "gce-xfstests-245-gabcdef01"},
                kconfig=kcfg_cand,
                syslog=make_setup_syslog(vdb="8g", vdc="10g", vdd="8g", total="69", pd_gib="150 GiB"),
                fs_config=make_fs_config(mkfs_opts="-b 4096 -O inline_data"),
            )
            res_diff = run_cli(str(r1), str(r3))
            self.assertEqual(res_diff.returncode, 0, res_diff.stderr)
            out = res_diff.stdout
            self.assertIn("CMDLINE:", out)
            self.assertIn("--gce-disk-spec size=150", out)
            self.assertIn("KERNEL (same release, different build):", out)
            self.assertNotIn("kernel\t", out)
            self.assertIn("KCONFIG (13 changed):", out)
            # High-priority debug/FS options appear before ZZ_OPT_* in compact preview.
            self.assertIn("+CONFIG_KASAN=y", out)
            self.assertIn("-CONFIG_LOCKDEP=y", out)
            self.assertIn("+CONFIG_EXT4_DEBUG=y", out)
            self.assertIn("use -v for full diff", out)
            self.assertIn("FSTESTIMG:", out)
            self.assertIn("xfstests-bld:", out)
            self.assertIn("(2 unchanged)", out)
            self.assertIn("LV sizes:    VDB: 5g -> 8g, VDC: 5g -> 10g, VDD: 5g -> 8g (total 58g -> 69g)", out)
            self.assertIn("SCRATCH_PD:  100 GiB -> 150 GiB", out)
            self.assertIn("Hardware:", out)
            self.assertIn("mkfs: -b 4096 -> -b 4096 -O inline_data", out)
            self.assertIn("zone: us-central1-a -> us-east5-c", out)

            # Verbose mode prints full KCONFIG diff and all FSTESTVER components.
            res_verb = run_cli("-v", str(r1), str(r3))
            self.assertEqual(res_verb.returncode, 0, res_verb.stderr)
            self.assertIn("+CONFIG_ZZ_OPT_9=y", res_verb.stdout)
            self.assertIn("All FSTESTVER components:", res_verb.stdout)
            self.assertIn("xfsprogs:", res_verb.stdout)

            # 3) Release + arch change.
            r4 = self._seed_direct_run(
                t / "arm",
                props={
                    "KERNEL": "kernel\t6.18.54-xfstests #1 SMP Sun Sep 27 15:19:00 EDT 2026 aarch64",
                },
            )
            res_arch = run_cli(str(r1), str(r4))
            self.assertEqual(res_arch.returncode, 0, res_arch.stderr)
            self.assertIn("KERNEL (release changed; arch x86_64 -> aarch64):", res_arch.stdout)

    def test_flaky_tests_pseudo_tests_and_status_transitions(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            # Baseline: generic/581 passes in 4s; generic/234 flaky(1/5); generic/701 skipped;
            # generic/099 hard fail.
            base_tc = (
                '  <testcase classname="xfstests.global" name="generic/581" time="4"/>\n'
                '  <testcase classname="xfstests.global" name="generic/234" time="5">'
                '<failure message="- output mismatch (see /results/ext4/results-1k/generic/234.out.bad)"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/234" time="5"/>\n'
                '  <testcase classname="xfstests.global" name="generic/234" time="5"/>\n'
                '  <testcase classname="xfstests.global" name="generic/234" time="5"/>\n'
                '  <testcase classname="xfstests.global" name="generic/234" time="5"/>\n'
                '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                '<skipped message="This test requires at least 5GB free on /xt-vdd to run"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/099" time="3">'
                '<failure message="- output mismatch"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="preempted" time="0"/>\n'
            )
            # Candidate: generic/581 fails 4 times and PASSES ON THE 5TH ATTEMPT (must be flaky(4/5), NOT pass!);
            # generic/234 fixed (pass); generic/701 now passes (45s); generic/099 still fails;
            # selftest/005 errored; timeout pseudo-test present.
            cand_tc = (
                '  <testcase classname="xfstests.global" name="generic/581" time="4">'
                '<failure message="- output mismatch (see /results/ext4/results-1k/generic/581.out.bad)"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/581" time="4">'
                '<failure message="- output mismatch"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/581" time="4">'
                '<failure message="- output mismatch"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/581" time="4">'
                '<failure message="- output mismatch"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/581" time="4"/>\n'
                '  <testcase classname="xfstests.global" name="generic/234" time="5"/>\n'
                '  <testcase classname="xfstests.global" name="generic/701" time="45"/>\n'
                '  <testcase classname="xfstests.global" name="generic/099" time="3">'
                '<failure message="- output mismatch"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="selftest/005" time="30">'
                '<error message="Machine rebooted (crash or test timeout)"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="timeout" time="0">'
                '<error message="Test VM timed out"/></testcase>\n'
            )
            r1 = self._seed_direct_run(t / "b", cfg="ext4/1k", testcases_xml=base_tc, wall_time=50)
            r2 = self._seed_direct_run(t / "c", cfg="ext4/1k", testcases_xml=cand_tc, wall_time=150)

            res = run_cli(str(r1), str(r2))
            self.assertEqual(res.returncode, 0, res.stderr)
            out = res.stdout
            # 5th attempt passing must NOT mask 4/5 failures.
            self.assertIn("generic/581", out)
            self.assertIn("pass -> flaky(4/5)", out)
            # Per-attempt mean of generic/581 is 4s vs 4s -> must NOT show as a +16s timing regression.
            self.assertNotIn("time    generic/581", out)
            # Fix and skip->pass reported with reason.
            self.assertIn("generic/234", out)
            self.assertIn("flaky(1/5) -> pass", out)
            self.assertIn("skip (5GB on /xt-vdd) -> pass", out)
            # Newly unskipped generic/701 (0s->45s) must not inflate common-test time or appear as timing delta.
            self.assertNotIn("time    generic/701", out)
            # Pseudo-tests surfaced as config events, never as regular test status lines.
            self.assertIn("event   baseline: 1 VM preempt", out)
            self.assertIn("event   candidate: VM timed out", out)
            self.assertNotIn("status  preempted", out)
            self.assertNotIn("status  timeout", out)
            # Added error test reported.
            self.assertIn("selftest/005", out)
            self.assertIn("- -> error", out)

    def test_space_skips_and_test_dir_probe_alerts(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            base_tc = (
                '  <testcase classname="xfstests.global" name="generic/701" time="0">'
                '<skipped message="This test requires at least 5GB free on /xt-vdd/ovl-mnt to run"/></testcase>\n'
                '  <testcase classname="xfstests.global" name="generic/038" time="0">'
                '<skipped message="This test requires at least 10GB free on /xt-vdc to run"/></testcase>\n'
            )
            cand_tc = (
                '  <testcase classname="xfstests.global" name="generic/701" time="20"/>\n'
                '  <testcase classname="xfstests.global" name="generic/038" time="0">'
                '<skipped message="This test requires at least 10GB free on /xt-vdc to run"/></testcase>\n'
            )
            usage_cand = (
                "1000 generic/001 ok total=8154588 used=200000 avail=7500000\n"
                "1010 generic/701 enospc total=8154588 used=8154588 avail=0\n"
            )
            r1 = self._seed_direct_run(t / "b", cfg="ext4/4k", testcases_xml=base_tc)
            r2 = self._seed_direct_run(
                t / "c", cfg="ext4/4k", testcases_xml=cand_tc, test_dir_usage=usage_cand
            )
            res = run_cli("-v", str(r1), str(r2))
            self.assertEqual(res.returncode, 0, res.stderr)
            out = res.stdout
            self.assertIn("Space skips:   TEST_DIR 1 -> 0; SCRATCH_MNT 1 -> 1", out)
            self.assertIn("** TEST_DIR probe alerts: 1 **", out)
            self.assertIn("enospc", out)
            self.assertIn("testdir candidate size=7963 MiB  peak=7963 MiB  min-avail=0 MiB", out)

    def test_dual_timing_abs_sort_filters_and_consistent_movers(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            b_root = t / "results-ltm-base"
            c_root = t / "results-ltm-cand"
            write_text(b_root / "ltm-run-stats", "TESTRUNID: ltm-base\nCMDLINE: -c ext4/all -g auto\n")
            write_text(c_root / "ltm-run-stats", "TESTRUNID: ltm-cand\nCMDLINE: -c ext4/all -g auto\n")

            cfgs = ["ext4/4k", "ext4/1k", "ext4/adv", "ext4/ext3"]
            for idx, cfg in enumerate(cfgs):
                sid = f"a{chr(ord('a') + idx)}"
                fs, tc = cfg.split("/")
                b_lines = []
                c_lines = []
                # generic/027 slows down consistently across all 4 configs (+40s..+46s).
                b_lines.append('  <testcase classname="xfstests.global" name="generic/027" time="100"/>\n')
                c_lines.append(
                    f'  <testcase classname="xfstests.global" name="generic/027" time="{140 + idx * 2}"/>\n'
                )
                # generic/204 speeds up consistently across 3/4 configs (-30s).
                b_lines.append('  <testcase classname="xfstests.global" name="generic/204" time="80"/>\n')
                c_lines.append(
                    f'  <testcase classname="xfstests.global" name="generic/204" time="{50 if idx < 3 else 78}"/>\n'
                )
                # On ext4/4k only: 3 small slowdowns (+12s) + 1 huge speedup (-90s) -> abs sort puts -90s first!
                if cfg == "ext4/4k":
                    for n in range(1, 4):
                        b_lines.append(f'  <testcase classname="xfstests.global" name="generic/10{n}" time="20"/>\n')
                        c_lines.append(f'  <testcase classname="xfstests.global" name="generic/10{n}" time="32"/>\n')
                    b_lines.append('  <testcase classname="xfstests.global" name="generic/900" time="120"/>\n')
                    c_lines.append('  <testcase classname="xfstests.global" name="generic/900" time="30"/>\n')

                write_text(
                    b_root / sid / fs / f"results-{tc}" / "results.xml",
                    make_results_xml(cfg, "".join(b_lines), wall_time=300),
                )
                write_text(
                    c_root / sid / fs / f"results-{tc}" / "results.xml",
                    make_results_xml(cfg, "".join(c_lines), wall_time=340),
                )

            res = run_cli("--top", "2", str(b_root), str(c_root))
            self.assertEqual(res.returncode, 0, res.stderr)
            out = res.stdout
            self.assertIn("Consistent timing movers", out)
            self.assertIn("generic/027", out)
            self.assertIn("4/4", out)
            self.assertIn("generic/204", out)
            self.assertIn("3/4", out)
            # On ext4/4k with --top 2, -90s speedup MUST appear before +12s slowdowns!
            ext4_4k_block = out.split("== ext4/4k:")[1].split("== ext4/")[0]
            self.assertIn("generic/900", ext4_4k_block)
            self.assertIn("-90s", ext4_4k_block)
            self.assertLess(ext4_4k_block.index("generic/900"), ext4_4k_block.index("generic/027"))
            self.assertIn("more tests moved by >= 10s", ext4_4k_block)

            # --no-movers hides consistent movers table while keeping per-config times.
            res_nomov = run_cli("--no-movers", str(b_root), str(c_root))
            self.assertEqual(res_nomov.returncode, 0, res_nomov.stderr)
            self.assertNotIn("Consistent timing movers", res_nomov.stdout)
            self.assertIn("time    generic/900", res_nomov.stdout)

            # --no-times hides both per-config times and consistent movers.
            res_notime = run_cli("--no-times", str(b_root), str(c_root))
            self.assertEqual(res_notime.returncode, 0, res_notime.stderr)
            self.assertNotIn("Consistent timing movers", res_notime.stdout)
            self.assertNotIn("   time ", res_notime.stdout)

            # --min-pct 50 suppresses +40% generic/027 while keeping -75% generic/900.
            res_pct = run_cli("--min-pct", "50", "-c", "ext4/4k", str(b_root), str(c_root))
            self.assertEqual(res_pct.returncode, 0, res_pct.stderr)
            self.assertIn("generic/900", res_pct.stdout)
            self.assertNotIn("time    generic/027", res_pct.stdout)
            self.assertNotIn("== ext4/1k:", res_pct.stdout)

            # Glob and comma-separated -c filter.
            res_glob = run_cli("-c", "ext4/1k,ext4/a*", str(b_root), str(c_root))
            self.assertEqual(res_glob.returncode, 0, res_glob.stderr)
            self.assertIn("== ext4/1k:", res_glob.stdout)
            self.assertIn("== ext4/adv:", res_glob.stdout)
            self.assertNotIn("== ext4/4k:", res_glob.stdout)

    def test_input_formats_tarball_single_cfg_xml_and_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            # Build an LTM directory WITH a top-level merged results.xml (must not double-count!)
            # and an assigned shard in ltm-info with missing results.
            ltm_dir = t / "results-ltm-20261202000001"
            write_text(ltm_dir / "ltm-run-stats", "TESTRUNID: ltm-20261202000001\nCMDLINE: -c ext4/4k,ext4/1k -g auto\n")
            write_text(
                ltm_dir / "ltm-info",
                "LTM test run ID 20261202000001\n"
                "Original command: -c ext4/4k,ext4/1k -g auto\n"
                "Aggregate results from 2 shards\n"
                "SHARD INFO:\n\n"
                "SHARD aa\n"
                "split config: ext4/4k\n"
                "machine type: e2-standard-2 (2 vCPUs, 8192 MB RAM, 100 GB SSD, 0 GB local SSD)\n\n"
                "SHARD ab\n"
                "split config: ext4/1k\n",
            )
            tc_xml = '  <testcase classname="xfstests.global" name="generic/001" time="12"/>\n'
            suite_xml = make_results_xml("ext4/4k", tc_xml, wall_time=12)
            write_text(ltm_dir / "aa" / "ext4" / "results-4k" / "results.xml", suite_xml)
            write_text(ltm_dir / "aa" / "ext4" / "results-4k" / "config", make_fs_config())
            write_text(ltm_dir / "aa" / "setup-syslog", make_setup_syslog(vdb="8g", vdd="8g", total="64"))
            write_gz(ltm_dir / "aa" / "config.gz", "CONFIG_EXT4_FS=y\n")
            # Top-level merged results.xml duplicating ext4/4k.
            write_text(ltm_dir / "results.xml", f"<testsuites>{suite_xml.split('?>', 1)[1]}</testsuites>\n")

            # Pack the LTM directory into both .tar.xz (with leading ./ prefix) and .tar.gz (wrapped dir).
            tar_xz = t / "results.ltm-20261202000001.tar.xz"
            with tarfile.open(tar_xz, "w:xz") as tf:
                for p in sorted(ltm_dir.rglob("*")):
                    tf.add(p, arcname="./" + str(p.relative_to(ltm_dir)))

            tar_gz = t / "wrapped.tar.gz"
            with tarfile.open(tar_gz, "w:gz") as tf:
                for p in sorted(ltm_dir.rglob("*")):
                    tf.add(p, arcname="results-ltm-20261202000001/" + str(p.relative_to(ltm_dir)))

            # Compare dir vs .tar.xz: must match with 0 duplicate warnings, 2 shards, missing ext4/1k detected.
            res_tar = run_cli(str(ltm_dir), str(tar_xz))
            self.assertEqual(res_tar.returncode, 0, res_tar.stderr)
            self.assertIn("(LTM, 2 shards)", res_tar.stdout)
            self.assertNotIn("duplicate config", res_tar.stdout)
            self.assertIn("== ext4/4k:", res_tar.stdout)
            self.assertIn("== ext4/1k:", res_tar.stdout)
            self.assertIn("Unchanged:", res_tar.stdout)
            self.assertIn("LV sizes", res_tar.stdout)

            # Wrapped .tar.gz vs .tar.xz also matches cleanly.
            res_gz = run_cli(str(tar_gz), str(tar_xz))
            self.assertEqual(res_gz.returncode, 0, res_gz.stderr)
            self.assertIn("Metadata: identical across both runs", res_gz.stdout)

            # Single results-4k directory vs standalone results.xml file.
            single_dir = ltm_dir / "aa" / "ext4" / "results-4k"
            standalone_xml = ltm_dir / "results.xml"
            res_single = run_cli(str(single_dir), str(standalone_xml))
            self.assertEqual(res_single.returncode, 0, res_single.stderr)
            self.assertIn("== ext4/4k:", res_single.stdout)

            # Fallback to check.time + .notrun when results.xml is absent.
            fb_dir = t / "fallback"
            fb_cfg = fb_dir / "ext4" / "results-4k"
            write_text(fb_cfg / "check.time", "generic/001 25\n")
            write_text(fb_cfg / "config", make_fs_config())
            write_text(
                fb_cfg / "generic" / "701.notrun",
                "This test requires at least 5GB free on /xt-vdd to run\n",
            )
            res_fb = run_cli(str(single_dir), str(fb_dir))
            self.assertEqual(res_fb.returncode, 0, res_fb.stderr)
            self.assertIn("missing results.xml", res_fb.stdout)
            self.assertIn("time    generic/001", res_fb.stdout)
            self.assertIn("Space skips:   TEST_DIR 0 -> 1", res_fb.stdout)

    def test_json_output_and_error_handling(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            r1 = self._seed_direct_run(t / "a")
            r2 = self._seed_direct_run(t / "b")

            res_json = run_cli("--json", str(r1), str(r2))
            self.assertEqual(res_json.returncode, 0, res_json.stderr)
            doc = json.loads(res_json.stdout)
            for key in ("baseline", "candidate", "metadata_diffs", "summary", "consistent_movers", "configs"):
                self.assertIn(key, doc)
            self.assertEqual(doc["summary"]["common_configs"], 1)

            # --gce-help -h prints GCE fetch options.
            res_help = run_cli("--prog", "gce-xfstests compare-runs", "--gce-help", "-h")
            self.assertEqual(res_help.returncode, 0, res_help.stderr)
            self.assertIn("gce-xfstests compare-runs", res_help.stdout)
            self.assertIn("--bucket-subdir", res_help.stdout)
            self.assertIn("--no-movers", res_help.stdout)

            # Error cases.
            res_miss = run_cli(str(t / "nope"), str(r2))
            self.assertEqual(res_miss.returncode, 1)
            self.assertIn("path does not exist", res_miss.stderr)

            empty = t / "empty"
            empty.mkdir()
            res_empty = run_cli(str(empty), str(r2))
            self.assertEqual(res_empty.returncode, 1)
            self.assertIn("no test results found", res_empty.stderr)

            res_neg = run_cli("--min-delta", "-5", str(r1), str(r2))
            self.assertNotEqual(res_neg.returncode, 0)


def make_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


FAKE_GCLOUD_PY = r'''#!/usr/bin/env python3
"""Minimal fake gcloud supporting storage ls/cp/hash for compare-runs tests."""
import base64
import fnmatch
import hashlib
import os
from pathlib import Path
import shutil
import sys

BUCKET_DIR = Path(os.environ["FAKE_GCS_ROOT"])
LOG_FILE = Path(os.environ["FAKE_GCLOUD_LOG"])
with LOG_FILE.open("a", encoding="utf-8") as f:
    f.write(" ".join(sys.argv[1:]) + "\n")

args = [a for a in sys.argv[1:] if not a.startswith("--project=") and a != "-q"]
# Drop "--project <val>" pairs too.
clean = []
i = 0
while i < len(args):
    if args[i] == "--project" and i + 1 < len(args):
        i += 2
        continue
    clean.append(args[i])
    i += 1
args = clean

if len(args) < 2 or args[0] != "storage":
    sys.stderr.write("unexpected gcloud args: %r\n" % (args,))
    sys.exit(2)

sub = args[1]
rest = [a for a in args[2:] if not a.startswith("-")]


def all_uris() -> list[tuple[str, Path]]:
    out = []
    for p in sorted(BUCKET_DIR.rglob("*")):
        if p.is_file():
            rel = p.relative_to(BUCKET_DIR).as_posix()
            out.append((f"gs://{rel}", p))
    return out


def match_uri(pattern: str, uri: str) -> bool:
    # Support gs://bucket/**suffix and normal globs.
    if "**" in pattern:
        pre, post = pattern.split("**", 1)
        if not uri.startswith(pre):
            return False
        tail = uri[len(pre):]
        # Match either directly after pre or after any subdir/.
        if fnmatch.fnmatchcase(tail, post):
            return True
        if "/" in tail and fnmatch.fnmatchcase(tail.rsplit("/", 1)[1], post):
            return True
        return fnmatch.fnmatchcase(tail, "*/" + post)
    return fnmatch.fnmatchcase(uri, pattern)


if sub == "ls":
    pat = rest[0]
    matches = [u for u, _ in all_uris() if match_uri(pat, u)]
    if not matches:
        sys.exit(1)
    for u in matches:
        print(u)
    sys.exit(0)

if sub == "cp":
    src, dst = rest[0], rest[1]
    assert src.startswith("gs://")
    src_path = BUCKET_DIR / src[len("gs://"):]
    if not src_path.is_file():
        sys.stderr.write(f"not found: {src}\n")
        sys.exit(1)
    dst_path = Path(dst)
    if dst_path.is_dir():
        dst_path = dst_path / src_path.name
    shutil.copy2(src_path, dst_path)
    sys.exit(0)

if sub == "hash":
    target = rest[0]
    p = (BUCKET_DIR / target[len("gs://"):]) if target.startswith("gs://") else Path(target)
    if not p.is_file():
        sys.exit(1)
    md5_b64 = base64.b64encode(hashlib.md5(p.read_bytes()).digest()).decode("ascii")
    print(f"md5_hash: {md5_b64}")
    sys.exit(0)

sys.stderr.write("unsupported storage subcommand: %r\n" % (args,))
sys.exit(2)
'''


class TestCompareRunsWrappers(unittest.TestCase):
    def _build_tarball(
        self,
        dest: Path,
        run_id: str,
        cmdline: str,
        t_time: int,
        fail_test: bool = False,
    ) -> Path:
        with tempfile.TemporaryDirectory() as src_tmp:
            s = Path(src_tmp)
            write_text(s / "ltm-run-stats", f"TESTRUNID: {run_id}\nCMDLINE: {cmdline}\n")
            tc = (
                f'  <testcase classname="xfstests.global" name="generic/001" time="{t_time}">'
                + ('<failure message="- output mismatch"/>' if fail_test else "")
                + "</testcase>\n"
            )
            write_text(
                s / "aa" / "ext4" / "results-4k" / "results.xml",
                make_results_xml("ext4/4k", tc, wall_time=t_time, props={"TESTRUNID": run_id}),
            )
            write_text(s / "aa" / "ext4" / "results-4k" / "config", make_fs_config())
            dest.parent.mkdir(parents=True, exist_ok=True)
            with tarfile.open(dest, "w:xz") as tf:
                for p in sorted(s.rglob("*")):
                    tf.add(p, arcname="./" + str(p.relative_to(s)))
        return dest

    def _setup_gce_env(self, root: Path) -> tuple[dict[str, str], Path, Path, Path]:
        gcs_root = root / "gcs"
        cache_dir = root / "cache"
        cache_dir.mkdir()
        stub_bin = root / "bin"
        gcloud_log = root / "gcloud.log"
        gcloud_log.write_text("", encoding="utf-8")
        make_executable(stub_bin / "gcloud", FAKE_GCLOUD_PY)

        cfg = root / "gce.conf"
        cfg.write_text(
            "GS_BUCKET=test-bucket\n"
            "GCE_PROJECT=test-proj\n"
            "GCE_ZONE=us-central1-a\n"
            "GCE_KERNEL=/dev/null\n",
            encoding="utf-8",
        )
        home = root / "home"
        home.mkdir()
        env = os.environ.copy()
        env["HOME"] = str(home)
        env["PATH"] = f"{stub_bin}:{env['PATH']}"
        env["XFSTESTS_CONFIG"] = str(cfg)
        env["GCE_XFSTESTS_DIR"] = str(RUN_FSTESTS)
        env["KVM_XFSTESTS_DIR"] = str(RUN_FSTESTS)
        env["FAKE_GCS_ROOT"] = str(gcs_root)
        env["FAKE_GCLOUD_LOG"] = str(gcloud_log)
        env["COMPARE_CACHE_DIR"] = str(cache_dir)
        env["GCE_NO_NETWORK_PROBES"] = "yes"
        return env, gcs_root, cache_dir, gcloud_log

    def test_kvm_xfstests_compare_runs(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, _, _, _ = self._setup_gce_env(t)
            t1 = self._build_tarball(t / "r1.tar.xz", "kvm-1", "-c ext4/4k generic/001", 10)
            t2 = self._build_tarball(t / "r2.tar.xz", "kvm-2", "-c ext4/4k generic/001", 30, fail_test=True)

            res_h = subprocess.run(
                [str(KVM_XFSTESTS), "compare-runs", "-h"],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res_h.returncode, 0, res_h.stderr)
            self.assertIn("kvm-xfstests compare-runs", res_h.stdout)
            self.assertNotIn("--bucket-subdir", res_h.stdout)

            res = subprocess.run(
                [str(KVM_XFSTESTS), "compare-runs", str(t1), str(t2)],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("pass -> fail", res.stdout)
            self.assertIn("+20s", res.stdout)

    def test_gce_xfstests_compare_runs_local_gcs_caching_and_errors(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            env, gcs_root, cache_dir, gcloud_log = self._setup_gce_env(t)

            # Seed fake GCS bucket objects.
            tb1 = self._build_tarball(
                gcs_root / "test-bucket" / "results" / "results.ltm-20261201000001.7.4.0.tar.xz",
                "ltm-20261201000001",
                "-c ext4/4k generic/001",
                10,
            )
            tb2 = self._build_tarball(
                gcs_root / "test-bucket" / "results" / "results.ltm-20261202000002.7.4.0.tar.xz",
                "ltm-20261202000002",
                "-c ext4/4k generic/001",
                25,
                fail_test=True,
            )
            # Duplicate ID in a second subdir to test ambiguity and --bucket-subdir disambiguation.
            self._build_tarball(
                gcs_root / "test-bucket" / "altdir" / "results.ltm-20261202000002.7.4.0.tar.xz",
                "ltm-20261202000002",
                "-c ext4/4k generic/001",
                45,
            )
            # Local unpacked dir for local-only & mixed tests.
            local_dir = t / "local-run"
            local_dir.mkdir()
            with tarfile.open(tb1, "r:xz") as tf:
                if sys.version_info >= (3, 12):
                    tf.extractall(local_dir, filter="data")
                else:
                    tf.extractall(local_dir)

            def gce(*args: str) -> subprocess.CompletedProcess[str]:
                return subprocess.run(
                    [str(GCE_XFSTESTS), *args],
                    env=env,
                    capture_output=True,
                    text=True,
                    start_new_session=True,
                )

            # 1) Local path vs local tarball -> ZERO gcloud calls.
            gcloud_log.write_text("", encoding="utf-8")
            res_loc = gce("compare-runs", str(local_dir), str(tb2))
            self.assertEqual(res_loc.returncode, 0, res_loc.stderr)
            self.assertEqual(gcloud_log.read_text(encoding="utf-8").strip(), "")
            self.assertIn("pass -> fail", res_loc.stdout)

            # 2) Missing strictly local path fails fast without touching GCS.
            gcloud_log.write_text("", encoding="utf-8")
            res_missing = gce("compare-runs", str(t / "does-not-exist"), str(local_dir))
            self.assertEqual(res_missing.returncode, 1)
            self.assertIn("path does not exist", res_missing.stderr)
            self.assertEqual(gcloud_log.read_text(encoding="utf-8").strip(), "")

            # 3) Bad option / arg count fails fast without touching GCS.
            gcloud_log.write_text("", encoding="utf-8")
            res_badopt = gce("compare-runs", "--bogus-flag", "20261201000001", "20261202000002")
            self.assertEqual(res_badopt.returncode, 1)
            self.assertIn("unknown option", res_badopt.stderr)
            self.assertEqual(gcloud_log.read_text(encoding="utf-8").strip(), "")

            res_onearg = gce("compare-runs", "20261201000001")
            self.assertEqual(res_onearg.returncode, 1)
            self.assertIn("Usage:", res_onearg.stderr)
            self.assertEqual(gcloud_log.read_text(encoding="utf-8").strip(), "")

            # 4) Ambiguous bare ID (in both results/ and altdir/) fails on stderr.
            res_ambig = gce("compare-runs", "20261201000001", "20261202000002")
            self.assertEqual(res_ambig.returncode, 1)
            self.assertIn("ambiguous", res_ambig.stderr)

            # 5) --bucket-subdir disambiguates and downloads to cache_dir.
            gcloud_log.write_text("", encoding="utf-8")
            res_sub = gce(
                "compare-runs",
                "--bucket-subdir",
                "results",
                "20261201000001",
                "20261202000002",
            )
            self.assertEqual(res_sub.returncode, 0, res_sub.stderr)
            self.assertIn("pass -> fail", res_sub.stdout)
            self.assertIn("+15s", res_sub.stdout)
            cached1 = cache_dir / tb1.name
            cached2 = cache_dir / tb2.name
            self.assertTrue(cached1.is_file())
            self.assertTrue(cached2.is_file())

            # 6) Second run reuses cached tarballs (no storage cp).
            gcloud_log.write_text("", encoding="utf-8")
            res_cached = gce(
                "compare-runs",
                "--bucket-subdir",
                "results",
                "20261201000001",
                "20261202000002",
            )
            self.assertEqual(res_cached.returncode, 0, res_cached.stderr)
            self.assertNotIn("storage cp", gcloud_log.read_text(encoding="utf-8"))

            # 7) --checksum detects mutated cached tarball and re-downloads it.
            cached2.write_bytes(b"corrupt-stale-cache")
            gcloud_log.write_text("", encoding="utf-8")
            res_chk = gce(
                "compare-runs",
                "--bucket-subdir",
                "results",
                "--checksum",
                "20261201000001",
                "20261202000002",
            )
            self.assertEqual(res_chk.returncode, 0, res_chk.stderr)
            self.assertIn("storage cp", gcloud_log.read_text(encoding="utf-8"))
            self.assertIn("pass -> fail", res_chk.stdout)

            # 8) --no-cache deletes ONLY newly downloaded tarball (preserves pre-existing cached1).
            cached2.unlink()
            res_nc = gce(
                "compare-runs",
                "--bucket-subdir",
                "results",
                "--no-cache",
                "20261201000001",
                "20261202000002",
            )
            self.assertEqual(res_nc.returncode, 0, res_nc.stderr)
            self.assertTrue(cached1.is_file(), "pre-existing cache was deleted by --no-cache")
            self.assertFalse(cached2.exists(), "newly downloaded tarball was not cleaned up by --no-cache")

            # 9) --unpack-dir unpacks cleanly, writes notice to stderr so --json stdout stays valid JSON,
            #    and subsequent run without tarball reuses unpacked dir in cache_dir without storage cp!
            unpack_target = cache_dir
            cached1.unlink()
            res_unp = gce(
                "compare-runs",
                "--unpack-dir",
                str(unpack_target),
                "--json",
                f"gs://test-bucket/results/{tb1.name}",
                f"altdir/{tb2.name}",
            )
            self.assertEqual(res_unp.returncode, 0, res_unp.stderr)
            self.assertIn("Unpacked results at", res_unp.stderr)
            doc = json.loads(res_unp.stdout)
            self.assertEqual(doc["summary"]["common_configs"], 1)
            self.assertEqual(doc["configs"][0]["time_deltas"][0]["delta_s"], 35.0)
            self.assertTrue((cache_dir / "results-ltm-20261201000001").is_dir())
            self.assertFalse(cached1.exists())

            # Reuse unpacked dir in cache_dir without re-downloading!
            gcloud_log.write_text("", encoding="utf-8")
            res_reuse_dir = gce(
                "compare-runs",
                "--bucket-subdir",
                "results",
                "20261201000001",
                str(local_dir),
            )
            self.assertEqual(res_reuse_dir.returncode, 0, res_reuse_dir.stderr)
            self.assertNotIn("storage cp", gcloud_log.read_text(encoding="utf-8"))

            # 10) --no-action echoes download & compare command without executing.
            (cache_dir / "results-ltm-20261202000002").rename(cache_dir / "moved-away")
            res_na = gce(
                "--no-action",
                "compare-runs",
                "--bucket-subdir",
                "results",
                "20261201000001",
                "20261202000002",
            )
            self.assertEqual(res_na.returncode, 0, res_na.stderr)
            self.assertIn("storage cp", res_na.stdout)
            self.assertIn("util/compare-runs", res_na.stdout)
            self.assertFalse(cached2.exists())

            # 11) -h displays GCE fetch options without touching GCS.
            gcloud_log.write_text("", encoding="utf-8")
            res_h = gce("compare-runs", "-h")
            self.assertEqual(res_h.returncode, 0, res_h.stderr)
            self.assertIn("gce-xfstests compare-runs", res_h.stdout)
            self.assertIn("--bucket-subdir", res_h.stdout)
            self.assertEqual(gcloud_log.read_text(encoding="utf-8").strip(), "")


if __name__ == "__main__":
    unittest.main()
