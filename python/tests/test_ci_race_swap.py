"""The race legs must add swap before anything compiles.

`sqlglot-go/sqlglot` takes the compiler more memory under `-race` than the
runner has to spare, and the kill reads as `runner has received a shutdown
signal`, which names neither the memory nor the package. See
docs/60-test-flakiness.md.
"""

import pathlib
import re

import pytest
import yaml

ROOT = pathlib.Path(__file__).resolve().parents[2]
CI = ROOT / ".github" / "workflows" / "ci.yml"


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


def second_build_problems(makefile):
    """`go test` recipes that would compile the package a second time.

    Listing a shard's test names without -race builds everything once for the
    list and again for the run, and that first build is minutes of sqlglot.
    """
    recipes = "\n".join(
        line for line in makefile.splitlines() if line.startswith("\t"))
    listing = re.findall(r"go test [^\n|]*-list [^\n|]*", recipes)
    if not listing:
        return ["no `go test -list` recipe found"]
    return [call for call in listing if " -race " not in call]


def test_a_shard_lists_its_tests_from_the_race_build():
    text = (ROOT / "Makefile").read_text(encoding="utf-8")
    assert second_build_problems(text) == []


def test_the_listing_guard_rejects_a_plain_list():
    line = "go test -list '^Test' $(PKG) "
    assert second_build_problems("\t" + line) == [line]


def test_the_listing_guard_is_not_vacuous():
    assert second_build_problems("\tgo test ./...") == [
        "no `go test -list` recipe found"]


def cache_problems(steps):
    """Race test steps whose build cache is not the one the job saves."""
    saved = [s["with"]["path"] for s in steps
             if s.get("uses", "").startswith("actions/cache@")]
    if not saved:
        return ["no actions/cache step"]
    tail = saved[0].removeprefix("~")
    return [s["run"] for s in steps
            if "make test-race" in s.get("run", "")
            and not s.get("env", {}).get("GOCACHE", "").endswith(tail)]


def test_the_race_steps_build_into_the_cache_the_job_saves():
    job = yaml.safe_load(CI.read_text(encoding="utf-8"))["jobs"]["race"]
    assert cache_problems(job["steps"]) == []


CACHE = {"uses": "actions/cache@abc", "with": {"path": "~/.cache/race"}}


@pytest.mark.parametrize("steps, want", [
    ([TEST], ["no actions/cache step"]),
    ([CACHE, TEST], [TEST["run"]]),
    ([CACHE, {**TEST, "env": {"GOCACHE": "/home/runner/.cache/go-build"}}], [TEST["run"]]),
    ([CACHE, {**TEST, "env": {"GOCACHE": "/home/runner/.cache/race"}}], []),
])
def test_the_cache_guard(steps, want):
    assert cache_problems(steps) == want
