#!/usr/bin/env python3
"""Offline self-test suite for run-fstests/bash-completion.

Exercises:
- The options, test commands, and sub-commands offered for each of
  gce-xfstests, kvm-xfstests, qemu-xfstests, and android-xfstests,
  against the ones derived from run-fstests/util/parse_cli (the getopt
  option lists and the supported_flavors calls) and from the sub-command
  dispatch at the top of each front-end script, so that the completion
  script fails this test instead of silently going stale
- Completion of sub-commands, their options, and their option arguments,
  including gce-xfstests' leading --no-action
- Completion of -c <fs>/<cfg>[,<fs>/<cfg>...] and --config
- That completion does not set variables in the interactive shell
"""

import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
RUN_FSTESTS = REPO_ROOT / "run-fstests"
BASH_COMPLETION = RUN_FSTESTS / "bash-completion"
PARSE_CLI = RUN_FSTESTS / "util" / "parse_cli"
FS_DIR = REPO_ROOT / "test-appliance" / "files" / "root" / "fs"

# Program name -> (flavor, front-end script)
PROGS = {
    "gce-xfstests": ("gce", RUN_FSTESTS / "gce-xfstests"),
    "kvm-xfstests": ("kvm", RUN_FSTESTS / "kvm-xfstests"),
    "qemu-xfstests": ("kvm", RUN_FSTESTS / "kvm-xfstests"),
    "android-xfstests": ("android", RUN_FSTESTS / "android-xfstests"),
}

# Options which parse_cli accepts for every flavor, but which only have
# an effect for gce-xfstests, and so are only offered for gce-xfstests.
GCE_ONLY_BY_CONVENTION = {
    "--monitor-timeout",
    "--watch-skip-initial",
    "--enable-serial",
    "--disable-serial",
}

# Sub-commands which are deliberately not offered: the short aliases
# (which are still recognized once they have been typed), and the
# deprecated launch-dashboard.
SUBCMDS_NOT_OFFERED = {"ls", "rm", "abort", "start", "stop", "launch-dashboard"}

ARCHES = ["i386", "amd64", "arm64"]


def complete(*words: str, script: Path = BASH_COMPLETION) -> list[str]:
    """Return what would be offered when completing the last of words."""
    bash = (
        'source "$1" ; shift\n'
        'COMP_WORDS=("$@")\n'
        "COMP_CWORD=$(( $# - 1 ))\n"
        "COMPREPLY=()\n"
        "_xfstests_bld_completions 2>/dev/null\n"
        'printf "%s\\n" "${COMPREPLY[@]}"\n'
    )
    res = subprocess.run(
        ["bash", "-c", bash, "bash", str(script), *words],
        capture_output=True,
        text=True,
    )
    if res.returncode != 0:
        raise AssertionError(f"completing {words!r} failed: {res.stderr}")
    return [line for line in res.stdout.splitlines() if line]


def parse_cli_getopt_options() -> set[str]:
    """The options which parse_cli passes to getopt."""
    text = PARSE_CLI.read_text(encoding="utf-8")
    m_short = re.search(r'^shortopts="([^"]*)"$', text, re.M)
    m_long = re.search(r"^longopts=\(\n(.*?)^\)$", text, re.M | re.S)
    if not m_short or not m_long:
        raise AssertionError("could not find shortopts/longopts in parse_cli")
    opts = {"-" + c for c in m_short.group(1) if c != ":"}
    opts |= {"--" + word.rstrip(":") for word in m_long.group(1).split()}
    return opts


def parse_cli_arms() -> tuple[dict[str, set[str] | None], dict[str, set[str] | None]]:
    """Parse the two argument loops in parse_cli.

    Returns (options, commands), each mapping a name to the set of
    flavors given to supported_flavors, or None if it is not restricted.
    """
    lines = PARSE_CLI.read_text(encoding="utf-8").splitlines()
    start = lines.index('eval set -- "$options"')
    options: dict[str, set[str] | None] = {}
    commands: dict[str, set[str] | None] = {}
    target = options
    current: list[str] = []
    for line in lines[start + 1:]:
        if line == "validate_group_names":
            break
        m = re.match(r"^\t([^\s)]+)\)(\s+shift)?\s*$", line)
        if m:
            names = m.group(1).split("|")
            if names == ["--"]:
                # End of the options; the test commands are next
                target = commands
                current = []
            elif names == ["*"]:
                current = []
            elif target is options:
                current = [n for n in names if n.startswith("-")]
            else:
                current = names
            for name in current:
                target.setdefault(name, None)
            continue
        m = re.match(r"^\t    supported_flavors (.+)$", line)
        if m:
            for name in current:
                target[name] = set(m.group(1).split())
    return options, commands


