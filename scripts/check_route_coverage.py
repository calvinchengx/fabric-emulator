#!/usr/bin/env python3
r"""A route the emulator serves must be exercised, or listed as not yet.

THE RATCHET, and it is the piece that makes a coverage number stay true.
`check_openapi_conformance.py` validates the responses a suite happened to
produce. It says nothing about the routes no suite touches, and those are the
ones where a wrong shape lives longest -- nobody is looking.

Measured when this landed: the emulator registers 133 routes under the
documented prefixes and one suite exercises 19 of them. A target of "all 133"
is not the gate. THE GATE IS THAT THE NUMBER CANNOT GET WORSE:

  * a NEW route registered with no conformance traffic fails, so an endpoint
    arrives with its evidence instead of acquiring it later;
  * a route that STOPS being exercised fails, because coverage silently
    regressing is the same defect a stale witness is;
  * a route that STARTS being exercised also fails, which sounds perverse and
    is the point -- the baseline is a record of what is not yet proved, and an
    improvement that does not shrink it leaves a lie in the file. Updating it
    is one command and the diff is the review.

WHY NOT SIMPLY REQUIRE FULL COVERAGE. Because the honest denominator is not
729 documented routes but the ones this emulator serves, and even those cannot
all be reached by the suites that exist today. A gate nobody can pass is a gate
somebody deletes. A gate that only ratchets is one that keeps paying.

WHAT COUNTS AS EXERCISED. One recorded response on a route, from any suite that
records. Not every status, not every parameter -- those are a second-order
target the recording already captures the data for. This is the crude, useful
question: has anything ever driven this route with a schema watching.

Usage:
    check_route_coverage.py <recording.jsonl> [...]        report, exit 0
    check_route_coverage.py <recording.jsonl> --strict     exit non-zero on drift
    check_route_coverage.py <recording.jsonl> --update     rewrite the baseline
"""
import argparse
import json
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
BASELINE = ROOT / "docs" / "route-coverage.json"

# Where routes are registered. Both packages mount on the same mux.
SOURCES = (ROOT / "internal" / "api", ROOT / "internal" / "server")

# The prefixes the recorder writes down, and therefore the only ones a
# recording can ever prove. Kept in step with recordable() in
# internal/server/record.go: widening one without the other makes this gate
# demand evidence the recorder cannot produce.
IN_SCOPE = ("/v1/", "/v1.0/")

METHODS = ("GET", "POST", "PUT", "PATCH", "DELETE", "HEAD")

# A registration whose pattern is one string literal AND NOTHING ELSE. The
# trailing lookahead is the whole point: without it this matched the PREFIX of
# a concatenation, so
#
#     mux.HandleFunc("GET /v1/workspaces/{wid}/"+collection, ...)
#
# yielded the truncated route `GET /v1/workspaces/{wid}/` and, because a match
# counts as resolved, the site never reached the unresolved report. 909 typed
# collection routes were absent from the denominator while four fictional ones
# sat inside it, and the guard written to make exactly that impossible stayed
# quiet -- a partial match reads as success.
_LITERAL = re.compile(
    r'HandleFunc\(\s*"(' + "|".join(METHODS) + r') (/[^"]*)"\s*[,)]')

# A registration ASSEMBLED FROM A VARIABLE, which is where this checker used to
# go blind. `mux.HandleFunc("POST "+prefix+"/refreshes", ...)` does not match a
# pattern that expects a closing quote after the path, so those routes were
# neither counted nor ever reportable as uncovered -- the exact failure the
# ratchet exists to prevent, sitting inside the ratchet. Measured when it was
# found: 31 in-scope routes invisible, including every dataset `refreshes` and
# `datasources` route, which are served AND exercised AND were uncounted.
# The leading literal may carry PART OF THE PATH as well as the method --
# `"GET /v1/workspaces/{wid}/"+collection` -- which is how the typed
# collections are mounted. Earlier this group ended at the space after the
# method, so those registrations matched neither pattern properly.
_ASSEMBLED = re.compile(
    r'HandleFunc\(\s*(?:"(?P<m>' + "|".join(METHODS) + r') (?P<head>/?[^"]*)"'
    r'|(?P<mvar>\w+)\s*\+\s*" "\s*)'
    r'\s*\+\s*(?P<var>\w+)(?P<rest>(?:\s*\+\s*"[^"]*")*)\s*[,)]')

