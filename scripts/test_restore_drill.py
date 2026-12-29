import io
import json
import tarfile
import unittest
from unittest.mock import patch

from scripts import restore_drill as drill


class RestoreDrillTests(unittest.TestCase):
    def test_cli_image_order(self):
        for args, source in [(["candidate"], "candidate"),
                             (["--from-image", "release", "candidate"], "release")]:
            with self.subTest(source=source), patch.object(drill, "docker") as docker, \
                    patch.object(drill, "wait_ready"), patch.object(drill, "verify_backup"), \
                    patch.object(drill, "seed", return_value=("tags", "path", "part")), \
                    patch.object(drill, "verify") as verify, patch("builtins.print"), \
                    patch.object(drill, "request", return_value=(
                        b'{"error":"Error decrypting secret"}', {})) as request:
                docker.side_effect = lambda op, *a, **kw: b"127.0.0.1:1234" if op == "port" else b"0"
                drill.main(args)
                calls = [c for c in docker.call_args_list if c.args[0] == "create"]
                self.assertEqual([c.args[-1] for c in calls], [source, "candidate", "candidate"])
                for call in calls:
                    self.assertIn("--pull=never", call.args)
                    self.assertIn("127.0.0.1::9001", call.args)
                self.assertIn("ACCESS_KEY_ID", calls[0].args)
                for call in calls[1:]:
                    self.assertNotIn("ACCESS_KEY_ID", call.args)
                    self.assertNotIn("SECRET_ACCESS_KEY", call.args)
                keys = [c.kwargs["env"]["ENCRYPTION_KEY"] for c in calls]
                self.assertTrue(keys[0] == keys[2] != keys[1])
                request.assert_called_once_with(1234, "GET", "/object", expected=500)
                verify.assert_called_once_with(1234, "tags", "path", "part")
                checks = [c.args for c in docker.call_args_list if c.args[0] == "exec"]
                self.assertEqual(checks, [("exec", "0", "/ByteBucket", "healthcheck")])
                self.assertEqual(sum(c.args[0] == "rm" for c in docker.call_args_list), 3)

    def test_invalid_source_never_starts_docker(self):
        with patch.object(drill, "docker") as docker, patch("sys.stderr", io.StringIO()):
            for source in ("", " ", "-bad"):
                with self.subTest(source=source), self.assertRaises(SystemExit) as error:
                    drill.main(["candidate", "--from-image=" + source])
                self.assertEqual(error.exception.code, 2)
            docker.assert_not_called()

    def test_restore_cleanup_on_failure(self):
        with patch.object(drill, "docker", return_value=b"temporary") as docker:
            docker.side_effect = [b"temporary", RuntimeError("copy failed"), b""]
            with self.assertRaisesRegex(RuntimeError, "copy failed"):
                with drill.instance("candidate", "key", io.BytesIO()):
                    self.fail("failed restore started")
            docker.assert_called_with("rm", "-fv", "temporary")

    def test_object_integrity(self):
        data = b"123456789"
        headers = {"x-amz-checksum-crc32": "y/Q5Jg==", "ETag": "tag",
                   "x-amz-meta-origin": "drill", "acl": "private"}
        with patch.object(drill, "request") as request:
            for field in [None, *headers, "bytes", "effective ACL"]:
                with self.subTest(field=field):
                    body = data if field != "bytes" else b"changed"
                    acl = "private" if field != "effective ACL" else "public-read"
                    values = {k: v for k, v in headers.items() if k != field}
                    request.side_effect = [(body, values), (json.dumps({"canned": acl}), {})]
                    args = (1234, "/private", data, "private", "tag")
                    if field is None:
                        drill.verify_object(*args)
                    else:
                        with self.assertRaises(RuntimeError):
                            drill.verify_object(*args)

    def test_both_acls_verified_before_and_after_backup(self):
        def response(port, method, path="", *args):
            if path == "/pending?uploads":
                return b'{"uploadId":"upload"}', {}
            if path == "/pending":
                return drill.PART, {}
            return b"", {"ETag": "tag"}

        with patch.object(drill, "request", side_effect=response), \
                patch.object(drill, "verify_object") as check:
            drill.verify(2222, *drill.seed(1111))
            for port in (1111, 2222):
                check.assert_any_call(port, "/object", drill.OBJECT, "public-read", "tag")
                check.assert_any_call(port, "/private", drill.PRIVATE, "private", "tag")

    def test_multipart_fixture_requires_upload_id_and_etag(self):
        saved = (b"", {"ETag": "tag"})
        for upload_id, error in [("", "upload ID"), ("upload", "part ETag")]:
            responses = [saved, saved, saved, (json.dumps({"uploadId": upload_id}), {}), (b"", {})]
            with self.subTest(error=error), patch.object(drill, "verify_object"), \
                    patch.object(drill, "request", side_effect=responses), \
                    self.assertRaisesRegex(RuntimeError, error):
                drill.seed(1234)

    def test_multipart_requires_original_bytes(self):
        with patch.object(drill, "verify_object"), \
                patch.object(drill, "request", return_value=(b"changed", {})) as request, \
                self.assertRaisesRegex(RuntimeError, "multipart mismatch"):
            drill.verify(1234, {"/object": "tag", "/private": "tag"}, "/pending?uploadId=id", "part")
        completion = request.call_args_list[0].args
        self.assertEqual(completion[:3], (1234, "POST", "/pending?uploadId=id"))
        self.assertEqual(json.loads(completion[3]), {"parts": [{"partNumber": 1, "etag": "part"}]})

    def test_archive_requires_private_sidecar(self):
        with io.BytesIO() as backup:
            with tarfile.open(fileobj=backup, mode="w") as archive:
                for name in ("data/users.db", "data/logs.db", "objects/drill/object",
                             "objects/drill/object.meta", "objects/drill/private"):
                    info = tarfile.TarInfo(name)
                    info.uid = info.gid = 65532
                    archive.addfile(info)
            with self.assertRaisesRegex(RuntimeError, "private.meta"):
                drill.verify_backup(backup)
