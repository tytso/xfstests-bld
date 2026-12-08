# LTM and KCS Server Developer Notes

These notes are for debugging the LTM and KCS servers.

## Overview

The LTM and KCS go source code is located at [gce-server/](../test-appliance/files/usr/local/lib/gce-server) in this repo. When you use the default GCE test appliance VM image or build your own image, the source code is located at `/usr/local/lib/gce-server/`, and pre-compiled into binary file `ltm` and `kcs` at `/usr/local/lib/bin/`. They are executed when LTM or KCS server is launched respectively.

## SSH into LTM or KCS server to check logs

When something unexpected happens, you can ssh into the LTM or KCS server with command:

        gce-xfstests ssh [xfstests-ltm|xfstests-kcs]

Where `xfstests-ltm` is for LTM server and `xfstests-kcs` is for KCS server.

The log files are located at `/var/log/go/` on the server. The web server's log goes to `server.log`, while logs for each request goes to separate folders under `ltm_logs/` or `kcs_logs/`, named with testID.

## Cache PD for KCS server

KCS server uses a persistent disk to cache data in order to speed up building. This cache pd is mounted to `/cache/` on the KCS server:

* `/cache/repositories/`: cached git repos from previous build tasks.
* `/cache/log`: packed log files from previous KCS runs. KCS server shuts down itself when stays idle, and all the log files during this run are packed in a tarball here, named with the shutdown time.
* `/cache/ccache/`: caches for ccache.

## Run Server in Debug Mode

If you make changes to the go source code, the normal approach for testing is to build a new image and launch new servers with it. You can also change code on the server directly and run it in debug mode.

After you ssh onto the server, you need to stop the running process that registered as system service first, and navigate to the go source code where you can run the server manaully.

On the LTM server:

        systemctl disable gce-ltm.service
        systemctl stop gce-ltm.service
        cd /usr/local/lib/gce-server/ltm
        go run .

On the KCS server:

        systemctl disable gce-kcs.service
        systemctl stop gce-kcs.service
        cd /usr/local/lib/gce-server/kcs
        go run .

To run the server in debug mode, set `DEBUG = true` in [logging.go](../test-appliance/files/usr/local/lib/gce-server/util/logging/logging.go) at `/usr/local/lib/gce-server/util/logging/logging.go` before you execute these commands.

In debug mode, logs are redirected to the console with human-friendly format, and KCS server will not shut down itself automatically.

Check code docs and function comments for more details about how the server works.

## The GCS relay

