#!/usr/bin/env python3
"""Offline self-test suite for `run-fstests/util/gce-ltm-info`."""

import argparse
import json
import os
import subprocess
import sys
import tempfile

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
RUN_FSTESTS = os.path.join(REPO_ROOT, "run-fstests")
GCE_XFSTESTS = os.path.join(RUN_FSTESTS, "gce-xfstests")
FORMATTER = os.path.join(RUN_FSTESTS, "util", "gce-ltm-info")

TESTS = []


def test(fn):
    TESTS.append(fn)
    return fn


def check(cond, msg=""):
    if not cond:
        raise AssertionError(msg or "check failed")


def run_formatter(payload, args=None):
    cmd = [sys.executable, FORMATTER] + list(args or [])
    proc = subprocess.run(
        cmd,
        input=json.dumps(payload) if isinstance(payload, (dict, list)) else payload,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    return proc.returncode, proc.stdout, proc.stderr


def assert_max_80_cols(output, context=""):
    for lineno, line in enumerate(output.splitlines(), 1):
        check(
            len(line) <= 80,
            "%sline %d exceeds 80 columns (%d): %r"
            % (context + ": " if context else "", lineno, len(line), line),
        )


def sample_full_status():
    return {
        "sharders": [
            {
                "id": "20261129021500",
                "command": "-c ext4/4k,ext4/1k,ext4/encrypt -g auto",
                "kernel_version": "6.13.0-rc3-xfstests-g1a2b3c4d5e6f",
                "kernel_arch": "amd64",
                "num_shards": 3,
                "percent": 47,
                "test_result": "default",
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k",
                        "zone": "us-central1-c",
                        "vm_status": "02:31 ext4/4k 62% generic/475",
                        "state": "running",
                        "percent": 62,
                        "since_update": "42s",
                        "test_result": "default",
                    },
                    {
                        "id": "ab",
                        "cfg": "ext4/1k",
                        "zone": "us-central1-c",
                        "vm_status": "02:30 ext4/1k 80% generic/388",
                        "state": "running",
                        "percent": 80,
                        "since_update": "1m15s",
                        "test_result": "default",
                    },
                    {
                        "id": "ac",
                        "cfg": "ext4/encrypt",
                        "zone": "us-east1-b",
                        "vm_status": "launching",
                        "state": "launching",
                        "percent": 0,
                        "since_update": "3m05s",
                        "test_result": "default",
                    },
                ],
            },
            # Child sharder belonging to watcher ext4-dev
            {
                "id": "ext4-dev-0007",
                "command": "-c ext4/4k,ext4/1k -g auto --watch dev",
                "kernel_version": "6.13.0-rc4-xfstests-00012-gabcdef",
                "kernel_arch": "amd64",
                "num_shards": 2,
                "percent": 12,
                "test_result": "default",
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k",
                        "zone": "us-central1-c",
                        "vm_status": "09:14 ext4/4k 24% generic/013",
                        "state": "running",
                        "percent": 24,
                        "since_update": "18s",
                        "test_result": "default",
                    },
                    {
                        "id": "ab",
                        "cfg": "ext4/1k",
                        "zone": "us-central1-c",
                        "vm_status": "launching",
                        "state": "launching",
                        "percent": 0,
                        "since_update": "2m01s",
                        "test_result": "default",
                    },
                ],
            },
            # Child sharder belonging to bisector 20261128120000
            {
                "id": "20261128120000-9f8e7d6c",
                "command": "-c ext4/4k generic/475 --bisect-bad v6.13-rc1 --bisect-good v6.12",
                "kernel_version": "6.12.0-xfstests-00431-g9f8e7d6c",
                "kernel_arch": "amd64",
                "num_shards": 1,
                "percent": 50,
                "test_result": "default",
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k",
                        "zone": "us-central1-c",
                        "vm_status": "09:14 ext4/4k 50% generic/475",
                        "state": "running",
                        "percent": 50,
                        "since_update": "42s",
                        "test_result": "default",
                    },
                ],
            },
        ],
        "watchers": [
            {
                "id": "ext4-dev",
                "command": "-c ext4/4k,ext4/1k -g auto --watch dev",
                "repo": "https://git.kernel.org/pub/scm/linux/kernel/git/tytso/ext4.git",
                "branch": "dev",
                "HEAD": "abcdef1234567890",
                "recent_tests": [
                    {
                        "test_id": "ext4-dev-0005",
                        "commit": "112233445566",
                        "update_time": "Nov 28 21:05:10",
                        "status": "pass",
                    },
                    {
                        "test_id": "ext4-dev-0006",
                        "commit": "778899aabbcc",
                        "update_time": "Nov 29 03:40:22",
                        "status": "fail",
                    },
                    {
                        "test_id": "ext4-dev-0007",
                        "commit": "abcdef123456",
                        "update_time": "Nov 29 09:12:04",
                        "status": "running",
                    },
                ],
                "packed_tests": [],
            },
            {
                "id": "btrfs-next",
                "command": "-c btrfs/4k -g quick --watch for-next",
                "repo": "https://git.kernel.org/pub/scm/linux/kernel/git/kdave/linux.git",
                "branch": "for-next",
                "HEAD": "0011223344556677",
                "recent_tests": [
                    {
                        "test_id": "btrfs-next-0001",
                        "commit": "001122334455",
                        "update_time": "Nov 28 18:00:00",
                        "status": "pass",
                    },
                ],
                "packed_tests": [],
            },
        ],
        "bisectors": [
            {
                "id": "20261128120000",
                "command": "-c ext4/4k generic/475 --bisect-bad v6.13-rc1 --bisect-good v6.12",
                "repo": "https://git.kernel.org/pub/scm/linux/kernel/git/tytso/ext4.git",
                "bad_commit": "v6.13-rc1",
                "good_commits": ["v6.12"],
                "current_test_id": "20261128120000-9f8e7d6c",
                "current_commit": "9f8e7d6c5b4a3210",
                "steps_done": 2,
                "steps_left": 2,
                "percent": 50,
                "tests": [
                    {
                        "test_id": "20261128120000-654b01c1",
                        "commit": "654b01c19e1f",
                        "subject": "ext4: fix extent split",
                        "update_time": "Nov 28 14:00:00",
                        "status": "pass",
                    },
                    {
                        "test_id": "20261128120000-eedcc577",
                        "commit": "eedcc577f332",
                        "subject": "ext4: refactor dio write",
                        "update_time": "Nov 28 16:00:00",
                        "status": "fail",
                    },
                    {
                        "test_id": "20261128120000-e32b2651",
                        "commit": "e32b2651fefb",
                        "subject": "ext4: clean up journal",
                        "update_time": "Nov 28 17:00:00",
                        "status": "error",
                    },
                    {
                        "test_id": "20261128120000-9f8e7d6c",
                        "commit": "9f8e7d6c5b4a",
                        "subject": "ext4: update block alloc",
                        "update_time": "Nov 29 09:00:00",
                        "status": "running",
                    },
                ],
                "last_active": "12m0s",
                "log": [
                    "git bisect start",
                    "# status: waiting for both 'good' and 'bad' commits",
                    "# bad: [b50b9903b79715281a47c695670f7b2fb2534372] Linux 6.13-rc1",
                    "git bisect bad b50b9903b79715281a47c695670f7b2fb2534372",
                    "# status: waiting for 'good' commit(s), 'bad' commit known",
                    "# good: [e329359bd9952a25fad52cdcd05caf38dd94ea22] Linux 6.12",
                    "git bisect good e329359bd9952a25fad52cdcd05caf38dd94ea22",
                    "# good: [654b01c19e1f82c74e1c83a92717c6f8c38b233b] ext4: fix extent split",
                    "git bisect good 654b01c19e1f82c74e1c83a92717c6f8c38b233b",
                    "# bad: [eedcc577f332424f76da332516fe6e5ada9a0326] ext4: refactor dio write",
                    "git bisect bad eedcc577f332424f76da332516fe6e5ada9a0326",
                    "# skip: [e32b2651fefbf31bd35a33654c10462e65a47d19] ext4: clean up journal",
                    "git bisect skip e32b2651fefbf31bd35a33654c10462e65a47d19",
                ],
            }
        ],
    }


