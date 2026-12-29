"""Local update policy. Check the release image before starting restore drills."""
import argparse
import datetime as dt
import json
import secrets
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

from scripts import restore_drill

# Trivy 0.77.0 and the multi-arch ByteBucket v0.13.4 upgrade fixture.
TRIVY = "aquasec/trivy@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36"
RELEASE = "ghcr.io/byteink/bytebucket@sha256:339619dc046950f0781d5c94bc455ac734db1ff30442d6bf01aaff0674069768"
CACHE_DIR = Path.home() / ".cache/trivy"
CACHE = "/root/.cache/trivy"
SANDBOX = ("run", "--rm", "--cap-drop=ALL", "--security-opt=no-new-privileges",
           "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev")
LOCKS = {("go.mod", "gomod"), ("web/package-lock.json", "npm"), ("e2e/package-lock.json", "npm")}


def docker(*args):
    result = subprocess.run(["docker", *args], text=True, capture_output=True, timeout=600)
    if result.returncode:
        sys.stderr.write(result.stderr)
        result.check_returncode()
    if "\tERROR\t" in result.stderr or "\tWARN\t" in result.stderr:
        raise RuntimeError(result.stderr)
    return result.stdout


def check_fresh(data):
    now = dt.datetime.now(dt.timezone.utc)
    updated = dt.datetime.fromisoformat(data["UpdatedAt"].replace("Z", "+00:00"))
    expires = dt.datetime.fromisoformat(data["NextUpdate"].replace("Z", "+00:00"))
    if not now - dt.timedelta(hours=24) <= updated <= now < expires:
        raise ValueError("Trivy advisory database is outside its freshness window")


def refresh():
    db, policy = CACHE_DIR / "db", CACHE_DIR / "policy"
    db.mkdir(parents=True, exist_ok=True)
    policy.mkdir(parents=True, exist_ok=True)
    docker(*SANDBOX, "-v", f"{db}:{CACHE}/db", TRIVY, "image", "--download-db-only", "--no-progress")
    check_fresh(json.loads((db / "metadata.json").read_text()))
    # Populate the checks cache on an empty tmpfs before mounting any project input.
    docker(*SANDBOX, "-v", f"{policy}:{CACHE}/policy", TRIVY, "config",
           "--skip-version-check", "--format", "json", "/tmp")


def scan(mode, directory):
    options = ["--scanners", "vuln", "--include-dev-deps", "/input"]
    if mode == "image":
        options = ["--scanners", "vuln,misconfig,secret", "--image-config-scanners", "misconfig,secret",
                   "--skip-check-update", "--input", "/input/app.tar"]
    result = docker(*SANDBOX, "--network=none", "--tmpfs", f"{CACHE}/fanal:rw,nosuid,nodev",
                    "-v", f"{CACHE_DIR}/db:{CACHE}/db:ro", "-v", f"{CACHE_DIR}/policy:{CACHE}/policy:ro",
                    "-v", f"{directory}:/input:ro", TRIVY,
                    mode, "--offline-scan", "--skip-db-update", "--skip-version-check",
                    "--list-all-pkgs", "--format", "json", *options)
    return json.loads(result)


def check_findings(result):
    if result.get("Secrets"):
        raise ValueError("Secret reported in image. Matched content withheld.")
    if result.get("Vulnerabilities"):
        item = result["Vulnerabilities"][0]
        raise ValueError(f"{result['Target']}: {item.get('PkgName', '')} {item['VulnerabilityID']}")
    if result.get("Misconfigurations"):
        raise ValueError(f"Image policy failed: {result['Misconfigurations'][0]['ID']}")


def inventory(report, kind):
    if report["ArtifactType"] != kind:
        raise ValueError("Unexpected Trivy report type")
    found = set()
    for result in report["Results"]:
        check_findings(result)
        if result.get("Packages"):
            found.add((result["Target"], result["Type"]))
    return found


def check_locks(report):
    missing = LOCKS - inventory(report, "filesystem")
    if missing:
        raise ValueError(f"Missing dependency inventory: {sorted(missing)}")


def check_image(report):
    if ("ByteBucket", "gobinary") not in inventory(report, "container_image"):
        raise ValueError("Missing ByteBucket binary inventory")
    config = report["Metadata"]["ImageConfig"]["config"]
    if config["User"] != "65532:65532" or config["Entrypoint"] != ["/ByteBucket"]:
        raise ValueError("Unexpected runtime identity or entrypoint")
    if config.get("Healthcheck", {}).get("Test") != ["CMD", "/ByteBucket", "healthcheck"]:
        raise ValueError("Missing built-in health check")
    checks = [r["MisconfSummary"] for r in report["Results"] if r.get("Type") == "dockerfile"]
    if len(checks) != 1 or checks[0].get("Successes", 0) <= 0 or checks[0]["Failures"] != 0:
        raise ValueError("Incomplete image configuration report")


def check_dependencies(directory):
    directory.mkdir()
    for name in ["go.mod", "go.sum", "web/package.json", "web/package-lock.json",
                 "e2e/package.json", "e2e/package-lock.json"]:
        dest = directory / name
        dest.parent.mkdir(exist_ok=True)
        shutil.copyfile(name, dest)
    check_locks(scan("fs", directory))
    print("PASS: Go and both npm dependency inventories including development packages", flush=True)


def verify(restore):
    refresh()
    tag = "bytebucket-check:" + secrets.token_hex(12)
    with tempfile.TemporaryDirectory() as tmp:
        check_dependencies(Path(tmp) / "locks")
        docker("build", "-f", "docker/Dockerfile", "-t", tag, ".")
        try:
            candidate = docker("image", "inspect", "-f", "{{.Id}}", tag).strip()
            docker("image", "save", "--output", str(Path(tmp) / "app.tar"), candidate)
            check_image(scan("image", Path(tmp)))
            print("PASS: production binary, secrets, image policy and non-root identity", flush=True)
            if restore:
                restore_drill.drill(candidate)
                restore_drill.drill(candidate, RELEASE)
        finally:
            docker("image", "rm", tag)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--restore", action="store_true")
    verify(parser.parse_args().restore)
