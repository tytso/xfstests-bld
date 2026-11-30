#!/usr/bin/env python3
"""Offline self-test suite for `run-fstests/util/gce-ltm-info`."""

import argparse
import json
import os
import subprocess
import sys

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
FORMATTER = os.path.join(REPO_ROOT, "run-fstests", "util", "gce-ltm-info")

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
