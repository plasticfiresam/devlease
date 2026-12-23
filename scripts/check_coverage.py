#!/usr/bin/env python3
"""Collect Go statement coverage from native tests and isolated CLI clients."""

import argparse
import os
from pathlib import Path
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
MINIMUM = 90


def run(*command, cwd=ROOT, **environment):
    print('+', *command, flush=True)
    subprocess.run(command, cwd=cwd, env={**os.environ, **environment}, check=True)


def collect(work, baseline, browser):
    """Use a fresh directory per suite so stale counters cannot mask a regression."""
    sources = []

    def source(name):
        directory = work / name
        directory.mkdir()
        sources.append(directory)
        return str(directory)

    unit = source('native')
    # go test sets GOCOVERDIR to a private build directory. Override it for
    # re-executed supervisors as well as the main test process.
    run('go', 'test', '-race', '-count=1', '-covermode=atomic', '-cover',
        '-exec', f'env "GOCOVERDIR={unit}"', './...', '-args', f'-test.gocoverdir={unit}',
        GORACE='atexit_sleep_ms=0')
    covered = work / 'devlease'
    plain = work / 'release' / 'devlease'
    run('go', 'build', '-trimpath', '-cover', '-covermode=atomic', '-o', covered, '.')
    run(sys.executable, '-m', 'unittest', 'discover', '-s', 'tests', '-v',
        DEVLEASE_BIN=str(covered), GOCOVERDIR=source('integration'))
    # Never measure the cost of writing coverage files as CLI or hook latency.
    run('go', 'build', '-trimpath', '-o', plain, '.')
    run(sys.executable, 'scripts/parity.py', '--baseline', baseline, '--binary', covered,
        '--resource-binary', plain, GOCOVERDIR=source('parity'))
    if browser:
        run('bun', 'test', '--timeout', '15000', cwd=ROOT / 'web',
            DEVLEASE_BIN=str(covered), GOCOVERDIR=source('browser'))
    return sources


def merge(sources, output):
    """Merge the test executable and the CLI by package, not by executable."""
    for directory in sources:
        if not all(any(directory.glob(pattern)) for pattern in ('covmeta.*', 'covcounters.*')):
            raise ValueError(f'no Go coverage data from {directory.name}')
    merged = sources[0].parent / 'merged'
    merged.mkdir()
    run('go', 'tool', 'covdata', 'merge', '-pcombine', '-i=' + ','.join(map(str, sources)), f'-o={merged}')
    run('go', 'tool', 'covdata', 'textfmt', f'-i={merged}', f'-o={output}')


def check(profile):
    """Weight blocks by statements and compare exact counts before rounding."""
    covered = total = 0
    with profile.open() as stream:
        if stream.readline().strip() != 'mode: atomic':
            raise ValueError('expected an atomic Go coverage profile')
        for line in stream:
            _, size, hits = line.rsplit(maxsplit=2)
            total += int(size)
            if int(hits) > 0:
                covered += int(size)
    if not total:
        raise ValueError('empty Go coverage profile')
    result = f'Combined Go coverage: {covered}/{total} statements ({100 * covered / total:.3f}%, minimum {MINIMUM}%)'
    print(result, flush=True)
    if summary := os.getenv('GITHUB_STEP_SUMMARY'):
        with open(summary, 'a') as report:
            print(f'### {result}\n\n```text', file=report, flush=True)
            subprocess.run(['go', 'tool', 'cover', f'-func={profile}'], cwd=ROOT, stdout=report, check=True)
            print('```', file=report)
    if 100 * covered < MINIMUM * total:
        raise ValueError(f'statement coverage below {MINIMUM}%')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--baseline', required=True, type=Path, help='Python checkout for parity tests')
    parser.add_argument('--output', required=True, type=Path, help='merged Go text profile')
    parser.add_argument('--browser', action='store_true', help='also run the Chrome suite (requires Bun)')
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix='devlease-coverage-') as scratch:
        sources = collect(Path(scratch).resolve(), args.baseline.resolve(), args.browser)
        merge(sources, args.output.resolve())
    check(args.output.resolve())


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f'FAIL coverage: {error}')
