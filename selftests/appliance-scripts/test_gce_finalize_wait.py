#!/usr/bin/env python3
"""Offline tests for test-appliance/files/usr/local/lib/gce-finalize-wait."""

import os
from pathlib import Path
import subprocess
import tempfile
import time
import unittest


REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = (
    REPO_ROOT / "test-appliance" / "files" / "usr" / "local" / "lib"
    / "gce-finalize-wait"
)


def make_stub_finalize(tmp: Path) -> tuple[Path, Path]:
    marker = tmp / "finalize-ran"
    stub = tmp / "stub-finalize"
    stub.write_text(
        "#!/bin/bash\n"
        f': > "{marker}"\n'
        "exit 0\n"
    )
    stub.chmod(0o755)
    return stub, marker


class TestGceFinalizeWait(unittest.TestCase):
    def _run_wait_case(self, extra_env: dict[str, str], hold_sec: float = 1.6):
        with tempfile.TemporaryDirectory(prefix="gce-fw-") as td:
            tmp = Path(td)
            wait_file = tmp / "wait-flag"
            stub, marker = make_stub_finalize(tmp)

            env = {
                "GCE_FINALIZE_WAIT_FILE": str(wait_file),
                "GCE_FINALIZE_CMD": str(stub),
            }
            env.update(extra_env)

            t0 = time.monotonic()
            proc = subprocess.Popen(
                ["/bin/bash", str(SCRIPT)],
                env=env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            try:
                # Wait for the script to create the wait file.
                deadline = time.monotonic() + 5.0
                while not wait_file.exists():
                    self.assertLess(
                        time.monotonic(), deadline,
                        "gce-finalize-wait did not create wait file",
                    )
                    self.assertIsNone(
                        proc.poll(),
                        "gce-finalize-wait exited before creating wait file",
                    )
                    time.sleep(0.02)

                # Hold the wait file in place and verify it never exits early.
                time.sleep(hold_sec)
                self.assertIsNone(
                    proc.poll(),
                    "gce-finalize-wait exited while wait file still existed",
                )
                self.assertFalse(
                    marker.exists(),
                    "gce-finalize ran while wait file still existed",
                )

                wait_file.unlink()
                out, err = proc.communicate(timeout=5.0)
                elapsed = time.monotonic() - t0
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait()

            self.assertEqual(proc.returncode, 0, f"stderr={err!r}")
            self.assertEqual(out, "", f"unexpected stdout: {out!r}")
            self.assertEqual(err, "", f"unexpected stderr: {err!r}")
            self.assertTrue(marker.exists(), "stub finalize was not exec'd")
            self.assertGreaterEqual(elapsed, hold_sec)

    def test_builtin_sleep_without_path(self):
        """With PATH empty (sleep unexecutable), waits silently with builtin."""
        self._run_wait_case({"PATH": ""}, hold_sec=1.6)

    def test_fallback_to_sleep_when_fd_unavailable(self):
        """When descriptor setup is skipped and PATH has sleep, waits cleanly."""
        self._run_wait_case(
            {
                "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
                "GCE_FINALIZE_WAIT_NO_FD": "1",
            },
            hold_sec=1.6,
        )

    def test_no_early_exit_and_silent_when_both_fd_and_sleep_unavailable(self):
        """Even if both fd and sleep fail, stays silent and never exits early."""
        self._run_wait_case(
            {
                "PATH": "",
                "GCE_FINALIZE_WAIT_NO_FD": "1",
            },
            hold_sec=0.6,
        )


if __name__ == "__main__":
    unittest.main()
