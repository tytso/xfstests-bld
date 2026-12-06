# xfstests-bld — Agent Guide

## What this is

1.  Build system for `xfstests` (the primary filesystem test suite for
Linux) and its dependencies, resulting in a xfstests.tar.gz tarball
file.  Located in the fstests-bld directory.

2.  Creation of a test-appliance which can be using qemu/kvm, in a
Google Compute Engine (GCE) VM, and in Android.  The test appliance
and the tools to build it are found in the test-appliance directory.
The client front-end programs (kvm-xfstests, gce-xfstests, and
android-xfstests) are found in the run-fstests directory.

3.  A lightweight test manager (ltm) management VM and a kernel
compilation service (kcs) utility VM which is found in the
`test-appliance/files/usr/local/lib/gce-server` directory.

4.  Infrastructure for building Linux kernels and creating a kernel
configuration file which is suitable for use by the test appliance is
found in the kernel-build directory.

5.  Self tests for the xfstests build system, test appliance generation,
and GCE orchestration tools (LTM/KCS) can be found in the selftests
directory.


## Coding Conventions

### Creating git commits
- Keep commits small and atomic for ease in human review.
- Tests should pass after each test to preserve bisectability.  Where
  applicable, add new tests in the selftests directory when adding
  new features or fixing bug, and run the existing off-line tests.
- When there are changes to the options or subcommands to command-line
  interfaces (such as gce-xfstests, kvm-xfstests, install-kconfig,
  kbuild, etc.) the run-fstests/bash-completion script should be updated.
- Unpushed commit fixups: When asked to fix or clean up something in an
  unpushed commit, fold fixes for problems that commit introduced into it
  by amending.

### Commit Messages & Patches
- Wrap commit message bodies at 75 columns and explain both the root
  cause and the fix.   Commit descriptions should be kept as short as
  its contents allows.  Use the imperative mode, leave out markdown,
  labels such as "Root cause:", intensifiers, a restatement of the
  subject, and the story of the investigation.
- GitHub Fixes: trailer format: Use the full GitHub issue URL in Fixes:
  trailers (e.g., Fixes: https://github.com/tytso/xfstests-bld/issues/43)
