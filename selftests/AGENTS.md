# selftests

This directory contains self-tests for the xfstests build system, test
appliance generation, and GCE orchestration tools (LTM/KCS).

## Configuration

Configuration is defined in the `config` file and can be overridden in
the `config.custom` file in the `selftests` directory.

Key variables:
- `KSRC`: Path to the kernel source tree used for test builds (defaults to `/usr/src/linux`). **You should override this in `config.custom` to point to your kernel sources.**
- `DISTRO`: Debian distribution used for building test appliances (defaults to `trixie`).
- `PRIMARY_FSTYPE`: Primary filesystem type to test (defaults to `ext4`).

## Test Scripts

The self-tests consist of build/runtime scripts (`build-kernel`, `appliance`, `ltm-kcs`, `ltm-auto-resume`, `ltm-stop`), standalone offline suites under `appliance-scripts/`, `bash-completion/`, `cfg-list/`, `compare-runs/`, `curl-relay/`, `group-check/`, `ltm-info/`, `ltm-retry/`, `ltm-serial/`, `ltm-sharding/`, `ltm-shutdown/`, `shared-bucket/`, `test-list/`, `test-times/`, `xfs-mkfs-config/`, and `xunit/`, and a unified offline runner `run-all-offline-tests`:

### 0. run-all-offline-tests
Runs all offline self-test suites in `xfstests-bld` without requiring GCE, GCP credentials, built kernels, or external network access.
- **Discovery**: Automatically runs every `selftests/*/test_*.py` Python suite and every Go module under `test-appliance/files/usr/local/lib/gce-server/` (`util`, `kcs`, `ltm`, via `go vet -mod=readonly ./...` and `go test -mod=readonly -race ./...` with `GOPROXY=off` and `GOTOOLCHAIN=local`).
- **Usage**: Can be invoked from any working directory. Supports `-l`/`--list`, `-v`/`--verbose`, `-f`/`--fail-fast`, `--no-python`, `--no-go`, `--no-vet`, `--no-race`, `--no-cache`, and optional positional suite-name substring filters.

### 1. build-kernel
Tests the kernel build infrastructure (`install-kconfig` and `kbuild`).
- **Behavior**: Builds kernels for specified architectures (default: `arm64`, `i386`, `amd64`).
- **Outputs**: Copies built kernel packages and images to **kernels** directory:
  - `kernels/kernel-$ARCH.deb`
  - `kernels/Image-$ARCH`

### 2. appliance
Tests building and running the test appliance images.
- **Prerequisites**: Requires kernels built by `build-kernel` to be present in `selftests/kernels/`. Requires build chroots (e.g., `trixie-$ARCH`) to exist on the host.
- **Behavior**:
  - Builds test appliance rootfs images using `build-appliance` script.
  - Tests KVM appliance by running a quick test (`generic/001`) via `kvm-xfstests` and verifying pass.
  - (Optional) If `~/.config/gce-xfstests` exists, builds GCE images, launches test VMs, runs tests, and verifies results.

### 3. ltm-kcs
Tests the Lightweight Test Manager (LTM) and Kernel Compilation Service (KCS) in GCE.
- **Prerequisites**: Requires GCE setup and kernels in `selftests/kernels/`.
- **Behavior**:
  - Shuts down existing LTM with `gce-xfstests stop-ltm --wait`.
  - Uploads prebuilt kernel deb (tests LTM path).
  - Triggers build from git repo/commit (tests KCS path).
  - Launches LTM with a batch file and waits for results in GCS.
  - Verifies test results.
  - Drains LTM and KCS with `gce-xfstests stop-ltm --wait` and verifies `xfstests-ltm`, `xfstests-kcs`, and shard instances/disks are removed while `kcs-cache-disk` is preserved.

### 3b. ltm-stop
Live GCE test for `gce-xfstests stop-ltm --abort --wait`.
- **Prerequisites**: Requires GCE setup and kernels in `selftests/kernels/`.
- **Behavior**:
  - Relaunches LTM, submits a long-running LTM test and a `--commit` KCS build, waits for shard VMs and `xfstests-kcs` to appear, runs `gce-xfstests stop-ltm --abort --wait`, and verifies all `xfstests-ltm`, `xfstests-ltm-*`, and `xfstests-kcs` instances and disks are deleted while `kcs-cache-disk` remains intact.

