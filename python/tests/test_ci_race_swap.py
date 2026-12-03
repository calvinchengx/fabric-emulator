"""The race legs must add swap before anything compiles.

`sqlglot-go/sqlglot` takes the compiler more memory under `-race` than the
runner has to spare, and the kill reads as `runner has received a shutdown
signal`, which names neither the memory nor the package. See
docs/60-test-flakiness.md.
"""

import pathlib

import pytest
import yaml

CI = pathlib.Path(__file__).resolve().parents[2] / ".github" / "workflows" / "ci.yml"


def swap_problems(steps):
    """Why a job's steps would compile the race build without extra swap."""
    swap = [i for i, s in enumerate(steps) if "swapon /" in s.get("run", "")]
    tests = [i for i, s in enumerate(steps) if "make test-race" in s.get("run", "")]
    if not tests:
        return ["no `make test-race` step found"]
    if not swap:
        return ["no step turns swap on"]
    problems = []
    if swap[0] > tests[0]:
        problems.append("swap is turned on after the first race test step")
    if "if" in steps[swap[0]]:
        problems.append("the swap step is conditional, so some legs go without")
    return problems


def test_the_race_job_adds_swap_before_its_first_compile():
    job = yaml.safe_load(CI.read_text(encoding="utf-8"))["jobs"]["race"]
    assert swap_problems(job["steps"]) == []


SWAP = {"run": "sudo swapon /race.swap"}
TEST = {"run": "make test-race PACKAGES=./..."}


@pytest.mark.parametrize("steps, want", [
    ([TEST], "no step turns swap on"),
    ([TEST, SWAP], "after the first race test step"),
    ([{**SWAP, "if": "matrix.shard != ''"}, TEST], "conditional"),
    ([SWAP], "no `make test-race` step"),
    # `swapon --show` only reports; it turns nothing on.
    ([{"run": "swapon --show"}, TEST], "no step turns swap on"),
])
def test_the_guard_rejects_a_job_that_would_run_short(steps, want):
    assert any(want in p for p in swap_problems(steps))
