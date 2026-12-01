#!/usr/bin/env python3
"""Offline self-test suite for --max-shards CLI validation and LTM serialization (#16).

Exercises:
- validate_max_shards() boundary and error handling in run-fstests/util/parse_cli
- send_to_ltm() JSON integer serialization and guardrails in run-fstests/util/gce-ltm-funcs
- End-to-end offline gce-xfstests / kvm-xfstests CLI invocations (LTM, --max-shards N,
  --max-shards=N, stray MAX_SHARDS env isolation, non-LTM rejection, KCS rejection,
  KVM rejection)
- Bash completion registration for --max-shards
"""

import base64
import json
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
PARSE_CLI = RUN_FSTESTS / "util" / "parse_cli"
GCE_LTM_FUNCS = RUN_FSTESTS / "util" / "gce-ltm-funcs"
BASH_COMPLETION = RUN_FSTESTS / "bash-completion"


def make_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


class TestValidateMaxShards(unittest.TestCase):
    def _run_validate(self, value: str) -> subprocess.CompletedProcess:
        script = (
            "set -e\n"
            f"eval \"$(sed -n '/^validate_max_shards()/,/^}}/p' '{PARSE_CLI}')\"\n"
            'validate_max_shards "$1" "--max-shards"\n'
        )
        return subprocess.run(
            ["bash", "-c", script, "_", value],
            capture_output=True,
            text=True,
        )

    def test_accepts_valid_positive_integers(self):
        for val in ("1", "2", "4", "16", "100", "1024"):
            with self.subTest(val=val):
                res = self._run_validate(val)
                self.assertEqual(res.returncode, 0, f"{val!r} rejected: {res.stderr}")

    def test_rejects_invalid_values(self):
        invalid = (
            "",
            "0",
            "-1",
            "-10",
            "+4",
            "04",
            "001",
            "1.5",
            "abc",
            "1025",
            "9999",
            "99999999999999999999",
            "4 ",
            " 4",
            "4\n",
            "4\t",
        )
        for val in invalid:
            with self.subTest(val=val):
                res = self._run_validate(val)
                self.assertNotEqual(res.returncode, 0, f"{val!r} unexpectedly accepted")


class TestGceLtmFuncsMaxShards(unittest.TestCase):
    def _run_send_to_ltm(self, max_shards_env: str | None) -> tuple[subprocess.CompletedProcess, dict | None]:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            (t / ".ltm_instance_testproj").write_text("GCE_LTM_EXT_IP=127.0.0.1\n", encoding="utf-8")
            (t / ".ltm_cookie_testproj").write_text("a.testproj.gce-xfstests\n", encoding="utf-8")
            out_json = t / "payload.json"

            set_var = ""
            if max_shards_env is not None:
                set_var = f"MAX_SHARDS={max_shards_env!r}\n"
            script = (
                "set -e\n"
                f"DIR='{t}'\n"
                "GCE_PROJECT=testproj\n"
                f"source '{GCE_LTM_FUNCS}'\n"
                "ltm_post_json() {\n"
                "  while test $# -gt 0; do\n"
                f"    if test \"$1\" = \"-d\"; then printf '%s' \"$2\" > '{out_json}'; fi\n"
                "    shift\n"
                "  done\n"
                "  return 0\n"
                "}\n"
                + set_var
                + "send_to_ltm 'bHRtIC1jIGV4dDQvNGsgc21va2U='\n"
            )
            res = subprocess.run(["bash", "-c", script], capture_output=True, text=True)
            payload = None
            if out_json.exists():
                payload = json.loads(out_json.read_text(encoding="utf-8"))
            return res, payload

    def test_serializes_max_shards_as_json_int(self):
        res, payload = self._run_send_to_ltm("4")
        self.assertEqual(res.returncode, 0, res.stderr)
        assert payload is not None
        opts = payload.get("options", {})
        self.assertIn("max_shards", opts)
        self.assertIs(type(opts["max_shards"]), int)
        self.assertEqual(opts["max_shards"], 4)

    def test_omits_max_shards_when_unset(self):
        res, payload = self._run_send_to_ltm(None)
        self.assertEqual(res.returncode, 0, res.stderr)
        assert payload is not None
        self.assertNotIn("max_shards", payload.get("options", {}))

    def test_rejects_invalid_max_shards_before_jq(self):
        for bad in ("0", "-1", "bogus", "1025", "99999999999999999999"):
            with self.subTest(bad=bad):
                res, payload = self._run_send_to_ltm(bad)
                self.assertNotEqual(res.returncode, 0)
                self.assertIsNone(payload)
                self.assertIn("Invalid MAX_SHARDS", res.stderr)