@test
def empty_status():
    for args in ([], ["-l"]):
        rc, out, err = run_formatter({"sharders": [], "watchers": [], "bisectors": []}, args)
        check(rc == 0 and err == "", "rc=%d err=%r" % (rc, err))
        check(out == "No active tests.\n", "unexpected output: %r" % out)


@test
def default_summary_and_child_suppression():
    data = sample_full_status()
    rc, out, err = run_formatter(data)
    check(rc == 0 and err == "", "rc=%d err=%r" % (rc, err))
    assert_max_80_cols(out, "default_summary")

    expected = (
        "Tests:\n"
        "20261129021500  6.13.0-rc3-xfstests-g1a2b3c4d5e6f   47%\n"
        "Git branch watches:\n"
        "ext4-dev        6.13.0-rc4-xfstests-00012-gabcdef   12%\n"
        "btrfs-next      -                                  idle\n"
        "Bisections:\n"
        "20261128120000  6.12.0-xfstests-00431-g9f8e7d6c     50%\n"
    )
    check(out == expected, "got:\n%s\nwant:\n%s" % (out, expected))
    # Child sharders must NOT appear under Tests:
    check("ext4-dev-0007" not in out, "watcher child leaked into default output")
    check("20261128120000-9f8e7d6c" not in out, "bisector child leaked into default output")


@test
def omit_empty_sections_and_orphan_visibility():
    data = sample_full_status()
    # Remove the watcher so its child sharder becomes orphaned and visible under Tests:
    data["watchers"] = []
    data["bisectors"] = []
    # Also remove bisector child so only user sharder + orphan watcher child remain
    data["sharders"] = [s for s in data["sharders"] if s["id"] != "20261128120000-9f8e7d6c"]
    data["sharders"][0]["kernel_version"] = "unknown_kernel_version"

    rc, out, err = run_formatter(data)
    check(rc == 0 and err == "", "rc=%d err=%r" % (rc, err))
    assert_max_80_cols(out, "omit_empty_sections")
    check("Tests:\n" in out, out)
    check("Git branch watches:" not in out, "empty watcher header printed")
    check("Bisections:" not in out, "empty bisection header printed")
    check("ext4-dev-0007" in out, "orphaned watcher child vanished: " + out)
    check("unknown" in out and "unknown_kernel_version" not in out, out)


@test
def long_overview_current_only():
    data = sample_full_status()
    rc, out, err = run_formatter(data, ["-l"])
    check(rc == 0 and err == "", "rc=%d err=%r" % (rc, err))
    assert_max_80_cols(out, "long_overview")

    expected = (
        "Tests:\n"
        "20261129021500  6.13.0-rc3-xfstests-g1a2b3c4d5e6f   47%\n"
        "  -c ext4/4k,ext4/1k,ext4/encrypt -g auto\n"
        "  aa  ext4/4k       02:31 ext4/4k 62% generic/475    42s\n"
        "  ab  ext4/1k       02:30 ext4/1k 80% generic/388  1m15s\n"
        "  ac  ext4/encrypt  launching                      3m05s\n"
        "Git branch watches:\n"
        "ext4-dev        6.13.0-rc4-xfstests-00012-gabcdef   12%\n"
        "  -c ext4/4k,ext4/1k -g auto --watch dev\n"
        "  ext4-dev-0007  abcdef123456  Nov 29 09:12:04\n"
        "    aa  ext4/4k  09:14 ext4/4k 24% generic/013    18s\n"
        "    ab  ext4/1k  launching                      2m01s\n"
        "btrfs-next      -                                  idle\n"
        "  -c btrfs/4k -g quick --watch for-next\n"
        "Bisections:\n"
        "20261128120000  6.12.0-xfstests-00431-g9f8e7d6c     50%\n"
        "  -c ext4/4k generic/475 --bisect-bad v6.13-rc1 --bisect-good v6.12\n"
        "  20261128120000-9f8e7d6c  step 3/5  ext4: update block alloc\n"
        "    aa  ext4/4k  09:14 ext4/4k 50% generic/475  42s\n"
    )
    check(out == expected, "got:\n%s\nwant:\n%s" % (out, expected))
    # Historical watcher and bisector entries must NOT appear in plain -l
    check("ext4-dev-0005" not in out and "ext4-dev-0006" not in out, out)
    check("btrfs-next-0001" not in out, out)
    check("20261128120000-654b01c1" not in out, out)
    check("default" not in out, "shard test_result leaked: " + out)


