"""The contracts of Skein for SQL and for vectors, with the service behind them.

It needs MUNINN_ADDRESS, and MUNINN_CREDENTIAL: a file with a credential."""

import itertools
import json
import os

import pytest
from skein.sdk.driver import DriverError
from skein.testing import driver_for_test
from skein_drivers_odin.sql import OdinSql
from skein_drivers_odin.vectors import OdinVectors
from skein_drivers_sql.testing import Database, Statements, sql_contract

SETTINGS = {
    "base_url": os.environ["MUNINN_ADDRESS"],
    "credential_file": os.environ["MUNINN_CREDENTIAL"],
}
STATEMENTS = Statements(
    create="CREATE TABLE skein_test (id INTEGER PRIMARY KEY, name TEXT)",
    insert="INSERT INTO skein_test (id, name) VALUES (?, ?)",
    named=None,
    select="SELECT id, name FROM skein_test ORDER BY id",
    refused=("DELETE FROM skein_test", "UPDATE skein_test SET name = 'x'"),
    two=("SELECT 1; DELETE FROM skein_test",),
    duplicate="SELECT 1 AS a, 2 AS a",
    types={
        "SELECT 1 AS v": 1,
        "SELECT 1.5 AS v": 1.5,
        "SELECT NULL AS v": None,
        "SELECT x'00ff' AS v": "AP8=",
        "SELECT 9007199254740993 AS v": "9007199254740993",
    },
    million=None,
    broken="SELEC 1",
    makes=("CREATE TABLE another (id INTEGER)", "SELECT * FROM another"),
)
numbers = itertools.count()


def sql(root, file, **more):
    return driver_for_test(OdinSql, root, {**SETTINGS, "file": file, "create": True, **more})


def database(root):
    file = f"contract/{next(numbers)}.db"
    sql(root, file).execute("CREATE TABLE made (id INTEGER)")
    return Database(
        driver=lambda: sql(root, file),
        statements=STATEMENTS,
        lose_after_statement="each change is one request",
        lose_at_commit="each change is one request",
    )


TestSql = sql_contract(make=database)


def test_two_that_write_to_one_file(tmp_path):
    one, two = (sql(tmp_path, "contract/two.db") for _ in range(2))
    one.execute(STATEMENTS.create)
    for number in range(4):
        assert (one, two)[number % 2].execute(STATEMENTS.insert, [number, "a"]) == 1
    assert len(one.query(STATEMENTS.select).rows) == 4


def test_a_file_that_is_not_there(tmp_path):
    with pytest.raises(DriverError, match="file_not_found"):
        sql(tmp_path, "contract/none.db", create=False).execute(STATEMENTS.create)


def test_many_rows_in_one_value_and_an_answer_that_is_cut(tmp_path):
    many = sql(tmp_path, "contract/many.db")
    many.execute(STATEMENTS.create)
    text = "INSERT INTO skein_test SELECT value ->> 0, value ->> 1 FROM json_each(?)"
    assert many.execute(text, [json.dumps([[id, "a"] for id in range(10_001)])]) == 10_001
    found = many.query(STATEMENTS.select)
    assert (len(found.rows), found.truncated) == (10_000, True)
    with pytest.raises(DriverError, match="has more"):
        many.rows(STATEMENTS.select)
    assert many.query("SELECT typeof(?) AS t", [b"a"]).rows == [{"t": "blob"}]


@pytest.mark.parametrize("metric", ["l2", "cosine", "dot"])
def test_vectors(tmp_path, metric):
    vectors = driver_for_test(OdinVectors, tmp_path, {**SETTINGS, "metric": metric})
    with pytest.raises(DriverError, match="no collection"):
        vectors.count("contract", metric)
    given = [[1.0, 0.0], [0.5, 0.5], [0.0, 1.0]]
    vectors.upsert("contract", metric, ["a", "b", "c"], given, [{"n": 1}, {"n": 2}, {"n": 1}])
    near = vectors.query("contract", metric, [1.0, 0.0], k=2)
    assert [(hit.id, hit.metadata) for hit in near] == [("a", {"n": 1}), ("b", {"n": 2})]
    only = vectors.query("contract", metric, [1.0, 0.0], where={"n": 1})
    assert [hit.id for hit in only] == ["a", "c"]
    vectors.upsert("contract", metric, ["a"], [[0.0, 1.0]])
    vectors.delete("contract", metric, ["b", "not there"])
    assert vectors.count("contract", metric) == 2
    assert vectors.query("contract", metric, [1.0, 0.0])[0].metadata == {}
    with pytest.raises(DriverError, match="dimension_mismatch"):
        vectors.query("contract", metric, [1.0])


def test_more_vectors_than_one_request_takes(tmp_path):
    vectors = driver_for_test(OdinVectors, tmp_path, SETTINGS)
    ids = [str(number) for number in range(501)]
    vectors.upsert("contract", "many", ids, [[1.0, float(number)] for number in range(501)])
    assert vectors.count("contract", "many") == 501
    vectors.delete("contract", "many", ids)
    assert vectors.count("contract", "many") == 0
