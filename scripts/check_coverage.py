"""Check the Go unit-test profile once, weighted by statements, not blocks."""

import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import TextIO

# Exact package paths relative to the Go module; make rename changes only the prefix.
MINIMUM = {
    "total": 70,
    "internal/auth": 85,
    "internal/oauth": 85,
    "internal/session": 80,
    "internal/revocation": 80,
    "internal/service/auth": 75,
    "internal/service/admin": 80,
    "internal/metrics": 85,
    # Leave room for the repo code added by two consecutive make new-module runs.
    "internal/repo/bunstore": 40,
}
BLOCK = re.compile(r"(.+\.go):\d+\.\d+,\d+\.\d+ (\d+) (\d+)")


@dataclass
class Coverage:
    covered: int = 0
    statements: int = 0

    def meets(self, minimum: int) -> bool:
        return self.statements > 0 and self.covered * 100 >= minimum * self.statements


def measure(profile: TextIO, module: str) -> dict[str, Coverage]:
    if profile.readline().strip() not in {"mode: atomic", "mode: count", "mode: set"}:
        raise ValueError("missing or invalid Go coverage mode")
    results = {scope: Coverage() for scope in MINIMUM}
    prefix = module + "/"
    for number, line in enumerate(profile, 2):
        block = BLOCK.fullmatch(line.rstrip("\n"))
        if not block or not block[1].startswith(prefix):
            raise ValueError(f"line {number}: invalid block or wrong Go module")
        package = block[1][len(prefix):].rpartition("/")[0]
        statements, hits = int(block[2]), int(block[3])
        for scope in {"total", package}:
            if scope in results:
                results[scope].statements += statements
                if hits:
                    results[scope].covered += statements
    return results


def report(results: dict[str, Coverage]) -> int:
    failed = False
    for scope, minimum in MINIMUM.items():
        cov = results[scope]
        actual = f"{100 * cov.covered / cov.statements:.2f}%" if cov.statements else "missing"
        summary = f"{scope:<28} {actual:>8} ({cov.covered}/{cov.statements} statements), minimum {minimum}%"
        if cov.meets(minimum):
            print(summary)
        else:
            print(f"::error::Coverage failed: {summary}")
            failed = True
    return int(failed)


def main() -> int:
    backend = Path(__file__).resolve().parents[1] / "backend"
    try:
        module = subprocess.check_output(["go", "list", "-m", "-f", "{{.Path}}"], cwd=backend, text=True).strip()
        with (backend / "coverage.out").open(encoding="utf-8") as profile:
            results = measure(profile, module)
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        print(f"::error::Cannot check coverage: {exc}", file=sys.stderr)
        return 1
    return report(results)


if __name__ == "__main__":
    sys.exit(main())
