# Selftests for xfstests-bld

This directory contains self-tests for xfstests-bld.  There are
currently three main build/runtime self-test scripts (which generally
should be run in order), standalone offline suites, and a runner for all
offline tests:

* build-kernel
* appliance
* ltm-kcs
* ltm-stop
* run-all-offline-tests
* appliance-scripts/test_dax_pmem_cli.py
* appliance-scripts/test_gce_finalize_wait.py
* appliance-scripts/test_gce_setup_scratch.py
* appliance-scripts/test_kvm_do_setup.py
* bash-completion/test_bash_completion.py
* compare-runs/test_compare_runs.py
* curl-relay/test_gcs_relay.py
* curl-relay/test_ssh_curl.py
* group-check/test_group_check.py
* ltm-info/test_ltm_info.py
* ltm-info/test_ltm_submit.py
* ltm-retry/test_ltm_retry.py
* ltm-serial/test_gce_logger.py
* ltm-sharding/test_max_shards.py
* ltm-shutdown/test_stop_cmds.py
* shared-bucket/test_shared_bucket.py
* test-list/test_test_list.py
* test-times/test_test_times.py
* xunit/test_xunit_reporting.py

These self-test scripts should be run out of the top-level directory
of xfstests-bld or the alternatively, the self-tests directory.

## run-all-offline-tests

Runs every offline test suite that does not require GCE, GCP credentials,
or external network access: all Python suites matching
`selftests/*/test_*.py` plus `go vet` and `go test` across the Go modules
under `test-appliance/files/usr/local/lib/gce-server/` (`util`, `kcs`,
`ltm`).  Supports `--list`, `-v`/`--verbose`, `-f`/`--fail-fast`,
`--no-python`, `--no-go`, `--no-vet`, `--no-race`, `--no-cache`, and
optional positional substring filters.

## build-kernel

This test script tests the install-kconfig and kbuild scripts.  It
also copies the built kernels into the selftests/kernels directory,
which are needed for the subsequent scripts.

The selftests/config script sets the default location of the kernel
sources to /usr/src/linux, but in general, the developer should set
kernel sources that should be used in the selftests/config.custom
file.  For example:

    KSRC=/usr/projects/linux/ext4-5.15

## appliance

This test script will build and run a quick self-test for the test
appliances for kvm-xfstests and gce-xfstests.  If the file
~/.config/gce-xfstests exist, then it will also build and test
gce-xfstets appliance images.

By default, the selftests/appliance script will build test appliances
for arm64, amd64, and i386 for kvm-xfstests, and amd64 and arm64 for
gce-xfstests.

## ltm-kcs

This test script will run self-tests for the LTM and KCS server, ending
with `gce-xfstests stop-ltm --wait` to drain both servers and verify
that `xfstests-ltm`, `xfstests-kcs`, and shard instances/disks are
removed while `kcs-cache-disk` is preserved.

## ltm-stop

This live GCE test script launches a fresh LTM, starts a long-running
LTM test and a `--commit` KCS build, waits until shard VMs and
`xfstests-kcs` are running, runs `gce-xfstests stop-ltm --abort --wait`,
and verifies that no `xfstests-ltm`, `xfstests-ltm-*`, or `xfstests-kcs`
instances or disks remain while `kcs-cache-disk` is preserved.

## appliance-scripts

`appliance-scripts/test_dax_pmem_cli.py` runs offline CLI tests for DAX
persistent-memory setup in `run-fstests/util/parse_cli`, verifying
`memmap=11G!4G:memmap=11G!16G`, default 30 GiB RAM and 4 vCPU sizing, the
28 GiB RAM floor, preservation of explicit `-n` and `--machtype`, and
`-o` option joining across `kvm-xfstests --no-action` and
`gce-xfstests --no-action`.

