import importlib.util
import json
import os
from pathlib import Path
import signal
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parent.parent


class RuntimeSettingsTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.base = Path(self.temp.name)
        self.output = self.base / "output.json"
        self.state = self.base / "state.json"
        self.log = self.base / "commands.log"
        self.state.write_text("{}")
        self.settings = {
            "project": "fixture-project", "region": "us-central1", "zone": "us-central1-a",
            "github_org": "fixture", "github_repository": "fixture/private",
            "github_app_id": "11", "github_installation_id": "22", "github_runner_group_id": "33",
            "viewer_member": "user:viewer@example.invalid", "operator_member": "user:owner@example.invalid",
            "additional_operator_members": ["user:delegate@example.invalid"],
            "additional_viewer_members": ["user:other@example.invalid"],
            "max_capacity": 3, "machine_type": "e2-standard-4",
            "prewarm_budget_micros": 1234, "prewarm_minutes": 7,
            "size_rates": {"e2-standard-4": 50000}, "enable_remote_mcp": True,
        }
        self.output.write_text(json.dumps({"installation_settings": {"value": self.settings}}))
        self.tf = self.executable("tf", """#!/usr/bin/env bash
printf 'tf %s\n' "$*" >> "$MOCK_LOG"
case "$2" in
  output) cat "$MOCK_OUTPUT" ;;
  show) cat "$MOCK_STATE" ;;
  init) exit 0 ;;
  *) exit 99 ;;
esac
""")
        self.cloud = self.executable("cloud", """#!/usr/bin/env bash
printf 'cloud %s\n' "$*" >> "$MOCK_LOG"
case "$1 $2 $3 $4" in
  "projects describe fixture-project --format=table(projectId,name,lifecycleState)") exit 0 ;;
  "compute instance-groups managed list") printf '%s\n' '[{"name":"spotci-workers","region":"us-central1"},{"name":"spotci-workers-e2-highcpu-2","region":"us-central1"}]' ;;
  "compute instance-groups managed describe")
      case "$5" in spotci-workers) echo 0;; spotci-workers-e2-highcpu-2) echo 1;; esac ;;
  "compute instance-groups managed list-instances") echo '[]' ;;
  *) exit 99 ;;
esac
""")
        self.env = {**os.environ, "PROJECT": "fixture-project", "REGION": "us-central1",
                    "TF": str(self.tf), "GCLOUD": str(self.cloud), "MOCK_LOG": str(self.log),
                    "MOCK_OUTPUT": str(self.output), "MOCK_STATE": str(self.state)}
        for key in ("ZONE", "GITHUB_ORG", "GITHUB_REPOSITORY", "GITHUB_APP_ID",
                    "GITHUB_INSTALLATION_ID", "GITHUB_RUNNER_GROUP_ID", "VIEWER_MEMBER",
                    "OPERATOR_MEMBER", "ADDITIONAL_OPERATOR_MEMBERS", "ADDITIONAL_VIEWER_MEMBERS",
                    "MAX_CAPACITY", "MACHINE_TYPE", "SECONDARY_REGION", "SECONDARY_ZONE", "PRIMARY_REGION_LIMIT", "SECONDARY_REGION_LIMIT", "SPOTCI_PREWARM_BUDGET_MICROS",
                    "SPOTCI_PREWARM_MINUTES", "SPOTCI_SIZE_RATES", "ENABLE_REMOTE_MCP",
                    "SPOTCI_CONTAINER_CONFIG", "SPOTCI_CONTAINER_HOST_IMAGE", "SPOTCI_CONTAINER_HOST_IMAGE_ID"):
            self.env.pop(key, None)

    def executable(self, name, body):
        path = self.base / name
        path.write_text(body)
        path.chmod(0o700)
        return path

    def inherit(self, overrides=None):
        return subprocess.run(
            ["bash", "-ec", """set -u
source scripts/runtime-settings.sh
load_runtime_settings
build_runtime_args
printf '%s\n' "$ZONE" "$GITHUB_REPOSITORY" "$OPERATOR_MEMBER" "$ADDITIONAL_OPERATOR_MEMBERS" "$ADDITIONAL_VIEWER_MEMBERS" "$MAX_CAPACITY" "$MACHINE_TYPE" "$SPOTCI_PREWARM_BUDGET_MICROS" "$SPOTCI_PREWARM_MINUTES" "$SPOTCI_SIZE_RATES" "$ENABLE_REMOTE_MCP"
"""], cwd=ROOT, env=dict(self.env, **(overrides or {})), capture_output=True, text=True)

    def test_upgrade_inherits_private_settings_and_explicit_override(self):
        result = self.inherit({"MAX_CAPACITY": "4", "ADDITIONAL_VIEWER_MEMBERS": "[]"})
        self.assertEqual(result.returncode, 0, result.stderr)
        values = result.stdout.splitlines()
        self.assertEqual(values[:3], ["us-central1-a", "fixture/private", "user:owner@example.invalid"])
        self.assertEqual(json.loads(values[3]), ["user:delegate@example.invalid"])
        self.assertEqual(json.loads(values[4]), [])
        self.assertEqual(values[5:9], ["4", "e2-standard-4", "1234", "7"])
        self.assertEqual(json.loads(values[9]), {"e2-standard-4": 50000})
        self.assertEqual(values[10], "1")

    def test_secondary_region_settings_survive_upgrade_and_rollback(self):
        self.settings.update({"secondary_region": "us-east1", "secondary_zone": "us-east1-b", "primary_region_limit": 1, "secondary_region_limit": 2})
        self.output.write_text(json.dumps({"installation_settings": {"value": self.settings}}))
        result = subprocess.run(
            ["bash", "-ec", """set -u
source scripts/runtime-settings.sh
load_runtime_settings
build_runtime_args
printf '%s\n' "${runtime_args[@]}"
SECONDARY_REGION=override-region
restore_runtime_settings
printf '%s\n' "$SECONDARY_REGION"
"""], cwd=ROOT, env=self.env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("-var=secondary_region=us-east1", result.stdout)
        self.assertIn("-var=secondary_zone=us-east1-b", result.stdout)
        self.assertIn("-var=primary_region_limit=1", result.stdout)
        self.assertIn("-var=secondary_region_limit=2", result.stdout)
        self.assertEqual(result.stdout.splitlines()[-1],"us-east1")

    def test_teardown_checks_secondary_region_targets(self):
        self.settings.update({"prewarm_budget_micros":0,"secondary_region":"us-east1","secondary_zone":"us-east1-b","primary_region_limit":1})
        self.output.write_text(json.dumps({"installation_settings":{"value":self.settings}}))
        cloud=self.executable("cloud-regional", """#!/usr/bin/env bash
printf 'cloud %s\n' "$*" >> "$MOCK_LOG"
case "$1 $2 $3 $4" in
  "projects describe fixture-project --format=table(projectId,name,lifecycleState)") exit 0 ;;
  "compute instance-groups managed list") echo '[{"name":"spotci-workers","region":"us-central1"},{"name":"spotci-workers-secondary-e2-standard-2","region":"us-east1"}]' ;;
  "compute instance-groups managed describe")
    case "$5" in spotci-workers) echo 0;; spotci-workers-secondary-e2-standard-2) echo 1;; esac ;;
  "compute instance-groups managed list-instances") echo '[]' ;;
  *) exit 99 ;;
esac
""")
        manifest=self.base/"manifest.json"
        manifest.write_text("{}")
        result=subprocess.run(["bash","scripts/teardown.sh","archive"],cwd=ROOT,
                              env=dict(self.env,GCLOUD=str(cloud),VERIFIED_RELEASE_MANIFEST=str(manifest)),capture_output=True,text=True)
        self.assertNotEqual(result.returncode,0)
        self.assertIn("Drain all worker groups",result.stderr)
        self.assertIn("describe spotci-workers-secondary-e2-standard-2 --region=us-east1",self.log.read_text())
        self.assertNotIn("plan -destroy",self.log.read_text())

    def test_container_settings_restore_and_teardown_custom_pool(self):
        host = "https://www.googleapis.com/compute/v1/projects/fixture-project/global/images/container-host"
        config = {"enabled": True, "managed_pool": {"name": "fixture-container-executor"}}
        self.settings.update(container_config=json.dumps(config), container_host_image=host,
                             container_host_image_id="55", prewarm_budget_micros=0)
        self.output.write_text(json.dumps({"installation_settings": {"value": self.settings}}))
        result = subprocess.run(["bash", "-ec", """
set -u
source scripts/runtime-settings.sh
load_runtime_settings
SPOTCI_CONTAINER_HOST_IMAGE=override
restore_runtime_settings
build_runtime_args
printf '%s\n' "${runtime_args[@]}"
"""], cwd=ROOT, env=self.env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("-var=container_config=" + json.dumps(config), result.stdout)
        self.assertIn("-var=container_host_image=" + host, result.stdout)
        self.assertIn("-var=container_host_image_id=55", result.stdout)
        script = self.cloud.read_text().replace("spotci-workers-e2-highcpu-2", "fixture-container-executor")
        self.cloud.write_text(script)
        manifest = self.base / "manifest.json"
        manifest.write_text("{}")
        result = subprocess.run(["bash", "scripts/teardown.sh", "archive"], cwd=ROOT,
                                env=dict(self.env, VERIFIED_RELEASE_MANIFEST=str(manifest)),
                                capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Drain all worker groups", result.stderr)
        self.assertIn("describe fixture-container-executor", self.log.read_text())
        self.assertNotIn("plan -destroy", self.log.read_text())

    def test_reconcile_queue_rotation_and_legacy_preservation(self):
        cloud = self.executable("queue-cloud", """#!/usr/bin/env bash
if [[ "$1 $2" == "storage cat" && -f "$MOCK_HEALTHY" ]]; then cat "$MOCK_HEALTHY"; else exit 1; fi
""")
        healthy = self.base / "healthy.json"
        env = dict(self.env, GCLOUD=str(cloud), MOCK_HEALTHY=str(healthy))
        env.pop("SPOTCI_RECONCILE_QUEUE_NAME", None)
        cmd = ["bash", "-ec", """set -u
source scripts/runtime-settings.sh
select_reconcile_queue
printf '%s\n' "$SPOTCI_RECONCILE_QUEUE_NAME"
"""]
        def select(**overrides):
            return subprocess.run(cmd, cwd=ROOT, env=dict(env, **overrides), capture_output=True, text=True)
        fresh = select()
        self.assertEqual(fresh.returncode, 0, fresh.stderr)
        self.assertEqual(fresh.stdout.strip(), "spotci-reconcile")
        healthy.write_text(json.dumps({"installation_settings": self.settings}))
        rotated = select()
        self.assertEqual(rotated.returncode, 0, rotated.stderr)
        self.assertRegex(rotated.stdout.strip(), r"^spotci-reconcile-[0-9]+-[0-9]+$")
        self.state.write_text(json.dumps({"values":{"root_module":{"resources":[{"type":"google_cloud_tasks_queue","name":"reconcile","values":{"name":"spotci-reconcile-active"}}]}}}))
        existing = select()
        self.assertEqual(existing.returncode, 0, existing.stderr)
        self.assertEqual(existing.stdout.strip(), "spotci-reconcile-active")
        rejected = select(SPOTCI_RECONCILE_QUEUE_NAME="spotci-reconcile-other")
        self.assertNotEqual(rejected.returncode, 0)
        self.assertIn("archive the idle installation", rejected.stderr)
        self.state.write_text("{}")
        explicit = select(SPOTCI_RECONCILE_QUEUE_NAME="spotci-reconcile-new")
        self.assertEqual(explicit.returncode, 0, explicit.stderr)
        self.assertEqual(explicit.stdout.strip(), "spotci-reconcile-new")

    def test_mismatched_saved_project_rejected(self):
        self.settings["project"] = "different-project"
        self.output.write_text(json.dumps({"installation_settings": {"value": self.settings}}))
        result = self.inherit()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("explicit project and region", result.stderr)

    def test_legacy_state_preserves_delegates_and_machine_settings(self):
        self.output.write_text("{}")
        resource = lambda kind, name, values, **extra: {"type": kind, "name": name, "values": values, **extra}
        controller_env = {k: str(v) for k, v in {
            "PROJECT_ID": "fixture-project", "REGION": "us-central1", "GITHUB_ORG": "fixture",
            "GITHUB_REPOSITORY": "fixture/private", "GITHUB_APP_ID": 11,
            "GITHUB_INSTALLATION_ID": 22, "GITHUB_RUNNER_GROUP_ID": 33,
            "SPOTCI_OPERATOR_EMAIL": "owner@example.invalid,delegate@example.invalid",
            "SPOTCI_MAX_CAPACITY": 3, "SPOTCI_DEFAULT_SIZE": "e2-standard-4",
            "SPOTCI_PREWARM_BUDGET_MICROS": 1234, "SPOTCI_PREWARM_MINUTES": 7,
            "SPOTCI_SIZE_RATES": '{"e2-standard-4":50000}',
        }.items()}
        state = {"values": {"root_module": {"resources": [
            resource("google_cloud_run_v2_service", "controller", {"template": [{"containers": [
                {"env": [{"name": k, "value": v} for k, v in controller_env.items()]}]}]}, index="controller"),
            resource("google_cloud_run_v2_service", "mcp", {"template": [{"containers": [{"env": []}]}]}),
            resource("google_iap_web_cloud_run_service_iam_member", "console_viewer", {"member": self.settings["viewer_member"]}),
            resource("google_iap_web_cloud_run_service_iam_member", "console_operator", {"member": self.settings["operator_member"]}),
            resource("google_iap_web_cloud_run_service_iam_member", "additional_console_users", {"member": "user:other@example.invalid"}),
            resource("google_compute_region_instance_group_manager", "worker", {"distribution_policy_zones": ["us-central1-a"]}),
        ]}}}
        self.state.write_text(json.dumps(state))
        result = self.inherit()
        self.assertEqual(result.returncode, 0, result.stderr)
        values = result.stdout.splitlines()
        self.assertEqual(values[:3], ["us-central1-a", "fixture/private", "user:owner@example.invalid"])
        self.assertEqual(json.loads(values[3]), ["user:delegate@example.invalid"])
        self.assertEqual(json.loads(values[4]), ["user:other@example.invalid"])
        self.assertEqual(values[5:9], ["3", "e2-standard-4", "1234", "7"])
        self.assertEqual(json.loads(values[9]), {"e2-standard-4": 50000})

    def test_teardown_rejects_nonzero_sized_target_even_without_members(self):
        self.settings["prewarm_budget_micros"] = 0
        self.output.write_text(json.dumps({"installation_settings": {"value": self.settings}}))
        manifest = self.base / "manifest.json"
        manifest.write_text("{}")
        result = subprocess.run(["bash", "scripts/teardown.sh", "archive"], cwd=ROOT,
                                env=dict(self.env, VERIFIED_RELEASE_MANIFEST=str(manifest)),
                                capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Drain all worker groups", result.stderr)
        commands = self.log.read_text()
        self.assertIn("describe spotci-workers-e2-highcpu-2", commands)
        self.assertNotIn("plan -destroy", commands)


class DemoCleanupTest(unittest.TestCase):
    def test_failed_install_cancels_fixture_before_archive_uninstall(self):
        with tempfile.TemporaryDirectory() as temp:
            env = {"DEMO_INSTALL_PROJECT": "fixture-project", "REGION": "us-central1",
                   "GITHUB_REPOSITORY": "fixture/private", "DEMO_ARTIFACTS": temp,
                   "RELEASE_PUBLIC_KEY": "public.pem", "RELEASE_KEY_FINGERPRINT": "fixture",
                   "RELEASE_BUNDLE": "initial", "UPGRADE_BUNDLE": "upgraded", "PROJECT": "other-project"}
            handler = signal.getsignal(signal.SIGTERM)
            try:
                with patch.dict(os.environ, env):
                    spec = importlib.util.spec_from_file_location("demo_install", ROOT / "scripts/demo-install.py")
                    demo = importlib.util.module_from_spec(spec)
                    spec.loader.exec_module(demo)
            finally:
                signal.signal(signal.SIGTERM, handler)
            demo.CLEANUP_ALLOWED = True
            demo.FOUNDATION_ATTEMPTED = True
            demo.RUNTIME_ATTEMPTED = True
            demo.CLEANUP_BUNDLE = "upgraded"
            demo.RUNS = {"request": ("smoke.yml", "Smoke", 123)}
            order = []
            states = iter(["in_progress", "completed"])
            def gh(*args, **kwargs):
                if "cancel" in args:
                    order.append("cancel")
                    return Mock(stdout="")
                return Mock(stdout=next(states))
            def apply(command, bundle, workspace, **kwargs):
                order.append(command)
                self.assertEqual(bundle, "upgraded")
                self.assertEqual(kwargs["retention"], "archive")
            with patch.object(demo, "gh", gh), patch.object(demo, "apply", apply),                  patch.object(demo, "cloud", return_value=Mock(returncode=0)),                  patch.object(demo, "clean_workers", return_value=True),                  patch.object(demo, "worker_groups", return_value=[]),                  patch.object(demo, "worker_disks", return_value=[]):
                demo.cleanup(Path(temp))
            self.assertEqual(order, ["cancel", "uninstall"])
            self.assertTrue(json.loads((Path(temp) / "result.json").read_text())["cleanup_archive"])


if __name__ == "__main__":
    unittest.main()