def script_subcommands(script: Path) -> set[str]:
    """The sub-commands handled by the 'case "$1" in' of a front-end script."""
    lines = script.read_text(encoding="utf-8").splitlines()
    names: set[str] = set()
    for line in lines[lines.index('case "$1" in') + 1:]:
        if line == "esac":
            break
        m = re.match(r"^    ([A-Za-z0-9|-]+)\)( shift)?$", line)
        if m:
            names.update(m.group(1).split("|"))
    return names


def supported(names: dict[str, set[str] | None], flavor: str) -> set[str]:
    return {n for n, flavors in names.items() if flavors is None or flavor in flavors}


class TestMatchesScripts(unittest.TestCase):
    """The completions must match what the scripts actually accept."""

    maxDiff = None

    def test_parse_cli_arms_cover_getopt_options(self):
        options, commands = parse_cli_arms()
        self.assertEqual(set(options), parse_cli_getopt_options())
        # Guard against the parser silently finding nothing
        self.assertEqual(options["--numa"], {"kvm"})
        self.assertEqual(options["-n"], {"kvm", "gce"})
        self.assertEqual(options["--no-log"], {"kvm", "android"})
        self.assertIsNone(options["--kernel"])
        self.assertEqual(commands["syz"], {"kvm"})
        self.assertEqual(commands["phoronix"], {"gce"})
        self.assertIsNone(commands["smoke"])

    def test_options_for_each_flavor(self):
        options, _ = parse_cli_arms()
        for prog, (flavor, _) in PROGS.items():
            with self.subTest(prog=prog):
                expected = supported(options, flavor)
                if flavor != "gce":
                    expected -= GCE_ONLY_BY_CONVENTION
                offered = complete(prog, "-")
                self.assertEqual(sorted(offered), sorted(set(offered)), "duplicate options offered")
                self.assertEqual(sorted(offered), sorted(expected))

    def test_run_commands_for_each_flavor(self):
        _, commands = parse_cli_arms()
        for prog, (flavor, _) in PROGS.items():
            with self.subTest(prog=prog):
                # After an option, so that no sub-commands are offered
                offered = [w for w in complete(prog, "-a", "") if not w.endswith("/")]
                self.assertEqual(sorted(offered), sorted(supported(commands, flavor)))

    def test_sub_commands_for_each_flavor(self):
        _, commands = parse_cli_arms()
        for prog, (flavor, script) in PROGS.items():
            with self.subTest(prog=prog):
                offered = {w for w in complete(prog, "") if not w.endswith("/")}
                offered -= supported(commands, flavor)
                expected = script_subcommands(script) - SUBCMDS_NOT_OFFERED
                self.assertTrue(expected, f"no sub-commands found in {script}")
                self.assertEqual(sorted(offered), sorted(expected))

    def test_fs_types_match_test_appliance(self):
        fs_types = sorted(d.name for d in FS_DIR.iterdir() if (d / "cfg").is_dir())
        self.assertEqual(sorted(w.rstrip("/") for w in complete("kvm-xfstests", "-c", "")), fs_types)


