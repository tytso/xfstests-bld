"""Parse and summarize per-test TEST_DIR health/usage logs and space skips.

Used both by the test-dir-debris CLI (writing $RESULT_BASE/test-dir-usage.summary)
and by gen_results_summary.py (surfacing TEST_DIR probe failures and space-related
test skips in direct, LTM, and KVM summary reports).
"""

from dataclasses import dataclass, field
import html
import os
import re
from typing import List, Optional, Tuple

from junitparser import Skipped

HARD_STATES = frozenset(("enospc", "erofs", "eio", "efsclean", "error"))
SPACE_SKIP_RE = re.compile(r"requires at least (\d+)GB free on (\S+) to run")
MIN_GROWTH_REPORT_KB = 64 * 1024  # 64 MiB threshold for email summary lines


@dataclass
class GrowthEntry:
    delta_kb: int
    first_test: str
    last_test: str
    observed_before: str

    def format_span(self) -> str:
        if self.first_test == self.last_test:
            return self.first_test
        return "%s..%s" % (self.first_test, self.last_test)

    def format_short(self) -> str:
        mib = self.delta_kb // 1024
        return "%s (+%d MiB)" % (self.format_span(), mib)


@dataclass
class HardFailure:
    state: str
    test_name: str
    avail_kb: Optional[int] = None


@dataclass
class TestDirSummary:
    samples: int = 0
    unmounted: int = 0
    total_kb: Optional[int] = None
    peak_used_kb: Optional[int] = None
    peak_used_after: Optional[str] = None
    min_avail_kb: Optional[int] = None
    min_avail_before: Optional[str] = None
    hard_failures: List[HardFailure] = field(default_factory=list)
    top_growth: List[GrowthEntry] = field(default_factory=list)


def _parse_int(val: str) -> Optional[int]:
    if not val or val == "-":
        return None
    try:
        n = int(val)
    except ValueError:
        return None
    return n if n >= 0 else None


def _format_peak_context(tests: List[str], observed_before: str) -> str:
    if not tests:
        return "before %s" % observed_before
    if len(tests) == 1:
        span = tests[0]
    else:
        span = "%s..%s" % (tests[0], tests[-1])
    return "after %s, before %s" % (span, observed_before)


def parse_test_dir_usage(path: str) -> Optional[TestDirSummary]:
    """Parse a test-dir-usage file into a TestDirSummary, or None if missing/empty."""
    if not path or not os.path.isfile(path):
        return None
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            lines = f.readlines()
    except OSError:
        return None

    summary = TestDirSummary()
    valid_lines = 0
    last_used_kb: Optional[int] = None
    tests_since_last: List[str] = []
    growth_entries: List[Tuple[int, int, GrowthEntry]] = []
    seq = 0

    for raw in lines:
        parts = raw.strip().split()
        if len(parts) < 3:
            continue
        _ts, test_name, state = parts[0], parts[1], parts[2]
        kv = {}
        for tok in parts[3:]:
            if "=" in tok:
                k, v = tok.split("=", 1)
                kv[k] = v
        valid_lines += 1

        if state == "unmounted":
            summary.unmounted += 1
            if last_used_kb is not None:
                tests_since_last.append(test_name)
            continue

        summary.samples += 1
        total_kb = _parse_int(kv.get("total", "-"))
        used_kb = _parse_int(kv.get("used", "-"))
        avail_kb = _parse_int(kv.get("avail", "-"))

        if total_kb is not None:
            if summary.total_kb is None or total_kb > summary.total_kb:
                summary.total_kb = total_kb

        if used_kb is not None:
            if last_used_kb is not None and tests_since_last:
                delta = used_kb - last_used_kb
                if delta > 0:
                    entry = GrowthEntry(
                        delta_kb=delta,
                        first_test=tests_since_last[0],
                        last_test=tests_since_last[-1],
                        observed_before=test_name,
                    )
                    growth_entries.append((delta, -seq, entry))
                    seq += 1
            if summary.peak_used_kb is None or used_kb > summary.peak_used_kb:
                summary.peak_used_kb = used_kb
                summary.peak_used_after = _format_peak_context(
                    tests_since_last, test_name
                )
            last_used_kb = used_kb
            tests_since_last = [test_name]
        elif last_used_kb is not None:
            tests_since_last.append(test_name)

        if avail_kb is not None:
            if summary.min_avail_kb is None or avail_kb < summary.min_avail_kb:
                summary.min_avail_kb = avail_kb
                summary.min_avail_before = test_name

        if state in HARD_STATES:
            summary.hard_failures.append(
                HardFailure(state=state, test_name=test_name, avail_kb=avail_kb)
            )

    if valid_lines == 0:
        return None

    growth_entries.sort(key=lambda item: (item[0], item[1]), reverse=True)
    summary.top_growth = [item[2] for item in growth_entries]
    return summary


