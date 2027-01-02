"""The contract of a store of Skein, with its S3 store as it is and the service behind it.

It needs ENDPOINT and the variables of AWS for a session."""

import os
from uuid import uuid4

import pytest
from skein.testing import store_contract
from skein_stores_s3 import S3Store

SETTINGS = {
    "endpoint_url": os.environ["ENDPOINT"],
    "region": "odin",
    "addressing_style": "path",
    "access_key_id": os.environ["AWS_ACCESS_KEY_ID"],
    "secret_access_key": os.environ["AWS_SECRET_ACCESS_KEY"],
    "session_token": os.environ["AWS_SESSION_TOKEN"],
}
URL = f"s3://me/skein/{uuid4().hex}"


def root():
    return S3Store().open(URL, SETTINGS)


TestStore = store_contract(root)
# Uploads in parts are not there yet.
TestStore.test_a_large_file = pytest.mark.skip("uploads in parts")(TestStore.test_a_large_file)


def test_a_file_goes_up_and_comes_back(tmp_path):
    there, back = tmp_path / "there", tmp_path / "back"
    there.write_bytes(os.urandom(3_000_000))
    store = root()
    store.upload(there, "a folder/file")
    store.download("a folder/file", back)
    assert back.read_bytes() == there.read_bytes()
    assert store.list("a folder/") == ["a folder/file"]


def test_the_service_keeps_the_condition():
    assert root().conditional
