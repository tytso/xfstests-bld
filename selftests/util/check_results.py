#!/usr/bin/python3

import sys
import argparse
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

ret=0
if args.fail is not None and args.fail != results_stats[args.config][args.test].failed:
    print(f"Error ({args.test}): expected {args.fail} failures but selftest had {results_stats[args.config][args.test].failed} failures.")
    ret=1

if args.skip is not None and args.skip != results_stats[args.config][args.test].skipped:
    print(f"Error ({args.test}): expected {args.skip} skips but selftest had {results_stats[args.config][args.test].skipped} skips.")
    ret=1

if args.error is not None and args.error != results_stats[args.config][args.test].error:
    print(f"Error ({args.test}): expected {args.error} errors but selftest had {results_stats[args.config][args.test].error} errors.")
    ret=1

if args.total is not None and args.total != results_stats[args.config][args.test].total:
    print(f"Error ({args.test}): expected {args.total} total tests but selftest had {results_stats[args.config][args.test].total} tests.")
    ret=1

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