`appliance-scripts/test_gce_finalize_wait.py` runs offline tests for
`test-appliance/files/usr/local/lib/gce-finalize-wait`, verifying that
it sleeps silently using bash builtins when `PATH` is empty (so
`/usr/bin/sleep` cannot be exec'd), falls back to `sleep` when the
descriptor is unavailable, and never exits the wait loop early.

`appliance-scripts/test_gce_setup_scratch.py` runs offline tests for
`gce-setup` and `gce-setup-scratch` disk sizing, verifying default 100 GB
sizing, `GCE_MIN_SCR_SIZE` above 100, explicit `--gce-disk-spec` sizes
(bare, `GB`, `TB`), clamping undersized specs to `LV_MIN_SCRATCH_SIZE`,
and missing LV diagnostics.

`appliance-scripts/test_kvm_do_setup.py` runs offline tests for
`run-fstests/util/kvm-do-setup` and the `kvm-xfstests` `< 8 GiB` disk
hint, covering fresh 8 GiB test-disk creation, growing existing 5 GiB
ext4 `vdb` and `vdd` images, leaving non-regular `VDB` paths untouched,
handling locked/failed `qemu-img resize` and `e2fsck` failures safely,
and verifying the `< 8 GiB` hint (pre-run pause and post-run repeat).

## bash-completion

`bash-completion/test_bash_completion.py` runs offline tests for
`run-fstests/bash-completion`.  It checks that the options, test
commands, and sub-commands offered for `gce-xfstests`, `kvm-xfstests`,
`qemu-xfstests`, and `android-xfstests` match the ones derived from
`run-fstests/util/parse_cli` (the `getopt` option lists and the
`supported_flavors` calls) and from the sub-command dispatch in each
front-end script, so that adding an option or a sub-command without
updating the completion script causes a test failure.  It also tests
the completion of sub-command options and their arguments, of
`-c <fs>/<cfg>` lists, and of `--config`.

## compare-runs

`compare-runs/test_compare_runs.py` runs offline tests for
`run-fstests/util/compare-runs`, `gce-xfstests compare-runs`, and
`kvm-xfstests compare-runs`.  It covers metadata diffing (`CMDLINE`,
`KERNEL`, `config.gz` `KCONFIG`, `FSTESTIMG`/`FSTESTVER`, LV/PD sizes,
hardware/zone, and per-config mkfs/mount options), flaky-test and
pseudo-test aggregation, dual wall/common timing and consistent timing
movers (`--movers`/`--no-movers`), space-skip and `TEST_DIR` probe
reporting, single-pass `.tar.xz`/`.tar.gz` streaming, standalone XML
and `check.time` fallbacks, `--json` output, and `gce-xfstests`
test-run-id GCS resolution/caching with a fake `gcloud` stub.

## curl-relay

`curl-relay/test_gcs_relay.py` runs local, offline end-to-end self-tests
for `GCE_CURL`, `run-fstests/util/gce-gcs-curl`, and
`test-appliance/files/usr/local/lib/gce-gcs-relay` against loopback
fakes of GCS, the GCE metadata server, `gcloud`, and LTM/KCS.

`curl-relay/test_ssh_curl.py` runs local, offline end-to-end self-tests
for `GCE_CURL` and `run-fstests/util/gce-ssh-curl` against loopback
fakes of `ssh` and LTM/KCS (plus a local OpenSSH `sshd` when installed).

Neither suite requires GCP access or built kernels.  See
[curl-relay/README.md](curl-relay/README.md) for options and details.

## group-check

`group-check/test_group_check.py` runs offline tests for
`run-fstests/util/gen-group-index`, the checked-in
`run-fstests/util/xfstests-groups` index, client `-g`/`-x` syntax and
group-name validation across `kvm-xfstests` and `gce-xfstests` (direct
and LTM), comma-separated group splitting, `--no-group-check` and
`--blktests` bypass rules, `mawk` compatibility, and bash completion.

## ltm-info

`ltm-info/test_ltm_info.py` runs offline unit and CLI integration tests
for `gce-xfstests ltm-info` (`run-fstests/util/gce-ltm-info`, CLI option
parsing, `--raw`, per-shard monitor timeouts and `last anomaly:` lines
in `-l` mode, version-skew fallbacks, 80-column formatting, the
`get-results` bare LTM test ID fallback, and `rm-results` companion
JUnit XML/summary deletion).

`ltm-info/test_ltm_submit.py` runs offline tests for `gce-xfstests ltm`
and `gce-xfstests kcs` request output (`run-fstests/util/gce-ltm-funcs`
and `run-fstests/util/gce-kcs-funcs`): one-line summaries, suppressed
`/login` replies, leading `--raw` mode and misplaced-flag rejection,
server rejections and stale-cookie cleanup, transport/non-JSON failures,
`SUBMIT_FORMAT` environment isolation, and control-character
sanitization.

## ltm-retry

`ltm-retry/test_ltm_retry.py` runs offline tests for client-side LTM/KCS
request retries, session re-login, and `launch-ltm --wait` /
`launch-kcs --wait` (`run_gce_curl_retry` in `run-fstests/util/get-config`,
`gce-ltm-funcs`, `gce-kcs-funcs`, `gce-launch-ltm`, and `gce-launch-kcs`).
It covers `safe` vs `once` curl exit-code classification, backoff and
shared deadlines, `GCE_CURL_RETRY_TIMEOUT` / `GCE_CURL_CONNECT_TIMEOUT`
validation, GCE instance-state early-stop checks, `SIGINT` tempfile
cleanup, direct/GCS-relay/SSH-tunnel retry flows against loopback HTTPS
and relay/SSH fakes, one-shot re-login on stale sessions, and `launch-*
--wait` fresh/existing/failure paths.

## ltm-serial

`ltm-serial/test_gce_logger.py` runs offline tests for `gce-logger`
structured `GCE-XFSTESTS-EVENT: v1` serial console markers, kernel flavor
propagation, metadata throttling, `runtests.sh` phase markers, and
`--stall-gate` / `--no-per-test-timeout` CLI validation and serialization.

## ltm-sharding

`ltm-sharding/test_max_shards.py` runs offline tests for `--max-shards`
CLI validation, `gce-ltm-funcs` JSON integer serialization, non-LTM/KCS/KVM
rejection, stray `MAX_SHARDS` environment isolation, and bash completion.

## ltm-shutdown

`ltm-shutdown/test_stop_cmds.py` runs offline tests for `gce-xfstests
stop-ltm` and `gce-xfstests stop-kcs` (`--abort`, `--wait`, `--no-action`,
instance-not-running handling, missing instance files, unreachable
servers, one-shot session re-login, HTTP 404/405 fallback to legacy
`gcloud` deletion, and direct `curl`, `gce-gcs-curl`, and `gce-ssh-curl`
transports).

## test-list

`test-list/test_test_list.py` runs offline tests for long custom test
sets and `--test-list` across the appliance and client scripts:
space/comma `FSTESTEXC` handling, `test-appliance/files/root/boot_utils`
continuation-file parsing/writing, `gce-load-kernel` kexec and `.deb`
1792-byte threshold offloading, `gce-xfstests` `--metadata-from-file`
and 64 KiB limits, `--test-list` parsing/validation/deduplication and
bash completion, `gce-xfstests ltm` `options.test_list` JSON
serialization, `gen_results_summary.py` trailer shortening, and
`kvm-xfstests` `/dev/vdh` upload-disk transport (`fstestapi=1.6`).

## test-times

`test-times/test_test_times.py` runs offline tests for
`detect_kernel_flavor`, `update_test_times` (`to-check-time` rounding and
`merge-ewma` (`alpha = 0.25`) updates), legacy `check-time.tar.gz`
migration, soak/stress upload guards, and GCS `--if-generation-match` CAS
retries.
