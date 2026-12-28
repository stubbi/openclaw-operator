"""Execute the catalog preparation and scorecard steps without publishing anything."""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]
DIGEST = "sha256:" + "a" * 64


class CatalogPreparationTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        for name in ["bundle", "hack"]:
            shutil.copytree(ROOT / name, self.root / name)
        for name in ["Makefile", ".release-please-manifest.json"]:
            shutil.copy(ROOT / name, self.root / name)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.requests = self.root / "requests"
        self.env = {
            **os.environ,
            "PATH": str(self.bin) + os.pathsep + os.environ["PATH"],
            "REQUESTS": str(self.requests),
            "DOCKER_DIGEST": DIGEST,
            "DOCKER_STATUS": "0",
            "GITHUB_OUTPUT": str(self.root / "outputs"),
            "KUBECONFIG": "/dev/null",
            "OPERATOR_SDK": str(self.bin / "operator-sdk"),
            "SCORECARD_STATUS": "0",
        }
        self.command("docker", '''printf "%s\\n" "$*" >> "$REQUESTS"
if [ "${DOCKER_MANIFEST+x}" = x ]; then
  printf '%s\\n' "$DOCKER_MANIFEST"
else
  case "$*" in
    *'json .Manifest'*) python3 -c 'import json, os; print(json.dumps({"digest": os.environ["DOCKER_DIGEST"]}))' ;;
    *) printf 'Name: fixture\\nDigest: %s\\n' "$DOCKER_DIGEST" ;;
  esac
fi
exit "$DOCKER_STATUS"
''')
        self.command("operator-sdk", '''printf "%s\\n" "$*" >> "$REQUESTS"
exit "$SCORECARD_STATUS"
''')

    def command(self, name, body):
        path = self.bin / name
        path.write_text("#!/bin/sh\nset -eu\n" + body)
        path.chmod(0o755)

    def steps(self, workflow, job):
        path = ROOT / ".github/workflows" / workflow
        return yaml.safe_load(path.read_text())["jobs"][job]["steps"]

    def run_step(self, workflow, job, name, tag="v0.40.0"):
        step = next(s for s in self.steps(workflow, job) if s.get("name") == name)
        script = step["run"].replace("${{ steps.version.outputs.version }}", tag.removeprefix("v"))
        script = script.replace("${{ steps.version.outputs.tag }}", tag)
        return subprocess.run(["bash", "-e", "-c", script], cwd=self.root,
                              env=self.env, capture_output=True, text=True)

    def prepare(self, job, tag):
        shutil.rmtree(self.root / "submission", ignore_errors=True)
        (self.root / "outputs").unlink(missing_ok=True)
        self.requests.unlink(missing_ok=True)
        return self.run_step("operatorhub.yaml", job, "Prepare bundle", tag)

    def test_each_catalog_pins_all_csv_image_references(self):
        tag = "v0.40.0"
        repository = "ghcr.io/paperclipinc/openclaw-operator"
        for job in ["submit", "submit-redhat"]:
            with self.subTest(job=job):
                result = self.prepare(job, tag)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f"inspect {repository}:{tag} ", self.requests.read_text())
                csv = next((self.root / f"submission/operators/openclaw-operator/{tag[1:]}/manifests").glob("*.clusterserviceversion.yaml"))
                bundle = yaml.safe_load(csv.read_text())
                expected = f"{repository}@{DIGEST}"
                self.assertEqual(bundle["metadata"]["name"], "openclaw-operator." + tag)
                self.assertEqual(bundle["spec"]["version"], tag[1:])
                self.assertEqual(bundle["metadata"]["annotations"]["containerImage"], expected)
                self.assertEqual(bundle["spec"]["install"]["spec"]["deployments"][0]["spec"]["template"]["spec"]["containers"][0]["image"], expected)
                self.assertEqual(bundle["spec"]["relatedImages"][0]["image"], expected)
                self.assertTrue((csv.parent.parent / "metadata/annotations.yaml").is_file())
                self.assertGreater(len(list(csv.parent.glob("openclaw.rocks_*.yaml"))), 0)

    def test_each_catalog_grants_the_generated_permissions(self):
        """The CSV is written by hand. OLM grants its rules and nothing else."""
        def rules(path):
            return yaml.safe_load((ROOT / "config" / path).read_text())["rules"]

        manager = next(d for d in yaml.safe_load_all((ROOT / "config/manager/manager.yaml").read_text())
                       if d["kind"] == "Deployment")["spec"]["template"]["spec"]["containers"][0]
        self.maxDiff = None
        for job in ["submit", "submit-redhat"]:
            with self.subTest(job=job):
                self.assertEqual(self.prepare(job, "v0.40.0").returncode, 0)
                csv = next(self.root.glob("submission/operators/openclaw-operator/0.40.0/manifests/*.clusterserviceversion.yaml"))
                spec = yaml.safe_load(csv.read_text())["spec"]["install"]["spec"]
                account = spec["deployments"][0]["spec"]["template"]["spec"]["serviceAccountName"]
                self.assertEqual(spec["clusterPermissions"], [{"serviceAccountName": account, "rules": rules("rbac/role.yaml")}],
                                 "copy the rules of config/rbac/role.yaml into the CSV")
                self.assertEqual(spec["permissions"], [{"serviceAccountName": account, "rules": rules("rbac/leader_election_role.yaml")}],
                                 "copy the rules of config/rbac/leader_election_role.yaml into the CSV")
                container = spec["deployments"][0]["spec"]["template"]["spec"]["containers"][0]
                self.assertEqual((container["args"], container["env"]), (manager["args"], manager["env"]))

    def test_each_catalog_rejects_missing_or_malformed_digests(self):
        for job in ["submit", "submit-redhat"]:
            for digest, status in [("", "1"), (DIGEST, "1"), ("", "0"), ("null", "0"), ("sha256:abc", "0"), ("<html>504</html>", "0"), (DIGEST + "\nextra=garbage", "0"), (DIGEST + "\n" + DIGEST, "0")]:
                with self.subTest(job=job, digest=digest, status=status):
                    self.env.update(DOCKER_DIGEST=digest, DOCKER_STATUS=status)
                    result = self.prepare(job, "v0.40.0")
                    self.assertNotEqual(result.returncode, 0, result.stdout)
                    self.assertFalse((self.root / "submission").exists())
                    self.assertFalse((self.root / "outputs").exists())

    def test_each_catalog_rejects_invalid_manifest_json(self):
        for job in ["submit", "submit-redhat"]:
            for payload in ["", "Name: fixture\nDigest: " + DIGEST, "{broken", "{}", '{"digest":null}']:
                with self.subTest(job=job, payload=payload):
                    self.env["DOCKER_MANIFEST"] = payload
                    result = self.prepare(job, "v0.40.0")
                    self.assertNotEqual(result.returncode, 0, result.stdout)
                    self.assertFalse((self.root / "submission").exists())
                    self.assertFalse((self.root / "outputs").exists())

    def check_scorecard_step(self, workflow, job, bundle):
        """The step checks the prepared bundle and fails when the scorecard does."""
        name = "Run scorecard tests"
        step = next(s for s in self.steps(workflow, job) if s.get("name") == name)
        self.assertNotIn("continue-on-error", step)
        self.assertNotIn("if", step)
        self.assertEqual(len(list((self.root / bundle / "manifests").glob("*.clusterserviceversion.yaml"))), 1)
        for status in ["0", "1"]:
            with self.subTest(workflow=workflow, job=job, status=status):
                self.requests.unlink(missing_ok=True)
                self.env["SCORECARD_STATUS"] = status
                result = self.run_step(workflow, job, name)
                self.assertEqual(result.returncode == 0, status == "0", result.stdout + result.stderr)
                self.assertIn(f"scorecard {bundle} ", self.requests.read_text())

    def test_failed_scorecard_stops_each_catalog_submission(self):
        for job in ["submit", "submit-redhat"]:
            self.assertEqual(self.prepare(job, "v0.40.0").returncode, 0)
            self.check_scorecard_step("operatorhub.yaml", job, "submission/operators/openclaw-operator/0.40.0")
            steps = self.steps("operatorhub.yaml", job)
            names = [s.get("name", "") for s in steps]
            self.assertTrue(names[-1].startswith("Fork and submit"), names)
            self.assertLess(names.index("Prepare bundle"), names.index("Run scorecard tests"))
            self.assertNotIn("if", steps[-1])

    def test_failed_scorecard_fails_ci(self):
        result = self.run_step("ci.yaml", "e2e", "Prepare release bundle")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.check_scorecard_step("ci.yaml", "e2e", "release-bundle")


if __name__ == "__main__":
    unittest.main()