# `name := "literal"` / `name = "literal"` / `const name = "literal"`, and a
# range over a slice literal of strings, which is how the two dataset spellings
# and the Livy verb list are written.
_ASSIGN = re.compile(r'(?:const\s+)?(\w+)\s*:?=\s*"([^"]*)"')
# The slice literal's items are terminated by the `}` that closes it followed
# by the `{` that opens the loop body -- NOT by the first `}`, because a route
# template is full of them: "/v1.0/myorg/datasets/{datasetId}" would otherwise
# be cut after `{datasetId`, which is how this was first written and why the
# dataset refreshes routes stayed invisible through the first fix.
_RANGE = re.compile(
    r'for\s+_,\s*(\w+)\s*:=\s*range\s*\[\]string\{(?P<items>.*?)\}\s*\{', re.S)
_ITEM = re.compile(r'"([^"]*)"')

# Any HandleFunc at all, so an unresolved one can be NAMED rather than dropped.
_ANY = re.compile(r'HandleFunc\(')

# Registration variables that are an ALIAS FAMILY over ONE handler, counted as
# a parameterised segment rather than expanded. Keyed by "file:variable".
#
# WHY NOT EXPAND. registerTypedCollection mounts 9 routes for each of 51 typed
# collections, in each of up to 2 spellings -- 909 registrations, all of them
# the SAME handler forced to a different item type. Expanding them would put
# 909 routes in a denominator currently around 160, and the ratchet would then
# demand traffic for `GET .../mlExperiments` as separate evidence from
# `GET .../notebooks` when the second exercises the identical code path. This
# file already records the argument against that: the honest denominator is
# what this emulator serves, and "a gate nobody can pass is a gate somebody
# deletes".
#
# So the collection is treated as what it behaves like -- a path parameter.
# `GET /v1/workspaces/{wid}/{collection}` is one route, which is one
# implementation, and driving any one collection covers it.
#
# THIS IS NOT THE SILENT CASE IT REPLACES. An entry here is a claim, written
# down, that a variable ranges over aliases of a single handler; anything else
# unresolved still fails the run.
PARAMETERISED = {
    "internal/api/definitions.go:collection":
        "the typed item collections: 51 names in up to 2 spellings, every one "
        "of them registerTypedCollection's generic handler with the item type "
        "forced. One route, one implementation.",
}


# Registrations this parser cannot turn into a route template, each allowed by
# NAME and reason. Anything in scope that is not listed here fails the run.
#
# THE POINT IS THAT THE LIST IS SHORT AND AUDITABLE. The bug this replaces was
# not that a form went unparsed -- it is that going unparsed was SILENT, so 34
# routes sat outside the denominator and could never be reported as uncovered.
# An unresolved registration is now either named here with a reason or it stops
# the gate.
UNPARSED_OK = {
    # Not a route template: a ServeMux SUBTREE (trailing slash) that dispatches
    # on the remainder itself. The individual job routes under it are
    # registered literally elsewhere and are counted there.
    "internal/api/schedules.go": 1,
    # Out of scope by prefix -- none of these is /v1/ or /v1.0/, so no
    # recording could prove them and IN_SCOPE would drop them anyway.
    "internal/api/kql.go": 1,          # /kusto/...
    "internal/api/mlflow.go": 1,       # /mlflow/...
    "internal/api/vscode.go": 3,       # /webapi/... (the MWC surface)
    "internal/server/portal.go": 1,    # the "/" catch-all
    "internal/server/terminal.go": 1,  # /_emulator/portal/terminal/
}


