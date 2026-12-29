#!/usr/bin/env python3
import argparse
import base64
import json
import os
import secrets
import subprocess
import tarfile
import tempfile
import time
import zlib
from contextlib import contextmanager
from http.client import HTTPConnection

ACCESS = secrets.token_hex(10)
SECRET = secrets.token_hex(20)
OBJECT = secrets.token_bytes(512)
PRIVATE = secrets.token_bytes(256)
OBJECTS = (("/object", OBJECT, "public-read"), ("/private", PRIVATE, "private"))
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


def verify_object(port, path, content, acl, etag):
    data, headers = request(port, "GET", path)
    checksum = base64.b64encode(zlib.crc32(content).to_bytes(4, "big")).decode("ascii")
    if not etag or data != content or headers.get("ETag") != etag:
        raise RuntimeError(f"{path} bytes or ETag mismatch")
    if headers.get("x-amz-checksum-crc32") != checksum:
        raise RuntimeError(f"{path} CRC32 mismatch")
    if headers.get("x-amz-meta-origin") != "drill":
        raise RuntimeError(f"{path} metadata mismatch")
    # Effective permissions alone cannot distinguish a lost override from the default.
    policy, _ = request(port, "GET", path + "?acl")
    if headers.get("acl") != acl or json.loads(policy)["canned"] != acl:
        raise RuntimeError(f"{path} ACL mismatch")


def seed(port):
    request(port, "PUT")
    etags = {}
    for path, content, acl in OBJECTS:
        _, headers = request(port, "PUT", path, content,
                             {"x-amz-acl": acl, "x-amz-meta-origin": "drill"})
        etags[path] = headers["ETag"]
        verify_object(port, path, content, acl, etags[path])
    data, _ = request(port, "POST", "/pending?uploads")
    upload_id = json.loads(data)["uploadId"]
    if not upload_id:
        raise RuntimeError("Missing multipart upload ID")
    path = "/pending?uploadId=" + upload_id
    _, part = request(port, "PUT", path + "&partNumber=1", PART)
    if not part.get("ETag"):
        raise RuntimeError("Missing multipart part ETag")
    return etags, path, part["ETag"]


def verify(port, etags, path, part_etag):
    for name, content, acl in OBJECTS:
        verify_object(port, name, content, acl, etags[name])
    body = json.dumps({"parts": [{"partNumber": 1, "etag": part_etag}]})
    request(port, "POST", path, body, {"Content-Type": "application/json"})
    if request(port, "GET", "/pending")[0] != PART:
        raise RuntimeError("Restored multipart mismatch")


def verify_backup(backup):
    backup.seek(0)
    required = {"data/users.db", "data/logs.db"}
    for path, _, _ in OBJECTS:
        required.update({"objects/drill" + path, "objects/drill" + path + ".meta"})
    with tarfile.open(fileobj=backup, mode="r:") as archive:
        for file in archive:
            if file.isfile():
                required.discard(file.name.removeprefix("./"))
                if (file.uid, file.gid) != (65532, 65532):
                    raise RuntimeError("Archive lost service ownership")
    if required:
        raise RuntimeError(f"Incomplete backup, missing {sorted(required)}")


def drill(image, from_image=None):
    key = secrets.token_hex(16)
    with tempfile.TemporaryFile(buffering=0) as backup:
        with instance(image if from_image is None else from_image, key) as (cid, port):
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
        with instance(image, key, backup) as (cid, port):
            docker("exec", cid, "/ByteBucket", "healthcheck")
            verify(port, *fixture)
    print("PASS: offline restore, health check, wrong key rejection, credentials, bytes, ETag, CRC32, "
          "metadata, private and public-read ACLs, multipart")


def main(argv=None):
    parser = argparse.ArgumentParser()
    parser.add_argument("image")
    parser.add_argument("--from-image", help="local source image for an offline upgrade drill")
    args = parser.parse_args(argv)
    for image in (args.image, args.from_image):
        if image is not None and (not image.strip() or image.startswith("-")):
            parser.error("expected a local Docker image reference")
    drill(args.image, args.from_image)


if __name__ == "__main__":
    main()