When gce-xfstests is configured with `GCE_CURL=gce-gcs-curl` (see
[Using the GCS relay to reach the LTM and KCS
servers](gce-xfstests.md#using-the-gcs-relay-to-reach-the-ltm-and-kcs-servers)),
requests do not arrive at the server directly from the user's
machine.  Instead the [gce-gcs-curl](../run-fstests/util/gce-gcs-curl)
script uploads each request to the GCS bucket, and the
[gce-gcs-relay](../test-appliance/files/usr/local/lib/gce-gcs-relay)
daemon, which runs on the LTM and KCS VMs as `gce-gcs-relay.service`,
fetches the request and sends it to `https://127.0.0.1:443`.  From the
point of view of the LTM or KCS server, the request comes from the
local host.  The comments at the beginning of the gce-gcs-relay script
describe the protocol.

The relay daemon logs one line for each request (but never the
contents of a request or response) to the journal:

        journalctl -u gce-gcs-relay.service

To get more details about what it is doing, it can be run by hand:

        systemctl stop gce-gcs-relay.service
        /usr/local/lib/gce-gcs-relay --debug

While a request is in transit it can be found in the GCS bucket as
`gs://$GS_BUCKET/gcs-relay/<instance>-$GCE_PROJECT/req/<id>.json`, and
its response as
`gs://$GS_BUCKET/gcs-relay/<instance>-$GCE_PROJECT/rsp/<id>.json`.

### Instance separation, Pub/Sub notifications, and concurrency

Although `gce-ltm-funcs` and `gce-kcs-funcs` use the same URL hostname
(`a.$GCE_PROJECT.gce-xfstests`) to match the wildcard certificate,
`run_gce_curl` (in `run-fstests/util/get-config`) passes the target VM
name (`xfstests-ltm` or `xfstests-kcs`) via `GCE_INSTANCE`, along with
`GCE_PROJECT`.  `gce-gcs-curl` uses both to scope objects under
`gcs-relay/<instance>-$GCE_PROJECT/` and uploads the request directly
without touching GCE instance metadata.

`gce-xfstests setup` configures a Cloud Storage `OBJECT_FINALIZE`
notification on `gs://$GS_BUCKET` (`--object-prefix=gcs-relay/`,
`--payload-format=none`) publishing to the `gce-xfstests-gcs-relay`
Pub/Sub topic (in `$GCE_PROJECT` when `$GS_BUCKET` belongs to
`$GCE_PROJECT`, or in the bucket's owning project when `$GS_BUCKET`
lives in another project or organization), and creates one filtered pull
subscription per server VM in `$GCE_PROJECT` (`xfstests-ltm-gcs-relay`
and `xfstests-kcs-gcs-relay`) with filter:

        hasPrefix(attributes.objectId, "gcs-relay/<instance>-<project>/req/")

On the appliance side, each VM's `gce-gcs-relay` queries
`instance/name` and `project/project-id` from the GCE metadata server
at startup, long-polls its own `<instance>-gcs-relay` subscription over
the Pub/Sub REST API, and only reads or lists objects under its own
`gcs-relay/<instance>-$GCE_PROJECT/` prefix.  This keeps LTM and KCS
traffic separate (an LTM upload is filtered out before reaching KCS)
and also allows multiple GCE projects using gce-xfstests to share a
single GCS bucket without colliding on `xfstests-ltm` or `xfstests-kcs`
(sharing the single bucket notification and topic in the bucket's
owning project).  Internal RPCs between LTM and KCS
(`/internal`, `/internal-status`, and `/internal-shutdown`) do not go through the relay; the
Go servers talk directly to each other over their VPC internal IPs.

Parallel client invocations against the same VM are also supported:

* Each request carries a unique `<id>` (`<UTC timestamp>-<pid>-<64-bit
  random hex>`), giving every in-flight call its own `req/<id>.json`
  and `rsp/<id>.json` objects.  Cookie jars written by `gce-gcs-curl`
  are replaced atomically via a temporary file.
* `gce-gcs-relay` keeps its Pub/Sub pull loop on the main thread and
  dispatches requests across a worker thread pool (`--max-workers`,
  default 8).  Notifications are acknowledged on receipt and treated as
  untrusted hints; each worker validates the object, enforces the size
  and timeout limits, tracks in-flight `(name, generation)` pairs, and
  claims the object with an `ifGenerationMatch` delete before
  forwarding it to `https://127.0.0.1:443`.  A slow endpoint therefore
  does not head-of-line block other concurrent requests, duplicate or
  late Pub/Sub deliveries are harmlessly ignored, and `SIGTERM` waits
  for already-claimed requests to finish while leaving any unclaimed
  ones in `req/` for the next daemon's startup scan.
* The daemon only lists the bucket on startup, after `--response-ttl`
  (default 300 s) to remove unclaimed responses, while saturated, after
  recovering from a Pub/Sub error, or when invoked with `--once`.

### Inspecting or removing the Pub/Sub resources

To inspect the notification and subscriptions configured by
`gce-xfstests setup`:

        gcloud storage buckets notifications list gs://$GS_BUCKET
        gcloud pubsub subscriptions list --project="$GCE_PROJECT"
        gcloud pubsub subscriptions describe xfstests-ltm-gcs-relay --project="$GCE_PROJECT"

To tear them down (for example when decommissioning a project):

        gcloud pubsub subscriptions delete xfstests-ltm-gcs-relay xfstests-kcs-gcs-relay --project="$GCE_PROJECT"
        gcloud storage buckets notifications delete projects/_/buckets/$GS_BUCKET/notificationConfigs/<ID>
        gcloud pubsub topics delete gce-xfstests-gcs-relay --project="<topic-project>"

## The SSH tunnel wrapper (`gce-ssh-curl`)

As an alternative to the GCS relay when SSH access to the server VMs is
available, configuring `GCE_CURL=gce-ssh-curl` (see [Using an SSH tunnel
to reach the LTM and KCS
servers](gce-xfstests.md#using-an-ssh-tunnel-to-reach-the-ltm-and-kcs-servers))
causes `run_gce_curl` to invoke
[gce-ssh-curl](../run-fstests/util/gce-ssh-curl).  Unlike `gce-gcs-curl`,
nothing special runs on the appliance VM beyond `sshd`:

        curl  <-->  gce-ssh-curl --tunnel-daemon  <-->  ssh -L ...  <==>  sshd on VM
              unix                                unix                    --> 127.0.0.1:443
              socket                              socket

From the LTM or KCS server's point of view, connections arrive at
`127.0.0.1:443` just as with the GCS relay, while `curl` still speaks
HTTPS end-to-end over `--unix-socket` and validates the server's
certificate against `a.$GCE_PROJECT.gce-xfstests`.

### Tunnel daemon lifecycle, leases, and concurrency

* **Per-VM isolation and socket security**: Each `(VERSION, ssh_command,
  remote)` tuple hashes to its own `<instance>.<hash>.{sock,lock,log}`
  prefix inside a mode-`0700` directory (`$SSH_CURL_DIR`,
  `$XDG_RUNTIME_DIR/ssh-curl`, or `/tmp/ssh-curl-<uid>`).  Sockets are
  created with mode `0700` and the daemon checks `SO_PEERCRED` on every
  accepted connection so only the owning UID can talk to it.
* **Multiplexing control and TLS traffic on one socket**: Connections
  from the `gce-ssh-curl` wrapper begin with `CONTROL_MAGIC`
  (`\0ssh_curl `), whereas connections from `curl --unix-socket` begin
  with a TLS `ClientHello` record (whose first byte is never `0x00`),
  allowing a single Unix-domain socket to serve both control commands
  (`lease`, `status`, `stop`) and raw TLS stream forwarding to `ssh`'s
  `<base>.<pid>.fwd` local-forwarding socket.
* **Cold-start serialization and active leases**: Concurrent
  invocations when no daemon is running synchronize via `flock` on
  `<base>.lock` so only one background `--tunnel-daemon` and `ssh`
  process is started.  Before `exec`ing `curl`, the wrapper acquires a
  `lease` control connection whose file descriptor is marked inheritable;
  the lease stays open until `curl` exits.  The daemon considers itself
  busy whenever any control or forwarded connection is open (so
  `SSH_CURL_IDLE` never cuts off an in-flight request) and re-acquires
  `<base>.lock` non-blockingly before exiting on idle to avoid racing
  with a new caller.
* **Process-group and file-descriptor cleanup**: `ssh` (by default
  `gcloud compute ssh`, which spawns `ssh` as a child process rather than
  `exec`ing it) is started with `start_new_session=True` and
  `PR_SET_PDEATHSIG(SIGTERM)`.  Killing the daemon—even with
  `SIGKILL`—tears down `ssh`, and normal shutdown (`SIGTERM`, idle
  timeout, socket removal, or `--tunnel-stop`) signals the entire
  process group via `os.killpg`.  Once the forwarding socket is ready,
  the daemon redirects stdout and stderr to `<base>.log` so caller
  pipelines (`ltm_post_json` / `kcs_post_json`) never block on held pipes.

### Inspecting and debugging SSH tunnels

To list active tunnel daemons (including their PIDs, `ssh` PIDs, idle
timers, socket paths, and log file paths) or stop them cleanly:

        ./run-fstests/util/gce-ssh-curl --tunnel-status
        ./run-fstests/util/gce-ssh-curl --tunnel-stop

Each daemon's `<base>.log` records the exact `ssh`/`gcloud` command line
and any `ssh` diagnostic output (never request payloads or session
cookies).  Setting `SSH_CURL_VERBOSE=1` also prints client-side tunnel
status messages on stderr.

## Shared GCS bucket layout across multiple GCE projects

Multiple GCE projects belonging to the same trust boundary can share a
single `GS_BUCKET`:

* **Authoritative project discovery on VMs**: `gce-funcs` queries
  `project/project-id` from the GCE metadata server and caches it in
  `/var/lib/gce-xfstests/gce_project` so appliance scripts always know
  their own project ID regardless of what is in the bucket's root
  `gce_xfstests.config`.
* **Batch and startup directories**: `gce-ltm.boot` runs persistent boot
  scripts from `gs://$GS_BUCKET/ltm-rc/$GCE_PROJECT/`, and
  `gce-ltm-batch-watcher` polls one-shot scripts from
  `gs://$GS_BUCKET/ltm-batch/$GCE_PROJECT/` (logging output to
  `gs://$GS_BUCKET/ltm-batch-$GCE_PROJECT.log`).
* **Config and TLS certificates (legacy-slot ownership)**: To keep
  single-project upgrades silent across client/appliance skew, the
  project named in the bucket-root `gs://$GS_BUCKET/gce_xfstests.config`
  (or the first project to run `setup` on an empty bucket) owns the root
  `gce_xfstests.config` and `gce-xfstests-{cert,key,server}.pem` files
  as its primary location and mirrors them under
  `gs://$GS_BUCKET/project/$GCE_PROJECT/`.  Every additional project
  sharing the bucket uses `gs://$GS_BUCKET/project/$GCE_PROJECT/`
  exclusively and never writes to the root slot.  On boot,
  `gce-fetch-gs-files` (and `gce-setup`) uses the root slot when its
  `GCE_PROJECT` matches the metadata server, else
  `project/$GCE_PROJECT/` if present, else falls back to the root config
  with `GCE_PROJECT` forced to the metadata-server value.

## Shard serial console monitoring and EWMA `test-times/`

LTM's `ShardWorker` ([ltm/shard.go](../test-appliance/files/usr/local/lib/gce-server/ltm/shard.go)) polls each running VM every 30 seconds (with random per-shard initial jitter) and incrementally scans raw `GetSerialPortOutput` chunks through `SerialScanner` ([ltm/serial.go](../test-appliance/files/usr/local/lib/gce-server/ltm/serial.go)):

* **Structured console events**: `gce-logger` appends single-line `GCE-XFSTESTS-EVENT: v1 kind={test,status,warn} ts=<epoch> cfg=<cfg> flavor=<flavor> [test=<name> progress=<pct>] [reason=<reason>] | <HH:MM> <status>` records to `/dev/console` while preserving its 1/minute `gce-add-metadata` writes. Once a shard sees a `v1` `test`/`status` console event, LTM treats serial events as authoritative (tracking `lastMetaStatus` separately to prevent metadata ping-pong) and uses the runtime `flavor=` field (`""`, `kasan`, `lockdep`, `kasan+lockdep` detected by `detect_kernel_flavor` in `gce-funcs`). Older appliance images automatically fall back to GCE metadata `"status"` plus `/dev/kmsg` `run fstests` lines. `kind=warn` events are purely observational: they record a monitor event and preserve `.serial` without altering `vmStatus`, `currentTest`, per-test timeouts, or active anomaly tracking.
* **TEST_DIR health probe & space-skip warnings**: On each `run xfstest <name>`, `gce-logger` probes mounted block `TEST_DIR`s (recording `df -kP` usage plus a 4 KiB write check to `$RESULT_BASE/test-dir-usage` before `syncfs`) and emits at most one `kind=warn` event per config on the first hard failure (`enospc`/`erofs`/`eio`/`efsclean`/`error`). `runtests.sh` summarizes usage deltas into `$RESULT_BASE/test-dir-usage.summary` via `test-dir-debris`, `gen_results_summary.py` surfaces hard probe failures and `TEST_DIR` space skips (matched from `<skipped>` messages against sibling `config`) in direct, LTM, and KVM summary reports without touching `report.failed`, and LTM falls back to `kind=warn` lines in `problemLines` if a shard dies without uploading `results.xml`.
* **Kernel anomalies & `--stall-gate`**: `SerialScanner` detects panics, hung tasks, soft/hard lockups, RCU stalls, workqueue lockups, and fatal Oops/BUG/GPF lines (while deliberately ignoring `WARNING:`, `BUG: MAX_LOCKDEP_*`, non-fatal debug checks, and OOM kills). Non-panic anomalies use `--stall-gate` (default `3m`; `0` triggers an immediate `ResetVM()`), while `Kernel panic - not syncing:` waits up to `5m` (`defaultPanicRebootGrace`) so `kernel.panic=60` can self-reboot cleanly. Boot-loop, stuck-test, and resume-loop circuit breakers abort shards after 3 consecutive panics/resets without test progress, 5 repeated incidents on the exact same `(cfg, test, progress)` tuple (persisted across intervening tests), or—for structured v1 serial events—re-running 3 distinct already-seen tests in the same config after a non-preemption reset/panic without passing a repeat boundary (`post-test cleanup`) or advancing progress. Detected anomalies set `sawKernelAnomaly` (preserving `.serial`), populate `ShardInfo.LastAnomaly`, and are logged under `monitor events:` in `ltm-info`.
* **Per-config, flavor-aware EWMA `test-times/`**: Before `./check`, `runtests.sh` fetches `gs://$GS_BUCKET/test-times/<fs>.<tc>[.<flavor>]` (migrating once from legacy `check-time.tar.gz` only when `flavor` is empty) and runs `update_test_times to-check-time` to emit rounded integers for `./check`. After `./check` (skipping soak/stress runs), `runtests.sh` folds only passing real tests from `results.xml` into the floating-point EWMA (`alpha = 0.25`) using `update_test_times merge-ewma` and uploads with `gcloud storage cp --if-generation-match` CAS retries. LTM's `TestTimeStore` ([ltm/testtimes.go](../test-appliance/files/usr/local/lib/gce-server/ltm/testtimes.go)) pre-warms expected durations for the run's configs, lazily loads runtime-observed flavors, and computes clamped per-test timeouts exposed in `ShardInfo.Timeout`.
* **Crashed & interrupted test timing**: On each `run xfstest <name>`, `gce-logger` atomically writes `<name> <epoch>` to `$RESULT_BASE/last-test-start` before calling `syncfs "$RESULT_BASE"` (leaving `$RESULT_BASE/completed` unchanged as one bare test name per line). On `--run-once` crash/hang resume, `runtests.sh` computes `max(0, btime - start_ts)` from `/proc/stat` `btime`, passes it to `record_test_error --time` / `add_error_xunit --time`, and removes `last-test-start`; Spot preemptions (`$RESULTS/preempted`) skip timing (`time=0`) because the VM may remain stopped arbitrarily long. On abnormal shutdown without reboot, `gce-shutdown` similarly uses wall-clock `shutdown_ts - start_ts` (captured before `systemctl stop kvm-xfstests`) for the interrupted real test while keeping `timeout` and `aborted` pseudo-tests at `time=0`. Crashed/interrupted durations are written only to `results.xml` (`<error>`) and never to `check.time`, keeping EWMA `test-times/` isolated.

## Client-side LTM/KCS retries, session re-login, and `launch-* --wait`

`run_gce_curl_retry` (in `run-fstests/util/get-config`, right below `run_gce_curl`) wraps all three client transports (`curl`, `gce-gcs-curl`, and `gce-ssh-curl`) so LTM and KCS requests tolerate a freshly booted server without server-side changes:

* **Two retry modes**: `ltm_post_json` and `kcs_post_json` accept `--retry-mode <safe|once>` (default `once`).  Side-effect-free requests (`/login`, `/status`) pass `safe` and retry on transport exit codes `7`, `28`, `35`, `52`, `55`, and `56`.  Work-starting submissions (`/gce-xfstests`) pass `once` and retry only on exit codes `7` (connection/tunnel/relay connect failure) and `35` (TLS handshake aborted before HTTP request transmission, including `gce-ssh-curl` when the remote port refuses connections).  HTTP replies (exit `0`), certificate verification errors (exit `60`), and usage/config errors (exit `2`) are never retried.
* **Shared deadline and early VM-state check**: `send_to_ltm`, `send_to_kcs`, `ltm_login`, and `kcs_login` scope a `local _gce_curl_deadline` (default `GCE_CURL_RETRY_TIMEOUT=300` s; `0` disables retries; `GCE_CURL_CONNECT_TIMEOUT=10` s passed via `--connect-timeout`).  Backoff grows `delay = min(15, delay * 3 / 2)` from `2` s with the final sleep clamped to the remaining budget.  On the first retryable failure, `run_gce_curl_retry` queries `gcloud compute instances describe --zone "$GCE_ZONE" --format='value(status)'` and stops immediately if the VM is missing (`not found`, excluding exit `127`/`command not found`) or in `STOPPING`/`STOPPED`/`SUSPENDING`/`SUSPENDED`/`TERMINATED`; permission or unknown errors fall back to retrying.  Progress messages and final-attempt stderr go to stderr (quoting the last non-empty stderr line) while stdout carries only the final response body.
* **One-shot session re-login**: When a request sent with an existing cookie file is rejected by `LoginHandler` with `"Login failed"` or `"Failed to retrieve user session"`, `*_post_json` removes the cookie and sets `LTM_SESSION_EXPIRED=1` / `KCS_SESSION_EXPIRED=1`; `send_to_ltm` / `send_to_kcs` then runs `ltm_login` / `kcs_login` once and resends the request once.
* **`launch-ltm --wait` / `launch-kcs --wait`**: Opt-in flag calling `ltm_login` / `kcs_login` after launch (or on an existing instance, overriding `GCE_CURL_RETRY_TIMEOUT=0` to `300`); without `--wait`, launch behaviour is unchanged so the servers' own `runLaunchKCS` / `fetchLTMConfig` invocations are unaffected.

## Internal LTM/KCS retries and replay safety

Inter-service `/internal` POST requests (`LTMBuild`, `LTMBisectStart`, `LTMBisectStep`, `KCSTest`, and `KCSBisectStep`) are sent by `server.SendInternalRequest` ([util/server/server.go](../test-appliance/files/usr/local/lib/gce-server/util/server/server.go)) and deduplicated by `server.ReplayCache` ([util/server/replay.go](../test-appliance/files/usr/local/lib/gce-server/util/server/replay.go)):

* **Per-send `request_id`**: `SendInternalRequest` unconditionally generates a fresh random 32-char hex `request_id` once per logical send and reuses it across transport/timeout retries.  Handlers clear `c.RequestID` right after the cache lookup so stored `TaskRequest` structs (`sharder.testRequest`, `bisector.testRequest`) never leak an old ID into a later hop.
* **Singleflight replay cache**: Both LTM and KCS attach a bounded 2-hour `ReplayCache` (4096 entries) to `/internal` (after internal password authentication).  Concurrent retries of an in-flight handler (such as a slow synchronous `NewShardScheduler`) block until the owner finishes and receive the same status and `SimpleResponse` with `"replayed": true`; mismatched payloads for the same `request_id` return `409 Conflict`.  Responses are committed to the cache before writing to the socket so a dropped HTTP 200 is replayed cleanly, while `503` shutdown rejections and pre-commit panics abort their entry.
* **Transport hardening**: `sendRequest` uses per-call transports with `DisableKeepAlives: true`, 10 s dial and TLS handshake timeouts, redirect suppression, no trailing sleep after the final failed attempt, wrapped error returns, and immediate fail-fast on certificate/pinning errors and context cancellation.
* **KCS shutdown race recovery**: `sendRequest` builds each attempt via a callback and retries HTTP `503 Service Unavailable` responses (without sleeping after the final attempt).  For KCS-bound requests, `SendInternalRequest` re-runs `accessKCS` and `UpdateConfig` before each attempt so requests racing with KCS idle shutdown—whether they hit a `503` before the HTTP server closes or a refused connection afterward—wait for KCS to finish shutting down, relaunch it, and resend with the same `request_id`.

## Graceful and abort shutdown (`/shutdown` and `/internal-shutdown`)

Both LTM and KCS share `server.Lifecycle` ([util/server/lifecycle.go](../test-appliance/files/usr/local/lib/gce-server/util/server/lifecycle.go)) to coordinate graceful drain and immediate abort shutdowns:

* **State machine & endpoints**: `Lifecycle` advances monotonically (`Running` → `drain` → `abort`), exposes a cancelable `AbortContext()`, and notifies background loops on a buffered channel.  Both servers expose `POST /shutdown` (cookie session auth via `LoginHandler`) and KCS also exposes `POST /internal-shutdown` (internal password auth for LTM cascades).  `StatusResponse` carries `active_tasks`, `active_builds`, `shutdown`, and `kcs_shutdown` so `gce-xfstests ltm-info` can display pending shutdown banners.
* **KCS drain, abort, and cache PD protection**: `TryBeginTaskKind` ([kcs/tracker.go](../test-appliance/files/usr/local/lib/gce-server/kcs/tracker.go)) distinguishes new work (rejected with `503` while draining) from continuing `LTMBisectStep` callbacks (admitted while draining).  Before deleting `xfstests-kcs`, KCS packs `/var/log/go` into `/cache/log`, runs `sync` and `umount /cache`, and inspects every attached disk via GCE API—clearing `autoDelete` with `gcp.SetDiskAutoDelete` if `kcs-cache`/`kcs-cache-disk` has `autoDelete=true`, and refusing to delete the VM if that check fails.  On abort, KCS cancels its abort context (stopping `SendInternalRequestContext` retries immediately), calls `check.TerminateAll(30s)` ([util/check/check.go](../test-appliance/files/usr/local/lib/gce-server/util/check/check.go)) to signal all tracked child process groups (`Setpgid: true`, `SIGTERM` then `SIGKILL`) and unblock `LimitedRunContext`, prevents `RunBisect` from skipping commits on aborted builds, cleans active and idle bisectors (removing bisect clones and sending one abort notice per bisection), and deletes `xfstests-kcs`.
* **LTM drain and abort**: LTM guards admission with `ltmAdmissionMu` and a monotonic `ltmWorkGen` counter ([ltm/shutdown.go](../test-appliance/files/usr/local/lib/gce-server/ltm/shutdown.go)).  On drain, LTM stops all `GitWatcher` goroutines immediately, rejects new `/gce-xfstests` submissions with `503` while still admitting `/internal` callbacks from KCS, and only declares itself idle when local work (handlers, KCS forwards, watchers, sharders) is zero, KCS reports zero active tasks/bisectors, and `ltmWorkGen` did not change across the KCS `/internal-status` query (closing the LTM↔KCS hand-off race).  It then cascades drain to KCS via `/internal-shutdown` (logging 404/405 on older KCS servers and letting them idle out), enables `autoDelete=true` on all LTM disks, and deletes `xfstests-ltm`.  On abort, LTM cascades abort to KCS immediately, cancels queued/running/mid-launch shards (`LimitedRunContext` + waking `monitor()`), sets `shutdown_reason=abort` and `autoDelete=true` on each shard VM before deleting it (ignoring `GCE_LTM_KEEP_DEAD_VM`), skips normal result aggregation and bisection callbacks, emails short abort notices for non-bisect runs, sweeps recorded shard VMs, and deletes `xfstests-ltm`.
* **Client transport & fallback**: `ltm_post_json` and `kcs_post_json` accept `--include-status`, passing `curl -i` (supported across `curl`, `gce-gcs-curl`, and `gce-ssh-curl`) and parsing the status line and body in pure bash (`_gce_split_http_response`).  Only HTTP `404` and `405` fall back to the legacy `gcloud` stop paths.

## Custom test lists (`--test-list` and `test_list`)

Long test sets exceed Linux's 2048-byte `COMMAND_LINE_SIZE` on both kexec and `.deb` GRUB boots.  The appliance and LTM handle custom test lists across four layers:

* **Continuation file (`boot_utils`, `gce-load-kernel`, `kvm-xfstests.boot`)**: When `root=/dev/sda1 ro $kopt` exceeds 1792 bytes (leaving a 256-byte reserve below 2048), `gce-load-kernel` atomically writes `fstestset`, `fstestexc`, and `orig_cmdline` to `/var/lib/gce-xfstests/test-args`, removes those three keys from `kopt`, retains `fstestcfg=`, and adds `fstestargs=file` plus the `fstestset=-g,needs-newer-appliance` placeholder.  `kvm-xfstests.boot` loads the file only when `fstestargs=file` is present on `/proc/cmdline` and rewrites `/run/test-env`.  Lines of 1792 bytes or less stay byte-for-byte unchanged on `/proc/cmdline`.
* **GCE metadata offloading**: When the metadata string exceeds 8 KiB, `gce-xfstests` moves `fstestset`, `fstestexc`, and `orig_cmdline` into temporary files passed via `--metadata-from-file` (avoiding `MAX_ARG_STRLEN`) and cleans them up on exit.  `parse_cli` caps `FSTESTSET` and `FSTESTEXC` at 64 KiB each and base64 `ORIG_CMDLINE` at 120 KiB.
* **LTM/KCS `test_list` field**: `parse_cli` parses `--test-list <file>` (repeatable; `<dir>/<name>` entries, `#` comments, deduplicated) into `TEST_LIST_ITEMS`, and `gce-ltm-funcs` sends it as `options.test_list` (using `-d @<tmpfile>` for payloads over 64 KiB) while preserving the user's `--test-list <file>` in `orig_cmdline`.  `server.ParseTaskRequest` validates every entry with `check.ValidateTestList` and rejects `--test-list` in `orig_cmdline` when `options.test_list` is empty.  `util/parser` strips `--test-list` from shard args, `ShardScheduler` writes `logDir/test-list`, appends `--test-list <path>` to both `buildProbeArgs` and `NewShardWorker`, and copies `test-list` into `ltm_logs/` in aggregated results.  `GitWatcher.cloneTaskRequest`, `kcs/build.go`, and `kcs/bisect.go` preserve `options.test_list` across watches, KCS builds, and bisections.

## Testing LTM, KCS, and offline suites locally

Run all offline Python and Go (`go vet` + `go test -race`) suites in one command without touching real GCP or GCS resources:

        ./selftests/run-all-offline-tests -v

Individual curl-relay loopback suites are located in
[selftests/curl-relay/](../selftests/curl-relay/README.md) and exercise
the `run_gce_curl` shell hooks, `gce-gcs-curl` + `gce-gcs-relay`, and
`gce-ssh-curl` (including against a local unprivileged `sshd` when
OpenSSH is installed):

        ./selftests/curl-relay/test_gcs_relay.py
        ./selftests/curl-relay/test_ssh_curl.py
