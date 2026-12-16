#!/usr/bin/env python3
"""Does Sail's count() still disagree with its own rows? Run this before a bump.

    uv run --no-project --python 3.12 --with "pysail==<version>" \\
      --with "pyspark-client==<client>" python scripts/probe_sail_count.py

Or point it at a server that is already running:

    SPARK_REMOTE=sc://127.0.0.1:50051 python scripts/probe_sail_count.py

This is the defect that holds `pysail` at 0.7.1. On 0.7.2, 0.7.3 and 0.8.0 the
final inner join is planned as a RightSemi join when only `count` is asked for,
so `count(*)` counts the matched build rows instead of the matches. `collect()`
of the same query is right, so nothing about the DataFrame looks wrong.

The smallest shape that shows it is a GROUP BY over `a CROSS JOIN (SELECT
DISTINCT k ...)`, joined back on k and a second column. The plan shape suggests,
and nothing here proves, that the DISTINCT's uniqueness on k survives the cross
join that destroys it.

`e2e/sail/driver.py` is the GATE: it asserts the same property inside the stack.
This script is the reproducer: no docker, no emulator, small enough to paste
into an upstream report.

Exit status: 0 every count matched, 1 a count was wrong, 2 inconclusive (the
control failed, so the run says nothing about the defect).
"""
import os
import sys

_SMALL = (
    "WITH cal AS (SELECT * FROM VALUES (1),(2),(3) AS c(day)), "
    "r AS (SELECT * FROM VALUES ('a',1),('a',2) AS r(k,q)), "
)

# (name, expected rows, query with `{}` where the select list goes). The first
# is the CONTROL: same GROUP BY and join, without the DISTINCT under a cross join.
SHAPES = (
    (
        "control: group by, join", 3,
        _SMALL + "x AS (SELECT * FROM VALUES (1,'a'),(2,'a'),(3,'a') AS x(day,k)), "
        "e AS (SELECT day, k, 1 AS m FROM x GROUP BY day, k) "
        "SELECT {} FROM e JOIN r ON e.k = r.k AND e.m = r.q",
    ),
    (
        "minimal: group by over cross join of distinct", 3,
        _SMALL + "x AS (SELECT day, k FROM cal CROSS JOIN (SELECT DISTINCT k FROM r)), "
        "e AS (SELECT day, k, 1 AS m FROM x GROUP BY day, k) "
        "SELECT {} FROM e JOIN r ON e.k = r.k AND e.m = r.q",
    ),
    (
        "consumer: dense daily rates", 88,
        "WITH cal AS (SELECT id + 1 AS day FROM range(45)), "
        "rates AS (SELECT * FROM VALUES (1,'a'),(2,'a'),(3,'b'),(4,'b') AS t(q, ccy)), "
        "quoted AS (SELECT d.day, d.ccy, max(p.q) AS quoted_on "
        "FROM (SELECT * FROM cal CROSS JOIN (SELECT DISTINCT ccy FROM rates)) d "
        "JOIN rates p ON d.ccy = p.ccy AND p.q <= d.day GROUP BY d.day, d.ccy) "
        "SELECT {} FROM quoted e JOIN rates q ON e.ccy = q.ccy AND e.quoted_on = q.q",
    ),
)


def measure(spark):
    """[(name, expected, rows collected, count claimed)] for every shape."""
    results = []
    for name, expected, query in SHAPES:
        rows = len(spark.sql(query.format("e.*")).collect())
        claimed = spark.sql(query.format("count(*)")).collect()[0][0]
        results.append((name, expected, rows, claimed))
    return results


def verdict(results):
    """(exit status, report lines). results[0] is the control."""
    lines = [
        f"  {name:<48} expected={expected} rows={rows} count={claimed}"
        for name, expected, rows, claimed in results
    ]
    wrong = [name for name, expected, rows, claimed in results
             if rows != expected or claimed != expected]
    if results[0][0] in wrong:
        lines.append("INCONCLUSIVE: the control failed, so this run says nothing about the defect.")
        return 2, lines
    if wrong:
        lines.append(f"WRONG COUNT in {len(wrong)} shape(s): keep the pysail hold.")
        return 1, lines
    lines.append("every count() matched its rows: this defect does not block the version under test.")
    return 0, lines


def connect(remote):
    """A session on `remote`, or on a server started in this process."""
    server = None
    if not remote:
        from pysail.spark import SparkConnectServer
        server = SparkConnectServer(ip="127.0.0.1", port=0)
        server.start()
        remote = f"sc://127.0.0.1:{server.listening_address[1]}"
    from pyspark.sql import SparkSession
    return SparkSession.builder.remote(remote).getOrCreate(), server


def main():
    spark, server = connect(os.environ.get("SPARK_REMOTE"))
    try:
        status, lines = verdict(measure(spark))
    finally:
        spark.stop()
        if server is not None:
            server.stop()
    print("\n".join(lines))
    return status


if __name__ == "__main__":
    sys.exit(main())