class TestSubCommands(unittest.TestCase):
    def test_prefix_of_sub_command_is_completed(self):
        # "ls", "rm", and "abort" are themselves (unoffered) sub-commands
        self.assertEqual(
            complete("gce-xfstests", "ls"),
            ["ls-instances", "ls-disks", "ls-disk", "ls-images", "ls-results", "ls-gcs"],
        )
        self.assertIn("rm-disks", complete("gce-xfstests", "rm"))
        self.assertEqual(complete("gce-xfstests", "abort"), ["abort-instances"])
        self.assertEqual(complete("gce-xfstests", "ssh"), ["ssh"])
        self.assertEqual(complete("kvm-xfstests", "k"), ["kbuild"])

    def test_sub_command_options(self):
        self.assertEqual(complete("gce-xfstests", "ls", ""), ["--gce"])
        self.assertEqual(complete("gce-xfstests", "abort", "--"), ["--wait"])
        self.assertEqual(complete("gce-xfstests", "setup", "--"), ["--regenerate-ssl-cert"])
        self.assertEqual(complete("gce-xfstests", "launch-ltm", "--s"), ["--skip-rc"])
        self.assertEqual(complete("gce-xfstests", "launch-kcs", "--s"), [])
        self.assertEqual(complete("gce-xfstests", "launch-ltm", "--w"), ["--wait"])
        self.assertEqual(complete("gce-xfstests", "launch-kcs", "--w"), ["--wait"])
        self.assertEqual(complete("gce-xfstests", "stop-ltm", "--a"), ["--abort"])
        self.assertEqual(complete("gce-xfstests", "stop-ltm", "--w"), ["--wait"])
        self.assertEqual(complete("gce-xfstests", "stop-kcs", "--a"), ["--abort"])
        self.assertEqual(complete("gce-xfstests", "stop-kcs", "--w"), ["--wait"])
        self.assertEqual(complete("gce-xfstests", "ltm-info", "--r"), ["--raw"])
        self.assertIn("--add-package", complete("gce-xfstests", "create-image", "--"))
        self.assertIn("--dest_project", complete("gce-xfstests", "copy-image", "--"))
        self.assertIn("-F", complete("gce-xfstests", "export-image", "-"))
        self.assertIn("--git-versions", complete("gce-xfstests", "import-image", "--"))
        self.assertIn("--bucket-subdir", complete("gce-xfstests", "compare-runs", "--"))
        self.assertIn("--no-movers", complete("gce-xfstests", "compare-runs", "--"))
        self.assertIn("--no-movers", complete("kvm-xfstests", "compare-runs", "--"))
        self.assertNotIn("--bucket-subdir", complete("kvm-xfstests", "compare-runs", "--"))

    def test_leading_no_action(self):
        self.assertEqual(complete("gce-xfstests", "--no-a"), ["--no-action"])
        self.assertEqual(
            complete("gce-xfstests", "--no-action", "ls-images", "--"),
            ["--project", "--image-project"],
        )
        self.assertEqual(complete("gce-xfstests", "--no-action", "launch-ltm", "--s"), ["--skip-rc"])
        self.assertEqual(complete("gce-xfstests", "--no-action", "launch-ltm", "--w"), ["--wait"])
        self.assertEqual(complete("gce-xfstests", "--no-action", "launch-kcs", "--w"), ["--wait"])
        self.assertEqual(complete("gce-xfstests", "--no-action", "stop-ltm", "--a"), ["--abort"])
        self.assertEqual(complete("gce-xfstests", "--no-action", "stop-kcs", "--w"), ["--wait"])
        offered = complete("gce-xfstests", "--no-action", "")
        self.assertIn("ls-instances", offered)
        self.assertIn("smoke", offered)
        # Only gce-xfstests allows --no-action before a sub-command
        self.assertNotIn("kbuild", complete("kvm-xfstests", "--no-action", ""))

    def test_sub_command_option_arguments(self):
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "bzImage").write_text("", encoding="utf-8")
            (Path(tmp) / "subdir").mkdir()
            prefix = f"{tmp}/"
            self.assertEqual(complete("gce-xfstests", "upload-kernel", "--arch", ""), ARCHES)
            self.assertEqual(complete("gce-xfstests", "launch-ltm", "--arch", ""), ARCHES)
            self.assertEqual(complete("kvm-xfstests", "kbuild", "--arch", ""), ARCHES)
            self.assertEqual(
                complete("gce-xfstests", "upload-kernel", "--kernel", prefix + "bz"),
                [prefix + "bzImage"],
            )
            self.assertEqual(
                complete("gce-xfstests", "import-image", "--git-versions", prefix + "bz"),
                [prefix + "bzImage"],
            )
            self.assertEqual(
                complete("gce-xfstests", "get-results", "--unpack-dir", prefix),
                [prefix + "subdir"],
            )
            self.assertEqual(
                complete("gce-xfstests", "compare-runs", "--unpack-dir", prefix),
                [prefix + "subdir"],
            )
            for subcmd in ("scp", "ltm-batch", "get-kernel-info", "describe-kernel", "compare-runs"):
                with self.subTest(subcmd=subcmd):
                    self.assertEqual(complete("gce-xfstests", subcmd, prefix + "bz"), [prefix + "bzImage"])
            self.assertEqual(
                complete("kvm-xfstests", "compare-runs", prefix + "bz"),
                [prefix + "bzImage"],
            )

    def test_no_test_run_completions_after_a_sub_command(self):
        self.assertEqual(complete("gce-xfstests", "setup", "s"), [])
        self.assertEqual(complete("gce-xfstests", "stop-ltm", "s"), [])
        self.assertEqual(complete("gce-xfstests", "stop-kcs", "s"), [])
        self.assertEqual(complete("gce-xfstests", "start", "xfstests-foo", ""), [])
        self.assertEqual(complete("gce-xfstests", "describe-vm", "--"), [])
        self.assertEqual(complete("kvm-xfstests", "setup", ""), [])
        self.assertNotIn("--kernel", complete("gce-xfstests", "launch-ltm", "--"))

    def test_sub_commands_which_start_a_test_run(self):
        for subcmd in ("ltm", "kcs", "ltm-batch-cmd"):
            with self.subTest(subcmd=subcmd):
                self.assertEqual(complete("gce-xfstests", subcmd, "--com"), ["--commit"])
                self.assertEqual(complete("gce-xfstests", subcmd, "sm"), ["smoke"])
                self.assertEqual(complete("gce-xfstests", subcmd, "-c", "ext"), ["ext2/", "ext3/", "ext4/"])
                # ... but not another sub-command
                offered = complete("gce-xfstests", subcmd, "se")
                self.assertNotIn("setup", offered)
                self.assertNotIn("serial", offered)

        # --raw is only accepted directly after ltm or kcs
        for subcmd in ("ltm", "kcs"):
            with self.subTest(raw_subcmd=subcmd):
                self.assertEqual(complete("gce-xfstests", subcmd, "--ra"), ["--raw"])
                self.assertEqual(complete("gce-xfstests", "--no-action", subcmd, "--ra"), ["--raw"])
                self.assertEqual(complete("gce-xfstests", subcmd, "--raw", "--ra"), [])
                self.assertEqual(complete("gce-xfstests", subcmd, "-c", "ext4/4k", "--ra"), [])
                self.assertEqual(complete("gce-xfstests", subcmd, "--raw", "--com"), ["--commit"])
        self.assertEqual(complete("gce-xfstests", "ltm-batch-cmd", "--ra"), [])
        self.assertEqual(complete("gce-xfstests", "--ra"), [])

    def test_sub_commands_only_as_first_argument(self):
        offered = complete("gce-xfstests", "-c", "ext4/4k", "s")
        self.assertIn("smoke", offered)
        self.assertNotIn("setup", offered)
        self.assertNotIn("kbuild", complete("kvm-xfstests", "smoke", "k"))
        # A test run argument is not mistaken for a sub-command
        self.assertIn("--kernel", complete("gce-xfstests", "smoke", "--k"))

    def test_kbuild_and_install_kconfig_sub_commands(self):
        for prog in PROGS:
            with self.subTest(prog=prog):
                self.assertEqual(complete(prog, "kbuild", "--k"), ["--kunit"])
                self.assertEqual(complete(prog, "install-kconfig", "--k"), ["--kasan", "--kcsan"])
        self.assertEqual(complete("kbuild", "--k"), ["--kunit"])
        self.assertEqual(complete("install-kconfig", "--k"), ["--kasan", "--kcsan"])

    def test_launch_dashboard_is_not_offered(self):
        self.assertEqual(complete("gce-xfstests", "launch-d"), [])
        self.assertNotIn("--skip-build", complete("gce-xfstests", "launch-dashboard", "--"))