@test
def specific_watcher_id_shows_full_history():
    data = sample_full_status()
    rc, out, err = run_formatter(data, ["-l", "ext4-dev"])
    check(rc == 0 and err == "", "rc=%d err=%r" % (rc, err))
    assert_max_80_cols(out, "watcher_id")

    expected = (
        "Git branch watches:\n"
        "ext4-dev  6.13.0-rc4-xfstests-00012-gabcdef   12%\n"
        "  -c ext4/4k,ext4/1k -g auto --watch dev\n"
        "  ext4-dev-0005  112233445566  Nov 28 21:05:10  pass\n"
        "  ext4-dev-0006  778899aabbcc  Nov 29 03:40:22  fail\n"
        "  ext4-dev-0007  abcdef123456  Nov 29 09:12:04  running\n"
        "    aa  ext4/4k  09:14 ext4/4k 24% generic/013    18s\n"
        "    ab  ext4/1k  launching                      2m01s\n"
    )
    check(out == expected, "got:\n%s\nwant:\n%s" % (out, expected))


@test
def specific_bisector_id_shows_full_bisection_log():
    data = sample_full_status()
    rc, out, err = run_formatter(data, ["-l", "20261128120000"])
    check(rc == 0 and err == "", "rc=%d err=%r" % (rc, err))
    assert_max_80_cols(out, "bisector_id")

    expected = (
        "Bisections:\n"
        "20261128120000  6.12.0-xfstests-00431-g9f8e7d6c   50%\n"
        "  -c ext4/4k generic/475 --bisect-bad v6.13-rc1 --bisect-good v6.12\n"
        "  bad:  b50b9903  Linux 6.13-rc1\n"
        "  good: e329359b  Linux 6.12\n"
        "  20261128120000-654b01c1  pass     ext4: fix extent split\n"
        "  20261128120000-eedcc577  fail     ext4: refactor dio write\n"
        "  20261128120000-e32b2651  error    ext4: clean up journal\n"
        "  20261128120000-9f8e7d6c  running  ext4: update block alloc\n"
        "    aa  ext4/4k  09:14 ext4/4k 50% generic/475  42s\n"
    )
    check(out == expected, "got:\n%s\nwant:\n%s" % (out, expected))


@test
def building_and_initializing_states():
    data = {
        "sharders": [],
        "watchers": [
            {
                "id": "ext4-watch",
                "command": "-c ext4/4k -g quick --watch dev",
                "recent_tests": [
                    {
                        "test_id": "ext4-watch-0001",
                        "commit": "deadbeef1234",
                        "update_time": "Nov 29 10:00:00",
                        "status": "running",
                    }
                ],
            }
        ],
        "bisectors": [
            {
                "id": "bisect-build",
                "command": "-c ext4/4k generic/475",
                "bad_commit": "v6.13-rc1",
                "good_commits": ["v6.12"],
                "current_test_id": "bisect-build-cafe1234",
                "current_commit": "cafe12345678",
                "steps_done": 1,
                "steps_left": 3,
                "percent": 20,
                "tests": [
                    {
                        "test_id": "bisect-build-11112222",
                        "commit": "111122223333",
                        "subject": "first commit",
                        "status": "pass",
                    },
                    {
                        "test_id": "bisect-build-cafe1234",
                        "commit": "cafe12345678",
                        "subject": "second commit",
                        "status": "building",
                    },
                ],
                "log": [],
            },
            {
                "id": "bisect-init",
                "command": "-c xfs/4k generic/001",
                "bad_commit": "HEAD",
                "good_commits": ["v6.12"],
                "steps_done": 0,
                "percent": 0,
                "log": ["Bisect log not available"],
            },
        ],
    }

    rc, out, err = run_formatter(data)
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "building_default")
    check("ext4-watch    building deadbeef    0%" in out, out)
    check("bisect-build  building cafe1234   20%" in out, out)
    check("bisect-init   initializing         0%" in out, out)

    rc, out, err = run_formatter(data, ["-l"])
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "building_long")
    check("ext4-watch-0001  deadbeef1234  Nov 29 10:00:00  building" in out, out)
    check("bisect-build-cafe1234  step 2/5  building: second commit" in out, out)


@test
def multi_running_watcher_and_direct_child_id_lookup():
    data = sample_full_status()
    data["sharders"].append({
        "id": "ext4-dev-0008",
        "command": "-c ext4/4k -g auto --watch dev",
        "kernel_version": "6.13.0-rc5",
        "num_shards": 1,
        "percent": 5,
        "test_result": "default",
        "shards": [
            {
                "id": "aa",
                "cfg": "ext4/4k",
                "vm_status": "09:20 ext4/4k 5% generic/001",
                "state": "running",
                "percent": 5,
                "since_update": "5s",
                "test_result": "default",
            }
        ],
    })
    data["watchers"][0]["recent_tests"].append({
        "test_id": "ext4-dev-0008",
        "commit": "fedcba987654",
        "update_time": "Nov 29 09:18:00",
        "status": "running",
    })

    # Default summary uses newest running child (ext4-dev-0008) and claims both children.
    rc, out, err = run_formatter(data)
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "multi_running_default")
    check("ext4-dev        6.13.0-rc5" in out and "  5%" in out, out)
    check("ext4-dev-0007" not in out and "ext4-dev-0008" not in out, out)

    # -l shows both running jobs under the watcher.
    rc, out, err = run_formatter(data, ["-l"])
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "multi_running_long")
    check("ext4-dev-0007" in out and "ext4-dev-0008" in out, out)

    # Direct lookup of a child sharder ID (and ltm- prefix tolerance) works.
    rc, out, err = run_formatter(data, ["-l", "ltm-ext4-dev-0007"])
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "child_lookup")
    check("Tests:\next4-dev-0007" in out and "09:14 ext4/4k 24% generic/013" in out, out)


