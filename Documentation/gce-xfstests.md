# Running xfstests on Google Compute Engine

Before running on Google Compute Engine for the first time, you will
need to do a number of setup tasks:

* Get a Google Compute Engine account
* Install the gce-xfstests script
* Install the software needed by gce-xfstests
* Get access to the File system test appliance
* Run "gce-xfstests setup"

## Get a Google Compute Engine account

If you don't have a GCE account, you can go to https://cloud.google.com
and sign up for a free trial.  This will get you $300 worth of credit
which you can use over a 12-month period (as of this writing).  Given
that a full test for ext4 costs around $1.50, and a smoke test costs
pennies, that should be enough for plenty of testing.  :-)

### Setting up a GCE project

Although you can use a pre-existing project, it is a good idea to set
up a new GCE project for gce-xfstests.  To set up a GCE project, go to
the [GCE Projects page](https://console.cloud.google.com/projects),
pick a project name and then click on the blue "Create Project" button
at the top of the page.  The GCE projects namespace is a global one,
so you will need to pick something like unique, such as
"yourName-xfstests" or "yourUserName-xfstests".  After you create it,
you will need to [enable
billing](https://support.google.com/cloud/answer/6293499#enable-billing)
for your newly created project.

Next, go to [GCE Instances
page](https://console.cloud.google.com/compute/instances) in order to
enable the GCE API for your project.  You can optionally try creating
a VM instances via the web interface, or follow the quickstart
tutorial if you like, although this won't be necessary, since the
gce-xfstests command line interface will take care of starting and
stopping instances for you automatically.  If you do start up some
test instances yourself, please make a point of going to the GCE
Instances page when you are done to make sure you have shut down any
test VM's so that you don't have unexpected charges to your account.

### Setting up a GCS bucket

The gce-xfstests system needs a Google Cloud Storage (GCS) bucket to
send kernel images to be tested and to save the results from the test
runs.  If you are already using GCS you can use a pre-existing
bucket, but it is strongly advisable that you use a dedicated bucket
for this purpose.  Detailed instructions for creating a new bucket can
be found in the [GCS
Quickstart](https://cloud.google.com/storage/docs/quickstart-console).

Multiple `gce-xfstests` configurations using different `GCE_PROJECT`
values can share the same `GS_BUCKET` (with or without GCS Hierarchical
Namespace enabled), provided that:

* Every project sharing the bucket uses an up-to-date `xfstests-bld`
  checkout and test appliance image, and `gce-xfstests setup` has been
  run for each project (so each project's VM service accounts are
  granted `roles/storage.objectUser` on the bucket and its per-project
  configuration and TLS certificates are populated under
  `gs://$GS_BUCKET/project/$GCE_PROJECT/`).
* All projects sharing the bucket belong to the same trust boundary:
  any principal with read/write access to `gs://$GS_BUCKET` can read
  the shared `ltm-pass` password and each project's configuration and
  TLS keys.
* Default upload filenames at the bucket root (such as `kernel.deb`,
  `bzImage`, `modules.tar.xz`, `build_config`, and `create-image/`)
  remain shared; pass an explicit `--kernel gs://...` path (and
  `BUCKET_SUBDIR` if separating results) when running concurrent
  uploads with different local kernels across projects.

### Setting up e-mail reports

Since virtual machines in GCE aren't allowed to send connect to the
normal SMTP mail ports (in order prevent abuse by spammers), in order
to send e-mail we need to use either a cloud mail service such as
sendgrid, or use an authenticated SMTP service which supports password
authentication.  (GMail and Microsoft Outlook no longer support
password authentication, and require using OATH2 authentication, which
is not supported by gce-xfstests.)

Setting up e-mailed reports is optional --- you can wait for the test
to complete and then use the gce-xfstests ls-results and get-results
command to fetch the test results --- but it's very handy to have the
test reports show up in your inbox once they are finished.

#### Using an authenticated SMTP service

If you run your own SMTP server, you enable password authentication
using port 587 with TLS authentication (recommended) or port 465 with
implicit TLS authentication.  There are various resources available on
the web explaining how to configure
[postfix](https://serverfault.com/questions/1046542/how-to-enable-tls-with-port-587-with-secure-authentication-on-postfix)
and
[exim](https://serverfault.com/questions/591133/set-up-exim-to-authenticate-users-and-then-relay-smtp-mail-via-smarthost-using-d),
or you can get help from a friendly neighborhood Unix/Linux sysadmin.
Once your SMTP server has been configured, you just need to set the
configuration variables GCE_SMTP_SERVER, GCE_SMTP_USER, and
GCE_SMTP_PASSWORD in gce-xfstests's config file.  See the "Configure
gce-xfstests" section below for more details.

If you are using fastmail.fm, you will need to configure an
app-specific password use that for GCE_SMTP_PASSWORD, set
GCE_SMTP_USER to your fastmail username, and set the GCE_SMTP_SERVER
to smtp.fastmail.com.  See this [help
article](https://www.fastmail.help/hc/en-us/articles/1500000279921-IMAP-POP-and-SMTP)
for more information.

If you have a username@kernel.org mail alias, you can use that
send-email, by setting the GCE_SMTP_SERVER to mail.kernel.org, and
setting GCE_SMTP_USER, GCE_SMTP_PASSWORD as described in the
kernel.org [documentation](https://korg.docs.kernel.org/mail.html).
(Note: the kernel.org documentation recommends using port 465, but it
also supports port 587, which is the more modern and standardized SMTP
submission port.)

If you wish, you can set up a mailjet account and configure use its
SMTP relay service.  The Google Cloud documentation has
[instructions](https://docs.cloud.google.com/compute/docs/tutorials/sending-mail/using-mailjet)
on how to set up a mailjet account.  The mailjet site also has
[documentation](https://www.mailjet.com/blog/email-best-practices/how-to-use-sinch-mailjet-smtp-server/).
The basic steps are to register for a free mailjet account, [configure
your sender e-mail address](https://app.mailjet.com/account/sender)
with mailjet, set up an [API
key](https://app.mailjet.com/account/apikeys) with a secret key, and
then configure GCE_SMTP_USER using the API key and GE_SMTP_PASSWORD
with the secret key, and set GCE_SMTP_SERVER to in-v3.mailjet.com).

#### Using Sendgrid

Sendgrid used to offer a free tier, and so this was the only method
which gce-xfstests supported.  Unfortunately, sendgrid has limited the
free tier to 60 days, and after that point, the cheapest plan is
$19.95/month.  As such, it is no longer recommended, and it is
deprecated.  However, it is still supported (for now) in case there
are gce-xfstests users who are still using sendgrid.  

To start using sendgrid, visit the [Sendgrid
website](http://www.sendgrid.com) and click on the "Start for Free"
button. It may take a day or two for sendgrid to decide you are a not
a robot spammer, so please start the process right away while you
familiarize yourself with the rest of gce-xfstests.

> **_NOTE:_** Starting on April 6 2020, Sendgrid requires new users to
verify their Sender Identities before using the service.  You should check
[this guide](https://sendgrid.com/docs/for-developers/sending-email/sender-identity/) for more details.

Once you have set up a Sendgrid account, get a new API key by going to
the url
[https://app.sendgrid.com/settings/api_keys](https://app.sendgrid.com/settings/api_keys)
and click on the blue "Create API Key" button.
Pick a name such as "gce-xfstests" and enter it into "API Key Name".
Then click on the Mail Send's "Full Access" bubble and
then click on the blue "Create & View" button.  Copy the API key that was
generated and use it to set the `GCE_SG_API` configuration variable in
gce-xfstests's config file.

Then go to Sendgrid's Tracking Settings web page at
[https://app.sendgrid.com/settings/tracking](https://app.sendgrid.com/settings/tracking)
and make sure all of the Tracking settings are set to inactive.  If
one of the trackers, such as Click Tracking, are enabled, click on the
down arrow in the Options column, and then click on "Off" to disable
the tracker.  This is important, because the reports are sent as plain
ASCII text, and the way sendgrid tries to translate the text report
into HTML results in something that looks really mangled if you are
using a mail client that tries to display the HTML version of an
e-mail message.

## Get and install the gce-xfstests script

The gce-xfstests and its associated helper scripts are part of the
xfstests-bld git repository.  If you have not fetched it, you will
need to do so now:

        git clone https://git.kernel.org/pub/scm/fs/ext2/xfstests-bld.git fstests

The gce-xfstests driver script needs to be customized so it can find
the "real" gce-xfstests script, which is located in
fstests/run-fstests/gce-xfstests.  To do this:

        cd fstests
        make

And then copy this script to a directory in your PATH.  For example,
if ~/bin is in your shell's search path:

        cp gce-xfstests ~/bin/gce-xfstests

## Install software required by gce-xfstests

1.  Install the Google Cloud SDK.  Instructions for can be found at:
https://cloud.google.com/sdk/docs/quickstart-linux

2.  Install the following packages (debian package names
used):

        % sudo apt-get install jq xz-utils dnsutils python3-crcmod

## Configure gce-xfstests

You will need to set up the following configuration parameters in
`~/.config/gce-xfstests`:

* GS_BUCKET
  * The name of the Google Storage bucket which should be used by
    gce-xfstests.  Your Google Compute Engine account must have access
    to read and write files in this bucket.
* GCE_PROJECT
  * The name of Google Compute Engine project which should
    be used to create and run GCE instances and disks.
* GCE_ZONE
  * The name of the Google Compute Engine zone which should be used
    by xfstests. 
* GCE_KERNEL
  * The pathname to kernel that should be used for gce-xfstests
    by default.

If you have a sendgrid or SMTP submission account, you can set the
following configuration parameters in order to have reports e-mailed
to you:

* GCE_SG_API
  * The Sendgrid API used to send the test report
* GCE_SMTP_SERVER
  * The SMTP server with an SMTP service on either port 587 or 465.
* GCE_SMTP_USER
  * The username used to authenticate to the SMTP submission server
* GCE_SMTP_PASSWORD
  * The password used to authenticate to the SMTP submission server
* GCE_SMTP_PORT
  * The SMTP submission port.  If not specified, the default is port 587
    with TLS enabled before sending the username and password.  If
    port 465 is used, TLS will be attempted as soon as the TCP/IP
    connection is established.
* GCE_REPORT_EMAIL
  * The comma separated list of email addresses for which test
    results should be sent.
* GCE_REPORT_FAIL_EMAIL
  * If set, reports with hard failures or errors will be redirected
    to this comma separated recipient list instead of going to
    GCE_REPORT_EMAIL.
* GCE_REPORT_SENDER
  * The email used as the sender for the test report.  This defaults
    to the first address in the `GCE_REPORT_EMAIL` configuration
    parameter.  If the domain used by `GCE_REPORT_EMAIL` has
    restrictive SPF settings, and you don't have control over the
    domain used by `GCE_REPORT_EMAIL`, you may need to choose a
    different sender address.

Other optional parameters include:

* GCE_FIREWALL_RULES
  * List of firewall rules to add to the GCP project if not already
    present.  By default a rule "allow-http" is created which makes
    the gce-xfstests web interface accessible to anyone over the
    Internet.  It may be useful to override this if you want to
    implement more restrictive firewall rules or disable access to the
    web interface entirely.  Note that existing firewall rules
    associated with the GCP project will not be removed, and by
    default there is a default-allow-ssh rule which allows SSH access.
* GCE_USER
  * Optional identifier for all test instance names. By default, if
    this is unset, test instances will be named
    "xfstests-USER-DATECODE". (USER will be the evaluation of `$USER`)
    This option can be set to the empty string,
    i.e. `GCE_USER=` or `GCE_USER=""` to disable having "$USER-" in
    instance names, and simply have them named "xfstests-DATECODE".
    This doesn't affect the instances managed by LTM server.
* GCE_UPLOAD_SUMMARY
  * If set to a non-empty string value, test appliances will upload
    a `summary.*.txt` file in addition to the regular results tarball.
    This summary file will be a copy of the summary file normally
    found at the root directory of the results tarball.
* BUCKET_SUBDIR
  * Optional parameter to specify the subdirectory to be used to
    upload results instead of the default `BUCKET_ROOT/results/` directory.
    e.g. `BUCKET_SUBDIR="4.13-rc5"` or `BUCKET_SUBDIR="my_subdir"`
* GCE_MIN_SCR_SIZE
  * Optional value to use as a minimum scratch disk size. Must be a
    number between 0 and 250 inclusive (default 100 in `config.gce`).
    When `--gce-disk-spec` does not specify an explicit size, the
    scratch disk created by test appliances will be at least
    `max(100, GCE_MIN_SCR_SIZE)` GB (and always at least the total
    logical volume size plus 1 GB overhead). Note: configurations that
    previously set `GCE_MIN_SCR_SIZE` above 100 were silently getting
    100 GB disks since `--gce-disk-spec` was added; they will now
    allocate the requested size (and incur the corresponding PD cost
    and SSD quota). An explicit `--gce-disk-spec` size smaller than
    the logical volume total plus 1 GB is clamped up to that minimum
    with a warning. This is useful for particularly IO-bound tests
    (e.g. generic/027), which will run faster with a larger disk size
    because GCE assigns IOPS per GB.
* GCE_LTM_KEEP_DEAD_VM
  * Optional string. If specified as a non-empty string, the LTM
    instance will preserve VMs that are presumed to have wedged/timed
    out rather than deleting the VM.
* GCE_CURL
  * The program which is used to send requests to the LTM and KCS
    servers.  The default is `curl`.  Setting this to `gce-gcs-curl`
    causes the requests to be relayed via the GCS bucket instead of
    being sent directly to the server's VM (see [Using the GCS relay
    to reach the LTM and KCS
    servers](#using-the-gcs-relay-to-reach-the-ltm-and-kcs-servers)
    below), while setting it to `gce-ssh-curl` forwards the requests
    over an on-demand SSH tunnel (see [Using an SSH tunnel to reach
    the LTM and KCS
    servers](#using-an-ssh-tunnel-to-reach-the-ltm-and-kcs-servers)
    below).
* GCE_CURL_RETRY_TIMEOUT
  * How long (in seconds) `gce-xfstests ltm`, `gce-xfstests ltm-info`,
    `gce-xfstests kcs`, `gce-xfstests stop-ltm`, and `gce-xfstests
    stop-kcs` keep retrying when the LTM or KCS server is
    not answering yet (for example, right after `launch-ltm` or
    `launch-kcs`).  The default is `300`.  Set to `0` to disable
    retries and fail immediately on the first transport error.
    (Explicitly passing `--wait` to `launch-ltm` or `launch-kcs`
    overrides `0` to `300`.)  Client-local; not uploaded to GCS.
* GCE_CURL_CONNECT_TIMEOUT
  * Per-attempt connection timeout in seconds passed to `curl` as
    `--connect-timeout` when talking to the LTM or KCS server.  The
    default is `10`.  Client-local; not uploaded to GCS.
* GIT_REPO
  * Optional git repo url. If specified, all kernel building requests
    will use this repo be default. It can be overridden by command
    line argument `--repo`.


An example ~/.config/gce-xfstests might look like this:

        GS_BUCKET=tytso-xfstests
        GCE_PROJECT=tytso-linux
        GCE_ZONE=us-central1-c
        GCE_KERNEL=/build/ext4-64/arch/x86/boot/bzImage

## Add yourself to the gce-xfstests group

By default gce-xfstests uses the pre-built image which is made
available via the xfstests-cloud project.  In order gain access to
this image, you will need add the google account used for your GCE
project to the gce-xfstests Google Group.  To do this, go the
[gce-xfstests Google
Groups](https://groups.google.com/forum/#!forum/gce-xfstests) page and
click on the blue "Join group" button.  This group is an
announcement-only so it will not have a large number of posts.

The pre-built image will receive periodic updates, and while we try to
keep backwards compatibility, it may be that some new images may
require updating your local copy of the xfstests-bld git repository to
get the latest version of the gce-xfstests script.  If you run an LTM
server, stop and relaunch it after a new image is released so LTM and
KCS run the same image version.

If you don't want to use the pre-built image, please see the section
[Creating a new GCE test appliance image](#creating-a-new-gce-test-appliance-image) below for instructions to
build your own image from source.

## Run "gce-xfstests setup"

The command `gce-xfstests setup` will set some GCE settings for
gce-xfstests, but more importantly, it will sanity check the
configuration parameters for gce-xfstests.  If there are any problems
or potential problems, it will report them so you can fix them.

# Running gce-xfstests

Once you have completed all of the set up tasks listed above, you can
now start using gce-xfstests.  The `GCE_KERNEL` configuration parameter
should be set to the location of your build directory or the kernel
that you want to boot.  So for example, you could set it to
`/build/ext4`, or /`build/ext4/arch/x86/boot/bzImage`.  If gce-xfstests is
run from the top-level of a kernel build or source tree where there is
a built kernel, gce-xfstests will use it.  Otherwise, it will use the
kernel specified by the GCE_KERNEL variable.

The design of gce-xfstests allows you to to apply a patch to your
kernel, build it, and then run `gce-xfstests smoke`, which will test
the kernel without needing to install it first; gce-xfstests will
upload it to Google Cloud Storage, and then the test appliance VM will
kexec into that kernel.  This speeds up your edit, compile, debug
cycle, so you can improve your development velocity.

Running gce-xfstests is much like [kvm-xfstests](kvm-xfstests.md):

	gce-xfstests [-c <cfg>] [-g <group>]|[<tests>] ...

As with kvm-xfstests, you can also use `gce-xfstests smoke` and
`gce-xfstests full`, to run the a quick smoke test and the full file
system regression test.  The command `gce-xfstests help` will provide
a quick summary of how tests can be run.

To run a custom list of tests from a file, pass `--test-list <file>`
(which may be repeated and combined with `-g`, `-x`, `-X`, or tests
named on the command line).  Files contain `<dir>/<name>` test names
separated by newlines, spaces, or commas; `#` starts a comment, groups
and wildcards are not accepted, duplicate entries are dropped, and the
combined test set is capped at 64 KiB.  Long test lists that exceed the
kernel command line threshold (1792 bytes) are passed to the test kernel
via a continuation file on the VM's root disk and therefore require a
test appliance image that supports it.

Group names passed via `-g` and `-x` (including comma-separated lists
such as `-g quick,rw` and directory-scoped names such as `-g xfs/quick`)
are validated before a VM is launched.  On direct `gce-xfstests` runs,
the client checks group names against the union of
`run-fstests/util/xfstests-groups` and any local `xfstests/tests` tree.
On `gce-xfstests ltm` runs, the client validates syntax only and leaves
authoritative group checking to the LTM server, which validates `-g`
and `-x` against its installed `/root/xfstests/tests/*/group.list`
files — including rejecting `-g <group>` when `<group>` has no tests
for one of the selected file systems (for example `-g balance -c
ext4/4k`), and rejecting unknown configurations or groups before
starting a git branch watcher or forwarding `--commit`/`--bisect`
builds to KCS.  Use `--no-group-check` to skip the known-group check
when running against a newer test appliance image that defines groups
absent from the client checkout or LTM VM.

The gce-xfstests command also has a few other commands, some of which
are described below:

### gce-xfstests ssh INSTANCE

Remotely login as root to a test instances.  This is a
convenience shorthand for: `gcloud compute --project
GCE_PROJECT ssh root@INSTANCE --zone GCE_ZONE`.

### gce-xfstests console INSTANCE

Fetch the serial console from a test instance.  This is a
convenience shorthand for: `gcloud compute --project
GCE_PROJECT get-serial-port-output INSTANCE --zone GCE_ZONE`.

### gce-xfstests console [--port N] INSTANCE

Connect to serial port N on a test instance.  Port 1 is the serial
console; the magic sysrq key can be accessed via the Enter key,
followed by the tilde ('~') key, followed by the 'B' key.  Ports 2, 3,
and 4 will connect to a serial port with a shell running on it.  In
the future serial port #4 may be repurposed to allow a remote gdb
connection to kgdb, if the kernel under test is built with with kgdb
support.

### gce-xfstests ls-instances [-l ]

List the current test instances.  With the -l option, it will
list the current status of each instance.

This command can be abbreviated as `gce-xfstests ls`.

The ls-gce option is a convenience command for `gcloud compute
--project GCE_PROJECT instances list --regexp ^xfstests.*`

### gce-xfstests rm-instances INSTANCE

Shut down the instance.  If test kernel has hung, it may be useful to
use `gce-xfstests console` to fetch the console, and then use
`gce-xfstests rm` and examine the results disk before deleting it.

This command can be abbreviated as `gce-xfstests rm`

### gce-xfstests abort-instances INSTANCE

this command functions much as the `gce-xfstests rm-instances`
command, except it makes sure the results disk will be deleted.

This command can be abbreviated as `gce-xfstests abort`

> **_NOTE:_** This command will delete the cache pd for KCS.

### gce-xfstests ls-disks

List the GCE disks.  This is a convenience command for `gcloud
compute --project "$GCE_PROJECT" disks list --regexp ^xfstests.*`

ALIAS: `gce-xfstests ls-disk`

### gce-xfstests rm-disks DISK

Delete a specified GCE disk.  This is a convenience command
for `gcloud compute --project "$GCE_PROJECT" disks delete DISK`

ALIAS: `gce-xfstests rm-disk`

### gce-xfstests ls-results

List the available results tarballs stored in the Google Cloud
Storage bucket.

### gce-xfstests rm-results RESULT_FILE

Delete a specified result tarball, along with its companion aggregate
JUnit XML file (`results.<id>.<kernel>.xml`) if present (and summary
text file when `GCE_UPLOAD_SUMMARY` is set).

### gce-xfstests get-results [--unpack | --summary | --failures ] RESULT_FILE

Fetch the run-tests.log file from the RESULT_FILE stored in
the Google Cloud Storage bucket.  The `--summary` or `--failures`
option will cause the log file to be piped into the
`get-results` script to summarize the log file using the `-s`
or `-F` option, respectively.  The `--failures` or `-F` option
results in a more succinct summary than the `--summary` or `-s`
option.

The `--unpack` option will cause the complete results directory
to be unpacked into a directory in `/tmp` instead.

### gce-xfstests compare-runs [OPTIONS] BASELINE CANDIDATE

Compare two test runs and report metadata differences, status
transitions, space-skip changes, and timing deltas.  `BASELINE` and
`CANDIDATE` may each be any combination of:

* A local pathname to an unpacked results directory (LTM multi-shard,
  direct GCE/KVM, or a single `results-<cfg>` directory), a results
  tarball (`.tar.xz`, `.tar.gz`, `.tgz`, `.tar` — streamed directly
  without unpacking), or a standalone `results.xml` file.
* A GCS test-run-id or `gs://` URI resolved using the same rules as
  `gce-xfstests get-results` (for example, `20261202003103`,
  `ltm-20261202003103`, `subdir/results.*`, or `gs://...`).  Bare IDs
  are resolved via GCS first (preserving ambiguity checks and
  `--bucket-subdir`), reusing any cached `/tmp/results.*.tar.xz`
  tarball or existing `/tmp/results-<id>` unpacked directory instead of
  re-downloading.  Pass a local pathname directly to compare locally
  cached runs without contacting GCS.

The report begins with a **Metadata differences** section highlighting
changes in the normalized invocation `CMDLINE`, `KERNEL` (distinguishing
release changes, same-release rebuilds, and architecture changes),
kernel `.config` (`config.gz` compact diff, full diff with `-v`),
`FSTESTIMG`, changed `FSTESTVER` components, LV/scratch PD sizes,
hardware/zone placement, and per-config mkfs/mount options.  It then
prints an aggregate summary (suite wall time, common-test runtime,
regressions including flaky rates such as `flaky(4/5)`, fixes, skip
transitions, space skips split by `TEST_DIR` vs `SCRATCH_MNT`, and any
`TEST_DIR` probe alerts), a cross-config **Consistent timing movers**
table when comparing three or more common configs, and per-config
details.

Examples:

        gce-xfstests compare-runs 20261125221427 20261202003103
        gce-xfstests compare-runs /tmp/results-ltm-20261125221427 20261202003103
        gce-xfstests compare-runs -c ext4/4k,ext4/adv --min-delta 5 ID1 ID2
        gce-xfstests compare-runs --no-times --only-changes ID1 ID2

Options:

* **GCE fetch options**:
  * `--bucket-subdir DIR`: Restrict GCS lookup for bare IDs to `gs://$GS_BUCKET/DIR/`.
  * `--checksum`: Verify MD5 hash against GCS before reusing cached `/tmp` tarballs.
  * `--no-cache`: Delete tarballs downloaded during this run on exit (preserves pre-existing files).
  * `--unpack` / `--unpack-dir DIR`: Also unpack fetched GCS tarballs to `/tmp/results-<id>` (or `DIR/results-<id>`).
* **Comparison and display options**:
  * `-c, --config CFG[,...]`: Filter to matching configs (repeatable; comma-separated; globs allowed).
  * `--min-delta SECS`: Minimum `|delta|` in seconds for per-test timing lines (default `10`).
  * `--min-pct PCT`: Minimum `|percent|` change for per-test timing lines (default `0`).
  * `--top N`: Maximum per-test timing deltas shown per config; `0` = unlimited (default `15`).
  * `--movers` / `--no-movers`: Show (default) or suppress the cross-config consistent timing movers table.
  * `--no-times`: Omit per-test timing deltas and consistent timing movers.
  * `--only-changes`: Omit configs with no status, event, space-skip, or qualifying timing changes.
  * `-v, --verbose`: Show all metadata (including unchanged `FSTESTVER`, full `KCONFIG` diff, and `TEST_DIR` usage metrics).
  * `--json`: Emit structured JSON output on stdout.

## Managing multiple tests with LTM server

Gce-xfstests provides a service called Lightweight Test Manager (LTM) to launch and manage multiple tests automatically. It can parallelize tests, monitor test progress, aggregate test results and do more. To launch the LTM server, use the following command:

        gce-xfstests launch-ltm [--wait]

It launches a VM named "xfstests-ltm" in your GCE project.  Passing `--wait` blocks after VM creation until the LTM server answers a login request (and when the LTM instance already exists, prints the existing message, waits for login, and exits 0 once the server answers).  Without `--wait`, `launch-ltm` returns as soon as the VM is created.  Then you can run tests through LTM server by adding `ltm` to the regular command:

        gce-xfstests ltm [--raw] [-c <cfg>] [-g <group>]|[<tests>] ...

By default, `gce-xfstests ltm` suppresses the `/login` JSON reply and prints a single human-readable line containing the server's response message and assigned test ID (for example, `Launching tests (test ID 20261201011510)`). Unless `--testrunid` is passed, the LTM server assigns a unique 14-digit UTC timestamp (`YYYYMMDDHHMMSS`) so concurrent submissions in the same second do not collide. Rejections and transport errors are written to stderr and exit non-zero. Pass `--raw` directly after `ltm` to print the raw JSON document returned by the server on stdout (useful for scripts that parse the reply; `--raw` is only accepted as the first argument after `ltm`). Scripts that previously parsed `gce-xfstests ltm` stdout as JSON must add `--raw`.

If the LTM server is still booting when `gce-xfstests ltm` or `gce-xfstests ltm-info` runs, the client automatically retries with exponential backoff for up to `GCE_CURL_RETRY_TIMEOUT` seconds (default `300`; set to `0` to disable retries), printing progress to stderr so stdout remains parseable.  If the VM does not exist or is stopped/terminated, the command fails immediately instead of waiting.  Submissions (`/gce-xfstests`) are only resent when the failed attempt could not have reached the server, avoiding duplicate test runs.  If the server rejects a stale session cookie, the client automatically logs in once and resends the request.

The LTM server attempts to split your config into smaller tests, one `cfg` for each. For example, it splits the config `full` into `-c ext4/data_journal full, -c ext4/encrypt full, -c ext4/ext3 full...` (and includes `ext4/64k` on 64-bit Linux 6.19 and newer kernels). Configuration `.list` files are preprocessed with `cpp -undef -P` using the target kernel's version (`ver=` / `krel=` GCS custom metadata) and architecture (`arch=` metadata or `--arch`), matching `kvm-xfstests` and single-VM `gce-xfstests` runs. For more details about how LTM splits the config, check [parser.go](../test-appliance/files/usr/local/lib/gce-server/util/parser/parser.go).

Then the LTM server will launch these tests in parallel and monitor each test VM's serial console and instance status. If a test hangs or triggers a fatal kernel stall, LTM resets the VM so it can automatically skip the stuck test and resume remaining tests. After all tests finish, the LTM server aggregates the test results into one tarball and uploads it to the GCS bucket.

> **_NOTE:_** Some command line arguments takes no affect with LTM., including `--instance-name, --gce-zone, --hooks` and more.

### Shard placement and `--max-shards`

By default, LTM inspects each requested configuration's VM resource requirements (machine type, CPU/memory sizing, disk/SSD/local-SSD, Spot, DAX/pmem, and Filestore) and packs shards across available GCE regions within project and regional quotas:

* **`--no-region-shard`**: Restricts shard VMs to the single local `$GCE_ZONE` instead of sharding across regions.
* **`--max-shards <N>`**: Caps the total number of shard VMs created for the LTM test run (`1..1024`; default uncapped, bounded by config count and available GCE quota). Applies to both multi-region sharding and `--no-region-shard`, and is preserved automatically across `--commit`, `--watch`, and `--bisect-good`/`--bisect-bad` runs. When `N` is smaller than the number of requested configs, configs with identical VM resource requirements are distributed round-robin across the available shards. Because configs with different VM requirements (for example, standard configs and `dax` or `filestore` configs) are never merged onto the same VM, specifying `--max-shards` smaller than the number of distinct VM requirement classes returns an error.

### Shard monitoring, per-test timeouts, and `--stall-gate`

LTM polls each test VM every 30 seconds, streaming the serial console for unthrottled test-start and lifecycle markers emitted by `gce-logger` (`GCE-XFSTESTS-EVENT: v1`) as well as Linux kernel crash/stall signatures (while `gce-logger` continues writing rate-limited instance `"status"` metadata so `gce-xfstests ls -l` works on standalone VMs and older LTM servers remain compatible):

* **Per-test timeouts & `gs://$GS_BUCKET/test-times/`**: Test VMs maintain per-configuration, kernel-flavor-aware floating-point test durations under `gs://$GS_BUCKET/test-times/<fs>.<tc>[.<flavor>]` (for example, `ext4.4k`, `ext4.1k.kasan`, or `xfs.64k.kasan+lockdep`). Each passing test updates the file via an Exponential Weighted Moving Average (EWMA, alpha = `0.25`) using GCS generation preconditions so concurrent shards do not overwrite one another; `runtests.sh` translates floating-point seconds to integers for xfstests `./check` and skips uploads on `--soak-duration` or `--stress-*` runs. LTM reads these timings (falling back read-only to legacy `check-time.tar.gz` for standard kernels) and sets each test's timeout to `max(5m, 4x + 2m)` for exact matches (`6x + 2m` for same-filesystem, same-flavor fallbacks), clamped to `--monitor-timeout` (default `1h`, scaling proportionally if raised above `1h`) and adjusted for `smoke`/`--soak-duration` and `--stress-*` runs. Non-test phases (such as `setup config` and `post-test cleanup`) and unknown tests use the full `--monitor-timeout`.
* **`--monitor-timeout <time>`**: Sets the ceiling and fallback monitoring timeout per test/phase (default `1h`).
* **`--no-per-test-timeout`**: Disables per-test timing scaling and uses a fixed `--monitor-timeout` for every test.
* **`--stall-gate <time>`**: Controls how long LTM waits after observing a qualifying non-panic kernel anomaly on the serial console (`INFO: task ... blocked`, soft/hard lockup, RCU stall, workqueue lockup, or Oops/BUG/GPF) before resetting the VM. Defaults to `3m` (units `s`, `m`, `h`; bare numbers are seconds). If the VM makes test/status progress within the gate, the reset is disarmed while preserving the shard's `.serial` log. Passing `--stall-gate 0` disables stall-gating and immediately resets the VM on any qualifying non-panic anomaly (even if another test starts in the same console chunk). Non-fatal `WARNING:`, `BUG: MAX_LOCKDEP_*`, atomic-sleep debug checks, and OOM messages are ignored. `Kernel panic - not syncing:` always retains a 5-minute self-reboot grace period so `kernel.panic=60` can flush its backtrace and reboot cleanly without a double-reset.

When the LTM server is running, the following command queries the LTM
running status and prints a compact 80-column summary grouped under
`Tests:`, `Git branch watches:`, and `Bisections:` showing each job's
test ID, kernel version, and overall completion percentage:

        gce-xfstests ltm-info [-l|--long] [ID...]
        gce-xfstests ltm-info --raw

* By default, `gce-xfstests ltm-info` displays one line per
  user-initiated test, git branch watch, and bisection (child test runs
  owned by an active watch or bisection are summarized on their parent's
  line rather than listed separately).
* With `-l` (or `--long`), each entry is followed by its test specifier
  and per-shard status (`id`, `cfg`, `vm_status`, and time since last
  update).  For running shards, when the LTM server reports the active
  per-test timeout, the time column shows `<since_update>/<monitor_timeout>`
  (a reset after a kernel anomaly can still occur sooner under
  `--stall-gate`); shards that have observed a kernel anomaly also show
  an indented `last anomaly:` line underneath.  For watches and
  bisections, `-l` shows only the currently running test job and its
  shards (if any).
* Passing one or more job IDs filters the output to those jobs.  With
  `-l <ID>`, a git branch watch shows its full recent test history and a
  bisection shows its boundary commits and full step log (with each
  step's test ID, result, and commit subject so individual results can
  be fetched with `gce-xfstests get-results <test_id>`).
* Passing `--raw` prints the raw JSON document returned by the LTM
  `/status` endpoint.
* When LTM or KCS has a pending shutdown, `gce-xfstests ltm-info`
  displays a banner at the top showing the shutdown mode (`drain` or
  `abort`), start time, and remaining test, bisection, and build counts
  (for example, `LTM is shutting down (drain since 16:02): waiting for 3
  tests, 1 bisection`).

### Stopping LTM and KCS (`stop-ltm` and `stop-kcs`)

To shut down the LTM or KCS server cleanly (for example, before
relaunching with an updated test appliance image), use:

        gce-xfstests stop-ltm [--abort] [--wait]
        gce-xfstests stop-kcs [--abort] [--wait]

* **Graceful drain (default)**:
  * `gce-xfstests stop-ltm` sends `POST /shutdown` (`{"abort": false}`)
    to `xfstests-ltm`.  LTM immediately stops all active git branch
    watchers, rejects new `/gce-xfstests` user requests with HTTP 503,
    and waits for all running tests, builds, and bisections to finish.
    Once idle, LTM cascades a drain shutdown to `xfstests-kcs` (if
    running) and deletes the `xfstests-ltm` VM along with its disks.
  * `gce-xfstests stop-kcs` sends `POST /shutdown` (`{"abort": false}`)
    to `xfstests-kcs`.  KCS rejects new builds and new bisections with
    HTTP 503 while still admitting follow-up bisection steps for
    existing bisections, waits for active builds and bisections to
    finish, syncs and unmounts `/cache`, verifies that `kcs-cache-disk`
    will not be auto-deleted, and deletes the `xfstests-kcs` VM while
    preserving `kcs-cache-disk`.
* **Immediate abort (`--abort`)**:
  * Passing `--abort` sends `{"abort": true}` and can also upgrade an
    already-pending drain to an abort.
  * On LTM, `--abort` immediately cascades an abort to KCS, stops all
    watchers, aborts all active and queued test shards (setting
    `shutdown_reason=abort` and enabling disk auto-delete on every test
    VM, ignoring `GCE_LTM_KEEP_DEAD_VM`), discards normal result
    aggregation, emails a short abort notice for each aborted run, and
    deletes `xfstests-ltm` and its disks.
  * On KCS, `--abort` terminates running build process groups
    (`SIGTERM`, then `SIGKILL` after a grace period), cleans up active
    and idle bisections (sending a single abort notice per bisection
    without skipping commits), unmounts `/cache`, and deletes
    `xfstests-kcs` while preserving `kcs-cache-disk`.
* **Waiting (`--wait`)**:
  * Without `--wait`, both commands return as soon as the server accepts
    the shutdown request.
  * With `--wait`, `stop-ltm` polls until both `xfstests-ltm` and
    `xfstests-kcs` are deleted (so `gce-xfstests stop-ltm --wait &&
    gce-xfstests launch-ltm` is safe), and `stop-kcs` polls until
    `xfstests-kcs` is deleted.  Interrupting `--wait` does not cancel
    the shutdown.
* **Older servers and error handling**:
  * If the instance is already stopped, both commands print a notice and
    exit 0.
  * If an older LTM or KCS server predates `/shutdown` and answers HTTP
    404 or 405, `stop-ltm` and `stop-kcs` print a notice and fall back
    to the legacy immediate `gcloud` deletion path (for LTM, queuing
    `ltm-batch/$GCE_PROJECT/stop-ltm` and running `gce-xfstests abort
    xfstests-ltm`, which leaves running test VMs alive; for KCS,
    running `gce-xfstests rm xfstests-kcs`).
  * If the server is unreachable or `.ltm_instance_$GCE_PROJECT` /
    `.kcs_instance_$GCE_PROJECT` is missing, the command exits non-zero
    without falling back and prints the direct `gce-xfstests abort
    xfstests-ltm` or `gce-xfstests rm xfstests-kcs` command to delete the
    VM manually.

> **_UPGRADE NOTE:_** Before launching LTM or KCS with the latest
> pre-built test appliance image, LTM users must update to the latest
> version of `xfstests-bld`, stop any running LTM and KCS servers
> (`gce-xfstests stop-ltm` and `gce-xfstests stop-kcs`), and run
> `gce-xfstests setup` so the project's TLS certificate includes a
> `subjectAltName` extension and bucket IAM permissions are up to date.
> Users with existing startup scripts in `gs://$GS_BUCKET/ltm-rc/`
> should move them to the per-project directory:
>
>         gcloud storage mv "gs://$GS_BUCKET/ltm-rc/*" "gs://$GS_BUCKET/ltm-rc/$GCE_PROJECT/"

### Batch commands and startup scripts (`ltm-batch` and `ltm-rc`)

In addition to sending HTTPS requests directly to the LTM server, shell
script fragments can be queued through the GCS bucket for execution on
the `xfstests-ltm` VM:

* **One-shot batch scripts (`gs://$GS_BUCKET/ltm-batch/$GCE_PROJECT/`)**:
  The `gce-ltm-batch-watcher` service on the LTM VM watches this
  per-project directory, downloads and deletes each script file before
  running it, and uploads the execution transcript to
  `gs://$GS_BUCKET/ltm-batch-$GCE_PROJECT.log`.
  * `gce-xfstests ltm-batch <script> [...]` uploads one or more shell
    script files to `gs://$GS_BUCKET/ltm-batch/$GCE_PROJECT/` and
    nudges `xfstests-ltm` to run them immediately.
  * `gce-xfstests ltm-batch-cmd <args...>` wraps `gce-xfstests ltm
    <args...>` into a one-shot batch script (defaulting to `--kernel
    gs://$GS_BUCKET/kernel.deb` when no `--kernel`, `--commit`,
    `--watch`, or `--bisect-bad` option is given) and queues it in
    `gs://$GS_BUCKET/ltm-batch/$GCE_PROJECT/ltm-batch-cmd`.
  * When talking to an older LTM server that predates `/shutdown`,
    `gce-xfstests stop-ltm` falls back to queuing a `stop-ltm` shutdown
    script in `gs://$GS_BUCKET/ltm-batch/$GCE_PROJECT/stop-ltm` and
    aborting the `xfstests-ltm` instance.
* **Persistent LTM startup scripts (`gs://$GS_BUCKET/ltm-rc/$GCE_PROJECT/`)**:
  Shell script fragments uploaded (for example via `gcloud storage cp`)
  to `gs://$GS_BUCKET/ltm-rc/$GCE_PROJECT/` are executed in sorted order
  every time `xfstests-ltm` boots and are **not** deleted after running.
  This is useful for automatically re-registering git branch watchers
  whenever the LTM server is restarted.  Pass `--skip-rc` to
  `gce-xfstests launch-ltm` to skip running `ltm-rc/$GCE_PROJECT/`
  scripts for a given launch.

## Building kernels remotely with KCS server

Gce-xfstests also provides a way to build kernel images remotely on the Kernel Compile Server (KCS). To build a kernel and run tests on it, you can specify the git repo for the kernel source code with `--repo` and a single revision (SHA-1 hash, tag name or branch name) with `--commit`:

        gce-xfstests ltm [-c <cfg>] [-g <group>]|[<tests>] ... [--repo <url>] --commit <rev>

The `--repo <url>` specifies the Git repository that should used to
find the specified commit (or branch, or tag).  If `--repo` is not
specified, the repository that will be used is the value of `GIT_REPO`
in `~/.config/gce-xfstests`, or Linus Torvalds' linux top-level git
repository if GIT_REPO is not configured in the user's config file.

The LTM server will launch the KCS server in a separate VM to build
the kernel and use the built image to run xfstests. KCS builds your
kernel using a kernel config installed via `gce-xfstests
install-kconfig` feature.  Options can be passed to install-kconfig
via `--kconfig-opts <opts>`.  Alternatively, you can specify a custom
kernel config using `--config <filepath>`.

Under rare conditions you might want to build the kernel image only. First make sure the KCS server is running with the command:

        gce-xfstests launch-kcs [--wait]

Then use the following command to build the kernel:

        gce-xfstests kcs [--raw] --repo <url> --commit <rev>

Like `gce-xfstests ltm`, `gce-xfstests kcs` automatically retries while KCS is coming online (for up to `GCE_CURL_RETRY_TIMEOUT` seconds), re-logs in once if a cached session cookie is rejected, and prints a one-line summary with the server's message and test ID by default (writing errors and retry progress to stderr), or the raw JSON response on stdout when `--raw` is passed directly after `kcs`.

After the compilation finishes, you will find the built kernel under GCS path `BUCKET_ROOT/kernels/`.

The KCS server uses a cache pd to store local repositories, cached compilations and build logs. The cache pd is auto-generated when launching KCS for the first time and gets reused later. While the LTM server keeps running unless you kill it explicitly, the KCS server shuts down itself automatically after being idle for more than one hour.

## Running gce-xfstests test spinner

With LTM and KCS, gce-xfstests supports a test spinner that watches a git repo and run tests on newly pushed code automatically. You can initiate a new watcher with command:

        gce-xfstests ltm [-c <cfg>] [-g <group>]|[<tests>] ... [--repo <url>] --watch <branch>

LTM server will check for new commit on `branch` periodically, build kernels and launch tests when new code are pushed to this branch. If you've set up the email service, a new email is sent to you every time a new round of tests finishes.

You can have multiple watchers running at the same time, even on the same branch. The watcher's testID is printed in the summary line when the watcher is created and can also be found with `gce-xfstests ltm-info`. To terminate a watcher, run:

        gce-xfstests ltm --unwatch <testID>

## Searching for buggy commits with git bisect

Sometimes you might apply some patches only to find some xfstests tests fails, and you want to find the commit that introduces the bug. Gce-xfstests provides an automated way to perform git-bisect on a git tree. To use git bisect, you need to provide the tests that you expect to fail, a `bad_rev` commit that is known to have the bug, and at least one `good_rev` commit that is known to be before the bug was introduced:

        gce-xfstests ltm [-c <cfg>] [-g <group>]|[<tests>] ... [--repo <url>] \
        --bisect-bad <bad_rev> --bisect-good <good_rev> [--bisect-good <good_rev1> ...]

The KCS server will use a binary search approach to find which commit between two endpoints that introduced a bug causing any of the tests to fail. This process involves multiple rounds of building kernels and running xfstests. If the server encounters a kernel build error or any test error (e.g. crashed test VMs), the corresponding commit is skipped.

After git bisect finishes, you will receive an email containing the bisect log report. Test results are also uploaded to the GCS bucket.

## Using the GCS relay to reach the LTM and KCS servers

Normally the gce-xfstests command sends its requests to the LTM and KCS
servers by using curl to connect to the https port of the VM where the
server is running.  This requires that the machine where gce-xfstests is
run be able to connect to that VM, which normally means that the VM has
to have firewall rules which allow the connection.  If that is not
possible, or not wanted --- for example, because you would rather not
have the LTM and KCS servers be reachable from the Internet --- the
requests can be relayed through the GCS bucket instead.  To do this, add
the following line to `~/.config/gce-xfstests`:

        GCE_CURL=gce-gcs-curl

When this feature is enabled, commands such as `gce-xfstests ltm`,
`gce-xfstests ltm-info`, `gce-xfstests kcs`, `gce-xfstests stop-ltm`,
and `gce-xfstests stop-kcs` relay commands through
files in the GCS bucket directory `gs://$GS_BUCKET/gcs-relay` instead of
using a TCP connection to port 443.  This means that the LTM and KCS VMs
do not need to have firewall rule which allows connections from the
public network.  There are some tradeoffs, however:

* It is slower.  Each request takes several seconds, most of which is
  the time it takes to run the gcloud command a few times, instead of
  a fraction of a second.  (A `gce-xfstests ltm` command sends one
  request, or two if it needs to log in to the server first.)
* For a newly updated installation, `gce-xfstests setup` must be run to
  set up the Cloud Pub/Sub topic and subscriptions, and the LTM and KCS
  VMs must be relaunched with an updated appliance image which includes
  the Pub/Sub-capable `gce-gcs-relay` service.

A request is passed to the server at most once, and a request which
could not be delivered before gce-xfstests gave up waiting is
discarded instead of being delivered late.  So if a timeout is
reported and `gce-gcs-curl` says the request was never picked up, it
was not acted upon.  If it reports that the request was claimed by the
relay before timing out, the server did receive the request but took
too long to answer; `gce-xfstests ltm-info` can be used to check
whether a test run was started.

Setting `GCE_CURL` only affects the client machine where it is set.
It does not change how the LTM and KCS servers are launched, how they
communicate with each other over the VPC internal network, or whether
the same servers can also be reached directly.  Clients using
`gce-gcs-curl` only need object access on `gs://$GS_BUCKET` (no
Compute Engine `setMetadata` permission is required).  The
`gce-gcs-relay` service waits for Cloud Storage `OBJECT_FINALIZE`
notifications on its Pub/Sub pull subscription, so it makes no Cloud
Storage API calls while the relay is idle, and the small attribute-only
notifications and empty pulls fit comfortably within Pub/Sub's monthly
free tier.

How long to wait for a response can be changed by adding, for example,

        export GCE_GCS_CURL_TIMEOUT=300

to `~/.config/gce-xfstests`; the default is 120 seconds.  If the relay
does not seem to be working, setting the environment variable
`GCE_GCS_CURL_DEBUG=1` will show the gcloud commands as they are run,
and the log of the relay service can be examined by running
`journalctl -u gce-gcs-relay` on the server VM (missing subscriptions,
missing IAM bindings, disabled APIs, or a missing Pub/Sub OAuth scope
are logged there directly).

## Using an SSH tunnel to reach the LTM and KCS servers

As an alternative to `gce-gcs-curl`, if external connections to HTTPS
port 443 on the LTM and KCS VMs are blocked by firewall or security
policies, but SSH to the VMs does work, requests can be forwarded over
an on-demand SSH tunnel instead.  To enable this, add the following line
to `~/.config/gce-xfstests`:

        GCE_CURL=gce-ssh-curl

By default `gce-ssh-curl` establishes its SSH connection in the same way
as `gce-xfstests ssh`:

        gcloud [--account $GCE_ACCOUNT] --project $GCE_PROJECT \
            compute ssh -q root@$GCE_INSTANCE --zone $GCE_ZONE -- <options>

Because `ssh` runs in the background without a controlling terminal, it
cannot prompt interactively for a password, passphrase, or host key
confirmation.  If `gce-xfstests ssh xfstests-ltm` works without asking
any questions, `gce-ssh-curl` should work as well; if tunnel setup
fails, run `gce-xfstests ssh xfstests-ltm` (or `xfstests-kcs`) by hand
to see what `gcloud` or `ssh` is asking about.

Since opening a new SSH session takes several seconds, `gce-ssh-curl`
starts a per-VM background daemon on first use that keeps the SSH local
port-forwarding tunnel open for subsequent invocations and exits
automatically once idle (10 minutes by default) or if the SSH connection
drops.  Compared to `gce-gcs-curl`:

* No extra daemon or Cloud Pub/Sub setup is needed on the LTM or KCS
  VMs (only `sshd` with local TCP forwarding enabled, which is enabled
  by default on the test appliance), and once a tunnel is open, follow-up
  requests complete in a fraction of a second.
* The client needs SSH login access to `xfstests-ltm` and `xfstests-kcs`
  (whereas `gce-gcs-curl` only needs GCS bucket object access).
* `curl` still speaks HTTPS end-to-end through the Unix-domain socket
  tunnel to `127.0.0.1:443` on the VM, including verifying the server's
  certificate against the hostname in the URL.

The following environment variables can be used to customize
`gce-ssh-curl` (use `export` when setting them in
`~/.config/gce-xfstests`):

* `SSH_CURL_IDLE` — Seconds the background tunnel daemon stays running
  after its last use (default: `600`).  If set to `0`, the daemon exits
  as soon as it is no longer in use so each invocation sets up its own
  SSH connection.
* `SSH_CURL_SSH` — Custom SSH command to connect to the VM instead of
  `gcloud compute ssh`.  It is split using shell quoting rules, and the
  placeholders `{instance}` (`$GCE_INSTANCE`), `{zone}` (`$GCE_ZONE`),
  `{project}` (`$GCE_PROJECT`), `{project_dns}` (`$GCE_PROJECT` formatted
  for DNS names, e.g. `example.com:foo` becomes `foo.example.com`),
  `{account}` (`$GCE_ACCOUNT`), and `{user}` (`$SSH_CURL_USER`) are
  expanded in each word.  Tunnel options (`-T -N -o BatchMode=yes ...
  -L <socket>:$SSH_CURL_REMOTE`) are appended at the end, so the
  template should end with the SSH destination.
* `SSH_CURL_USER` — Remote user to log in as on the VM (default: `root`).
* `SSH_CURL_REMOTE` — Target `host:port` from the VM's point of view
  (default: `127.0.0.1:443`).
* `SSH_CURL_TIMEOUT` — Seconds to wait for the SSH tunnel to become
  ready (default: `60`).
* `SSH_CURL_DIR` — Mode-`0700` directory for sockets and daemon log
  files (default: `$XDG_RUNTIME_DIR/ssh-curl`, or `/tmp/ssh-curl-<uid>`
  if `XDG_RUNTIME_DIR` is unset).
* `SSH_CURL_CURL` — `curl` executable to invoke (default: `curl`).
* `SSH_CURL_VERBOSE` — If set and non-empty, prints tunnel status
  messages to stderr.

Active SSH tunnels can be inspected or shut down manually with:

        run-fstests/util/gce-ssh-curl --tunnel-status
        run-fstests/util/gce-ssh-curl --tunnel-stop

`--tunnel-status` also shows the path to each daemon's log file, which
records `ssh` diagnostics.

`GCE_CURL` can also be set to the pathname of some other program which
accepts curl's command-line options, for sites which have some other
way of reaching the server VMs.  The name of the VM which the request
is for is passed to the program in the `GCE_INSTANCE` environment
variable, along with `GCE_PROJECT`, `GCE_ZONE`, `GS_BUCKET`, and
`GCE_ACCOUNT`.

# Creating a new GCE test appliance image

By default gce-xfstests uses the prebuilt image which is made
available via the xfstests-cloud project.  However, if you want to
build your own image, you must first build the xfstests tarball as
described in the [instructions for building
xfstests](building-xfstests.md).  Then run the command `gce-xfstests
create-image`.  This will create a new GCE image with a name such as
"xfstests-201608132226" where 201608132226 indicates when the image
was created (in this case, August 13, 2016 at 22:26).

As with kvm-xfstests, if you want to include any additional Debian
packages, place them in the directory
test-appliance/debs.  See the [documentation for building
kvm-xfstests appliances](building-rootfs.md) for more information.
Note that gce-xfstests requires packages for the amd64 architecture;
packages for other architectures will not be installed.

This image will be created as part of an image family called xfstests.
By default, when you start a test using gce-xfstests, the most
recently created image in the xfstests image family will be used.

In order to use the xfstests image family created in your GCE project
(instead of the xfstests-cloud project), add the following line to your
`~/.config/gce-xfstests` configuration file after the GCE_PROJECT
variable is defined:

        GCE_IMAGE_PROJECT="$GCE_PROJECT"

Normally, the most recently created image in the xfstests image family
will be used by default.  You can however override this and use a
specific image by setting `ROOT_FS` in your `~/.config/gce-xfstests`
configuration file, or by using the -I option to gce-xfstests.  (For
example: `ROOT_FS=xfstests-201608130052`, or "gce-xfstests -I
xfstests-201608130052 smoke".)  You can also use the --image-project
command line option to override the GCE_IMAGE_PROJECT setting in your
configuration file.

# Visualizing test results using gce-xfstests dashboard

Test results uploaded to GCS bucket can be visualized in a web based
GUI. To setup the web dashboard, ensure that you have run
`gce-xfstests setup` command. If you are upgrading from older
gce-xfstests version, please re-run `gce-xfstests setup` command to
setup the dashboard.

Run `gce-xfstests launch-dashboard` command to launch the test
dashboard on Google cloud run. This may take a while. Once this
command completes, it will print a URL where the dashboard is live.

You can optionally pass `--local` flag to above command to run
dashboard locally.
