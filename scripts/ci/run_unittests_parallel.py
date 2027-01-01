#!/usr/bin/env python3
"""Run every test of the named unittest modules, each in its own process.

    python3 scripts/ci/run_unittests_parallel.py --jobs 8 scripts.tests.test_a ...

For suites that mostly wait (scripts that pause between polls). Nothing is
retried or left out: the run fails unless each discovered test ran exactly once
and passed. A failing test's full output is printed.
"""

from __future__ import annotations

import argparse
import re
import subprocess
import sys
import time
import unittest
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]


def test_ids(suite: unittest.TestSuite) -> list[str]:
    ids: list[str] = []
    for item in suite:
        ids.extend(test_ids(item) if isinstance(item, unittest.TestSuite) else [item.id()])
    return ids


def run_one(test_id: str) -> tuple[str, bool, float, str]:
    started = time.monotonic()
    proc = subprocess.run(
        [sys.executable, "-m", "unittest", "-v", test_id],
        cwd=REPO_ROOT, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace",
    )
    ok = proc.returncode == 0 and re.search(r"^Ran 1 test in ", proc.stdout, re.M) is not None
    return test_id, ok, time.monotonic() - started, proc.stdout


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--jobs", type=int, required=True)
    parser.add_argument("modules", nargs="+")
    args = parser.parse_args()

    sys.path.insert(0, str(REPO_ROOT))
    ids: list[str] = []
    for module in args.modules:
        found = test_ids(unittest.defaultTestLoader.loadTestsFromName(module))
        if not found:
            print(f"FAIL: no tests found in {module}")
            return 1
        ids.extend(found)

    failed: list[str] = []
    timings: list[tuple[float, str]] = []
    with ThreadPoolExecutor(args.jobs) as pool:
        for future in as_completed([pool.submit(run_one, test_id) for test_id in ids]):
            test_id, ok, seconds, output = future.result()
            timings.append((seconds, test_id))
            skipped = " ... skipped " in output
            print(f"{'skipped' if ok and skipped else 'ok' if ok else 'FAIL'} {seconds:6.1f}s {test_id}", flush=True)
            if not ok:
                failed.append(test_id)
            if not ok or skipped:
                print(output, flush=True)

    print("slowest: " + ", ".join(f"{s:.1f}s {t.rsplit('.', 1)[-1]}" for s, t in sorted(timings, reverse=True)[:5]))
    print(f"{len(timings)} of {len(ids)} tests ran, {len(failed)} failed")
    for test_id in failed:
        print(f"FAIL {test_id}")
    return 1 if failed or len(timings) != len(ids) else 0


if __name__ == "__main__":
    sys.exit(main())