@test
def old_server_version_skew_fallback():
    old_payload = {
        "sharders": [
            {
                "id": "20261120000001",
                "command": "-c ext4/4k -g quick",
                "kernel_version": "6.12.0",
                "kernel_arch": "amd64",
                "num_shards": 1,
                "test_result": "default",
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k",
                        "zone": "us-central1-c",
                        "vm_status": "10:00 ext4/4k 30% generic/013",
                        "since_update": "10s",
                        "test_result": "default",
                    }
                ],
            },
            {
                "id": "oldbisect-a1b2c3d4",
                "command": "-c ext4/4k generic/475",
                "kernel_version": "6.12.0-rc2",
                "kernel_arch": "amd64",
                "num_shards": 1,
                "test_result": "default",
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k",
                        "zone": "us-central1-c",
                        "vm_status": "10:05 ext4/4k 70% generic/475",
                        "since_update": "22s",
                        "test_result": "default",
                    }
                ],
            },
        ],
        "watchers": [],
        "bisectors": [
            {
                "id": "oldbisect",
                "command": "-c ext4/4k generic/475 --bisect-bad v6.13 --bisect-good v6.12",
                "repo": "https://example.com/linux.git",
                "bad_commit": "v6.13",
                "good_commits": ["v6.12"],
                "last_active": "5m0s",
                "log": [
                    "git bisect start",
                    "# bad: [bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb] Linux 6.13",
                    "git bisect bad bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
                    "# good: [aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa] Linux 6.12",
                    "git bisect good aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
                    "# good: [1111111111111111111111111111111111111111] ext4: good commit",
                    "git bisect good 1111111111111111111111111111111111111111",
                    "# skip: [2222222222222222222222222222222222222222] ext4: broken build",
                    "git bisect skip 2222222222222222222222222222222222222222",
                ],
            }
        ],
    }

    rc, out, err = run_formatter(old_payload)
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "old_server_default")
    check("oldbisect-a1b2c3d4" not in out, "old bisector child leaked: " + out)
    check("20261120000001  6.12.0         ?" in out, out)
    check("oldbisect       6.12.0-rc2     ?" in out, out)

    rc, out, err = run_formatter(old_payload, ["-l", "oldbisect"])
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "old_server_bisect_long")
    check("  bad:  bbbbbbbb  Linux 6.13" in out, out)
    check("  good: aaaaaaaa  Linux 6.12" in out, out)
    check("  good  11111111  ext4: good commit" in out, out)
    check("  skip  22222222  ext4: broken build" in out, out)
    check("  oldbisect-a1b2c3d4  running" in out, out)
    check("    aa  ext4/4k  10:05 ext4/4k 70% generic/475" in out, out)


@test
def watcher_drops_status_when_over_80_cols():
    long_wid = "very-long-watcher-identifier-that-leaves-no-room-for-status"
    data = {
        "sharders": [],
        "watchers": [
            {
                "id": long_wid,
                "command": "-c ext4/4k -g quick --watch main",
                "recent_tests": [
                    {
                        "test_id": long_wid + "-0001",
                        "commit": "123456789abc",
                        "update_time": "Nov 29 12:00:00",
                        "status": "fail",
                    }
                ],
            }
        ],
        "bisectors": [],
    }
    rc, out, err = run_formatter(data, ["-l", long_wid])
    check(rc == 0 and err == "", err)
    assert_max_80_cols(out, "watcher_drop_status")
    check(long_wid + "-0001" in out, out)
    check("fail" not in out, "status should be dropped when >80 cols: " + out)


@test
def adversarial_80_column_constraint():
    data = {
        "sharders": [
            {
                "id": "user-sharder-" + "x" * 55,
                "command": (
                    "-c ext4/4k,ext4/1k,ext4/data_journal,ext4/encrypt -g auto "
                    "--repo https://git.kernel.org/pub/scm/linux/kernel/git/tytso/"
                    "ext4-super-long-repository-path-name-that-exceeds-eighty-columns.git "
                    "--monitor-timeout 2h"
                ),
                "kernel_version": "6.14.0-rc7-xfstests-00412-g" + "a" * 50,
                "num_shards": 2,
                "percent": 100,
                "test_result": "default",
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k,ext4/1k,ext4/data_journal,ext4/encrypt",
                        "vm_status": (
                            "aborted (LTM detected test timeout after 1h0m0s) at: "
                            "02:31 ext4/data_journal 62% generic/475"
                        ),
                        "state": "done",
                        "percent": 100,
                        "since_update": "12h34m56s",
                        "test_result": "crash",
                    }
                ],
            },
            {
                "id": "bisect-" + "b" * 35 + "-deadbeef",
                "command": "-c ext4/4k generic/475",
                "kernel_version": "6.14.0-rc1-" + "k" * 60,
                "num_shards": 1,
                "percent": 75,
                "test_result": "default",
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/data_journal,ext4/bigalloc_4k",
                        "vm_status": "14:22 ext4/data_journal 75% generic/475 with extra long message text here",
                        "state": "running",
                        "percent": 75,
                        "since_update": "2h10m05s",
                        "test_result": "default",
                    }
                ],
            },
        ],
        "watchers": [
            {
                "id": "watch-" + "w" * 42,
                "command": "--watch very-long-branch-name --repo https://example.com/" + "r" * 80 + " -c ext4/4k -g auto",
                "recent_tests": [
                    {
                        "test_id": "watch-" + "w" * 42 + "-0001",
                        "commit": "abcdef012345",
                        "update_time": "Nov 29 09:00:00",
                        "status": "pass",
                    },
                    {
                        "test_id": "watch-" + "w" * 42 + "-0002",
                        "commit": "1234567890ab",
                        "update_time": "Nov 29 10:00:00",
                        "status": "running",
                    },
                ],
            }
        ],
        "bisectors": [
            {
                "id": "bisect-" + "b" * 35,
                "command": "--bisect-bad v6.14-rc7 --bisect-good v6.13 -c ext4/4k generic/475",
                "bad_commit": "v6.14-rc7",
                "good_commits": ["v6.13"],
                "current_test_id": "bisect-" + "b" * 35 + "-deadbeef",
                "current_commit": "deadbeef12345678",
                "steps_done": 4,
                "steps_left": 1,
                "percent": 79,
                "tests": [
                    {
                        "test_id": "bisect-" + "b" * 35 + "-11111111",
                        "commit": "111111111111",
                        "subject": "ext4: " + "very long commit subject word " * 4,
                        "status": "pass",
                    },
                    {
                        "test_id": "bisect-" + "b" * 35 + "-deadbeef",
                        "commit": "deadbeef1234",
                        "subject": "ext4: " + "another very long subject " * 4,
                        "status": "running",
                    },
                ],
                "log": [
                    "# bad: [bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb] " + "B" * 100,
                    "# good: [aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa] " + "G" * 100,
                ],
            }
        ],
    }

    for args in (
        [],
        ["-l"],
        ["-l", "user-sharder-" + "x" * 55],
        ["-l", "watch-" + "w" * 42],
        ["-l", "bisect-" + "b" * 35],
    ):
        rc, out, err = run_formatter(data, args)
        check(rc == 0 and err == "", "args=%r rc=%d err=%r" % (args, rc, err))
        assert_max_80_cols(out, "adversarial %r" % (args,))


