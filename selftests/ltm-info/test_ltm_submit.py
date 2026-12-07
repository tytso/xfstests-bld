#!/usr/bin/env python3
"""Offline tests for `gce-xfstests ltm` and `gce-xfstests kcs` request output.

Covers:
- Default one-line summary output and suppressed `/login` replies
- Leading `--raw` option on `ltm` and `kcs` (and rejection when misplaced)
- Server rejections (`status: false`), login failures, and stale cookie cleanup
- Curl / non-JSON transport errors and stderr routing
- Stray `SUBMIT_FORMAT` environment isolation
- Missing/empty fields, non-object JSON, and control-character sanitization
- Both end-to-end CLI paths (`gce-xfstests ltm`, `gce-xfstests kcs`,
  `gce-xfstests ltm-info`) and direct `send_to_kcs` sourcing
"""

import base64
import json
import os
import re
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
GCE_KCS_FUNCS = RUN_FSTESTS / "util" / "gce-kcs-funcs"


def make_executable(path: Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


FAKE_CURL_TEMPLATE = """#!/usr/bin/env python3
import json
import os
import sys
from pathlib import Path
from urllib.parse import urlparse

spec_path = Path({spec_path!r})
log_path = Path({log_path!r})

argv = sys.argv[1:]
url = argv[-1]
endpoint = urlparse(url).path

cookie_out = None
body = None
i = 0
while i < len(argv):
    if argv[i] == "-c" and i + 1 < len(argv):
        cookie_out = argv[i + 1]
        i += 2
        continue
    if argv[i] == "-d" and i + 1 < len(argv):
        body = argv[i + 1]
        i += 2
        continue
    i += 1

with log_path.open("a", encoding="utf-8") as f:
    f.write(json.dumps({{
        "instance": os.environ.get("GCE_INSTANCE", ""),
        "url": url,
        "endpoint": endpoint,
        "body": body,
    }}) + "\\n")

specs = json.loads(spec_path.read_text(encoding="utf-8"))
entry = specs.get(endpoint)
if entry is None:
    sys.stderr.write(f"unexpected endpoint: {{endpoint}}\\n")
    sys.exit(1)

rc = entry.get("rc", 0)
stderr_text = entry.get("stderr", "")
if stderr_text:
    sys.stderr.write(stderr_text)

if "raw_stdout" in entry:
    stdout_text = entry["raw_stdout"]
elif "json" in entry:
    stdout_text = json.dumps(entry["json"]) + "\\n"
else:
    stdout_text = ""

if endpoint == "/login" and cookie_out and rc == 0:
    j = entry.get("json")
    if isinstance(j, dict) and j.get("status") is True:
        host = urlparse(url).hostname
        Path(cookie_out).write_text(
            f"{{host}}\\tFALSE\\t/\\tFALSE\\t0\\tsingle-session\\ttoken\\n",
            encoding="utf-8",
        )

if stdout_text:
    sys.stdout.write(stdout_text)
sys.exit(rc)
"""


class SubmitHarness:
    def __init__(self, tmp: Path):
        self.tmp = tmp
        self.fake_root = tmp / "repo"
        self.fake_run = self.fake_root / "run-fstests"
        self.fake_run.mkdir(parents=True)
        (self.fake_root / "test-appliance").symlink_to(REPO_ROOT / "test-appliance")

        for entry in RUN_FSTESTS.iterdir():
            if (
                entry.name.startswith(".")
                or entry.name in ("disks", "logs")
                or entry.name.endswith("~")
            ):
                continue
            (self.fake_run / entry.name).symlink_to(entry)

        self.cert = tmp / "cert.pem"
        self.cert.write_text("dummy-cert\n", encoding="utf-8")

        (self.fake_run / ".ltm_instance_testproj").write_text(
            f"GCE_LTM_SERVER_CERT={self.cert}\n"
            "GCE_LTM_NAME=xfstests-ltm\n"
            "GCE_LTM_EXT_IP=127.0.0.1\n"
            "GCE_LTM_PWD=sekrit\n",
            encoding="utf-8",
        )
        (self.fake_run / ".kcs_instance_testproj").write_text(
            f"GCE_KCS_SERVER_CERT={self.cert}\n"
            "GCE_KCS_NAME=xfstests-kcs\n"
            "GCE_KCS_EXT_IP=127.0.0.1\n"
            "GCE_KCS_PWD=sekrit\n",
            encoding="utf-8",
        )

        self.spec_path = tmp / "responses.json"
        self.log_path = tmp / "calls.jsonl"
        self.fake_curl = tmp / "fake-curl"
        make_executable(
            self.fake_curl,
            FAKE_CURL_TEMPLATE.format(
                spec_path=str(self.spec_path),
                log_path=str(self.log_path),
            ),
        )

        self.fake_bin = tmp / "bin"
        self.fake_bin.mkdir()
        self.gcloud_log = tmp / "gcloud.jsonl"
        make_executable(
            self.fake_bin / "gcloud",
            f"""#!/usr/bin/env python3
import json
import sys
from pathlib import Path

log_path = Path({str(self.gcloud_log)!r})
argv = sys.argv[1:]
with log_path.open("a", encoding="utf-8") as f:
    f.write(json.dumps(argv) + "\\n")

joined = " ".join(argv)
if "storage ls" in joined and "build_config" in joined:
    print("gs://test-bucket/build_config")
    sys.exit(0)
if "storage hash" in joined:
    target = argv[-1]
    if not target.startswith("gs://"):
        print("md5_hash: localfakehash==")
        sys.exit(0)
    sys.exit(1)
if "storage cp" in joined:
    sys.exit(0)
sys.exit(1)
""",
        )
        make_executable(
            self.fake_bin / "git",
            """#!/bin/bash
if test "${1:-}" = "ls-remote"; then
    printf '0123456789abcdef0123456789abcdef01234567\\trefs/heads/master\\n'
    printf '1111111111111111111111111111111111111111\\trefs/tags/v6.11\\n'
    printf '2222222222222222222222222222222222222222\\trefs/tags/v6.12\\n'
    exit 0
fi
exit 1
""",
        )

        self.fake_home = tmp / "home"
        cfg_dir = self.fake_home / ".config"
        cfg_dir.mkdir(parents=True)
        (cfg_dir / "gce-xfstests").write_text(
            "GS_BUCKET=test-bucket\n"
            "GCE_PROJECT=testproj\n"
            "GCE_ZONE=us-central1-c\n"
            "GCE_KERNEL=gs://test-bucket/bzImage\n"
            "GIT_REPO=https://example.com/linux.git\n"
            f"GCE_CURL={self.fake_curl}\n",
            encoding="utf-8",
        )

        self.env = os.environ.copy()
        self.env.update(
            {
                "HOME": str(self.fake_home),
                "GCE_XFSTESTS_DIR": str(self.fake_run),
                "SKIP_GS_CONFIG_UPDATE": "yes",
                "GCE_NO_NETWORK_PROBES": "yes",
                "GCE_CURL_RETRY_TIMEOUT": "0",
                "PATH": f"{self.fake_bin}:{self.env.get('PATH', '')}",
            }
        )
        self.env.pop("XFSTESTS_CONFIG", None)
        self.env.pop("SUBMIT_FORMAT", None)

        self.set_responses()

    @property
    def ltm_cookie(self) -> Path:
        return self.fake_run / ".ltm_cookie_testproj"

    @property
    def kcs_cookie(self) -> Path:
        return self.fake_run / ".kcs_cookie_testproj"

    def set_responses(self, **overrides) -> None:
        specs = {
            "/login": {"json": {"status": True, "testID": "", "msg": "login succeeded"}},
            "/gce-xfstests": {
                "json": {
                    "status": True,
                    "testID": "20261201011510",
                    "msg": "Launching tests",
                }
            },
            "/status": {"json": {"sharders": [], "watchers": [], "bisectors": []}},
        }
        specs.update(overrides)
        self.spec_path.write_text(json.dumps(specs), encoding="utf-8")

    def reset_calls(self) -> None:
        if self.log_path.exists():
            self.log_path.unlink()

    def calls(self) -> list[dict]:
        if not self.log_path.exists():
            return []
        return [
            json.loads(line)
            for line in self.log_path.read_text(encoding="utf-8").splitlines()
            if line.strip()
        ]

    def gcloud_calls(self) -> list[list[str]]:
        if not self.gcloud_log.exists():
            return []
        return [
            json.loads(line)
            for line in self.gcloud_log.read_text(encoding="utf-8").splitlines()
            if line.strip()
        ]

    def run_cli(
        self, args: list[str], extra_env: dict[str, str] | None = None
    ) -> subprocess.CompletedProcess:
        env = dict(self.env)
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            [str(self.fake_run / "gce-xfstests"), *args],
            env=env,
            capture_output=True,
            text=True,
        )

    def run_kcs_func(
        self, script_tail: str, extra_env: dict[str, str] | None = None
    ) -> subprocess.CompletedProcess:
        env = dict(self.env)
        if extra_env:
            env.update(extra_env)
        script = (
            f"DIR={str(self.fake_run)!r}\n"
            "GCE_PROJECT=testproj\n"
            "GCE_ZONE=us-central1-c\n"
            "GS_BUCKET=test-bucket\n"
            "GCE_ACCOUNT=\n"
            f"GCE_CURL={str(self.fake_curl)!r}\n"
            'run_gcloud() { gcloud "$@"; }\n'
            'run_gcloud_always() { gcloud "$@"; }\n'
            'run_gce_curl() { local inst="$1"; shift; '
            'GCE_INSTANCE="$inst" "$GCE_CURL" "$@"; }\n'
            'eval "$(sed -n \'/^    function run_gce_curl_retry ()/,/^    }/p\' '
            '"$DIR/util/get-config")"\n'
            '. "$DIR/util/gce-kcs-funcs"\n'
            + script_tail
        )
        return subprocess.run(
            ["bash", "-c", script],
            env=env,
            capture_output=True,
            text=True,
        )