def unparsed_registrations():
    """Files whose HandleFunc calls this parser could not resolve, vs allowed."""
    seen = []
    registered(seen)
    surprises = []
    for rel, count in seen:
        if count != UNPARSED_OK.get(rel):
            surprises.append((rel, count, UNPARSED_OK.get(rel, 0)))
    return surprises



_MAP_KEY = re.compile(r'"([A-Za-z0-9_]+)":')

# Go line comments, stripped from a map literal's body BEFORE its keys are
# harvested. _MAP_KEY reads `"name":` out of raw source and cannot tell code
# from prose, and internal/api/definitions.go documents where its item types
# came from by QUOTING A PAYLOAD -- `"type": "CopyJob"` -- inside a comment.
# That one sentence invented a `type` collection and, through
# registerTypedCollection, nine routes nothing registers:
# GET/POST /v1/workspaces/{wid}/type, .../type/{iid}, its getDefinition and
# updateDefinition, and its job-instance pair.
#
# THE COLLAPSED COUNTS HERE NEVER MOVED, and saying so is the honest scope of
# this fix: every family route folds to `{collection}`, so nine fictional
# spellings folded onto labels the real collections already produced. It is
# not benign for check_undocumented_routes.py, whose baseline lists the
# EXPANDED names -- nine routes that do not exist would have been written down
# as emulator surface somebody had adjudicated.
#
# Line comments only. A `/* */` block would need balancing against the string
# literals around it, this repository writes `//` throughout, and a name this
# misses still has to survive every check downstream of it.
_LINE_COMMENT = re.compile(r"//[^\n]*")


def alias_values(key):
    """The literal names a PARAMETERISED variable stands for.

    The ratchet deliberately does NOT expand these -- one generic handler is
    one route, and demanding traffic for all 51 collections would ask for 51
    proofs of the same code path. The LEDGER does expand them, because its
    question is different: Microsoft documents `.../notebooks` and
    `.../warehouses` as separate operations, and this emulator answers both.
    Same registrations, two honest readings.
    """
    # rpartition, not partition: the path half is absolute when the file is
    # outside the repo, and on Windows that starts `C:`, so splitting at the
    # FIRST colon cut at the drive letter and resolved no collections at all.
    # A Go identifier never contains a colon, so the last one is the seam.
    rel, _, var = key.rpartition(":")
    source = ROOT / rel
    if not source.is_file():
        return []
    text = source.read_text(encoding="utf-8")
    # The map is named for what it holds, not for the loop variable, so find
    # any map[string]string literal in the file that the loop ranges over.
    m = re.search(r'range\s+(\w+)\s*\{[^}]*?\b' + re.escape(var) + r'\b', text)
    if not m:
        m = re.search(r'for\s+' + re.escape(var) + r'\s*,\s*\w+\s*:=\s*range\s+(\w+)', text)
    if not m:
        return []
    lit = re.search(r'\b' + re.escape(m.group(1)) + r' = map\[string\]string\{(.*?)\n\}',
                    text, re.S)
    if not lit:
        return []
    return _MAP_KEY.findall(_LINE_COMMENT.sub("", lit.group(1)))


def alias_spellings(key):
    """The collection paths registered by collectionSpellings in Go."""
    names = []
    for name in alias_values(key):
        names.append(name)
        upper = name[:1].upper() + name[1:]
        if upper != name:
            names.append(upper)
    return names


def _rel(path):
    """Repo-relative when the file is in the repo, absolute otherwise.

    SOURCES is monkeypatched to a temp directory by the tests, and
    Path.relative_to raises rather than returning the absolute path, so the
    reporter would crash on exactly the case the tests exist to cover.
    """
    try:
        rel = str(path.relative_to(ROOT))
    except ValueError:
        rel = str(path)
    # FORWARD SLASHES ALWAYS. UNPARSED_OK is keyed by repo-relative POSIX
    # paths, and on Windows this returned `internal\api\schedules.go`, which
    # matched no key -- so every allowlisted registration read as a surprise
    # and the gate failed on the Windows leg alone. The rest of this repo's
    # stdlib checkers already normalise the same way; this one did not.
    return rel.replace("\\", "/")