@test
def long_mode_monitor_timeout_and_last_anomaly():
    # 1. Both fields present, each alone, neither, and non-running states.
    data = {
        "sharders": [
            {
                "id": "20261201090000",
                "command": "-c ext4/4k,ext4/1k,ext4/encrypt,ext4/nojournal,ext4/inline -g auto",
                "kernel_version": "6.13.0-rc3",
                "num_shards": 5,
                "percent": 40,
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k",
                        "vm_status": "02:31 ext4/4k 62% generic/475",
                        "state": "running",
                        "percent": 62,
                        "since_update": "42s",
                        "monitor_timeout": "22m0s (exact)",
                    },
                    {
                        "id": "ab",
                        "cfg": "ext4/1k",
                        "vm_status": "02:30 ext4/1k 80% generic/388",
                        "state": "running",
                        "percent": 80,
                        "since_update": "1m15s",
                        "monitor_timeout": "1h0m0s (monitor-timeout)",
                        "last_anomaly": "hung_task on ext4/1k generic/388",
                    },
                    {
                        "id": "ac",
                        "cfg": "ext4/encrypt",
                        "vm_status": "launching",
                        "state": "launching",
                        "percent": 0,
                        "since_update": "3m05s",
                        "monitor_timeout": "1h0m0s (monitor-timeout)",
                    },
                    {
                        "id": "ad",
                        "cfg": "ext4/nojournal",
                        "vm_status": "02:32 ext4/nojournal 10% generic/001",
                        "state": "running",
                        "percent": 10,
                        "since_update": "5s",
                        "last_anomaly": "soft_lockup on ext4/nojournal generic/001",
                    },
                    {
                        "id": "ae",
                        "cfg": "ext4/inline",
                        "vm_status": "done",
                        "state": "done",
                        "percent": 100,
                        "since_update": "12s",
                        "monitor_timeout": "15m0s",
                    },
                ],
            }
        ],
        "watchers": [],
        "bisectors": [],
    }
    rc, out, err = run_formatter(data, ["-l"])
    check(rc == 0 and err == "", (rc, out, err))
    assert_max_80_cols(out, "timeout_and_anomaly")
    lines = out.splitlines()

    aa_line = next(l for l in lines if l.startswith("  aa  "))
    ab_idx = next(i for i, l in enumerate(lines) if l.startswith("  ab  "))
    ac_line = next(l for l in lines if l.startswith("  ac  "))
    ad_idx = next(i for i, l in enumerate(lines) if l.startswith("  ad  "))
    ae_line = next(l for l in lines if l.startswith("  ae  "))

    check(aa_line.endswith("42s/22m0s") and "(exact)" not in aa_line, aa_line)
    check(lines[ab_idx].endswith("1m15s/1h0m0s") and "(monitor-timeout)" not in lines[ab_idx], lines[ab_idx])
    check(lines[ab_idx + 1] == "      last anomaly: hung_task on ext4/1k generic/388", repr(lines[ab_idx + 1]))
    # Launching shard must omit monitor_timeout.
    check(ac_line.endswith("  3m05s") and "/" not in ac_line.rsplit(None, 1)[-1], ac_line)
    # Anomaly alone without monitor_timeout.
    check(lines[ad_idx].endswith("  5s") and "/" not in lines[ad_idx].rsplit(None, 1)[-1], lines[ad_idx])
    check(lines[ad_idx + 1] == "      last anomaly: soft_lockup on ext4/nojournal generic/001", repr(lines[ad_idx + 1]))
    # Done shard must omit monitor_timeout.
    check(ae_line.endswith("  12s") and "/" not in ae_line.rsplit(None, 1)[-1], ae_line)

    # Bare timeout without parenthetical source works on a running shard.
    bare = {
        "sharders": [
            {
                "id": "bare-timeout",
                "command": "-c ext4/4k smoke",
                "kernel_version": "6.13.0",
                "percent": 10,
                "shards": [
                    {
                        "id": "aa",
                        "cfg": "ext4/4k",
                        "vm_status": "02:31 ext4/4k 10% generic/001",
                        "state": "running",
                        "since_update": "8s",
                        "monitor_timeout": "15m0s",
                    }
                ],
            }
        ],
        "watchers": [],
        "bisectors": [],
    }
    rc, out, err = run_formatter(bare, ["-l"])
    check(rc == 0 and err == "" and "8s/15m0s" in out, (rc, out, err))


@test
def watcher_and_bisector_shards_show_timeout_and_anomaly():
    data = sample_full_status()
    # Add timeout and anomaly to the watcher child shard and bisector child shard.
    data["sharders"][1]["shards"][0]["monitor_timeout"] = "18m0s (same-fs-fallback)"
    data["sharders"][1]["shards"][0]["last_anomaly"] = "rcu_stall on ext4/4k generic/013"
    data["sharders"][1]["shards"][1]["monitor_timeout"] = "1h0m0s (monitor-timeout)"
    data["sharders"][2]["shards"][0]["monitor_timeout"] = "25m0s (exact)"
    data["sharders"][2]["shards"][0]["last_anomaly"] = "panic on ext4/4k generic/475"

    for args in (["-l"], ["-l", "ext4-dev"], ["-l", "20261128120000"]):
        rc, out, err = run_formatter(data, args)
        check(rc == 0 and err == "", (args, rc, out, err))
        assert_max_80_cols(out, "nested %r" % (args,))
        if args != ["-l", "20261128120000"]:
            check("18s/18m0s" in out, out)
            check("        last anomaly: rcu_stall on ext4/4k generic/013" in out, out)
            # Launching shard under watcher omits timeout.
            w_launch = next(l for l in out.splitlines() if l.startswith("    ab  "))
            check(w_launch.endswith("  2m01s") and "/" not in w_launch.rsplit(None, 1)[-1], w_launch)
        if args != ["-l", "ext4-dev"]:
            check("42s/25m0s" in out, out)
            check("        last anomaly: panic on ext4/4k generic/475" in out, out)


@test
def timeout_and_anomaly_80_cols_and_control_char_flattening():
    data = {
        "sharders": [
            {
                "id": "ctrl-and-long",
                "command": "-c ext4/data_journal -g auto",
                "kernel_version": "6.14.0",
                "percent": 50,
                "shards": [
                    {
                        "id": "shard001",
                        "cfg": "ext4/data_journal,ext4/bigalloc_4k",
                        "vm_status": "14:22 ext4/data_journal 75% generic/475 with very long extra status message",
                        "state": "running",
                        "since_update": "12h34m56s",
                        "monitor_timeout": "24h0m0s (monitor-timeout)",
                        "last_anomaly": "hung_task\x1b[31m on\r\next4/data_journal\tgeneric/475\x07\x9b0m " + "x" * 90,
                    }
                ],
            }
        ],
        "watchers": [],
        "bisectors": [],
    }
    rc, out, err = run_formatter(data, ["-l"])
    check(rc == 0 and err == "", (rc, out, err))
    assert_max_80_cols(out, "long_timeout_and_anomaly")
    check("\x1b" not in out and "\x07" not in out and "\x9b" not in out and "\r" not in out, repr(out))
    anom_lines = [l for l in out.splitlines() if "last anomaly:" in l]
    check(len(anom_lines) == 1, anom_lines)
    check(
        anom_lines[0].startswith(
            "            last anomaly: hung_task[31m on ext4/data_journal generic/4750m "
        ),
        repr(anom_lines[0]),
    )
    check(anom_lines[0].endswith("..."), repr(anom_lines[0]))
    shard_line = next(l for l in out.splitlines() if l.startswith("  shard001"))
    check("12h34m56s/24h0m0s" in shard_line, repr(shard_line))


