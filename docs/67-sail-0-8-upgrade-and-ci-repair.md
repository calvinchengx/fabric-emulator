# Sail 0.8.0 upgrade, and the CI that is actually red

Two pieces of work, kept apart on purpose. The upgrade is a **measurement** of the
engine this repository ships; the CI repair is **four independent defects**, none of
which the upgrade causes. Doing them in one change would make a red run ambiguous:
you could not tell an engine regression from a runner image that dropped a font.

Measured on 2026-12-13, against `main` at `5c2a6ff9` and the open pull requests.

## 1. What "broken CI" means here

`main` is green. Every workflow on that commit concluded `success` — CI, Security,
CodeQL, Scorecard, Attribution, Make targets, Docs site. The failures are on open
pull requests and stale branches. That distinction matters because three of the four
causes below are *already fixed on main* and only look broken on a branch that has
not been rebased.

| # | Where | Failing job | Real cause | State |
|---|---|---|---|---|
| 1 | #753 (actions bump) | Every supported parity claim names its witness | `check_cron_workflow_freshness.py` compares workflow **bytes**; a `uses:` SHA bump rewrites five cron-only workflows that cannot be re-run cheaply | **fixed in this change** |
| 2 | #748 (python bump) | ruff + ty | `ty` moved 0.0.91 → 0.0.92 and reported 51 `missing-union-attribute` diagnostics on unchanged code; the `lint` specifier had no ceiling | **fixed in this change** |
| 3 | #748 | Flow view's terminal pane | `ubuntu-latest` is now 26.04, whose archive lacks `fonts-unifont`, `xfonts-*`, `fonts-freefont-ttf` — `playwright install --with-deps` exits 100 | **fixed in this change** |
| 4 | #726, #724 | govulncheck, JS/Python advisories | `go 1.27.3` → `1.27.5` (GO-2026-7037/7038), `css-what 7.0.0` → 8.1.0, python lock drift | **stale branches — rebase, no code change** |
| 5 | #748, beyond its two red checks | — | The bump moves `pysail` 0.7.1 → **0.7.3** and `pyspark-client` 4.2.0 → **4.3.0**. `pysail 0.7.3`'s own `test` extra pins `pyspark-client==4.2.0`, so this makes the client lead the server by one Spark minor — the direction `pyproject.toml` forbids — *and* lifts the 0.7.2/0.7.3 `count()` hold as a side effect of a group update | **close / supersede, do not repair** |
| 6 | Dependabot Updates (schedule, 2026-12-09) | Dependabot updater | `great-expectations>=1.25.0` needs `pydantic>=2.13.0` on Python ≥3.14, `dbt-databricks==1.13.1` caps `<2.13.0`; `requires-python = ">=3.12"` had no ceiling, so the 3.14 split was unsatisfiable and the updater failed before opening PRs | **fixed in #757** — `requires-python = ">=3.12,<3.14"` |

Evidence, so the next reader does not have to re-derive it:

- Witness gate: `runs/48894975607` job `150370996994` — *"no run has executed the
  committed workflow; the most recent run was … of a different version"* naming
  `pbix-desktop`, `real-fabric`, `sempy`, `spark-jvm`, `xmla`.
- `ty`: `runs/48431644037` job `148759648562` — `Found 51 diagnostics`, all
  `missing-union-attribute`; `#748`'s diff moves `ty 0.0.91` in `uv.lock`.
- Playwright: `runs/48431644037` job `148759649926` — `E: Unable to locate package
  fonts-unifont` … `Error: Installation process exited with code: 100`, twice.
- govulncheck: `runs/48668841580` job `149589131664` — `GO-2026-7038` and
  `GO-2026-7037`, both `Found in: net/http@go1.27.4`; `go.mod` now declares `1.27.5`.
- Advisories: `runs/48668841580` job `149589131774` — three `css-what 7.0.0`
  GHSAs; `package.json` now overrides `css-what@<8.1.0` to `^8.1.0`.

### 1.1 The three landed fixes

**Pin-only workflow delta.** `scripts/check_cron_workflow_freshness.py` now accepts a
committed workflow whose only difference from the newest run is `uses:` pin lines,
and prints the acceptance with the short SHA. Everything else — a step, a trigger,
an `if:`, a `with:`, a `run:`, even prose on a non-pin line — still fails until
someone dispatches it. The pins remain covered by the Dependabot pull request,
`Dependency review`, and the next scheduled run. Five new tests pin the boundary
from both sides (`python/tests/test_cron_workflow_freshness.py`).