def _string_vars(text):
    """Simple string bindings in a file: name -> list of possible values.

    Deliberately not a Go parser. It resolves the two forms this repository
    actually uses to build a route -- a plain assignment and a range over a
    slice literal -- and everything it cannot resolve is REPORTED rather than
    silently skipped, which is the whole lesson of the bug this replaces.
    """
    values = {}
    for name, literal in _ASSIGN.findall(text):
        values.setdefault(name, []).append(literal)
    for match in _RANGE.finditer(text):
        values.setdefault(match.group(1), []).extend(_ITEM.findall(match.group("items")))
    return values


def registered(report_unresolved=None, families=None):
    """Every (method, path template) the emulator mounts, in scope."""
    found = set()
    for source in SOURCES:
        for path in sorted(source.rglob("*.go")):
            if path.name.endswith("_test.go"):
                continue
            text = path.read_text(encoding="utf-8")
            # CALL SITES, not expansions: one registration inside a two-element
            # range loop yields two routes, and counting those against the
            # number of HandleFunc calls would report negative unresolved.
            sites = 0
            for match in _LITERAL.finditer(text):
                sites += 1
                method, route = match.group(1), match.group(2)
                if route.startswith(IN_SCOPE):
                    found.add(f"{method} {route}")
            values = _string_vars(text)
            for match in _ASSEMBLED.finditer(text):
                methods = ([match.group("m")] if match.group("m")
                           else values.get(match.group("mvar"), []))
                var = match.group("var")
                head = match.group("head") or ""
                bases = [head + v for v in values.get(var, [])]
                if not bases:
                    # An ALIAS FAMILY expands to the names it really serves.
                    # A `{var}` placeholder here would be a WILDCARD in the
                    # matcher and would swallow its own siblings: measured,
                    # `GET /v1/workspaces/{wid}/{collection}` took the credit
                    # for `.../items`, which every suite drives, and reported
                    # it unexercised. Families are collapsed for REPORTING
                    # instead, once matching is done.
                    bases = [head + v for v in alias_spellings(f"{_rel(path)}:{var}")]
                if not bases or not methods:
                    continue  # unresolved; counted below and reported
                sites += 1
                suffix = "".join(_ITEM.findall(match.group("rest") or ""))
                is_family = f"{_rel(path)}:{var}" in PARAMETERISED and not values.get(var)
                for base in bases:
                    for method in methods:
                        if method in METHODS and (base + suffix).startswith(IN_SCOPE):
                            label = f"{method} {base + suffix}"
                            found.add(label)
                            if is_family and families is not None:
                                families.add(label)
            total = len(_ANY.findall(text))
            if report_unresolved is not None and sites < total:
                report_unresolved.append((_rel(path), total - sites))
    return found


# `{name...}` is Go 1.22+ ServeMux's REST-OF-PATH wildcard: it matches
# everything after it, slashes included. `{name}` matches one segment. Order
# matters here -- `...` params must be substituted BEFORE the general `{name}`
# pass, which would otherwise match them too and produce the single-segment
# form.
#
# FOUND BY AN ORACLE, NOT BY READING: every recorded response the emulator's
# own mux actually routed must match some registered template, or the parser
# is blind to whatever handled it. 95 non-404 responses matched nothing --
# almost all of them Livy statement calls two segments past `{livypath...}`,
# like `.../versions/2023-12-01/sessions/0/statements/3`. The single-segment
# substitution could match the CREATE call (one segment: `sessions`) and
# nothing after it, so GET and DELETE on `{livypath...}` sat in the baseline
# as not-yet-exercised while every e2e/livy run drove them.
_DOTDOTDOT = re.compile(r"\{[A-Za-z_][A-Za-z0-9_]*\.\.\.\}")
_PARAM = re.compile(r"\{[^}]+\}")