@test
def error_handling():
    data = sample_full_status()
    rc, out, err = run_formatter(data, ["-l", "nonexistent"])
    check(rc == 1, "expected exit 1, got %d" % rc)
    check(out == "", "expected empty stdout, got %r" % out)
    check("job not found: nonexistent" in err, err)

    # Mixed existing + missing: prints found job, reports missing, exits 1.
    rc, out, err = run_formatter(data, ["ext4-dev", "missing-id"])
    check(rc == 1, "expected exit 1, got %d" % rc)
    check("ext4-dev" in out, out)
    check("job not found: missing-id" in err, err)

    # Invalid JSON exits 1 with message on stderr.
    rc, out, err = run_formatter("{not-json")
    check(rc == 1 and "invalid JSON" in err, "rc=%d err=%r" % (rc, err))


def make_cli_env(tmp, payload_dict, gcloud_script=None):
    rundir = os.path.join(tmp, "run-fstests")
    os.makedirs(rundir)
    for name in ("util", "config.common", "config.gce"):
        os.symlink(os.path.join(RUN_FSTESTS, name), os.path.join(rundir, name))

    cert_path = os.path.join(tmp, "cert.pem")
    with open(cert_path, "w") as f:
        f.write("dummy-cert\n")

    with open(os.path.join(rundir, ".ltm_instance_test-proj"), "w") as f:
        f.write("GCE_LTM_EXT_IP=127.0.0.1\n")
        f.write("GCE_LTM_SERVER_CERT=%s\n" % cert_path)
        f.write("GCE_LTM_PWD=sekrit\n")

    payload_path = os.path.join(tmp, "status.json")
    with open(payload_path, "w") as f:
        json.dump(payload_dict, f)

    fake_curl = os.path.join(tmp, "fake-curl")
    with open(fake_curl, "w") as f:
        f.write(
            "#!/usr/bin/env python3\n"
            "import json, sys\n"
            "args = sys.argv[1:]\n"
            "url = args[-1]\n"
            "if url.endswith('/login'):\n"
            "    idx = args.index('-c')\n"
            "    with open(args[idx + 1], 'w') as cf:\n"
            "        cf.write('a.test-proj.gce-xfstests\\tFALSE\\t/\\tFALSE\\t0\\tsid\\tok\\n')\n"
            "    print(json.dumps({'status': True, 'msg': 'login succeeded'}))\n"
            "elif url.endswith('/status'):\n"
            "    print(open(%r).read())\n"
            "else:\n"
            "    sys.exit(1)\n" % payload_path
        )
    os.chmod(fake_curl, 0o755)

    bindir = os.path.join(tmp, "bin")
    os.makedirs(bindir)
    if gcloud_script is not None:
        fake_gcloud = os.path.join(bindir, "gcloud")
        with open(fake_gcloud, "w") as f:
            f.write(gcloud_script)
        os.chmod(fake_gcloud, 0o755)

    cfg_path = os.path.join(tmp, "gce-xfstests.cfg")
    with open(cfg_path, "w") as f:
        f.write("GS_BUCKET=test-bucket\n")
        f.write("GCE_PROJECT=test-proj\n")
        f.write("GCE_ZONE=us-central1-c\n")
        f.write("SKIP_GS_CONFIG_UPDATE=yes\n")
        f.write("GCE_CURL=%s\n" % fake_curl)

    env = dict(os.environ)
    env["HOME"] = tmp
    env["XFSTESTS_CONFIG"] = cfg_path
    env["GCE_XFSTESTS_DIR"] = rundir
    env["PATH"] = bindir + ":" + env.get("PATH", "")
    return env


@test
def cli_end_to_end_and_option_validation():
    data = sample_full_status()
    with tempfile.TemporaryDirectory() as tmp:
        env = make_cli_env(tmp, data)

        def run_cli(*args):
            p = subprocess.run(
                [GCE_XFSTESTS, "ltm-info"] + list(args),
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                env=env,
            )
            return p.returncode, p.stdout, p.stderr

        # Help works and exits 0.
        rc, out, err = run_cli("--help")
        check(rc == 0 and "Usage: gce-xfstests ltm-info" in out, (rc, out, err))

        # Invalid option combinations fail with usage on stderr.
        for bad_args in (
            ("-l", "--raw"),
            ("--raw", "-l"),
            ("--raw", "20261129021500"),
            ("20261129021500", "--raw"),
            ("--raw", "--", "20261129021500"),
            ("--unknown-flag",),
        ):
            rc, out, err = run_cli(*bad_args)
            check(rc == 1 and "Usage:" in err, "bad_args=%r -> %r" % (bad_args, (rc, out, err)))

        # Default pretty output suppresses login JSON and matches formatter output.
        rc, out, err = run_cli()
        check(rc == 0 and err == "", (rc, out, err))
        check("login succeeded" not in out, "login leaked into stdout: " + out)
        check("Tests:\n" in out and "Git branch watches:\n" in out and "Bisections:\n" in out, out)
        assert_max_80_cols(out, "cli_default")

        # --raw returns exactly one valid JSON document (even on a fresh login).
        cookie = os.path.join(env["GCE_XFSTESTS_DIR"], ".ltm_cookie_test-proj")
        if os.path.exists(cookie):
            os.remove(cookie)
        rc, out, err = run_cli("--raw")
        check(rc == 0 and err == "", (rc, out, err))
        parsed = json.loads(out)
        check(len(parsed["sharders"]) == 3 and len(parsed["bisectors"]) == 1, parsed)

        # -l <id> shows full bisection history end-to-end.
        rc, out, err = run_cli("-l", "20261128120000")
        check(rc == 0 and err == "", (rc, out, err))
        check("20261128120000-654b01c1  pass" in out, out)
        assert_max_80_cols(out, "cli_long_id")