LTM_BASE_ARGS = [
    "--skip-kernel-arch-probe",
    "--kernel",
    "gs://test-bucket/bzImage",
    "-c",
    "ext4/4k",
    "smoke",
]


class TestLtmAndKcsSubmitOutput(unittest.TestCase):
    def test_fresh_login_and_reuse_ltm_summary(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            self.assertFalse(h.ltm_cookie.exists())

            res = h.run_cli(["ltm", *LTM_BASE_ARGS])
            self.assertEqual(res.returncode, 0, f"stdout={res.stdout!r} stderr={res.stderr!r}")
            self.assertEqual(res.stdout, "Launching tests (test ID 20261201011510)\n")
            self.assertEqual(res.stderr, "")
            self.assertNotIn("login succeeded", res.stdout)
            self.assertTrue(h.ltm_cookie.exists())
            self.assertEqual([c["endpoint"] for c in h.calls()], ["/login", "/gce-xfstests"])

            # Second call reuses the cookie without hitting /login again.
            h.reset_calls()
            res2 = h.run_cli(["ltm", *LTM_BASE_ARGS])
            self.assertEqual(res2.returncode, 0, f"stdout={res2.stdout!r} stderr={res2.stderr!r}")
            self.assertEqual(res2.stdout, "Launching tests (test ID 20261201011510)\n")
            self.assertEqual(res2.stderr, "")
            self.assertEqual([c["endpoint"] for c in h.calls()], ["/gce-xfstests"])

    def test_all_server_success_messages_and_unwatch(self):
        cases = [
            (
                "ltm_tests",
                ["ltm", *LTM_BASE_ARGS],
                {"status": True, "testID": "20261201011510", "msg": "Launching tests"},
                "Launching tests (test ID 20261201011510)\n",
            ),
            (
                "ltm_commit",
                [
                    "ltm",
                    "--skip-kernel-arch-probe",
                    "--commit",
                    "v6.12",
                    "-c",
                    "ext4/4k",
                    "smoke",
                ],
                {
                    "status": True,
                    "testID": "20261201011511",
                    "msg": "Calling KCS to build kernel",
                },
                "Calling KCS to build kernel (test ID 20261201011511)\n",
            ),
            (
                "ltm_watch",
                [
                    "ltm",
                    "--skip-kernel-arch-probe",
                    "--watch",
                    "master",
                    "-c",
                    "ext4/4k",
                    "smoke",
                ],
                {
                    "status": True,
                    "testID": "20261201011512",
                    "msg": "Git repo monitor initiating",
                },
                "Git repo monitor initiating (test ID 20261201011512)\n",
            ),
            (
                "ltm_bisect",
                [
                    "ltm",
                    "--skip-kernel-arch-probe",
                    "--bisect-good",
                    "v6.11",
                    "--bisect-bad",
                    "v6.12",
                    "-c",
                    "ext4/4k",
                    "generic/001",
                ],
                {
                    "status": True,
                    "testID": "20261201011513",
                    "msg": "Calling KCS to initiate git bisect",
                },
                "Calling KCS to initiate git bisect (test ID 20261201011513)\n",
            ),
            (
                "ltm_unwatch",
                ["ltm", "--skip-kernel-arch-probe", "--unwatch", "20261201011512"],
                {"status": True, "testID": "", "msg": "Git repo monitor terminated"},
                "Git repo monitor terminated\n",
            ),
            (
                "kcs_commit",
                ["kcs", "--commit", "v6.12"],
                {
                    "status": True,
                    "testID": "20261201011514",
                    "msg": "Building kernel for user",
                },
                "Building kernel for user (test ID 20261201011514)\n",
            ),
        ]

        for name, args, reply, expected in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                h = SubmitHarness(Path(tmp))
                h.set_responses(**{"/gce-xfstests": {"json": reply}})
                res = h.run_cli(args)
                self.assertEqual(
                    res.returncode, 0, f"stdout={res.stdout!r} stderr={res.stderr!r}"
                )
                self.assertEqual(res.stdout, expected)
                self.assertEqual(res.stderr, "")

    def test_raw_mode_on_fresh_login_and_stripped_from_orig_cmdline(self):
        cases = [
            (
                "ltm",
                ["ltm", "--raw", *LTM_BASE_ARGS],
                {"status": True, "testID": "20261201011510", "msg": "Launching tests"},
            ),
            (
                "kcs",
                ["kcs", "--raw", "--commit", "v6.12"],
                {
                    "status": True,
                    "testID": "20261201011514",
                    "msg": "Building kernel for user",
                },
            ),
        ]
        for name, args, reply in cases:
            with self.subTest(cmd=name), tempfile.TemporaryDirectory() as tmp:
                h = SubmitHarness(Path(tmp))
                h.set_responses(**{"/gce-xfstests": {"json": reply}})
                res = h.run_cli(args)
                self.assertEqual(
                    res.returncode, 0, f"stdout={res.stdout!r} stderr={res.stderr!r}"
                )
                self.assertEqual(res.stderr, "")
                # Exactly one valid JSON document on stdout (no login JSON).
                self.assertEqual(json.loads(res.stdout), reply)
                calls = h.calls()
                self.assertEqual([c["endpoint"] for c in calls], ["/login", "/gce-xfstests"])
                req_body = json.loads(calls[-1]["body"])
                decoded = base64.b64decode(req_body["orig_cmdline"]).decode("utf-8")
                self.assertNotIn("--raw", decoded)

    def test_ltm_rejection_default_and_raw(self):
        reply = {
            "status": False,
            "testID": "",
            "msg": 'invalid test configuration: unknown group "quik"',
        }
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            h.set_responses(**{"/gce-xfstests": {"json": reply}})

            res = h.run_cli(["ltm", *LTM_BASE_ARGS])
            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertEqual(
                res.stderr,
                'LTM rejected the request: invalid test configuration: unknown group "quik"\n',
            )

            res_raw = h.run_cli(["ltm", "--raw", *LTM_BASE_ARGS])
            self.assertEqual(res_raw.returncode, 1)
            self.assertEqual(json.loads(res_raw.stdout), reply)
            self.assertEqual(
                res_raw.stderr,
                'LTM rejected the request: invalid test configuration: unknown group "quik"\n',
            )

            # Empty msg falls back to generic "Request failed." without dangling colon.
            h.set_responses(**{"/gce-xfstests": {"json": {"status": False, "msg": ""}}})
            res_empty = h.run_cli(["ltm", *LTM_BASE_ARGS])
            self.assertEqual(res_empty.returncode, 1)
            self.assertEqual(res_empty.stdout, "")
            self.assertEqual(res_empty.stderr, "Request failed.\n")

    def test_ltm_login_rejection_and_stale_cookie_removal(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            h.set_responses(
                **{
                    "/login": {
                        "json": {"status": False, "testID": "", "msg": "Wrong password"}
                    }
                }
            )
            for extra in ([], ["--raw"]):
                with self.subTest(extra=extra):
                    res = h.run_cli(["ltm", *extra, *LTM_BASE_ARGS])
                    self.assertEqual(res.returncode, 1)
                    self.assertEqual(res.stdout, "")
                    self.assertEqual(res.stderr, "LTM login failed: Wrong password\n")
                    self.assertFalse(h.ltm_cookie.exists())

        for stale_msg in ("Login failed", "Failed to retrieve user session"):
            with self.subTest(stale_msg=stale_msg), tempfile.TemporaryDirectory() as tmp:
                h = SubmitHarness(Path(tmp))
                h.ltm_cookie.write_text(
                    "a.testproj.gce-xfstests\tFALSE\t/\tFALSE\t0\tsingle-session\tstale\n",
                    encoding="utf-8",
                )
                h.set_responses(
                    **{
                        "/gce-xfstests": {
                            "json": {"status": False, "testID": "", "msg": stale_msg}
                        }
                    }
                )
                res = h.run_cli(["ltm", *LTM_BASE_ARGS])
                self.assertEqual(res.returncode, 1)
                self.assertEqual(res.stdout, "")
                self.assertEqual(res.stderr, f"LTM rejected the request: {stale_msg}\n")
                self.assertFalse(h.ltm_cookie.exists())

    def test_ltm_info_rejection_default_and_raw(self):
        reply = {"status": False, "testID": "", "msg": "Login failed"}
        for args, expect_raw in (([], False), (["--raw"], True)):
            with self.subTest(args=args), tempfile.TemporaryDirectory() as tmp:
                h = SubmitHarness(Path(tmp))
                h.ltm_cookie.write_text(
                    "a.testproj.gce-xfstests\tFALSE\t/\tFALSE\t0\tsingle-session\tstale\n",
                    encoding="utf-8",
                )
                h.set_responses(**{"/status": {"json": reply}})
                res = h.run_cli(["ltm-info", *args])
                self.assertEqual(res.returncode, 1)
                if expect_raw:
                    self.assertEqual(json.loads(res.stdout), reply)
                else:
                    self.assertEqual(res.stdout, "")
                self.assertEqual(res.stderr, "LTM rejected the request: Login failed\n")
                self.assertFalse(h.ltm_cookie.exists())

    def test_curl_failure_and_non_json_body(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            h.ltm_cookie.write_text(
                "a.testproj.gce-xfstests\tFALSE\t/\tFALSE\t0\tsingle-session\tok\n",
                encoding="utf-8",
            )
            # Curl transport error (non-zero exit, empty stdout).
            h.set_responses(
                **{
                    "/gce-xfstests": {
                        "rc": 7,
                        "raw_stdout": "",
                        "stderr": "curl: (7) Failed to connect\n",
                    }
                }
            )
            res = h.run_cli(["ltm", *LTM_BASE_ARGS])
            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertIn("Failed to connect", res.stderr)
            self.assertIn("Request failed.", res.stderr)
            self.assertIn("launch-ltm", res.stderr)

            # HTTP 502 / non-JSON body.
            h.set_responses(
                **{"/gce-xfstests": {"rc": 0, "raw_stdout": "502 Bad Gateway\n"}}
            )
            res_html = h.run_cli(["ltm", "--raw", *LTM_BASE_ARGS])
            self.assertEqual(res_html.returncode, 1)
            self.assertEqual(res_html.stdout, "")
            self.assertIn("502 Bad Gateway", res_html.stderr)
            self.assertIn("Request failed.", res_html.stderr)
            self.assertIn("launch-ltm", res_html.stderr)

            # Non-JSON failure during login.
            h.ltm_cookie.unlink()
            h.set_responses(**{"/login": {"rc": 0, "raw_stdout": "Wrong password\n"}})
            res_login = h.run_cli(["ltm", *LTM_BASE_ARGS])
            self.assertEqual(res_login.returncode, 1)
            self.assertEqual(res_login.stdout, "")
            self.assertIn("Wrong password", res_login.stderr)
            self.assertIn("Login failed.", res_login.stderr)
            self.assertIn("launch-ltm", res_login.stderr)
            self.assertFalse(h.ltm_cookie.exists())

    def test_misplaced_raw_fails_before_curl(self):
        bad_invocations = [
            ["ltm", "--skip-kernel-arch-probe", "--kernel", "gs://test-bucket/bzImage", "-c", "ext4/4k", "--raw", "smoke"],
            ["ltm", "--raw", "--raw", *LTM_BASE_ARGS],
            ["kcs", "--commit", "v6.12", "--raw"],
            ["kcs", "--raw", "--raw", "--commit", "v6.12"],
        ]
        for args in bad_invocations:
            with self.subTest(args=args), tempfile.TemporaryDirectory() as tmp:
                h = SubmitHarness(Path(tmp))
                res = h.run_cli(args)
                self.assertNotEqual(res.returncode, 0)
                self.assertEqual(h.calls(), [], "fake curl should not be called")

    def test_stray_submit_format_env_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            res_ltm = h.run_cli(
                ["ltm", *LTM_BASE_ARGS],
                extra_env={"SUBMIT_FORMAT": "raw"},
            )
            self.assertEqual(
                res_ltm.returncode,
                0,
                f"stdout={res_ltm.stdout!r} stderr={res_ltm.stderr!r}",
            )
            self.assertEqual(
                res_ltm.stdout, "Launching tests (test ID 20261201011510)\n"
            )
            self.assertEqual(res_ltm.stderr, "")

            h.set_responses(
                **{
                    "/gce-xfstests": {
                        "json": {
                            "status": True,
                            "testID": "20261201011514",
                            "msg": "Building kernel for user",
                        }
                    }
                }
            )
            res_kcs = h.run_cli(
                ["kcs", "--commit", "v6.12"],
                extra_env={"SUBMIT_FORMAT": "raw"},
            )
            self.assertEqual(
                res_kcs.returncode,
                0,
                f"stdout={res_kcs.stdout!r} stderr={res_kcs.stderr!r}",
            )
            self.assertEqual(
                res_kcs.stdout, "Building kernel for user (test ID 20261201011514)\n"
            )
            self.assertEqual(res_kcs.stderr, "")

    def test_missing_fields_non_object_and_control_char_sanitization(self):
        cases = [
            ("missing_both", {"status": True}, "Request accepted\n"),
            (
                "empty_msg_with_id",
                {"status": True, "msg": "", "testID": "t-42"},
                "Request accepted (test ID t-42)\n",
            ),
            ("non_object_array", [], "Request accepted\n"),
            (
                "control_chars_stripped",
                {
                    "status": True,
                    "msg": "Launching\t\x1b[31mtests\x07\r\x7f\x9b31m\nnext",
                    "testID": "id\x1b]0;title\x07-1",
                },
                "Launching\t[31mtests31m\nnext (test ID id]0;title-1)\n",
            ),
        ]
        for name, payload, expected in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as tmp:
                h = SubmitHarness(Path(tmp))
                h.set_responses(**{"/gce-xfstests": {"json": payload}})
                res = h.run_cli(["ltm", *LTM_BASE_ARGS])
                self.assertEqual(
                    res.returncode, 0, f"stdout={res.stdout!r} stderr={res.stderr!r}"
                )
                self.assertEqual(res.stdout, expected)
                self.assertEqual(res.stderr, "")

        # Control characters in rejection messages are stripped as well.
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            h.set_responses(
                **{
                    "/gce-xfstests": {
                        "json": {
                            "status": False,
                            "msg": "bad \x1b[31mgroup\x07\r\x9b0m\tline1\nline2",
                        }
                    }
                }
            )
            res = h.run_cli(["ltm", *LTM_BASE_ARGS])
            self.assertEqual(res.returncode, 1)
            self.assertEqual(res.stdout, "")
            self.assertEqual(
                res.stderr,
                "LTM rejected the request: bad [31mgroup0m\tline1\nline2\n",
            )

    def test_send_to_kcs_function_level(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            reply = {
                "status": True,
                "testID": "kcs-2026120101",
                "msg": "Building kernel for user",
            }
            h.set_responses(**{"/gce-xfstests": {"json": reply}})

            # Fresh login + default summary.
            res = h.run_kcs_func("COMMIT=v6.12 send_to_kcs Y21k\n")
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(
                res.stdout, "Building kernel for user (test ID kcs-2026120101)\n"
            )
            self.assertEqual(res.stderr, "")
            self.assertTrue(h.kcs_cookie.exists())

            # Raw mode on fresh login returns single JSON document.
            h.kcs_cookie.unlink()
            res_raw = h.run_kcs_func("SUBMIT_FORMAT=raw COMMIT=v6.12 send_to_kcs Y21k\n")
            self.assertEqual(res_raw.returncode, 0, res_raw.stderr)
            self.assertEqual(json.loads(res_raw.stdout), reply)
            self.assertEqual(res_raw.stderr, "")

            # Rejection default and raw.
            rej = {"status": False, "testID": "", "msg": "KCS server is shutting down"}
            h.set_responses(**{"/gce-xfstests": {"json": rej}})
            res_rej = h.run_kcs_func("COMMIT=v6.12 send_to_kcs Y21k\n")
            self.assertEqual(res_rej.returncode, 1)
            self.assertEqual(res_rej.stdout, "")
            self.assertEqual(
                res_rej.stderr,
                "KCS rejected the request: KCS server is shutting down\n",
            )

            res_rej_raw = h.run_kcs_func(
                "SUBMIT_FORMAT=raw COMMIT=v6.12 send_to_kcs Y21k\n"
            )
            self.assertEqual(res_rej_raw.returncode, 1)
            self.assertEqual(json.loads(res_rej_raw.stdout), rej)
            self.assertEqual(
                res_rej_raw.stderr,
                "KCS rejected the request: KCS server is shutting down\n",
            )

            # Stale cookie removal.
            for stale_msg in ("Login failed", "Failed to retrieve user session"):
                h.kcs_cookie.write_text(
                    "a.testproj.gce-xfstests\tFALSE\t/\tFALSE\t0\tsingle-session\tstale\n",
                    encoding="utf-8",
                )
                h.set_responses(
                    **{"/gce-xfstests": {"json": {"status": False, "msg": stale_msg}}}
                )
                res_stale = h.run_kcs_func("COMMIT=v6.12 send_to_kcs Y21k\n")
                self.assertEqual(res_stale.returncode, 1)
                self.assertEqual(res_stale.stdout, "")
                self.assertEqual(
                    res_stale.stderr, f"KCS rejected the request: {stale_msg}\n"
                )
                self.assertFalse(h.kcs_cookie.exists())

            # Login rejection.
            h.set_responses(
                **{"/login": {"json": {"status": False, "msg": "Wrong password"}}}
            )
            res_login_rej = h.run_kcs_func(
                "SUBMIT_FORMAT=raw COMMIT=v6.12 send_to_kcs Y21k\n"
            )
            self.assertEqual(res_login_rej.returncode, 1)
            self.assertEqual(res_login_rej.stdout, "")
            self.assertEqual(res_login_rej.stderr, "KCS login failed: Wrong password\n")
            self.assertFalse(h.kcs_cookie.exists())

            # Non-JSON / curl error routes hints to stderr.
            h.kcs_cookie.write_text(
                "a.testproj.gce-xfstests\tFALSE\t/\tFALSE\t0\tsingle-session\tok\n",
                encoding="utf-8",
            )
            h.set_responses(**{"/gce-xfstests": {"rc": 0, "raw_stdout": "bad gateway\n"}})
            res_bad = h.run_kcs_func("COMMIT=v6.12 send_to_kcs Y21k\n")
            self.assertEqual(res_bad.returncode, 1)
            self.assertEqual(res_bad.stdout, "")
            self.assertIn("bad gateway", res_bad.stderr)
            self.assertIn("Request failed.", res_bad.stderr)
            self.assertIn("launch-kcs", res_bad.stderr)

            # Control-char sanitization & missing msg fallback.
            h.set_responses(
                **{
                    "/gce-xfstests": {
                        "json": {"status": True, "msg": "", "testID": "k\x1b[1m1"}
                    }
                }
            )
            res_clean = h.run_kcs_func("COMMIT=v6.12 send_to_kcs Y21k\n")
            self.assertEqual(res_clean.returncode, 0, res_clean.stderr)
            self.assertEqual(res_clean.stdout, "Request accepted (test ID k[1m1)\n")
            self.assertEqual(res_clean.stderr, "")

            # Stubbed kcs_post_json leaving KCS_POST_RESP unset succeeds under set -e.
            res_stub = h.run_kcs_func(
                "set -e\n"
                "kcs_post_json() { return 0; }\n"
                "COMMIT=v6.12 send_to_kcs Y21k\n"
            )
            self.assertEqual(res_stub.returncode, 0, res_stub.stderr)
            self.assertEqual(res_stub.stdout, "")
            self.assertEqual(res_stub.stderr, "")

    def test_ltm_omits_default_test_run_id_and_preserves_explicit(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))

            # Without --testrunid, test_run_id is omitted so LTM generates it,
            # and any stray TESTRUNID/ONERUN_ID in the environment is ignored.
            res = h.run_cli(
                ["ltm", *LTM_BASE_ARGS],
                extra_env={"TESTRUNID": "leaked-id", "ONERUN_ID": "leaked-onerun"},
            )
            self.assertEqual(res.returncode, 0, f"stdout={res.stdout!r} stderr={res.stderr!r}")
            submit_calls = [c for c in h.calls() if c["endpoint"] == "/gce-xfstests"]
            self.assertEqual(len(submit_calls), 1)
            body = json.loads(submit_calls[0]["body"])
            self.assertNotIn("test_run_id", body.get("options", {}))

            # Explicit --testrunid is forwarded verbatim.
            h.reset_calls()
            res_exp = h.run_cli(["ltm", "--testrunid", "custom-id", *LTM_BASE_ARGS])
            self.assertEqual(
                res_exp.returncode,
                0,
                f"stdout={res_exp.stdout!r} stderr={res_exp.stderr!r}",
            )
            submit_calls = [c for c in h.calls() if c["endpoint"] == "/gce-xfstests"]
            self.assertEqual(len(submit_calls), 1)
            body_exp = json.loads(submit_calls[0]["body"])
            self.assertEqual(body_exp["options"]["test_run_id"], "custom-id")

    def test_ltm_onerun_uploads_isolated_and_explicit_preserved(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            h = SubmitHarness(tmp_path)
            local_kernel = tmp_path / "bzImage"
            local_kernel.write_bytes(b"fake-kernel-image\n")
            local_modules = tmp_path / "modules.tar.xz"
            local_modules.write_bytes(b"fake-modules-archive\n")

            # Seed the login cookie first so parallel launches hit /gce-xfstests directly.
            h.ltm_cookie.write_text(
                "a.testproj.gce-xfstests\tFALSE\t/\tFALSE\t0\tsingle-session\tok\n",
                encoding="utf-8",
            )

            args = [
                str(h.fake_run / "gce-xfstests"),
                "ltm",
                "--skip-kernel-arch-probe",
                "--kernel",
                str(local_kernel),
                "--modules",
                str(local_modules),
                "-c",
                "ext4/4k",
                "smoke",
            ]
            env = dict(h.env)
            env["ONERUN_ID"] = "leaked-from-env"
            p1 = subprocess.Popen(args, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            p2 = subprocess.Popen(args, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            out1, err1 = p1.communicate(timeout=30)
            out2, err2 = p2.communicate(timeout=30)
            self.assertEqual(p1.returncode, 0, f"stdout={out1!r} stderr={err1!r}")
            self.assertEqual(p2.returncode, 0, f"stdout={out2!r} stderr={err2!r}")

            submit_calls = [c for c in h.calls() if c["endpoint"] == "/gce-xfstests"]
            self.assertEqual(len(submit_calls), 2)
            kernels = []
            for c in submit_calls:
                body = json.loads(c["body"])
                self.assertNotIn("test_run_id", body.get("options", {}))
                gs_kernel = body["options"]["gs_kernel"]
                self.assertRegex(
                    gs_kernel,
                    r"^gs://test-bucket/\d{14}-\d+-[0-9a-f]{8}-onerun\.bzImage$",
                )
                kernels.append(gs_kernel)
            self.assertNotEqual(kernels[0], kernels[1])

            cp_dests = [
                argv[-1]
                for argv in h.gcloud_calls()
                if "storage" in argv and "cp" in argv
            ]
            kernel_dests = [d for d in cp_dests if d.endswith("-onerun.bzImage")]
            module_dests = [d for d in cp_dests if "/modules-" in d and d.endswith("-onerun")]
            self.assertEqual(sorted(kernel_dests), sorted(kernels))
            self.assertEqual(len(module_dests), 2)
            self.assertNotEqual(module_dests[0], module_dests[1])
            for m in module_dests:
                self.assertRegex(
                    m,
                    r"^gs://test-bucket/modules-\d{14}-\d+-[0-9a-f]{8}-onerun$",
                )
            # Each invocation reuses its own ONERUN_ID across kernel and modules.
            kernel_ids = {
                d.removeprefix("gs://test-bucket/").removesuffix("-onerun.bzImage")
                for d in kernel_dests
            }
            module_ids = {
                d.removeprefix("gs://test-bucket/modules-").removesuffix("-onerun")
                for d in module_dests
            }
            self.assertEqual(kernel_ids, module_ids)

            # Explicit --testrunid retains <testrunid>-onerun.<ext> and modules-<testrunid>-onerun.
            h.reset_calls()
            h.gcloud_log.unlink()
            res_exp = h.run_cli(
                [
                    "ltm",
                    "--testrunid",
                    "run1",
                    "--skip-kernel-arch-probe",
                    "--kernel",
                    str(local_kernel),
                    "--modules",
                    str(local_modules),
                    "-c",
                    "ext4/4k",
                    "smoke",
                ]
            )
            self.assertEqual(
                res_exp.returncode,
                0,
                f"stdout={res_exp.stdout!r} stderr={res_exp.stderr!r}",
            )
            submit_calls = [c for c in h.calls() if c["endpoint"] == "/gce-xfstests"]
            self.assertEqual(len(submit_calls), 1)
            body_exp = json.loads(submit_calls[0]["body"])
            self.assertEqual(body_exp["options"]["test_run_id"], "run1")
            self.assertEqual(
                body_exp["options"]["gs_kernel"],
                "gs://test-bucket/run1-onerun.bzImage",
            )
            cp_dests_exp = [
                argv[-1]
                for argv in h.gcloud_calls()
                if "storage" in argv and "cp" in argv
            ]
            self.assertIn("gs://test-bucket/run1-onerun.bzImage", cp_dests_exp)
            self.assertIn("gs://test-bucket/modules-run1-onerun", cp_dests_exp)

    def test_direct_non_ltm_no_action_keeps_instance_name(self):
        with tempfile.TemporaryDirectory() as tmp:
            h = SubmitHarness(Path(tmp))
            (h.fake_home / ".config" / "gce-xfstests").write_text(
                "GS_BUCKET=test-bucket\n"
                "GCE_PROJECT=testproj\n"
                "GCE_ZONE=us-central1-c\n"
                "GCE_KERNEL=gs://test-bucket/bzImage\n",
                encoding="utf-8",
            )
            res = h.run_cli(
                [
                    "--no-action",
                    "--skip-kernel-arch-probe",
                    "--machtype",
                    "n1-standard-2",
                    "--kernel",
                    "gs://test-bucket/bzImage",
                    "-c",
                    "ext4/4k",
                    "smoke",
                ],
                extra_env={"USER": "alice"},
            )
            self.assertEqual(res.returncode, 0, f"stdout={res.stdout!r} stderr={res.stderr!r}")
            self.assertRegex(
                res.stdout,
                r"Launching xfstests-alice-\d{14} using n1-standard-2\.\.\.",
            )
            self.assertRegex(
                res.stdout,
                r"instances create xfstests-alice-\d{14} ",
            )


if __name__ == "__main__":
    unittest.main()