class TestConfigCompletion(unittest.TestCase):
    def test_fs_config_names(self):
        offered = complete("kvm-xfstests", "-c", "ext4/")
        cfg_dir = FS_DIR / "ext4" / "cfg"
        expected = {"default"}
        for entry in cfg_dir.iterdir():
            if entry.name.endswith(".exclude"):
                continue
            expected.add(entry.name.removesuffix(".list"))
        self.assertEqual(sorted(offered), sorted("ext4/" + name for name in expected))
        self.assertIn("ext4/default", offered)
        self.assertIn("ext4/4k", offered)
        self.assertEqual(complete("kvm-xfstests", "-c", "ext4/4"), ["ext4/4k"])
        self.assertEqual(complete("gce-xfstests", "-c", "xfs/def"), ["xfs/default"])
        self.assertEqual(complete("android-xfstests", "-c", "f2fs/def"), ["f2fs/default"])
        self.assertEqual(complete("kvm-xfstests", "-c", "bogus/"), [])

    def test_default_is_valid_and_offered_once_for_every_fs(self):
        for fs in sorted(d.name for d in FS_DIR.iterdir() if (d / "cfg").is_dir()):
            with self.subTest(fs=fs):
                self.assertEqual(complete("kvm-xfstests", "-c", f"{fs}/default"), [f"{fs}/default"])

    def test_comma_separated_list(self):
        self.assertEqual(complete("kvm-xfstests", "-c", "ext4/4k,ext4/1"), ["ext4/4k,ext4/1k"])
        self.assertEqual(complete("kvm-xfstests", "-c", "ext4/4k,xf"), ["ext4/4k,xfs/"])
        self.assertEqual(
            complete("kvm-xfstests", "-c", "ext4/4k,ext4/1k,btrfs/def"),
            ["ext4/4k,ext4/1k,btrfs/default"],
        )

    def test_without_test_appliance_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            comp_copy = Path(tmp) / "run-fstests" / "bash-completion"
            comp_copy.parent.mkdir()
            shutil.copy2(BASH_COMPLETION, comp_copy)
            self.assertEqual(complete("kvm-xfstests", "-c", "xf", script=comp_copy), ["xfs/"])
            self.assertEqual(complete("kvm-xfstests", "-c", "ext4/", script=comp_copy), ["ext4/default"])
            self.assertEqual(complete("kvm-xfstests", "-c", "ext4/4", script=comp_copy), [])
            self.assertEqual(complete("kvm-xfstests", "-c", "bogus/", script=comp_copy), [])

    def test_config_is_a_kernel_config_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "kernel.config").write_text("", encoding="utf-8")
            self.assertEqual(
                complete("gce-xfstests", "ltm", "--config", f"{tmp}/ker"),
                [f"{tmp}/kernel.config"],
            )
        # ... and not a file system configuration
        self.assertNotIn("ext4/", complete("gce-xfstests", "ltm", "--config", "ext"))