@test
def get_results_bare_ltm_id_fallback():
    gcloud_log_name = "gcloud.log"
    with tempfile.TemporaryDirectory() as tmp:
        log_path = os.path.join(tmp, gcloud_log_name)
        gcloud_script = (
            "#!/usr/bin/env python3\n"
            "import sys\n"
            "args = sys.argv[1:]\n"
            "with open(%r, 'a') as f:\n"
            "    f.write(' '.join(args) + '\\n')\n"
            "if 'storage' in args and 'ls' in args:\n"
            "    pat = args[-1]\n"
            "    if 'results.ltm-20261128120000-654b01c1.' in pat:\n"
            "        print('gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.tar.xz')\n"
            "        sys.exit(0)\n"
            "    sys.exit(1)\n"
            "sys.exit(0)\n" % log_path
        )
        env = make_cli_env(tmp, {"sharders": [], "watchers": [], "bisectors": []}, gcloud_script)

        # Bare LTM test_id falls back to results.ltm-<id>.*.tar.xz.
        p = subprocess.run(
            [GCE_XFSTESTS, "--no-action", "get-results", "20261128120000-654b01c1"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
            start_new_session=True,
        )
        check(p.returncode == 0, "bare id failed: rc=%d out=%r err=%r" % (p.returncode, p.stdout, p.stderr))
        calls = open(log_path).read().splitlines()
        check(any("results.20261128120000-654b01c1." in c for c in calls), calls)
        check(any("results.ltm-20261128120000-654b01c1." in c for c in calls), calls)

        # Explicit ltm-<id> matches directly without a second fallback query.
        os.remove(log_path)
        p = subprocess.run(
            [GCE_XFSTESTS, "--no-action", "get-results", "ltm-20261128120000-654b01c1"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
            start_new_session=True,
        )
        check(p.returncode == 0, "ltm- id failed: rc=%d out=%r err=%r" % (p.returncode, p.stdout, p.stderr))
        ls_calls = [c for c in open(log_path).read().splitlines() if "storage ls" in c]
        check(len(ls_calls) == 1, "expected 1 ls call, got %r" % ls_calls)


@test
def rm_results_removes_companion_xml():
    with tempfile.TemporaryDirectory() as tmp:
        log_path = os.path.join(tmp, "gcloud.log")
        gcloud_script = (
            "#!/usr/bin/env python3\n"
            "import sys\n"
            "args = sys.argv[1:]\n"
            "with open(%r, 'a') as f:\n"
            "    f.write(' '.join(args) + '\\n')\n"
            "if 'storage' in args and 'ls' in args:\n"
            "    pat = args[-1]\n"
            "    if 'results.ltm-20261128120000-654b01c1.' in pat:\n"
            "        if pat.endswith('.xml'):\n"
            "            print('gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.xml')\n"
            "        else:\n"
            "            print('gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.tar.xz')\n"
            "        sys.exit(0)\n"
            "    if 'results.old-run.' in pat:\n"
            "        print('gs://test-bucket/results/results.old-run.6.6.0.tar.xz')\n"
            "        sys.exit(0)\n"
            "    sys.exit(1)\n"
            "if 'storage' in args and 'rm' in args:\n"
            "    target = args[-1]\n"
            "    if target.endswith('results.old-run.6.6.0.xml'):\n"
            "        sys.stderr.write('ERROR: matched no objects: ' + target + '\\n')\n"
            "        sys.exit(1)\n"
            "    sys.exit(0)\n"
            "sys.exit(0)\n" % log_path
        )
        base_env = make_cli_env(tmp, {"sharders": [], "watchers": [], "bisectors": []}, gcloud_script)
        base_env.pop("GCE_UPLOAD_SUMMARY", None)

        def run_rm(cli_args, extra_env=None):
            if os.path.exists(log_path):
                os.remove(log_path)
            env = dict(base_env)
            if extra_env:
                env.update(extra_env)
            p = subprocess.run(
                [GCE_XFSTESTS] + list(cli_args),
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                env=env,
                start_new_session=True,
            )
            calls = open(log_path).read().splitlines() if os.path.exists(log_path) else []
            rm_targets = [c.split()[-1] for c in calls if "storage rm" in c]
            return p, rm_targets

        # Bare LTM ID removes both tarball and companion XML, but not summary.
        p, rm_targets = run_rm(["rm-results", "20261128120000-654b01c1"])
        check(p.returncode == 0 and p.stderr == "", (p.returncode, p.stdout, p.stderr))
        check(
            rm_targets == [
                "gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.tar.xz",
                "gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.xml",
            ],
            rm_targets,
        )

        # With GCE_UPLOAD_SUMMARY set, also removes the summary text object.
        p, rm_targets = run_rm(
            ["rm-results", "20261128120000-654b01c1"],
            extra_env={"GCE_UPLOAD_SUMMARY": "yes"},
        )
        check(p.returncode == 0 and p.stderr == "", (p.returncode, p.stdout, p.stderr))
        check(
            rm_targets == [
                "gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.tar.xz",
                "gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.xml",
                "gs://test-bucket/results/summary.ltm-20261128120000-654b01c1.6.12.0.txt",
            ],
            rm_targets,
        )

        # Missing companion XML (e.g. older run) is ignored without error noise.
        p, rm_targets = run_rm(["rm-results", "old-run"])
        check(p.returncode == 0 and p.stderr == "", (p.returncode, p.stdout, p.stderr))
        check(
            rm_targets == [
                "gs://test-bucket/results/results.old-run.6.6.0.tar.xz",
                "gs://test-bucket/results/results.old-run.6.6.0.xml",
            ],
            rm_targets,
        )

        # Explicit XML object is removed once without companion/summary attempts.
        p, rm_targets = run_rm(
            ["rm-results", "results.ltm-20261128120000-654b01c1.6.12.0.xml"],
            extra_env={"GCE_UPLOAD_SUMMARY": "yes"},
        )
        check(p.returncode == 0 and p.stderr == "", (p.returncode, p.stdout, p.stderr))
        check(
            rm_targets == [
                "gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.xml",
            ],
            rm_targets,
        )

        # Non-results tarball via rm-gcs is removed once without XML/summary probes.
        p, rm_targets = run_rm(
            ["rm-gcs", "gs://test-bucket/other/archive.tar.xz"],
            extra_env={"GCE_UPLOAD_SUMMARY": "yes"},
        )
        check(p.returncode == 0 and p.stderr == "", (p.returncode, p.stdout, p.stderr))
        check(
            rm_targets == ["gs://test-bucket/other/archive.tar.xz"],
            rm_targets,
        )

        # Earlier "results." path components are preserved when deriving summary URI.
        p, rm_targets = run_rm(
            ["rm-results", "gs://results.bucket/results.sub/results.run1.6.18.0.tar.xz"],
            extra_env={"GCE_UPLOAD_SUMMARY": "yes"},
        )
        check(p.returncode == 0 and p.stderr == "", (p.returncode, p.stdout, p.stderr))
        check(
            rm_targets == [
                "gs://results.bucket/results.sub/results.run1.6.18.0.tar.xz",
                "gs://results.bucket/results.sub/results.run1.6.18.0.xml",
                "gs://results.bucket/results.sub/summary.run1.6.18.0.txt",
            ],
            rm_targets,
        )

        # --no-action prints both tarball and XML rm commands without executing rm.
        p, rm_targets = run_rm(["--no-action", "rm-results", "20261128120000-654b01c1"])
        check(p.returncode == 0, (p.returncode, p.stdout, p.stderr))
        check(rm_targets == [], rm_targets)
        check(
            "storage rm gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.tar.xz"
            in p.stdout,
            p.stdout,
        )
        check(
            "storage rm gs://test-bucket/results/results.ltm-20261128120000-654b01c1.6.12.0.xml"
            in p.stdout,
            p.stdout,
        )


@test
def shutdown_banners_drain_abort_and_kcs():
    # LTM drain banner with active tests.
    data = sample_full_status()
    data["shutdown"] = {
        "mode": "drain",
        "since": "2026-12-07T16:02:45Z",
        "waiting": {"tests": 3, "bisections": 1, "builds": 0},
    }
    rc, out, err = run_formatter(data)
    check(rc == 0 and err == "", (rc, out, err))
    assert_max_80_cols(out, "ltm_drain_banner")
    lines = out.splitlines()
    check(
        lines[0] == "LTM is shutting down (drain since 16:02): waiting for 3 tests, 1 bisection",
        lines[0],
    )
    check(lines[1] == "Tests:", lines[:3])

    # LTM abort banner + KCS abort banner simultaneously.
    data["shutdown"] = {
        "mode": "abort",
        "since": "2026-12-07T16:05:10.500Z",
        "waiting": {"tests": 1, "bisections": 0, "builds": 2},
    }
    data["kcs_shutdown"] = {
        "mode": "abort",
        "since": "2026-12-07T16:05:11Z",
        "waiting": {"tests": 0, "bisections": 0, "builds": 1},
    }
    rc, out, err = run_formatter(data)
    check(rc == 0 and err == "", (rc, out, err))
    assert_max_80_cols(out, "ltm_and_kcs_abort")
    lines = out.splitlines()
    check(
        lines[0] == "LTM is shutting down (abort since 16:05): aborting 1 test, 2 builds",
        lines[0],
    )
    check(
        lines[1] == "KCS is shutting down (abort since 16:05): aborting 1 build",
        lines[1],
    )
    check(lines[2] == "Tests:", lines[:4])

    # KCS-only drain banner (e.g. `gce-xfstests stop-kcs` while LTM runs)
    # when no tests are active.
    empty = {
        "sharders": [],
        "watchers": [],
        "bisectors": [],
        "kcs_shutdown": {
            "mode": "drain",
            "since": "2026-12-07T16:03:00Z",
            "waiting": {"tests": 0, "bisections": 0, "builds": 1},
        },
    }
    rc, out, err = run_formatter(empty)
    check(rc == 0 and err == "", (rc, out, err))
    assert_max_80_cols(out, "kcs_only_empty")
    check(
        out == "KCS is shutting down (drain since 16:03): waiting for 1 build\nNo active tests.\n",
        repr(out),
    )

    # Shutdown with no waiting counts (or all zero) omits the waiting clause,
    # and still shows up when filtering by ID (matching or missing).
    no_wait = {
        "sharders": [],
        "watchers": [],
        "bisectors": [],
        "shutdown": {"mode": "drain", "since": "2026-12-07T16:09:00Z"},
    }
    rc, out, err = run_formatter(no_wait)
    check(rc == 0 and err == "", (rc, out, err))
    check(out == "LTM is shutting down (drain since 16:09)\nNo active tests.\n", repr(out))

    rc, out, err = run_formatter(no_wait, ["missing-job"])
    check(rc == 1 and "job not found: missing-job" in err, (rc, out, err))
    check(out == "LTM is shutting down (drain since 16:09)\n", repr(out))


@test
def shutdown_banner_edge_cases_and_old_server_compat():
    # Wrapping > 80 cols and control-character sanitization.
    wide = {
        "sharders": [],
        "watchers": [],
        "bisectors": [],
        "shutdown": {
            "mode": "drain\x1b[31m",
            "since": "2026-12-07T16:02:00Z",
            "waiting": {"tests": 12, "bisections": 10, "builds": 5},
        },
    }
    rc, out, err = run_formatter(wide)
    check(rc == 0 and err == "", (rc, out, err))
    assert_max_80_cols(out, "wide_shutdown_banner")
    check("\x1b" not in out, repr(out))
    flat = " ".join(out.split())
    check("12 tests" in flat and "10 bisections" in flat and "5 builds" in flat, repr(out))

    # Null / empty / missing shutdown fields produce identical output to old servers.
    base = sample_full_status()
    rc0, out0, err0 = run_formatter(base)
    check(rc0 == 0 and err0 == "", (rc0, out0, err0))
    for extra in (
        {"shutdown": None, "kcs_shutdown": None},
        {"shutdown": {"mode": ""}, "kcs_shutdown": {}},
    ):
        d = dict(base, **extra)
        rc1, out1, err1 = run_formatter(d)
        check(rc1 == 0 and err1 == "" and out1 == out0, (extra, out1))


def main():
    parser = argparse.ArgumentParser(description="Offline tests for gce-ltm-info")
    parser.add_argument("--list", action="store_true", help="List tests and exit")
    parser.add_argument("-k", metavar="SUBSTR", help="Only run matching tests")
    parser.add_argument("-v", "--verbose", action="store_true", help="Verbose output")
    args = parser.parse_args()

    selected = [
        fn for fn in TESTS if not args.k or args.k in fn.__name__
    ]
    if args.list:
        for fn in selected:
            print(fn.__name__)
        return 0

    passed = 0
    failed = 0
    for fn in selected:
        try:
            fn()
            passed += 1
            if args.verbose:
                print("PASS %s" % fn.__name__)
        except Exception as e:
            failed += 1
            print("FAIL %s: %s" % (fn.__name__, e), file=sys.stderr)

    print("%d passed, %d failed" % (passed, failed))
    return 0 if failed == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
