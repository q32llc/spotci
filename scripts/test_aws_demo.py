import importlib.util
import json
import sys
import time
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from aws_demo_support import Installation, cold_start_evidence
from aws_demo_queue import queue_explanation, QueueScenario

SCRIPT = Path(__file__).with_name("demo-aws.py")
SPEC = importlib.util.spec_from_file_location("demo_aws", SCRIPT)
demo = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(demo)


class DemoTests(unittest.TestCase):
    def installation(self):
        i = Installation({"pool": "demo", "account_id": "123456789012",
                          "region": "us-east-1", "github_repository": "acme/private",
                          "max_capacity": 2}, {}, "/tmp/spotci", {})
        return i

    def test_correlation_rejects_different_runner(self):
        i = self.installation()
        raw = {"id": 42, "status": "in_progress", "runner_name": "spotci-i-example-1",
               "runner_id": 123, "labels": ["self-hosted", "spotci"]}
        i.cli = Mock(return_value={"id": 42, "run_id": 7, "repository": "acme/private",
                                    "instance_id": "i-example", "generation": 1,
                                    "runner_id": 123, "runner_name": "spotci-i-example-1"})
        self.assertEqual(i.correlation(7, raw)["instance_id"], "i-example")
        with self.assertRaises(RuntimeError):
            i.correlation(7, dict(raw, runner_id=999))
        with self.assertRaises(RuntimeError):
            i.correlation(8, raw)

    def test_group_blocks_on_demand(self):
        i = self.installation()
        group = {"AutoScalingGroupARN": "arn:aws:autoscaling:us-east-1:123456789012:autoScalingGroup:x:autoScalingGroupName/demo",
                 "Tags": [{"Key": "spotci:managed", "Value": "true"}, {"Key": "spotci:pool", "Value": "demo"}],
                 "MixedInstancesPolicy": {"InstancesDistribution": {"OnDemandBaseCapacity": 0,
                                                                     "OnDemandPercentageAboveBaseCapacity": 0}},
                 "MinSize": 0, "MaxSize": 2, "DesiredCapacity": 0, "Instances": []}
        i.aws = Mock(return_value={"AutoScalingGroups": [group]})
        self.assertEqual(i.group(), group)
        group["MixedInstancesPolicy"]["InstancesDistribution"]["OnDemandBaseCapacity"] = 1
        with self.assertRaises(RuntimeError):
            i.group()

    def test_idle_rejects_leaked_disk_or_runner(self):
        i = self.installation()
        i.group = Mock(return_value={"DesiredCapacity": 0, "Instances": []})
        i.volumes = Mock(return_value=[])
        i.instances = Mock(return_value=[])
        i.registered = Mock(return_value=[])
        i.cli = Mock(return_value={"queued": 0, "running": 0, "pool": {"worker_count": 0}})
        self.assertEqual(i.idle({"fixture"})["worker_disks"], 0)
        i.volumes.return_value = ["disk"]
        self.assertIsNone(i.idle({"fixture"}))
        i.volumes.return_value = []
        i.registered.return_value = ["fixture"]
        self.assertIsNone(i.idle({"fixture"}))

    def test_waiting_explanation_requires_both_interfaces_and_hard_cap(self):
        value = {"reason": "pool_limit", "job": {"id": 42, "status": "queued"},
                 "pool": {"limit": 2, "hard_limit": 2}}
        self.assertTrue(queue_explanation(value, value, 42, 2))
        self.assertFalse(queue_explanation(value, dict(value, reason="capacity_requested"), 42, 2))
        self.assertFalse(queue_explanation(value, dict(value, pool={"limit": 1, "hard_limit": 2}), 42, 2))
        self.assertFalse(queue_explanation(value, value, 43, 2))

    def test_cold_start_requires_same_new_version_in_active_window(self):
        events = [
            {"timestamp": 90, "message": "START RequestId: early Version: 2"},
            {"timestamp": 120, "message": "REPORT RequestId: early Init Duration: 1.2 ms"},
            {"timestamp": 130, "message": "START RequestId: old Version: 1"},
            {"timestamp": 140, "message": "REPORT RequestId: old Init Duration: 1.2 ms"},
            {"timestamp": 150, "message": "START RequestId: warm Version: 2"},
            {"timestamp": 160, "message": "REPORT RequestId: warm Duration: 2.0 ms"},
            {"timestamp": 170, "message": "START RequestId: cold Version: 2"},
            {"timestamp": 180, "message": "REPORT RequestId: cold Duration: 3.0 ms Init Duration: 4.5 ms"},
        ]
        result = cold_start_evidence(events, "2", 100, 200)
        self.assertEqual(result["request_id"], "cold")
        self.assertEqual(result["init_duration_ms"], 4.5)
        self.assertIsNone(cold_start_evidence(events, "3", 100, 200))
        self.assertIsNone(cold_start_evidence(events, "2", 100, 175))

    def test_resume_inventory_distinguishes_partial_and_complete_state(self):
        with TemporaryDirectory() as temp:
            path = Path(temp) / "terraform.tfstate"
            foundation = {"module": "module.foundation", "type": "aws_dynamodb_table", "name": "pool",
                          "mode": "managed", "instances": [{"attributes": {"id": "demo-table"}}]}
            path.write_text(json.dumps({"resources": [foundation]}))
            self.assertEqual(demo.partial_installation(path), {"module.foundation.aws_dynamodb_table.pool": "demo-table"})
            worker = {"module": "module.workers", "type": "aws_autoscaling_group", "name": "worker",
                      "mode": "managed", "instances": [{"attributes": {"id": "demo-worker"}}]}
            gateway = {"module": "module.runtime", "type": "aws_lambda_alias", "name": "gateway",
                       "mode": "managed", "instances": [{"attributes": {"id": "demo-gateway"}}]}
            path.write_text(json.dumps({"resources": [foundation, worker, gateway]}))
            with self.assertRaises(ValueError):
                demo.partial_installation(path)

    def test_restore_refuses_changed_capacity_policy(self):
        installation = self.installation()
        installation.cli = Mock(side_effect=[{"status": "succeeded", "scale_expires_at": "ours"},
                                             {"pool": {"limit": 2, "base_limit": 1, "scale_expires_at": "other"}}])
        mock_demo = Mock(installation=installation)
        scenario = QueueScenario(mock_demo)
        scenario.scale_intent = {"id": "scale"}
        scenario.scale = {"status": "succeeded", "scale_expires_at": "ours"}
        with self.assertRaises(RuntimeError):
            scenario.restore()
        self.assertEqual(installation.cli.call_count, 2)

    def test_capped_queue_orchestration_targets_and_restores_only_fixture(self):
        i = self.installation()
        i.config["github_installation_id"] = 99
        base = {"id": "demo", "limit": 1, "base_limit": 1, "hard_limit": 2}
        capped = dict(base, limit=2, scale_expires_at="ours")
        fleet = {"pool": capped, "running": 2, "queued": 1, "oldest_waiting": {"id": 13}}
        explanation = {"reason": "pool_limit", "pool": capped, "job": {"id": 13, "status": "queued"}}
        stage = {"scale": False, "restore": False}
        def cli(*args):
            if args[0] == "fleet":
                return fleet if stage["scale"] and not stage["restore"] else {"pool": base}
            if args[:2] == ("jobs", "explain"):
                return explanation
            if args[:2] == ("operations", "preview"):
                kind, target = args[2:4]
                op_id = "drain" if kind == "drain_runner" else ("restore" if stage["scale"] else "scale")
                return {"id": op_id, "kind": kind, "target": target, "status": "previewed",
                        "project": "123456789012", "installation_id": 99, "affected_jobs": [11]}
            if args[:2] == ("operations", "commit"):
                if args[2] == "scale":
                    stage["scale"] = True
                    return {"id": "scale", "status": "succeeded", "scale_expires_at": "ours"}
                if args[2] == "drain":
                    return {"id": "drain", "status": "pending"}
                stage["restore"] = True
                return {"id": "restore", "status": "succeeded"}
            if args[:2] == ("operations", "get"):
                status = {"scale": "succeeded", "drain": "succeeded", "restore": "expired"}[args[2]]
                return {"id": args[2], "status": status, "scale_expires_at": "ours"}
            raise AssertionError(args)
        i.cli = Mock(side_effect=cli)
        i.idle = Mock(return_value={"target_size": 0})
        i.group = Mock(return_value={"DesiredCapacity": 2, "Instances": [{"InstanceId": "i-11"}, {"InstanceId": "i-12"}]})
        i.mcp = Mock(return_value=explanation)
        i.jobs = Mock(side_effect=lambda run, attempt: {"id": run, "status": "queued"} if run == 13 else {
            "id": run, "status": "completed", "conclusion": "success",
        })
        def running(run, attempt):
            identity = {"id": run, "instance_id": f"i-{run}", "runner_name": f"spotci-i-{run}-1", "generation": 1}
            return {"id": run, "status": "in_progress"}, identity, {"instance_id": identity["instance_id"], "lifecycle": "spot"}
        mock_demo = Mock(installation=i, runners=set(), request="fixture")
        mock_demo.dispatch.side_effect = [(11, "holder-1"), (12, "holder-2"), (13, "waiting")]
        mock_demo.running.side_effect = running
        mock_demo.terminal.side_effect = lambda run, request, attempt: {
            "github_job": {"run_id": run, "id": run, "status": "completed"},
            "timeline": {"run_id": run, "id": run, "status": "completed"},
            "explanation": {}, "mcp": {},
        }
        with patch("aws_demo_queue.poll", side_effect=lambda fn, *args: fn()):
            scenario = QueueScenario(mock_demo)
            scenario.run()
        self.assertTrue(scenario.restored)
        self.assertEqual(mock_demo.dispatch.call_count, 3)
        self.assertEqual(mock_demo.terminal.call_count, 3)
        self.assertTrue(stage["restore"])
        i.cli.assert_any_call("operations", "preview", "drain_runner", "spotci-i-11-1", "--generation", "1")
        mock_demo.save.assert_any_call(verified_capped_queue=True)
        terminal_calls = [call.kwargs["queue_results"] for call in mock_demo.save.call_args_list
                          if "queue_results" in call.kwargs]
        self.assertEqual([result["github_job"]["run_id"] for result in terminal_calls[-1]], [11, 12, 13])
        self.assertTrue(all(result["github_job"]["run_id"] == result["timeline"]["run_id"]
                            for result in terminal_calls[-1]))


    def test_rollout_only_requires_existing_and_signed_upgrade(self):
        required = ["demo-aws.py", "--config", "config.json", "--destination", "state",
                    "--artifacts", "/tmp/demo", "--cli", "spotci", "--rollout-only"]
        with patch.object(sys, "argv", required), patch("sys.stderr"):
            with self.assertRaises(SystemExit):
                demo.parse_args()
        arguments = required + ["--existing", "--upgrade-config", "upgrade.json"]
        for field in demo.RELEASE_FIELDS:
            arguments.extend(["--" + field, field + "-value"])
        with patch.object(sys, "argv", arguments):
            args = demo.parse_args()
            self.assertTrue(args.rollout_only)
        for conflict in ("--queue", "--smoke-only", "--resume-install"):
            with patch.object(sys, "argv", arguments + [conflict]), patch("sys.stderr"):
                with self.assertRaises(SystemExit):
                    demo.parse_args()

    def test_rollout_only_runs_rollout_and_cleanup_with_no_recovery_claim(self):
        instance = demo.Demo.__new__(demo.Demo)
        instance.args = SimpleNamespace(cli=Path("spotci"), existing=True, rollout_only=True,
                                        upgrade_config=Path("upgrade.json"), smoke_only=False,
                                        queue=False, resume_install=False)
        instance.config = {}
        instance.env = {}
        instance.created = False
        instance.started = time.monotonic()
        instance.verify_release = Mock(return_value=Path("verified-cli"))
        instance.release_arguments = Mock(return_value={})
        instance.outputs = Mock(return_value={})
        instance.ensure_identity = Mock()
        instance.smoke = Mock()
        instance.interrupt = Mock()
        instance.rollout = Mock()
        instance.cleanup = Mock()
        instance.save = Mock()
        with patch.object(demo, "Installation"):
            instance.execute()
        instance.smoke.assert_not_called()
        instance.interrupt.assert_not_called()
        instance.rollout.assert_called_once_with(Path("verified-cli"))
        instance.cleanup.assert_called_once_with(Path("verified-cli"))
        coverage = next(call.kwargs for call in instance.save.call_args_list if "verified_recovery" in call.kwargs)
        self.assertFalse(coverage["verified_recovery"])
        self.assertFalse(coverage["verified_smoke"])
        self.assertTrue(coverage["verified_upgrade_rollback"])
        self.assertTrue(coverage["verified_controller_cold_restart"])


    def test_job_not_visible_yet_is_pollable(self):
        i = self.installation()
        i.gh = Mock(return_value=json.dumps({"total_count": 0, "jobs": []}))
        self.assertIsNone(i.jobs(7, 1))


if __name__ == "__main__":
    unittest.main()