**`ty` is pinned.** `ty>=0.0.1a14` claimed to be "pinned tight" and had no ceiling.
It is now `ty==0.0.91` with a `LIFT THIS` naming the 51 diagnostics as the exit
condition, which is what `check_dependency_risk.py` invariant 6 requires of an
exact pin.

**Playwright jobs run on `ubuntu-24.04`.** `portal` and `portal-terminal` only.
Both carry a comment naming the missing packages and the exit condition (a
Playwright release that drops them), because a runner pin with no exit becomes
permanent by accident.

**`requires-python` is capped below 3.14 (#757).** The Dependabot updater had been
failing without any PR to show it, because `great-expectations>=1.25.0` needs
`pydantic>=2.13.0` on 3.14 while `dbt-databricks==1.13.1` caps `<2.13.0`.
Measured outside this repository — `uv pip compile --python-version 3.14` reports
no solution, `3.12` resolves — so the cap is the fix and not a guess. The lock
loses 1183 lines and moves no package: 272 before and after, zero `version =`
changes; what it drops is the 3.14 marker forks and `cp314` wheels.

### 1.2 What is left to do, and it is operational

None of these need a code change; they need a rebase and a re-run.

1. **#726, #724** — rebase onto `main`. `go.mod` is already 1.27.5 and the
   `css-what` override is already in `package.json`; the failures are the branch's
   old bytes. If a rebase still shows the advisory, the override did not reach the
   lockfile and `pnpm install` must be run and committed.
2. **#748** — **close it, do not fix it.** The `ty` hold and the runner pin make
   its two red checks go away, which is the trap: it would then merge a 0.7.3
   server with a 4.3.0 client. `pysail 0.7.3` declares `pyspark-client==4.2.0` in
   its own `test` extra, so 4.3.0 makes the client lead the server — the direction
   the `spark-client` comment says must never happen — and 0.7.3 is inside the
   `count()` hold. The Sail upgrade in §2 moves both numbers together and runs the
   probe; that is the change which may carry these versions, and it is not this
   one.
3. **#753** — the pin-only acceptance makes this green once this change is on
   `main`. Until then, the honest alternative is to dispatch the five workflows on
   the branch (`gh workflow run <stem>.yml --ref dependabot/…`); it costs hours and
   proves orchestration nobody touched.
4. **Close #724** if it is superseded; it is a November branch whose advisories are
   fixed on `main`.

Definition of done: `gh pr list --json statusCheckRollup` shows no `FAILURE` on any
open PR, and a re-run of `main` stays green. Cancelled checks on superseded pushes
are not failures and must not be counted as such.

Three things are red in a wider sense and belong on the same list:

- **#753 needs a re-run, not a commit.** The five cron workflows *were* dispatched
  and all succeeded at 23:11 on `da9befe`, which is still the PR's head. The
  failing check job simply predates them (23:06) and was never re-run, so the
  rollup is stale evidence rather than a live defect. Re-run that job.
- **Open alerts.** 10 Dependabot alerts (3 × high: `soupsieve` ReDoS,
  2 × `msgpack` memory leak) and 3 code-scanning alerts (1 high
  `VulnerabilitiesID`, 1 high `BranchProtectionID`, 1 medium `SASTID`). None of
  these fail a workflow today, which is exactly why they are listed here rather
  than discovered later.
- **`microsoft/fabric Terraform provider` is flaky by construction.** It failed
  on `main` at 2026-12-10 00:59 with `could not query provider registry for
  registry.terraform.io/microsoft/fabric: … context deadline exceeded` after two
  attempts, and passed on the next `main` run. The e2e depends on a live public
  registry, so it can go red for reasons invented outside this repository. A
  mirrored provider directory (`terraform providers mirror`) or an install from a
  local plugin directory is the fix; a retry only shortens the window.

## 2. Sail 0.7.1 → 0.8.0

### 2.1 Why this is not a version bump

`pyproject.toml` records the reason in the `sail` group, and it is a correctness
gate, not caution:

> 0.7.2 returns a WRONG `count()` for a plan that joins a frame built from an
> aggregate to another frame: 132 where `collect()` and the written table both have
> 180.

`v0.40.0` shipped 0.7.1 and passed; `v0.41.0` shipped 0.7.2 and a consumer found it
first (`silver_fx_daily 132 != fx_currencies 4 * fx_calendar_days 45`). We go
0.7.1 → 0.8.0 in one step, so 0.7.2 and 0.7.3 are **inside** this jump and the
probe that caught the bug must be the first thing that runs. It exists:
`e2e/sail/driver.py` builds the exact shape (distinct under a cross join, non-equi
join, `groupBy`, equi join back) and asserts `count() == len(collect())`.

The second reason is coupling. `pysail` and `pyspark-client` are one number: the
server embeds CPython and runs the client's UDF protocol. PyPI metadata for
`pysail==0.8.0` declares `pyspark-client==4.3.0` in its `test` extra, so **0.8.0
means 4.3.0**, which means Spark 4.3 semantics.

### 2.2 The pins that move together

| File | From | To |
|---|---|---|
| `pyproject.toml` `sail`, `sail-delta` | `pysail==0.7.1` | `pysail==0.8.0` |
| `pyproject.toml` `spark-client` | `pyspark-client==4.2.0` | `pyspark-client==4.3.0` |
| `examples/medallion-*/pyproject.toml` (4 files) | `pyspark-client==4.2.0` | `4.3.0` |
| 9 × `uv.lock` | resolved | `uv lock` |
| `scripts/image_tags.py` | derived | no edit — it reads the pins |
| `docs/20-lakesail-engine.md`, `docs/01-quickstart.md`, `docs/42` | "0.7.0/0.7.1" | 0.8.0 / Spark 4.3, with the measured evidence |

`scripts/fetch_connect_client_jars.py` pins the **JVM** client at 4.1.2 with a
written rationale about Sail 0.7.1. That file is a separate compatibility witness;
re-measure it against 0.8.0 rather than bumping it by reflex, and say in its
docstring which server it was measured against.

### 2.3 Breaking changes that reach this tree

From the 0.8.0 changelog, filtered to what we actually touch:

1. **`system.session.sessions`** now stores a server-generated UUID in
   `session_id` and adds `client_session_id`. Any query, doc or test that reads
   `session_id` expecting the client's value changes meaning silently.
2. **Telemetry configuration** moved from `telemetry.export_traces` /
   `export_metrics` / `export_logs` / `exporter.system.enabled` to per-exporter
   `telemetry.exporter.otlp.signals` and `telemetry.exporter.system.signals`. A
   removed key is the quiet kind of failure: nothing errors, the signal stops.
3. **Parquet options removed**: `parquet.write_batch_size`, `parquet.encoding`,
   `parquet.allow_single_file_parallelism`,
   `parquet.maximum_parallel_row_group_writers`,
   `parquet.maximum_buffered_record_batches_per_stream`, and the matching data
   source options. Any session conf we set or serve is now invalid.
4. **Most Python tests are no longer in the release package.** Anything importing
   `pysail.test…` breaks on install, not on import of the server.
5. **Optimizer defaults changed** — cost-based join reordering and window top-N are
   on by default. This is the highest-risk item for our golden data and for
   `docs/engine-matrix.md`: plans change, row order can change, and a silently
   wrong aggregate is exactly the failure class above. Treat any diff as a finding
   to explain, not as noise to regenerate.
6. **Spark 4.3 function catalog alignment** — `SHOW FUNCTIONS`, `DESCRIBE`, and
   expression coercion can differ; the notes in `e2e/conformance/probes.py` and
   `e2e/conformance/live.py` about 0.7.1 behaviours must be re-measured.

### 2.4 Order of work

Each step is a commit, and each has a stopping condition. Do not batch them: the
whole point is to know which change turned something red.

**Step 0 — baseline, before touching a pin.** Run `e2e/sail` on 0.7.1 and record
the aggregate-fidelity line. A baseline that was already red makes every later
comparison worthless.

**Step 1 — pins only.** `pysail==0.8.0`, `pyspark-client==4.3.0`, the four example
manifests, `uv lock` in all nine lockfiles. No source edits. Stop if resolution
fails: that is a dependency-environment problem, not an engine one.

**Step 2 — the correctness gate.** `e2e/sail`, which is bare Sail with no
`delta_ops`, so native engine behaviour cannot be supplied by delta-rs. Required:
`count() == collect() == <baseline>` on the aggregate-fidelity probe, Delta write,
append, `versionAsOf`, and `MERGE INTO` still passing. **Stop on any wrong number.**
A failure here does not get worked around; it gets pinned back to 0.7.1 and reported
upstream with the probe attached.

**Step 3 — session and configuration surfaces.** Audit and fix, in this order:
`system.session.sessions` consumers → telemetry keys → removed Parquet options →
any `pysail.test` import. Grep for each string rather than trusting the changelog
list to be complete; the changelog names the interface, not our call sites.

**Step 4 — the delta-rs boundary.** `python/spark_agent/delta_ops.py` carries a
"MEASURED AGAIN ON pysail 0.7.1" note about a MERGE/schema shape. Re-run that
measurement. If 0.8.0 plans it correctly, the intercept may now be removable — and
removing it is a separate change with its own evidence, not a tidy-up.

**Step 5 — engine matrix and conformance.** Regenerate `docs/engine-matrix.md` and
diff it. Every changed cell is either a capability Sail gained, which is good news
to write down, or a regression, which stops the upgrade. Then `conformance (sail)`,
`conformance (jvm)` and `conformance (warehouse)`: the JVM leg is the oracle, so a
sail-only divergence is the finding.

**Step 6 — the notebook path.** `livy-native`, then one medallion pair (Sail +
delta-rs against JVM). This is where a Spark 4.3 client/server mismatch would show
up as a UDF or `createDataFrame` failure rather than as a wrong number.

**Step 7 — docs and release notes.** Update the pin prose and the "Why Do I Need"
comments so the next reader is not told 0.7.1 is current. Write the release note
around what was measured, including the aggregate-fidelity number and the engine
matrix diff.

### 2.5 Rollback

One revert of Step 1 plus the lockfiles returns the stack to 0.7.1, because every
other step is either a source fix that stands on its own or a regenerated artifact.
That is the reason Step 1 is pins-only: a rollback that also has to unpick source
edits is a rollback nobody performs under pressure.

### 2.6 What would stop the upgrade

- The aggregate-fidelity probe returning anything other than the baseline. Same
  class of defect as 0.7.2; no workaround is acceptable.
- A conformance divergence with no JVM explanation.
- A `system.session.sessions` consumer we cannot re-key without changing a public
  response shape.
- A removed Parquet option that is load-bearing for a documented workflow.

Anything else is a fix, not a blocker.

## 3. Sequence

Land the CI repair first. It is four small, independent fixes with their own
evidence, and it takes `main` from "green today" to "green and unable to be
surprised by the next actions bump". Then run the Sail upgrade against a green
baseline, so the only red in the next week is the engine's.

## 4. Result, 2026-12-16: the upgrade stops at step 2

`pysail 0.8.0` returns the same wrong `count()` that held 0.7.2. The pins stay at
`pysail 0.7.1` / `pyspark-client 4.2.0`. Steps 3 to 7 were not run.

| Step | Run | Result |
|---|---|---|
| 0 | `e2e/sail` on 0.7.1 + 4.2.0 | passes, `count() == collect() == 88` |
| 1 | pins to 0.8.0 + 4.3.0, five lockfiles | resolves (the table in §2.2 says nine; five carry these packages) |
| 2 | `e2e/sail` on 0.8.0 + 4.3.0 | **fails**: `count() said 4, the frame has 88 rows` |

`scripts/probe_sail_count.py` reproduces it with no docker and no emulator:

| pysail | client | control | minimal (3 rows) | consumer (88 rows) |
|---|---|---|---|---|
| 0.7.1 | 4.2.0 | 3 | 3 | 88 |
| 0.7.2 | 4.2.0 | 3 | **1** | **4** |
| 0.7.3 | 4.2.0 | 3 | **1** | **4** |
| 0.8.0 | 4.3.0 | 3 | **1** | **4** |

The smallest shape found:

```sql
WITH cal AS (SELECT * FROM VALUES (1),(2),(3) AS c(day)),
     r   AS (SELECT * FROM VALUES ('a',1),('a',2) AS r(k,q)),
     x   AS (SELECT day, k FROM cal CROSS JOIN (SELECT DISTINCT k FROM r)),
     e   AS (SELECT day, k, 1 AS m FROM x GROUP BY day, k)
SELECT count(*) FROM e JOIN r ON e.k = r.k AND e.m = r.q   -- 1; the join has 3 rows
```

`EXPLAIN` on 0.8.0, for the consumer shape, plans the last inner join as
`HashJoinExec: join_type=RightSemi` with `projection=[]`, so the count is the 4
matched `rates` rows rather than the 88 matches. A semi join is only that inner
join's equal if the other side is unique on the join keys, and it is not. That
the `DISTINCT`'s uniqueness on `k` survives the cross join is a reading of the
plan shape, not something measured in the source.

Dependabot is now told to skip 0.7.2, 0.7.3 and 0.8.0 of `pysail`, and minor
and major bumps of `pyspark-client`. A later release still arrives as a pull
request.

**To do, and it needs a person:** report this to `lakehq/sail` with the SQL
above. A search of its issues for wrong counts found no existing report.