### 4. curl-relay/test_gcs_relay.py
Offline loopback self-test suite for `GCE_CURL`, `run-fstests/util/gce-gcs-curl`,
and `test-appliance/files/usr/local/lib/gce-gcs-relay`.
- **Prerequisites**: Python 3 (stdlib only), `bash`, `curl`, `jq`, and `openssl`. No GCP credentials, bucket, VMs, or network access required.
- **Usage**: Can be invoked from any working directory (auto-detects the repo root relative to itself, or accepts `--repo PATH`). Supports `--list`, `-k SUBSTRING`, `-v`, and `--keep`.
- **Behavior**: Starts local fakes (`fake_gcp.py`, `fake_gcloud.py`, `fake_ltm.py`) with an ephemeral self-signed CN-only cert and tests default `curl`, `GCE_CURL` hooking, LTM/KCS routing isolation, multi-project bucket isolation, concurrent requests, duplicate/delayed/malformed Pub/Sub notifications, missing subscription / OAuth scope / IAM errors and recovery, saturation, cookie-jar interop, error/timeout handling (including claimed vs. unclaimed timeouts), `SetupGcsRelay` provisioning, and `SIGTERM` draining.

### 5. curl-relay/test_ssh_curl.py
Offline loopback self-test suite for `GCE_CURL` and `run-fstests/util/gce-ssh-curl`.
- **Prerequisites**: Python 3 (stdlib only), `bash`, `curl`, `jq`, and `openssl` (plus optional `ssh`, `ssh-keygen`, and `sshd` for the `real_ssh` test; skipped automatically if OpenSSH is not installed). No GCP credentials, VMs, or external network access required.
- **Usage**: Can be invoked from any working directory (auto-detects the repo root relative to itself, or accepts `--repo PATH`). Supports `--list`, `-k SUBSTRING`, `-v`, and `--keep`.
- **Behavior**: Starts local fakes (`fake_ltm.py`, `fake_ssh.py`) with an ephemeral self-signed CN-only cert—plus an unprivileged local `sshd` when available—and tests `GCE_CURL=gce-ssh-curl` LTM/KCS flows vs. plain `curl`, on-demand tunnel daemon startup and socket permissions, tunnel reuse and idle expiration, active lease holding, idle-boundary races, SSH login failure/disconnect/timeout handling, daemon crash and stale-socket recovery, concurrent cold-start locking and parallel requests, file-descriptor/session isolation, `--tunnel-status` and `--tunnel-stop`, `curl` exit-code and TLS verification passthrough, configuration validation, `gcloud compute ssh` process-group cleanup, and end-to-end OpenSSH forwarding.

### 6. shared-bucket/test_shared_bucket.py
Offline self-test suite for multi-project shared GCS bucket scoping across client (`run-fstests/`) and test appliance (`test-appliance/files/usr/local/lib/`) scripts.
- **Prerequisites**: Python 3 (stdlib only), `bash`, `curl`, `jq`, `openssl`, and `git` (with commit `1471b22ddb5d` present in history for version-skew checks, overrideable via `--old-ref`). No GCP credentials, bucket, VMs, or external network access required.
- **Usage**: Can be invoked from any working directory (auto-detects the repo root relative to itself, or accepts `--repo PATH`). Supports `--list`, `-k SUBSTRING`, `-v`, `--keep`, and `--old-ref REF`.
- **Behavior**: Starts an in-process GCE metadata server and local `fake_gcloud.py` modeling both Flat and Hierarchical Namespace (HNS) GCS buckets (including persistent empty HNS folders, `ls` vs. `rsync` empty-folder semantics, and VM service account IAM enforcement). Exercises pre-shared-bucket (`1471b22ddb5d`) vs. current client/appliance plain test VM skew in both directions, mixed old/new clients, byte-identical root preservation and mirror creation on in-place upgrade, metadata and root-read failure fallbacks, two-project isolation across Flat and HNS buckets, `roles/storage.objectUser` bucket IAM provisioning, empty-bucket setup races, Step 2/Step 3 appliance fallbacks, domain-scoped and invalid `GCE_PROJECT` values, and `ltm-batch`/`ltm-rc`/`stop-ltm` execution and migration.