def _route_regex(template):
    pattern = _DOTDOTDOT.sub(".*", template)
    pattern = _PARAM.sub("[^/]+", pattern)
    return re.compile("^" + pattern + "$")


_SUBTREE = re.compile(r'HandleFunc\(\s*"(/[^"]*/)"\s*,')


def subtree_prefixes():
    """In-scope paths dispatched by hand from a ServeMux SUBTREE registration.

    `mux.HandleFunc("/v1/workspaces/{wid}/items/{iid}/jobs/", a.jobsSubtree)`
    has no method keyword and a trailing slash -- Go's prefix-match form. What
    lands there is not describable as a route TEMPLATE by this parser (that is
    what UNPARSED_OK records), so recorded traffic under it cannot be checked
    against a template and must not be reported as ORPHANED either. Found
    programmatically rather than hand-listed, so a new subtree handler is
    excluded the day it is written rather than the day someone remembers to
    list it.
    """
    prefixes = set()
    for source in SOURCES:
        for path in sorted(source.rglob("*.go")):
            if path.name.endswith("_test.go"):
                continue
            for prefix in _SUBTREE.findall(path.read_text(encoding="utf-8", errors="ignore")):
                if prefix.startswith(IN_SCOPE):
                    prefixes.add(prefix)
    return prefixes


def orphaned(recordings):
    """Recorded traffic no registered template explains.

    A DIFFERENT ORACLE FROM THE OTHER TWO CHECKS IN THIS FILE, and a stronger
    one. Route coverage and the unresolved-registration guard both trust that
    registered() is complete; this does not. Every response the recorder wrote
    down was routed by THIS EMULATOR'S OWN MUX -- recordable() wraps s.mux
    directly -- so if the parser can explain none of it, the parser is wrong,
    not the traffic.

    A 404 is excluded: the catch-all in internal/server/portal.go answers one
    for any unrouted path, so a 404 proves only that nothing served the
    request, which is a legitimate outcome this parser has nothing to say
    about. Anything else -- 200, 201, 202, 400, 409, whatever the handler that
    actually ran chose to answer -- proves a handler ran, which proves a
    registration this parser failed to turn into a matching template.

    FOUND THIS WAY: the {name...} substitution used the same [^/]+ as {name},
    a single path segment, where Go's `...` wildcard matches the rest of the
    path including slashes. 95 responses two-plus segments past a `...`
    route -- almost all e2e/livy's Statements API -- matched nothing, and
    GET/DELETE on the Livy passthrough sat in the baseline as not-yet-exercised
    while every run of that suite drove them.
    """
    patterns = []
    for label in registered():
        method, _, template = label.partition(" ")
        patterns.append((method, _route_regex(template)))
    # A subtree PREFIX still carries its own path parameters --
    # `/v1/workspaces/{wid}/items/{iid}/jobs/` -- so matching it against a
    # recorded path needs the same param substitution as a route template, not
    # a literal startswith. A literal comparison never matches a real GUID and
    # every one of these orphans would misreport as unexplained.
    subtree_regexes = [re.compile("^" + _DOTDOTDOT.sub(".*", _PARAM.sub("[^/]+", p)))
                       for p in subtree_prefixes()]
    found = []
    for recording in recordings:
        for line in recording.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line:
                continue
            try:
                entry = json.loads(line)
            except json.JSONDecodeError:
                continue
            if entry.get("status") == 404:
                continue
            path = entry.get("path", "")
            if any(rx.match(path) for rx in subtree_regexes):
                continue
            if any(m == entry.get("method") and rx.match(path) for m, rx in patterns):
                continue
            found.append(entry)
    return found