class TestNoLeakedVariables(unittest.TestCase):
    def test_completion_does_not_set_shell_variables(self):
        bash = (
            'source "$1"\n'
            "COMP_WORDS=() ; COMP_CWORD=0 ; COMPREPLY=() ; before= ; words=\n"
            "before=$(compgen -v | sort)\n"
            "for words in 'gce-xfstests -' 'gce-xfstests ' 'gce-xfstests ls --'"
            " 'gce-xfstests ltm -c ext4/' 'gce-xfstests -g a' 'kvm-xfstests -'"
            " 'kvm-xfstests --arch ' 'android-xfstests -' 'kbuild -'"
            " 'install-kconfig -' 'get-results -' ; do\n"
            "    COMP_WORDS=($words)\n"
            '    if [[ $words == *" " ]] ; then COMP_WORDS+=("") ; fi\n'
            "    COMP_CWORD=$(( ${#COMP_WORDS[@]} - 1 ))\n"
            "    _xfstests_bld_completions 2>/dev/null\n"
            "done\n"
            'comm -13 <(echo "$before") <(compgen -v | sort)\n'
        )
        res = subprocess.run(
            ["bash", "-c", bash, "bash", str(BASH_COMPLETION)],
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual(res.stdout.split(), [])


if __name__ == "__main__":
    unittest.main()