### 7. xunit/test_xunit_reporting.py
Offline self-test suite for xUnit helper scripts, summary generation, `runtests.sh` config error/skip paths, and `gce-shutdown` manual abort/timeout handling.
- **Prerequisites**: Python 3 (stdlib only) and `bash`. No GCP credentials, VMs, root privileges, or network access required.
- **Usage**: `python3 selftests/xunit/test_xunit_reporting.py -v`
- **Behavior**: Exercises `add_error_xunit` (`--message`, `--type`, `--skipped`, `--empty`, default `hostname`/`timestamp` metadata), `gen_results_summary.py` (`setup` error/skip, `aborted`, defensive `None` handling, `Totals:` and `report.failed`), `get_one_fs_config` return-code disambiguation, `runtests.sh` failure/skip paths and exit-code hardening, and `gce-shutdown` behavior on `abort`, `manual stop`/powerbtn with partial `result.xml`, and `Timeout`.

### 8. ltm-serial/test_gce_logger.py
Offline self-test suite for `gce-logger` structured serial console events, `runtests.sh` GCE phase markers, and `--stall-gate` / `--no-per-test-timeout` CLI validation and LTM JSON request serialization.

### 9. ltm-sharding/test_max_shards.py
Offline self-test suite for `--max-shards` CLI validation, LTM JSON integer serialization, non-LTM/KCS/KVM rejection, stray `MAX_SHARDS` environment isolation, and bash completion.

### 10. test-times/test_test_times.py
Offline self-test suite for `detect_kernel_flavor`, `update_test_times` (`to-check-time` and `merge-ewma`), legacy `check-time.tar.gz` seeding, soak/stress guards, and GCS `--if-generation-match` CAS retry uploads.

### 11. group-check/test_group_check.py
Offline self-test suite for `run-fstests/util/gen-group-index`, `run-fstests/util/xfstests-groups`, `parse_cli` `-g`/`-x` group validation and comma splitting across `kvm-xfstests` and `gce-xfstests` (direct and LTM), `--no-group-check`/`--blktests` bypasses, `mawk` compatibility, and bash completion.

### 12. bash-completion/test_bash_completion.py
Offline self-test suite for `run-fstests/bash-completion`.
- **Prerequisites**: Python 3 (stdlib only) and `bash`. No GCP credentials, VMs, or network access required.
- **Behavior**: Derives the per-flavor options and test commands from `run-fstests/util/parse_cli` (`shortopts`/`longopts` plus `supported_flavors` calls) and the sub-commands from the `case "$1" in` dispatch of `gce-xfstests`, `kvm-xfstests`, and `android-xfstests`, and requires the completions offered for each flavor to match exactly. **When adding an option, test command, or sub-command, update `run-fstests/bash-completion` or this suite fails.** Deliberate exceptions live in `GCE_ONLY_BY_CONVENTION` and `SUBCMDS_NOT_OFFERED` at the top of the test. Also covers sub-command options and option arguments, a leading `gce-xfstests --no-action`, `-c <fs>/<cfg>[,...]` (including the `default` alias and the no-`test-appliance` fallback), `--config`, and leaked shell variables.

### 13. ltm-info/test_ltm_info.py and ltm-info/test_ltm_submit.py
Offline self-test suites for LTM/KCS client formatting (`run-fstests/util/gce-ltm-info`, `gce-ltm-funcs`, and `gce-kcs-funcs`).
- **Prerequisites**: Python 3 (stdlib only), `bash`, and `jq`. No GCP credentials, VMs, or network access required.
- **Behavior**: `test_ltm_info.py` exercises the 80-column `ltm-info` formatter (compact summary, `-l`/`--long` per-shard monitor timeouts and `last anomaly:` lines, watcher/bisection history, version-skew fallbacks, CLI option validation, and `get-results` bare LTM ID fallback). `test_ltm_submit.py` exercises `gce-xfstests ltm`, `gce-xfstests kcs`, `gce-xfstests ltm-info`, and `send_to_kcs` output formatting (one-line summaries, suppressed `/login` output, leading `--raw` mode, rejection/error stderr handling, stale-cookie removal, and control-character sanitization).

