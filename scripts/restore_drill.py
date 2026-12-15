#!/usr/bin/env python3
import argparse
import json
import os
import secrets
import subprocess
import tarfile
import tempfile
import time
from contextlib import contextmanager
from http.client import HTTPConnection

ACCESS = secrets.token_hex(10)
SECRET = secrets.token_hex(20)
OBJECT = secrets.token_bytes(512)
PART = secrets.token_bytes(1024)
BUCKET = "/api/s3/drill"


def docker(*args, stdout=subprocess.PIPE, **kwargs):
    return subprocess.run(
        ["docker", *args], check=True, timeout=60, stdout=stdout, **kwargs
    ).stdout


@contextmanager
def instance(image, key, backup=None):
    env = {"ENCRYPTION_KEY": key}
    if backup is None:
        env.update(ACCESS_KEY_ID=ACCESS, SECRET_ACCESS_KEY=SECRET)
    flags = [item for name in env for item in ("-e", name)]
    cid = docker("create", "--pull=never", "-p", "127.0.0.1::9001", *flags, image,
                 env={**os.environ, **env}).decode().strip()
    try:
        if backup is not None:
            backup.seek(0)
            docker("cp", "-a", "-", cid + ":/data", stdin=backup)
        docker("start", cid)
        port = int(docker("port", cid, "9001/tcp").rsplit(b":", 1)[1])
        wait_ready(port)
        yield cid, port
    finally:
        docker("rm", "-fv", cid)


def wait_ready(port):
    for _ in range(50):
        conn = HTTPConnection("127.0.0.1", port, timeout=1)
        try:
            conn.request("GET", "/health")
            if conn.getresponse().status == 200:
                return
        except OSError:
            pass
        finally:
            conn.close()
        time.sleep(0.1)
    raise RuntimeError("Container failed to become healthy")


def request(port, method, path="", body=b"", headers=None, expected=200):
    auth = {"X-Admin-AccessKey": ACCESS, "X-Admin-Secret": SECRET}
    conn = HTTPConnection("127.0.0.1", port, timeout=5)
    try:
        conn.request(method, BUCKET + path, body, {**auth, **(headers or {})})
        response = conn.getresponse()
        data = response.read(65536)
        if response.status != expected:
            raise RuntimeError(f"{method} {path} got {response.status}, expected {expected}")
        return data, response.headers
    finally:
        conn.close()


def seed(port):
    request(port, "PUT")
    _, obj = request(port, "PUT", "/object", OBJECT,
                     {"x-amz-acl": "public-read", "x-amz-meta-origin": "drill"})
    data, _ = request(port, "POST", "/pending?uploads")
    path = "/pending?uploadId=" + json.loads(data)["uploadId"]
    _, part = request(port, "PUT", path + "&partNumber=1", PART)
    return obj["ETag"], path, part["ETag"]


def verify(port, etag, path, part_etag):
    data, headers = request(port, "GET", "/object")
    if data != OBJECT or headers["ETag"] != etag or not etag:
        raise RuntimeError("Restored object mismatch")
    if headers["x-amz-meta-origin"] != "drill":
        raise RuntimeError("Restored metadata mismatch")
    acl, _ = request(port, "GET", "/object?acl")
    if json.loads(acl)["canned"] != "public-read":
        raise RuntimeError("Restored ACL mismatch")
    body = json.dumps({"parts": [{"partNumber": 1, "etag": part_etag}]})
    request(port, "POST", path, body, {"Content-Type": "application/json"})
    if request(port, "GET", "/pending")[0] != PART:
        raise RuntimeError("Restored multipart mismatch")


def verify_backup(backup):
    backup.seek(0)
    required = {"data/users.db", "data/logs.db", "objects/drill/object", "objects/drill/object.meta"}
    with tarfile.open(fileobj=backup, mode="r:") as archive:
        for file in archive:
            if file.isfile():
                required.discard(file.name.removeprefix("./"))
                if (file.uid, file.gid) != (65532, 65532):
                    raise RuntimeError("Archive lost service ownership")
    if required:
        raise RuntimeError(f"Incomplete backup, missing {sorted(required)}")


def drill(image):
    key = secrets.token_hex(16)
    with tempfile.TemporaryFile(buffering=0) as backup:
        with instance(image, key) as (cid, port):
            fixture = seed(port)
            docker("stop", cid)
            if docker("inspect", "-f", "{{.State.ExitCode}}", cid).strip() != b"0":
                raise RuntimeError("Unclean shutdown")
            docker("cp", "-a", cid + ":/data/.", "-", stdout=backup)
        verify_backup(backup)
        with instance(image, secrets.token_hex(16), backup) as (_, port):
            error, _ = request(port, "GET", "/object", expected=500)
            if json.loads(error)["error"] != "Error decrypting secret":
                raise RuntimeError("Wrong key did not cause a decryption failure")
        with instance(image, key, backup) as (_, port):
            verify(port, *fixture)
    print("PASS: offline restore, wrong key rejection, credentials, bytes, ETag, metadata, ACL, multipart")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("image")
    drill(parser.parse_args().image)