def read_config_test_dir(config_dir: str) -> Tuple[str, str]:
    """Return (TEST_DIR, TEST_DEV) from sibling config file, or ('', '')."""
    cfg_path = os.path.join(config_dir, "config")
    test_dir = ""
    test_dev = ""
    if not os.path.isfile(cfg_path):
        return test_dir, test_dev
    try:
        with open(cfg_path, "r", encoding="utf-8", errors="replace") as f:
            for line in f:
                if ":" not in line:
                    continue
                k, v = line.split(":", 1)
                k = k.strip()
                v = v.strip()
                if k == "TEST_DIR":
                    test_dir = v.rstrip("/")
                elif k == "TEST_DEV":
                    test_dev = v
    except OSError:
        return "", ""
    return test_dir, test_dev


def find_test_dir_space_skips(
    testsuite, config_dir: str, total_kb: Optional[int] = None
) -> List[Tuple[str, int]]:
    """Return deduplicated [(test_name, required_gb)] skipped for space on TEST_DIR.

    Matches _require_fs_space messages against TEST_DIR (exact or path prefix,
    covering overlay mounts under OVL_BASE_TEST_DIR) and ignores scratch skips.
    Suppresses skips when the device is too small ever to satisfy the test
    (e.g. 4 GiB /dev/pmem0 DAX configs).
    """
    test_dir, test_dev = read_config_test_dir(config_dir)
    if not test_dir:
        return []

    seen = set()
    skips: List[Tuple[str, int]] = []
    for testcase in testsuite:
        for entry in testcase.result:
            if not isinstance(entry, Skipped) or not entry.message:
                continue
            msg = html.unescape(entry.message)
            m = SPACE_SKIP_RE.search(msg)
            if not m:
                continue
            req_gb = int(m.group(1))
            mnt = m.group(2).rstrip("/")
            if mnt != test_dir and not mnt.startswith(test_dir + "/"):
                continue
            if total_kb is not None:
                if req_gb * 1024 * 1024 >= total_kb:
                    continue
            elif test_dev == "/dev/pmem0" and req_gb >= 4:
                continue
            key = (testcase.name, req_gb)
            if key not in seen:
                seen.add(key)
                skips.append(key)
    return skips


def _distinct_states(failures: List[HardFailure]) -> str:
    seen = []
    for hf in failures:
        if hf.state not in seen:
            seen.append(hf.state)
    return "/".join(seen)


