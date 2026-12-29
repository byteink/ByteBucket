import datetime as dt
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from scripts import verify_update as gate


def packages(target, kind):
    return {"Target": target, "Type": kind, "Packages": [{"Name": "test"}]}


def locks():
    return {"ArtifactType": "filesystem", "Results": [
        packages("go.mod", "gomod"), packages("web/package-lock.json", "npm"),
        packages("e2e/package-lock.json", "npm")
    ]}


def image():
    config = {"User": "65532:65532", "Entrypoint": ["/ByteBucket"],
              "Healthcheck": {"Test": ["CMD", "/ByteBucket", "healthcheck"]}}
    return {"ArtifactType": "container_image", "Metadata": {"ImageConfig": {"config": config}},
            "Results": [packages("ByteBucket", "gobinary"),
                        {"Target": "/input/app.tar", "Type": "dockerfile",
                         "MisconfSummary": {"Successes": 27, "Failures": 0}}]}


class Policy(unittest.TestCase):
    def test_reports(self):
        gate.check_locks(locks())
        gate.check_image(image())

    def test_inventory_required(self):
        for index in range(3):
            report = locks()
            report["Results"][index]["Packages"] = []
            with self.assertRaises(ValueError):
                gate.check_locks(report)
        report = locks()
        report["Results"].pop()
        with self.assertRaises(ValueError):
            gate.check_locks(report)
        for index in range(2):
            report = image()
            report["Results"].pop(index)
            with self.assertRaises(ValueError):
                gate.check_image(report)

    def test_image_policy(self):
        for name, value in [("User", "0"), ("Entrypoint", ["sh"]), ("Healthcheck", {})]:
            report = image()
            report["Metadata"]["ImageConfig"]["config"][name] = value
            with self.assertRaises(ValueError):
                gate.check_image(report)
        for changes in [{"MisconfSummary": {}}, {"MisconfSummary": {"Successes": 1, "Failures": 1}},
                        {"Misconfigurations": [{"ID": "TEST", "Severity": "LOW"}]},
                        {"Misconfigurations": [{"ID": "TEST", "Severity": "CRITICAL"}]}]:
            report = image()
            report["Results"][-1].update(changes)
            with self.assertRaises(ValueError):
                gate.check_image(report)

    def test_even_low_unfixed_and_secrets_block(self):
        for report, check in [(locks(), gate.check_locks), (image(), gate.check_image)]:
            report["Results"][0]["Vulnerabilities"] = [{"VulnerabilityID": "TEST", "Severity": "LOW"}]
            with self.assertRaisesRegex(ValueError, "TEST"):
                check(report)
            report["Results"].append({"Target": "other", "Secrets": [{"Match": "sensitive"}]})
            del report["Results"][0]["Vulnerabilities"]
            with self.assertRaises(ValueError) as exc:
                check(report)
            self.assertNotIn("sensitive", str(exc.exception))

    def test_database_freshness(self):
        now = dt.datetime.now(dt.timezone.utc)
        for start, end, ok in [(-1, 1, True), (-2, -1, False), (1, 2, False), (-72, 1, False)]:
            data = {"UpdatedAt": (now + dt.timedelta(hours=start)).isoformat(),
                    "NextUpdate": (now + dt.timedelta(hours=end)).isoformat()}
            if ok:
                gate.check_fresh(data)
            else:
                with self.assertRaises(ValueError):
                    gate.check_fresh(data)

    def test_offline_scans(self):
        for mode, report in [("fs", locks()), ("image", image())]:
            with patch.object(gate, "docker", return_value=json.dumps(report)) as docker:
                self.assertEqual(gate.scan(mode, Path("/fixture")), report)
                args = docker.call_args.args
                self.assertIn("--network=none", args)
                self.assertIn("/fixture:/input:ro", args)
                self.assertFalse(any("docker.sock" in a for a in args))
                self.assertNotIn("--ignore-unfixed", args)
                self.assertIn("--include-dev-deps" if mode == "fs" else "--image-config-scanners", args)

    def test_run_and_cleanup(self):
        for restore, fail in [(True, False), (False, False), (True, True)]:
            with patch.object(gate, "docker", return_value="sha256:built\n") as docker, \
                    patch.object(gate, "refresh"), patch.object(gate, "scan") as scan, \
                    patch.object(gate.restore_drill, "drill") as drill, patch("builtins.print"):
                scan.side_effect = [locks(), image() if not fail else ValueError("scan failed")]
                if fail:
                    with self.assertRaisesRegex(ValueError, "scan failed"):
                        gate.verify(restore)
                else:
                    gate.verify(restore)
                self.assertEqual(docker.call_args.args[:2], ("image", "rm"))
                self.assertEqual(drill.call_count, 2 if restore and not fail else 0)
                if drill.called:
                    self.assertEqual(drill.call_args_list[0].args, ("sha256:built",))
                    self.assertEqual(drill.call_args_list[1].args, ("sha256:built", gate.RELEASE))
                for call in scan.call_args_list:
                    self.assertFalse(call.args[1].exists())

    def test_missing_healthcheck(self):
        report = image()
        del report["Metadata"]["ImageConfig"]["config"]["Healthcheck"]
        with self.assertRaises(ValueError):
            gate.check_image(report)

    def test_fallback_is_an_error(self):
        with patch.object(gate.subprocess, "run") as run, self.assertRaises(RuntimeError):
            run.return_value.returncode = 0
            run.return_value.stderr = "date\tERROR\tFalling back to embedded checks"
            gate.docker("run", "--rm", gate.TRIVY)

    def test_refresh(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(gate, "CACHE_DIR", Path(tmp)), \
                patch.object(gate, "docker") as docker, patch.object(gate, "check_fresh") as verify:
            (Path(tmp) / "db").mkdir()
            (Path(tmp) / "db/metadata.json").write_text('{"Version": 2}')
            gate.refresh()
            verify.assert_called_once_with({"Version": 2})
            self.assertIn("--download-db-only", docker.call_args_list[0].args)
            self.assertIn("config", docker.call_args_list[1].args)

    def test_unexpected_inventory(self):
        with self.assertRaisesRegex(ValueError, "report type"):
            gate.check_locks(image())

    def test_docker_errors_are_fatal(self):
        with patch.object(gate.subprocess, "run") as run, patch.object(gate.sys.stderr, "write"):
            run.return_value = gate.subprocess.CompletedProcess(["docker"], 1, stderr="failed")
            with self.assertRaises(gate.subprocess.CalledProcessError):
                gate.docker("version")
            run.return_value = gate.subprocess.CompletedProcess(["docker"], 0, stderr="date\tWARN\tfallback")
            with self.assertRaises(RuntimeError):
                gate.docker("version")
            run.return_value = gate.subprocess.CompletedProcess(["docker"], 0, stdout="ok", stderr="")
            self.assertEqual(gate.docker("version"), "ok")

    def test_advisory_stops_before_build(self):
        with patch.object(gate, "refresh"), patch.object(gate, "docker") as docker, \
                patch.object(gate, "scan", return_value=locks() | {"Results": []}), \
                self.assertRaises(ValueError):
            gate.verify(True)
        docker.assert_not_called()