def exercised(recordings):
    """The registered routes at least one recorded response matched.

    Matching is the template's, not the literal path's: a recording holds
    `/v1/workspaces/<guid>/items` and the registration holds
    `{wid}`. Longest template first, so `/items/{iid}` is credited before the
    shorter `/items` when both could match.
    """
    patterns = []
    for label in registered():
        method, _, template = label.partition(" ")
        patterns.append((method, _route_regex(template), template, label))
    patterns.sort(key=lambda p: len(p[2]), reverse=True)

    seen = set()
    for recording in recordings:
        for line in recording.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line:
                continue
            try:
                entry = json.loads(line)
            except json.JSONDecodeError:
                continue
            for method, regex, _, label in patterns:
                if method == entry.get("method") and regex.match(entry.get("path", "")):
                    seen.add(label)
                    break
    return seen


def collapser():
    """A function folding FAMILY-EXPANDED routes back to one label each.

    The denominator must not be hundreds of rows that are one handler: this
    file already argues that a baseline nobody reads is the same as no gate.
    So matching happens against the real names and counting against the family.

    IT FOLDS BY PROVENANCE, NOT BY SPELLING, and that distinction is not
    academic. `sqlEndpoints` is itself a typed collection, so a name-matching
    version folded `POST .../sqlEndpoints/{epid}/refreshMetadata` -- a route
    registered literally and specific to SQL endpoints -- into the family, and
    thereby claimed all 51 collections answer refreshMetadata. Only routes
    this parser produced BY expanding the family are folded.
    """
    families = set()
    registered(families=families)
    names = {}
    for key in PARAMETERISED:
        var = key.rpartition(":")[2]
        for name in alias_spellings(key):
            names[name] = "{" + var + "}"

    def collapse(label):
        if label not in families:
            return label
        method, _, template = label.partition(" ")
        return f"{method} " + "/".join(names.get(p, p) for p in template.split("/"))

    return collapse


def read_baseline():
    if not BASELINE.is_file():
        return None
    return set(json.loads(BASELINE.read_text(encoding="utf-8"))["notYetExercised"])


def count_problems(data, live_total):
    """Why the baseline's two counts cannot be believed.

    The ratchet above compares route NAMES. The counts beside them are what a
    reader quotes, and `registered` sat at 174 while the tree held 189 because
    nothing read it. Both follow from the registrations and the list, so no
    recording is needed to check them.
    """
    registered_count = data.get("registered")
    exercised_count = data.get("exercised")
    unproved = len(data["notYetExercised"])
    problems = []
    if registered_count != live_total:
        problems.append(f"`registered` is {registered_count}, and the tree "
                        f"registers {live_total}")
    if exercised_count != live_total - unproved:
        problems.append(f"`exercised` is {exercised_count}, and {live_total} "
                        f"registered less {unproved} not yet exercised is "
                        f"{live_total - unproved}")
    return problems


