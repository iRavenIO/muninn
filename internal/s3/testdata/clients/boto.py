import os

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

s3 = boto3.client("s3", endpoint_url=os.environ["ENDPOINT"], config=Config(s3={"addressing_style": "path"}))


def refused(code, call, **args):
    try:
        call(Bucket="me", **args)
    except ClientError as e:
        assert e.response["Error"]["Code"] == code, e.response
    else:
        raise AssertionError(f"not refused: {args}")


key = "boto/a folder/ünï+=&.txt"
tag = s3.put_object(Bucket="me", Key=key, Body=b"hello world", ContentType="text/plain", Metadata={"one": "two  words"})["ETag"]
got = s3.get_object(Bucket="me", Key=key)
assert got["Body"].read() == b"hello world" and got["ContentType"] == "text/plain" and got["Metadata"] == {"one": "two  words"}, got
assert got["ETag"] == tag and s3.head_object(Bucket="me", Key=key)["ContentLength"] == 11
assert s3.get_object(Bucket="me", Key=key, Range="bytes=6-", IfMatch=tag)["Body"].read() == b"world"
s3.put_object(Bucket="me", Key="boto/lock", Body=b"1", IfNoneMatch="*", ChecksumAlgorithm="SHA256")
refused("PreconditionFailed", s3.put_object, Key="boto/lock", Body=b"2", IfNoneMatch="*")
refused("NoSuchKey", s3.get_object, Key="boto/none")
for n in range(5):
    s3.put_object(Bucket="me", Key=f"boto/many/{n}", Body=b"x" * 70_000)
pages = s3.get_paginator("list_objects_v2").paginate(Bucket="me", Prefix="boto/", PaginationConfig={"PageSize": 2})
keys = [o["Key"] for page in pages for o in page.get("Contents", [])]
assert keys == [key, "boto/lock"] + [f"boto/many/{n}" for n in range(5)], keys
level = s3.list_objects_v2(Bucket="me", Prefix="boto/", Delimiter="/")
assert [p["Prefix"] for p in level["CommonPrefixes"]] == ["boto/a folder/", "boto/many/"], level
with open("large", "wb") as f:
    f.write(os.urandom(200_000_000))
s3.upload_file("large", "me", "boto/many/large")
s3.download_file("me", "boto/many/large", "back")
with open("large", "rb") as f, open("back", "rb") as g:
    assert f.read() == g.read()
assert s3.list_objects_v2(Bucket="me", Prefix="boto/many/large")["Contents"][0]["Size"] == 200_000_000
keys.append("boto/many/large")
upload = s3.create_multipart_upload(Bucket="me", Key="boto/never")["UploadId"]
s3.upload_part(Bucket="me", Key="boto/never", UploadId=upload, PartNumber=1, Body=b"x")
assert s3.list_parts(Bucket="me", Key="boto/never", UploadId=upload)["Parts"][0]["Size"] == 1
assert [u["Key"] for u in s3.list_multipart_uploads(Bucket="me")["Uploads"]] == ["boto/never"]
s3.abort_multipart_upload(Bucket="me", Key="boto/never", UploadId=upload)
assert "Uploads" not in s3.list_multipart_uploads(Bucket="me")
rules = [{"ID": "tmp", "Status": "Enabled", "Filter": {"Prefix": "tmp/"}, "Expiration": {"Days": 2}}]
s3.put_bucket_lifecycle_configuration(Bucket="me", LifecycleConfiguration={"Rules": rules})
assert s3.get_bucket_lifecycle_configuration(Bucket="me")["Rules"] == rules
s3.delete_bucket_lifecycle(Bucket="me")
for k in keys:
    s3.delete_object(Bucket="me", Key=k)
assert s3.list_objects_v2(Bucket="me", Prefix="boto/")["KeyCount"] == 0