class TestEndToEndCliMaxShards(unittest.TestCase):
    def _make_offline_env(self, tmp: Path) -> tuple[Path, Path, dict[str, str]]:
        fake_root = tmp / "repo"
        fake_run = fake_root / "run-fstests"
        fake_run.mkdir(parents=True)
        (fake_root / "test-appliance").symlink_to(REPO_ROOT / "test-appliance")

        for entry in RUN_FSTESTS.iterdir():
            if (entry.name.startswith(".")
                    or entry.name in ("disks", "logs")
                    or entry.name.endswith("~")):
                continue
            (fake_run / entry.name).symlink_to(entry)

        (fake_run / ".ltm_instance_testproj").write_text(
            f"GCE_LTM_SERVER_CERT={fake_run}/.cert.pem\n"
            "GCE_LTM_NAME=xfstests-ltm\n"
            "GCE_LTM_EXT_IP=127.0.0.1\n"
            "GCE_LTM_PWD=secret\n",
            encoding="utf-8",
        )
        (fake_run / ".ltm_cookie_testproj").write_text(
            "a.testproj.gce-xfstests\n", encoding="utf-8"
        )
        (fake_run / ".kcs_instance_testproj").write_text(
            f"GCE_KCS_SERVER_CERT={fake_run}/.cert.pem\n"
            "GCE_KCS_NAME=xfstests-kcs\n"
            "GCE_KCS_EXT_IP=127.0.0.1\n"
            "GCE_KCS_PWD=secret\n",
            encoding="utf-8",
        )

        capture_file = tmp / "captured-payload.json"
        fake_curl = tmp / "fake-curl"
        make_executable(
            fake_curl,
            f"""#!/bin/bash
while test $# -gt 0; do
    if test "$1" = "-d"; then
        printf '%s' "$2" > "{capture_file}"
        shift 2
        continue
    fi
    shift
done
printf '{{"status":true,"testID":"test-123","msg":"Launching tests"}}\\n'
""",
        )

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
        env.update(
            {
                "HOME": str(fake_home),
                "GCE_XFSTESTS_DIR": str(fake_run),
                "KVM_XFSTESTS_DIR": str(fake_run),
                "SKIP_GS_CONFIG_UPDATE": "yes",
                "GCE_NO_NETWORK_PROBES": "yes",
            }
        )
        env.pop("XFSTESTS_CONFIG", None)
        env.pop("MAX_SHARDS", None)
        return fake_run, capture_file, env

    def test_ltm_max_shards_separate_and_equals_forms(self):
        for flag_args, want in (
            (["--max-shards", "4"], 4),
            (["--max-shards=2"], 2),
            (["--no-region-shard", "--max-shards", "1024"], 1024),
        ):
            with self.subTest(flag_args=flag_args), tempfile.TemporaryDirectory() as tmp:
                fake_run, capture, env = self._make_offline_env(Path(tmp))
                cmd = [
                    str(fake_run / "gce-xfstests"),
                    "ltm",
                    *flag_args,
                    "--skip-kernel-arch-probe",
                    "--kernel",
                    "gs://test-bucket/bzImage",
                    "-c",
                    "ext4/4k",
                    "smoke",
                ]
                res = subprocess.run(cmd, env=env, capture_output=True, text=True)
                self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")
                self.assertTrue(capture.exists(), "expected fake GCE_CURL to be invoked")
                payload = json.loads(capture.read_text(encoding="utf-8"))
                opts = payload.get("options", {})
                self.assertIs(type(opts.get("max_shards")), int)
                self.assertEqual(opts.get("max_shards"), want)
                decoded = base64.b64decode(payload["orig_cmdline"]).decode("utf-8")
                self.assertIn("--max-shards", decoded)

    def test_stray_max_shards_env_is_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            fake_run, capture, env = self._make_offline_env(Path(tmp))
            env["MAX_SHARDS"] = "bogus"
            cmd = [
                str(fake_run / "gce-xfstests"),
                "ltm",
                "--skip-kernel-arch-probe",
                "--kernel",
                "gs://test-bucket/bzImage",
                "-c",
                "ext4/4k",
                "smoke",
            ]
            res = subprocess.run(cmd, env=env, capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, f"stderr:\n{res.stderr}\nstdout:\n{res.stdout}")
            payload = json.loads(capture.read_text(encoding="utf-8"))
            self.assertNotIn("max_shards", payload.get("options", {}))

    def test_invalid_ltm_max_shards_fails_before_curl(self):
        for bad in ("0", "-2", "abc", "1025"):
            with self.subTest(bad=bad), tempfile.TemporaryDirectory() as tmp:
                fake_run, capture, env = self._make_offline_env(Path(tmp))
                cmd = [
                    str(fake_run / "gce-xfstests"),
                    "ltm",
                    "--max-shards",
                    bad,
                    "--skip-kernel-arch-probe",
                    "--kernel",
                    "gs://test-bucket/bzImage",
                    "-c",
                    "ext4/4k",
                    "smoke",
                ]
                res = subprocess.run(cmd, env=env, capture_output=True, text=True)
                self.assertNotEqual(res.returncode, 0)
                self.assertFalse(capture.exists(), "GCE_CURL must not be called on invalid --max-shards")

    def test_non_ltm_kcs_and_kvm_reject_max_shards(self):
        with tempfile.TemporaryDirectory() as tmp:
            fake_run, capture, env = self._make_offline_env(Path(tmp))

            # Standalone gce-xfstests without ltm
            res_gce = subprocess.run(
                [
                    str(fake_run / "gce-xfstests"),
                    "--max-shards",
                    "4",
                    "--skip-kernel-arch-probe",
                    "--kernel",
                    "gs://test-bucket/bzImage",
                    "-c",
                    "ext4/4k",
                    "smoke",
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res_gce.returncode, 0)
            self.assertIn("only works with LTM", res_gce.stderr)
            self.assertFalse(capture.exists())

            # Standalone gce-xfstests kcs
            res_kcs = subprocess.run(
                [
                    str(fake_run / "gce-xfstests"),
                    "kcs",
                    "--max-shards",
                    "4",
                    "--commit",
                    "HEAD",
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res_kcs.returncode, 0)
            self.assertIn("only works with LTM", res_kcs.stderr)
            self.assertFalse(capture.exists())

            # kvm-xfstests (non-gce flavor)
            res_kvm = subprocess.run(
                [
                    str(fake_run / "kvm-xfstests"),
                    "--max-shards",
                    "4",
                    "smoke",
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res_kvm.returncode, 0)

    def test_bash_completion_includes_max_shards(self):
        text = BASH_COMPLETION.read_text(encoding="utf-8")
        self.assertIn("--max-shards", text)


if __name__ == "__main__":
    unittest.main()