def write_baseline(uncovered, total):
    BASELINE.write_text(json.dumps({
        "_comment": [
            "Routes the emulator serves that no recording has exercised.",
            "A RECORD OF WHAT IS NOT YET PROVED, not a list of exemptions:",
            "every line is a surface whose response shape nothing has ever",
            "checked against Microsoft's schema. It is meant to shrink.",
            "scripts/check_route_coverage.py fails when this file and the",
            "tree disagree in either direction -- a new unexercised route,",
            "or an exercised one still listed here. Regenerate with",
            "check_route_coverage.py <recording> --update and let the diff",
            "be the review.",
        ],
        "exercised": total - len(uncovered),
        "registered": total,
        "notYetExercised": sorted(uncovered),
    }, indent=2) + "\n", encoding="utf-8")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("recordings", nargs="+", type=pathlib.Path)
    parser.add_argument("--strict", action="store_true",
                        help="exit non-zero when the baseline and the tree disagree")
    parser.add_argument("--update", action="store_true",
                        help="rewrite the baseline from this run")
    arguments = parser.parse_args()

    present = [r for r in arguments.recordings if r.is_file()]
    if not present:
        print("check_route_coverage: no recording exists. Set "
              "FABRIC_RECORD_RESPONSES on the emulator and re-run a suite.",
              file=sys.stderr)
        return 1

    surprises = unparsed_registrations()
    if surprises:
        print("check_route_coverage: a route registration could not be parsed, so it "
              "would be missing from the denominator:", file=sys.stderr)
        for rel, found, allowed in surprises:
            print(f"    {rel}: {found} unresolved HandleFunc call(s), "
                  f"{allowed} allowed in UNPARSED_OK", file=sys.stderr)
        print("  -> teach registered() the form, or add it to UNPARSED_OK with the "
              "reason it is not a route template.", file=sys.stderr)
        return 1

    orphans = orphaned(present)
    if orphans:
        print("check_route_coverage: recorded traffic that no registered template "
              "explains -- the parser is missing something, not the traffic:",
              file=sys.stderr)
        by_route = {}
        for o in orphans:
            by_route.setdefault((o["method"], o["path"]), o["status"])
        for (method, path), status in list(by_route.items())[:10]:
            print(f"    {method} {path} -> {status}", file=sys.stderr)
        if len(by_route) > 10:
            print(f"    … and {len(by_route) - 10} more", file=sys.stderr)
        print("  -> teach registered()/exercised() the form that produced this "
              "traffic, or subtree_prefixes() if it is dispatched by hand.",
              file=sys.stderr)
        return 1

    # MATCH ON THE EXPANDED ROUTES, COUNT ON THE COLLAPSED ONES. A recording
    # of `.../notebooks` must credit the route it really hit, and the baseline
    # must not carry 459 rows that are one handler.
    collapse = collapser()
    all_routes = {collapse(r) for r in registered()}
    covered = {collapse(r) for r in exercised(present)}
    uncovered = all_routes - covered

    if arguments.update:
        write_baseline(uncovered, len(all_routes))
        print(f"check_route_coverage: baseline rewritten — "
              f"{len(covered)}/{len(all_routes)} exercised")
        return 0

    pinned = read_baseline()
    if pinned is None:
        print(f"check_route_coverage: no baseline at {BASELINE}. "
              f"Create one with --update.", file=sys.stderr)
        return 1

    print(f"check_route_coverage: {len(covered)}/{len(all_routes)} registered "
          f"routes exercised by {len(present)} recording(s)")

    newly_uncovered = sorted(uncovered - pinned)
    newly_covered = sorted(pinned - uncovered)
    miscounted = count_problems(
        json.loads(BASELINE.read_text(encoding="utf-8")), len(all_routes))
    if miscounted:
        print("\nthe baseline's counts are stale:\n")
        for problem in miscounted:
            print(f"  - {problem}")
        print("\n  -> run --update, or correct the two numbers.")
    if not newly_uncovered and not newly_covered and not miscounted:
        print(f"  {len(pinned)} route(s) not yet exercised, as recorded")
        return 0

    if newly_uncovered:
        print(f"\n{len(newly_uncovered)} route(s) the emulator serves with no "
              f"conformance traffic, and not in the baseline:\n")
        for route in newly_uncovered:
            print(f"  - {route}")
        print("\n  -> drive it from a suite that records, so its shape is "
              "checked against Microsoft's schema. If it genuinely cannot be "
              "driven yet, add it with --update and say why in the change.")
    if newly_covered:
        print(f"\n{len(newly_covered)} route(s) are now exercised but still "
              f"listed as not yet:\n")
        for route in newly_covered:
            print(f"  - {route}")
        print("\n  -> run --update. The baseline records what is NOT proved, "
              "so leaving a proved route in it is a lie in the file.")
    return 1 if arguments.strict else 0


if __name__ == "__main__":
    sys.exit(main())
