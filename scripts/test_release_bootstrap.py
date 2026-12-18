import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent.parent
PROJECT = "fixture-project"
REVISION = "a" * 40
RUNNER = f"https://www.googleapis.com/compute/v1/projects/{PROJECT}/global/images/runner"
HOST = f"https://www.googleapis.com/compute/v1/projects/{PROJECT}/global/images/host"
DIGEST = "sha256:" + "b"*64
SERVICE = f"us-central1-docker.pkg.dev/{PROJECT}/spotci/service@{DIGEST}"


class BootstrapManifestTest(unittest.TestCase):
    """Run real bootstrap against a fake CLI and inspect the saved final record."""

    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.base = Path(work.name)
        (self.base / "scripts").mkdir()
        for filename in ("bootstrap.sh", "runtime-settings.sh"):
            shutil.copyfile(ROOT / "scripts" / filename, self.base / "scripts" / filename)
        self.bin = self.base / "bin"
        self.bin.mkdir()
        self.manifest = self.base / "source.json"
        self.healthy = self.base / "healthy.json"
        self.settings = self.base / "settings.json"
        self.settings.write_text(json.dumps({"project": PROJECT, "region": "us-central1",
                                              "zone": "us-central1-a", "github_org": "fixture",
                                              "github_repository": "fixture/private",
                                              "github_app_id": "11", "github_installation_id": "22",
                                              "github_runner_group_id": "33",
                                              "viewer_member": "user:viewer@example.invalid"}))
        self.executable("cloud", """#!/usr/bin/env bash
set -eu
case "$1 $2" in
  "projects describe") exit 0 ;;
  "billing projects") echo True ;;
  "secrets versions") echo 1 ;;
  "artifacts docker") echo "$MOCK_DIGEST" ;;
  "compute images")
    [[ "$5" == "--project=fixture-project" && "$6" == "--format=value(id)" ]]
    case "$4" in runner) echo 1234567890123456789;; host) echo 2234567890123456789;; *) exit 99;; esac ;;
  "run services") echo '{"status":{"conditions":[{"type":"Ready","status":"True"}]}}' ;;
  "storage cp")
    if [[ "$3" == gs://* ]]; then exit 1; fi
    cp "$3" "$MOCK_HEALTHY" ;;
  *) exit 99 ;;
esac
""")
        self.executable("tf", """#!/usr/bin/env bash
set -eu
case "$2" in
  init|plan|apply) exit 0 ;;
  show) echo '{"values":{"root_module":{"resources":[{"type":"google_cloud_tasks_queue","name":"reconcile","values":{"name":"spotci-reconcile"}}]}}}' ;;
  output)
    if [[ "${4:-}" == installation_settings ]]; then cat "$MOCK_SETTINGS"
    else jq '{installation_settings: {value:.}}' "$MOCK_SETTINGS"; fi ;;
  *) exit 99 ;;
esac
""")
        # Raw manifests still execute the actual bootstrap archive/test sequence.
        self.executable("git", """#!/usr/bin/env bash
case "$1" in rev-parse) echo "$MOCK_REVISION";; archive) tar -cf - --files-from /dev/null;; *) exit 99;; esac
""")
        self.executable("go", "#!/usr/bin/env bash\nexit 0\n")
        self.env = {"PATH": f"{self.bin}:{os.environ['PATH']}", "PROJECT": PROJECT,
                    "REGION": "us-central1", "GCLOUD": str(self.bin / "cloud"),
                    "TF": str(self.bin / "tf"), "REUSE_FOUNDATION": "1",
                    "MOCK_HEALTHY": str(self.healthy), "MOCK_DIGEST": DIGEST,
                    "MOCK_SETTINGS": str(self.settings), "MOCK_REVISION": REVISION,
                    "ENABLE_REMOTE_MCP": "0"}

    def executable(self, name, body):
        path = self.bin / name
        path.write_text(body)
        path.chmod(0o700)

    def run_bootstrap(self, fields, signed=False, build_only=False, managed=True):
        self.manifest.write_text(json.dumps(dict(revision=REVISION, service_image=SERVICE,
                                                 runner_image=RUNNER, **fields)))
        self.healthy.unlink(missing_ok=True)
        env = dict(self.env)
        env["VERIFIED_RELEASE_MANIFEST" if signed else "RELEASE_MANIFEST"] = str(self.manifest)
        if build_only:
            env.update(BUILD_ONLY="1", ZONE="us-central1-a")
        if managed:
            env["SPOTCI_CONTAINER_CONFIG"] = '{"enabled":true,"managed_pool":{}}'
        return subprocess.run(["bash", "scripts/bootstrap.sh"], cwd=self.base, env=env,
                              capture_output=True, text=True)

    def test_raw_legacy_and_pinned_ids_in_final_record(self):
        for runner in ({}, {"runner_image_id": "1234567890123456789"}):
            with self.subTest(runner=runner):
                fields = dict(container_host_image=HOST, container_host_image_id="2234567890123456789", **runner)
                result = self.run_bootstrap(fields)
                self.assertEqual(result.returncode, 0, result.stderr)
                healthy = json.loads(self.healthy.read_text())
                self.assertEqual(healthy["runner_image_id"], "1234567890123456789")
                self.assertEqual(healthy["container_host_image"], HOST)
                self.assertEqual(healthy["container_host_image_id"], "2234567890123456789")
                self.assertFalse(healthy["remote_mcp"])
                self.assertNotIn("viewer@example.invalid", result.stdout)

    def test_build_only_retains_same_identities(self):
        result = self.run_bootstrap({"container_host_image": HOST, "container_host_image_id": "2234567890123456789"},
                                    build_only=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('"runner_image_id": "1234567890123456789"', result.stdout)
        self.assertIn('"container_host_image_id": "2234567890123456789"', result.stdout)
        self.assertFalse(self.healthy.exists())

    def test_signed_host_pair_and_no_host_variant(self):
        for host_fields in ({}, {"container_host_image": HOST, "container_host_image_id": "2234567890123456789"}):
            with self.subTest(host_fields=host_fields):
                result = self.run_bootstrap(dict(runner_image_id="1234567890123456789", **host_fields),
                                            signed=True, managed=False)
                self.assertEqual(result.returncode, 0, result.stderr)
                healthy = json.loads(self.healthy.read_text())
                self.assertEqual(healthy["runner_image_id"], "1234567890123456789")
                for key in ("container_host_image", "container_host_image_id"):
                    self.assertEqual(healthy.get(key), host_fields.get(key))

    def test_mismatched_or_incomplete_identities_cannot_publish(self):
        for fields in ({"runner_image_id": "999"}, {"runner_image_id": ""},
                       {"container_host_image": HOST}, {"container_host_image": HOST, "container_host_image_id": "999"}):
            with self.subTest(fields=fields):
                result = self.run_bootstrap(fields)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(self.healthy.exists())