def format_email_warnings(
    summary: Optional[TestDirSummary],
    space_skips: List[Tuple[str, int]],
) -> List[str]:
    """Build per-config warning lines for gen_results_summary, or [] if healthy."""
    lines: List[str] = []

    if summary is not None and summary.hard_failures:
        states = _distinct_states(summary.hard_failures)
        n = len(summary.hard_failures)
        n_str = "1 test" if n == 1 else "%d tests" % n
        first_test = summary.hard_failures[0].test_name
        metrics = []
        if summary.min_avail_kb is not None:
            metrics.append("min avail %d MiB" % (summary.min_avail_kb // 1024))
        if summary.peak_used_kb is not None:
            if summary.total_kb is not None:
                metrics.append(
                    "peak used %d/%d MiB"
                    % (summary.peak_used_kb // 1024, summary.total_kb // 1024)
                )
            else:
                metrics.append("peak used %d MiB" % (summary.peak_used_kb // 1024))
        metric_str = ("; " + ", ".join(metrics)) if metrics else ""
        lines.append(
            "** WARNING: TEST_DIR health probe failed: %s (%s, first before %s%s) **"
            % (states, n_str, first_test, metric_str)
        )

    if space_skips:
        skip_str = ", ".join(
            "%s (needs %dGB)" % (name, gb) for name, gb in space_skips
        )
        lines.append(
            "** WARNING: skipped for lack of space on TEST_DIR: %s **" % skip_str
        )

    if lines and summary is not None:
        big_growth = [
            g for g in summary.top_growth if g.delta_kb >= MIN_GROWTH_REPORT_KB
        ][:3]
        if big_growth:
            growth_str = ", ".join(g.format_short() for g in big_growth)
            lines.append("**   Top TEST_DIR growth: %s **" % growth_str)

    return lines


def format_rollup_item(
    cfg: str,
    summary: Optional[TestDirSummary],
    space_skips: List[Tuple[str, int]],
) -> Optional[str]:
    """Return a concise per-config clause for the Totals roll-up line, or None."""
    parts = []
    if summary is not None and summary.hard_failures:
        states = _distinct_states(summary.hard_failures)
        parts.append("%s before %s" % (states, summary.hard_failures[0].test_name))
    if space_skips:
        skip_list = ", ".join("%s [%dGB]" % (name, gb) for name, gb in space_skips)
        parts.append("skipped %s" % skip_list)
    if not parts:
        return None
    return "%s: %s" % (cfg, ", ".join(parts))


def format_rollup_line(items: List[str]) -> Optional[str]:
    if not items:
        return None
    n = len(items)
    label = "1 config" if n == 1 else "%d configs" % n
    return "** TEST_DIR alerts: %s (%s) **" % (label, "; ".join(items))


def format_detail_report(summary: Optional[TestDirSummary], top_n: int = 10) -> str:
    """Format a human-readable summary for $RESULT_BASE/test-dir-usage.summary."""
    if summary is None:
        return "No TEST_DIR usage data recorded.\n"

    out = []
    out.append(
        "Mounted samples: %d (unmounted: %d)" % (summary.samples, summary.unmounted)
    )
    if summary.total_kb is not None:
        out.append(
            "Device size:     %d MiB (%d KiB)"
            % (summary.total_kb // 1024, summary.total_kb)
        )
    if summary.peak_used_kb is not None:
        after = (" (%s)" % summary.peak_used_after) if summary.peak_used_after else ""
        out.append(
            "Peak used:       %d MiB (%d KiB)%s"
            % (summary.peak_used_kb // 1024, summary.peak_used_kb, after)
        )
    if summary.min_avail_kb is not None:
        before = (
            (" (before %s)" % summary.min_avail_before)
            if summary.min_avail_before
            else ""
        )
        out.append(
            "Min available:   %d MiB (%d KiB)%s"
            % (summary.min_avail_kb // 1024, summary.min_avail_kb, before)
        )
    if summary.hard_failures:
        states = _distinct_states(summary.hard_failures)
        out.append(
            "Probe failures:  %d (%s; first before %s)"
            % (len(summary.hard_failures), states, summary.hard_failures[0].test_name)
        )
    if summary.top_growth:
        out.append("")
        out.append("Largest TEST_DIR usage increases:")
        for g in summary.top_growth[:top_n]:
            out.append(
                "  +%6d MiB (+%9d KiB)  during %s (observed before %s)"
                % (g.delta_kb // 1024, g.delta_kb, g.format_span(), g.observed_before)
            )
    return "\n".join(out) + "\n"
