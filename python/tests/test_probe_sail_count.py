"""probe_sail_count.py: the verdict, without a Sail server.

The measurement itself needs pysail; what is tested here is that a wrong number
is reported as wrong, a broken probe is not reported as a defect, and the
session and server are both released.
"""
import sys
import types

import probe_sail_count as probe


class _Frame:
    def __init__(self, rows):
        self.rows = rows

    def collect(self):
        return self.rows


class _Spark:
    """Answers each shape in order: (rows collected, count claimed)."""

    def __init__(self, answers):
        self.answers = list(answers)
        self.queries = []
        self.stopped = False

    def sql(self, query):
        self.queries.append(query)
        rows, claimed = self.answers[(len(self.queries) - 1) // 2]
        if "count(*)" in query:
            return _Frame([(claimed,)])
        return _Frame([None] * rows)

    def stop(self):
        self.stopped = True


GOOD = [(3, 3), (3, 3), (88, 88)]
# What pysail 0.7.2, 0.7.3 and 0.8.0 answered.
BAD = [(3, 3), (3, 1), (88, 4)]


def test_every_shape_is_asked_for_its_rows_and_for_its_count():
    spark = _Spark(GOOD)
    results = probe.measure(spark)
    assert [(r[2], r[3]) for r in results] == GOOD
    assert len(spark.queries) == 2 * len(probe.SHAPES)
    assert all("{}" not in q for q in spark.queries)


def test_matching_counts_pass():
    status, lines = probe.verdict(probe.measure(_Spark(GOOD)))
    assert status == 0
    assert "does not block" in lines[-1]


def test_the_measured_defect_fails():
    status, lines = probe.verdict(probe.measure(_Spark(BAD)))
    assert status == 1
    assert "WRONG COUNT in 2 shape(s)" in lines[-1]
    assert "rows=88 count=4" in lines[2]


def test_wrong_rows_fail_even_when_count_agrees_with_them():
    status, _ = probe.verdict(probe.measure(_Spark([(3, 3), (1, 1), (88, 88)])))
    assert status == 1


def test_a_failing_control_is_inconclusive_not_a_defect():
    status, lines = probe.verdict(probe.measure(_Spark([(3, 1), (3, 1), (88, 4)])))
    assert status == 2
    assert lines[-1].startswith("INCONCLUSIVE")


def _fake_modules(monkeypatch, spark, seen):
    class _Server:
        listening_address = ("127.0.0.1", 4711)

        def __init__(self, ip, port):
            seen["bound"] = (ip, port)
            seen["server"] = self
            self.started = self.stopped = False

        def start(self):
            self.started = True

        def stop(self):
            self.stopped = True

    class _Builder:
        def remote(self, url):
            seen["remote"] = url
            return self

        def getOrCreate(self):
            return spark

    session = types.SimpleNamespace(builder=_Builder())
    for name, module in {
        "pysail": types.ModuleType("pysail"),
        "pysail.spark": types.SimpleNamespace(SparkConnectServer=_Server),
        "pyspark": types.ModuleType("pyspark"),
        "pyspark.sql": types.SimpleNamespace(SparkSession=session),
    }.items():
        monkeypatch.setitem(sys.modules, name, module)


def test_main_starts_its_own_server_and_releases_it(monkeypatch, capsys):
    spark, seen = _Spark(BAD), {}
    _fake_modules(monkeypatch, spark, seen)
    monkeypatch.delenv("SPARK_REMOTE", raising=False)
    assert probe.main() == 1
    assert seen["bound"] == ("127.0.0.1", 0)
    assert seen["remote"] == "sc://127.0.0.1:4711"
    assert seen["server"].started and seen["server"].stopped
    assert spark.stopped
    assert "WRONG COUNT" in capsys.readouterr().out


def test_main_uses_a_running_server_when_told_to(monkeypatch):
    spark, seen = _Spark(GOOD), {}
    _fake_modules(monkeypatch, spark, seen)
    monkeypatch.setenv("SPARK_REMOTE", "sc://elsewhere:50051")
    assert probe.main() == 0
    assert seen == {"remote": "sc://elsewhere:50051"}
    assert spark.stopped
