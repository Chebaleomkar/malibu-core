#!/usr/bin/env python3
"""Run one Go package's tests in several processes of a single test binary.

    python3 scripts/ci/run_go_tests_parallel.py --dir coordinator --jobs 4 \\
        ./internal/billing [--chunk 20] [--race] [--timeout 30m]

For packages whose tests run one after another in one process. The binary is
compiled once; the names it lists are split into chunks. Nothing is retried or
left out: the run fails unless each listed test reported exactly one result and
every process passed. Each process gets its number in GO_TEST_PROCESS. Tests
named in go_tests_alone.txt run last, in one process with nothing beside it.
"""

from __future__ import annotations

import argparse
import collections
import os
import re
import subprocess
import sys
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
ALONE = Path(__file__).with_name("go_tests_alone.txt")
# test2json mode marks each result with \x16, also after output with no newline.
# Top-level tests only: a subtest is named Parent/Sub.
RESULT = re.compile(r"\x16--- (PASS|FAIL|SKIP): ([^\s/]+) \(([\d.]+)s\)")


def run_chunk(binary: Path, cwd: Path, index: int, names: list[str], timeout: str) -> tuple[int, str]:
    pattern = "^(" + "|".join(re.escape(n) for n in names) + ")$"
    proc = subprocess.run(
        [str(binary), "-test.v=test2json", "-test.paniconexit0", f"-test.timeout={timeout}", f"-test.run={pattern}"],
        cwd=cwd, env={**os.environ, "GO_TEST_PROCESS": str(index)},
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, encoding="utf-8", errors="replace",
    )
    return proc.returncode, proc.stdout


def alone_patterns(package_dir: str) -> list[str]:
    lines = [line.split() for line in ALONE.read_text(encoding="utf-8").splitlines() if line and not line.startswith("#")]
    for directory, _ in lines:
        if not (REPO_ROOT / directory).is_dir():
            sys.exit(f"FAIL: {directory} in {ALONE.name} is not a directory")
    return [pattern for directory, pattern in lines if directory == package_dir]


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--dir", required=True, help="Go module directory, relative to the repository")
    parser.add_argument("--jobs", type=int, required=True)
    parser.add_argument("--chunk", type=int, default=20, help="tests per process")
    parser.add_argument("--race", action="store_true")
    parser.add_argument("--timeout", default="30m", help="go test timeout of each process")
    parser.add_argument("package", help="one package, e.g. ./internal/billing")
    args = parser.parse_args()

    module = REPO_ROOT / args.dir
    cwd = module / args.package
    started = time.monotonic()
    with tempfile.TemporaryDirectory(prefix="go-tests-") as tmp:
        binary = Path(tmp) / "package.test.exe"
        build = ["go", "test", "-c", "-o", str(binary), *(["-race"] if args.race else []), args.package]
        subprocess.run(build, cwd=module, check=True)
        listed = subprocess.run(
            [str(binary), "-test.list=^(Test|Fuzz|Example)"], cwd=cwd, check=True, stdout=subprocess.PIPE, text=True
        ).stdout.split()
        if not listed:
            print(f"FAIL: no tests listed in {args.package}")
            return 1
        built = time.monotonic() - started

        alone: list[str] = []
        for pattern in alone_patterns(Path(args.dir, args.package).as_posix()):
            matches = [n for n in listed if re.fullmatch(pattern, n)]
            if not matches:
                print(f"FAIL: {pattern} in {ALONE.name} matches no test in {args.package}")
                return 1
            alone += [n for n in matches if n not in alone]
        shared = [n for n in listed if n not in alone]

        count = -(-len(shared) // args.chunk)
        # Many more chunks than workers: a free worker takes the next one, so slow tests spread out.
        chunks = [shared[i::count] for i in range(count)]
        seen: collections.Counter[str] = collections.Counter()
        slowest: list[tuple[float, str]] = []
        failed = 0

        def record(result: tuple[int, str]) -> None:
            nonlocal failed
            code, output = result
            for _, name, seconds in RESULT.findall(output):
                seen[name] += 1
                slowest.append((float(seconds), name))
            if code != 0:
                failed += 1
                print(output, flush=True)

        with ThreadPoolExecutor(args.jobs) as pool:
            for future in as_completed([pool.submit(run_chunk, binary, cwd, i, c, args.timeout) for i, c in enumerate(chunks)]):
                record(future.result())
        if alone:
            before = time.monotonic()
            record(run_chunk(binary, cwd, count, alone, args.timeout))
            print(f"alone: {len(alone)} tests in {time.monotonic() - before:.0f}s")

    wrong = [n for n in listed if seen[n] != 1]
    print("slowest: " + ", ".join(f"{s:.1f}s {n}" for s, n in sorted(slowest, reverse=True)[:5]))
    print(
        f"{'FAIL' if failed or wrong else 'ok'} {args.package}: {sum(seen[n] for n in listed)} results for {len(listed)} "
        f"tests, {failed} of {len(chunks) + bool(alone)} processes failed, build {built:.0f}s, total {time.monotonic() - started:.0f}s"
    )
    for name in wrong:
        print(f"FAIL {name}: {seen[name]} results, expected 1")
    return 1 if failed or wrong else 0


if __name__ == "__main__":
    sys.exit(main())
