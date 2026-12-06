#!/usr/bin/python3

import sys
import argparse
import html
from junitparser import JUnitXml, TestSuite
from gen_results_summary import get_property, get_results
from get_stats import get_stats_from_dir


def get_test_times(results_dir, config, test_name):
    times = []
    for filename in get_results(results_dir):
        ts = JUnitXml.fromfile(filename)
        cfg = get_property(ts.properties(), 'TESTCFG') or get_property(ts.properties(), 'FSTESTCFG')
        if cfg != config:
            continue
        for tc in ts:
            if tc.name == test_name:
                times.append(tc.time or 0)
    return times


def get_config_diagnostics(results_dir, config):
    """Return human-readable setup/abort/timeout error details for config."""
    details = []
    for filename in get_results(results_dir):
        xml = JUnitXml.fromfile(filename)
        suites = [xml] if isinstance(xml, TestSuite) else list(xml)
        for ts in suites:
            cfg = get_property(ts.properties(), 'TESTCFG') or get_property(ts.properties(), 'FSTESTCFG')
            if cfg != config:
                continue
            for tc in ts:
                if tc.name not in ('setup', 'aborted', 'timeout'):
                    continue
                for elem in tc.result:
                    raw = elem.message or elem.text or elem.type or ''
                    msg = html.unescape(raw).strip()
                    if msg:
                        details.append(f"{tc.name}: {msg}")
                    else:
                        details.append(f"{tc.name}: {elem._tag}")
    return details


parser = argparse.ArgumentParser()
parser.add_argument('results', help='Results directory')
parser.add_argument('config', help='Test config')
parser.add_argument('test', help='Test name you are intersted in')
parser.add_argument('--fail', help='Expected number of failures', type=int, required=False)
parser.add_argument('--skip', help='Expected number of skips', type=int, required=False)
parser.add_argument('--error', help='Expected number of errors', type=int, required=False)
parser.add_argument('--total', help='Expected number of total tests', type=int, required=False)
parser.add_argument('--min-time', help='Minimum expected elapsed time (seconds) for each occurrence',
                    type=float, required=False)
args = parser.parse_args()

results_stats = get_stats_from_dir(args.results)
if results_stats is None:
    print(f"Error ({args.config} {args.test}): no valid test results found in {args.results}.")
    sys.exit(1)

if args.config not in results_stats:
    avail = ', '.join(sorted(results_stats)) or 'none'
    print(f"Error ({args.config} {args.test}): config {args.config} not found in {args.results} (available configs: {avail}).")
    sys.exit(1)

cfg_stats = results_stats[args.config]
if args.test not in cfg_stats:
    recorded = ', '.join(sorted(cfg_stats)) or 'none'
    print(f"Error ({args.test}): test not found in {args.config} results (recorded: {recorded}).")
    for detail in get_config_diagnostics(args.results, args.config):
        print(f"  {detail}")
    sys.exit(1)

test_stats = cfg_stats[args.test]
ret = 0
if args.fail is not None and args.fail != test_stats.failed:
    print(f"Error ({args.test}): expected {args.fail} failures but selftest had {test_stats.failed} failures.")
    ret = 1

if args.skip is not None and args.skip != test_stats.skipped:
    print(f"Error ({args.test}): expected {args.skip} skips but selftest had {test_stats.skipped} skips.")
    ret = 1

if args.error is not None and args.error != test_stats.error:
    print(f"Error ({args.test}): expected {args.error} errors but selftest had {test_stats.error} errors.")
    ret = 1

if args.total is not None and args.total != test_stats.total:
    print(f"Error ({args.test}): expected {args.total} total tests but selftest had {test_stats.total} tests.")
    ret = 1

if args.min_time is not None:
    times = get_test_times(args.results, args.config, args.test)
    if not times:
        print(f"Error ({args.test}): expected time >= {args.min_time}s but found no matching testcases.")
        ret = 1
    else:
        for idx, tc_time in enumerate(times, 1):
            if tc_time < args.min_time:
                print(f"Error ({args.test}): expected time >= {args.min_time}s but occurrence {idx} had {tc_time}s.")
                ret = 1

sys.exit(ret)