### 14. ltm-retry/test_ltm_retry.py
Offline self-test suite for client-side LTM/KCS request retries, session re-login, and `launch-ltm --wait` / `launch-kcs --wait` (`run_gce_curl_retry`, `gce-ltm-funcs`, `gce-kcs-funcs`, `gce-launch-ltm`, `gce-launch-kcs`).
- **Prerequisites**: Python 3 (stdlib only), `bash`, `curl`, `jq`, and `openssl`. No GCP credentials, VMs, or external network access required.
- **Behavior**: Exercises `run_gce_curl_retry` (`safe` vs `once` exit-code rules, backoff progression, shared deadlines, timeout validation, instance-state early-stop checks, and `SIGINT` tempfile cleanup), end-to-end LTM and KCS retries across direct `curl`, GCS relay (`gce-gcs-curl` + `gce-gcs-relay`), and SSH tunnel (`gce-ssh-curl` + `fake_ssh.py`), one-shot session re-login on stale cookies, and `launch-ltm --wait` / `launch-kcs --wait` fresh, existing, terminated, wrong-arch, and timeout paths.

### 15. xfs-mkfs-config/test_xfs_mkfs_config.py
Offline self-test suite for `fstests-bld/gen-tarball` xfsprogs >= v7.2.0 packaging checks, `/usr/local/lib/xfs-mkfs-defaults/mkfs.xfs`, `runtests_utils` XFS LTS selection and wrapper activation (`xfs`, `xfs:overlay`, `xfs:nfs`), `--mkfs-config none`, `xfs/metadir`, and `runtests.sh` end-to-end provenance and error handling.

### 16. cfg-list/test_cfg_list.py
Offline self-test suite for `cpp -undef -P` preprocessing of filesystem configuration `.list` files and architecture/version macro generation (`emit_kernel_cpp_defs`, `gen_version_files`, `expand_cfg_list`, `get_one_fs_config`, `runtests.sh` exclude-file `ARCH_*`/`BITS_PER_LONG` conditionals, `gce-record-setup-error`, shipped `.list` validation, and `ext4/all.list` / `ext4/cfg/64k` `REQUIRE_FEATURE=blocksize_gt_pagesize` behavior).

### 17. ltm-shutdown/test_stop_cmds.py
Offline self-test suite for `gce-xfstests stop-ltm` and `gce-xfstests stop-kcs`.
- **Prerequisites**: Python 3 (stdlib only), `bash`, `curl`, `jq`, and `openssl`. No GCP credentials, VMs, or external network access required.
- **Behavior**: Exercises `POST /shutdown` drain and `--abort` requests, `--wait` instance-deletion polling, not-running instances, missing `.ltm_instance`/`.kcs_instance` files, unreachable servers (error without fallback), one-shot session re-login, HTTP 404/405 fallback to legacy `gcloud` stop commands, `--no-action` and CLI option validation, and direct `curl`, `gce-gcs-curl` + `gce-gcs-relay`, and `gce-ssh-curl` + `fake_ssh.py` transports.

### 18. test-list/test_test_list.py
Offline self-test suite for long custom test sets and `--test-list` across `boot_utils`, `gce-load-kernel`, `parse_cli`, `gce-xfstests`, `gce-ltm-funcs`, `gen_results_summary.py`, and `kvm-xfstests`.
- **Prerequisites**: Python 3 (stdlib only), `bash`, and `jq` (plus `junitparser` via `test-appliance/files/usr/lib/python3/dist-packages/`). No GCP credentials, VMs, or network access required.
- **Behavior**: Exercises comma/space `FSTESTEXC` splitting, `boot_utils` continuation-file reads/writes (up to 64 KiB), `gce-load-kernel` 1792-byte kexec and `.deb` threshold offloading, `gce-xfstests` `--metadata-from-file` and size caps, `--test-list` validation/deduplication/completion, `gce-xfstests ltm` `options.test_list` serialization (including `-d @file` for large payloads), `gen_results_summary.py` text-trailer shortening, and `kvm-xfstests` `/dev/vdh` upload-disk transport (`fstestapi=1.6`) with exact 1792/1793-byte boundary checks.

