import json
import unittest

from aws_cost_manifest import extract_attempts, extract_resources
from aws_cost_metrics import utc

ACCOUNT = "123456789012"
REGION = "us-east-1"
POOL = "fixture"
BEGIN = utc("2026-12-18T00:00:00Z")
END = utc("2026-12-18T00:20:00Z")


def installation():
    state = {"version": 4, "resources": [], "outputs": {
        "pool_name": {"value": POOL},
        "controller_url": {"value": f"https://example123.execute-api.{REGION}.amazonaws.com"},
        "gateway_url": {"value": f"https://example456.execute-api.{REGION}.amazonaws.com"}}}

    def add(module, kind, name, values, mode="managed"):
        instances = []
        for key, attrs in values.items():
            instance = {"attributes": attrs}
            if key is not None:
                instance["index_key"] = key
            instances.append(instance)
        state["resources"].append({"module": "module." + module, "mode": mode,
                                   "type": kind, "name": name, "instances": instances})

    def attrs(service, field, value):
        return {field: value, "arn": f"arn:aws:{service}:{REGION}:{ACCOUNT}:resource/{value}"}

    add("workers", "aws_autoscaling_group", "worker", {None: attrs("autoscaling", "name", POOL)})
    add("runtime", "aws_lambda_function", "service",
        {key: {**attrs("lambda", "function_name", f"{POOL}-{key}"),
               "environment": [{"variables": {"PRIVATE_SENTINEL": "do-not-emit"}}]}
         for key in ("controller", "webhook")})
    add("runtime", "aws_lambda_function", "gateway",
        {None: attrs("lambda", "function_name", f"{POOL}-gateway")})
    add("runtime", "aws_cloudwatch_log_group", "service",
        {key: attrs("logs", "name", f"/aws/lambda/{POOL}-{key}")
         for key in ("controller", "gateway", "webhook")})
    for key, suffix in (("reconcile", "reconcile"), ("dead_letter", "reconcile-dlq")):
        add("foundation", "aws_sqs_queue", key, {None: attrs("sqs", "name", f"{POOL}-{suffix}")})
    add("foundation", "aws_dynamodb_table", "pool", {None: attrs("dynamodb", "name", f"{POOL}-state")})
    for key, identifier in (("controller", "example123"), ("gateway", "example456")):
        add("runtime", "aws_apigatewayv2_api", key, {None: {"name": f"{POOL}-{key}", "id": identifier}})
    for key, suffix in (("github_key", "github-private-key"), ("webhook", "github-webhook-secret")):
        add("foundation", "aws_secretsmanager_secret", key,
            {None: {**attrs("secretsmanager", "name", f"{POOL}/{suffix}"), "value": "do-not-emit"}})
    add("foundation", "aws_s3_bucket", "artifacts",
        {None: {"bucket": f"{POOL}-artifacts-{ACCOUNT}-{REGION}"}})
    add("workers", "aws_ami", "worker", {None: {"id": "ami-a1", "owner_id": ACCOUNT,
        "root_device_name": "/dev/sda1", "block_device_mappings": [
            {"device_name": "/dev/sda1", "ebs": {"snapshot_id": "snap-a1"}}]}}, "data")
    add("workers", "aws_launch_template", "worker", {None: {"image_id": "ami-a1",
        "network_interfaces": [{"associate_public_ip_address": "true"}],
        "block_device_mappings": [{"device_name": "/dev/sda1", "ebs": [
            {"volume_type": "gp3", "volume_size": 30}]}]}})
    binding = {"account_id": ACCOUNT, "region": REGION, "pool": POOL, "discard": "do-not-emit"}
    return binding, state


def success(run, job, instance, minute):
    runner = f"spotci-{instance}-1"
    github = {"run_id": run, "id": job, "runner_name": runner, "runner_id": 7,
              "status": "completed", "conclusion": "success", "labels": ["self-hosted", "spotci"],
              "started_at": f"2026-12-18T00:{minute:02d}:00Z",
              "completed_at": f"2026-12-18T00:{minute+1:02d}:00Z"}
    return {"github_job": github, "timeline": {**github, "instance_id": instance, "generation": 1}}


def demo():
    target = {"id": 21, "run_id": 2, "instance_id": "i-b1"}
    original = {**target, "events": [
        {"kind": "running", "at": "2026-12-18T00:03:00Z"},
        {"kind": "worker_lost", "at": "2026-12-18T00:05:00Z"}],
        "recovery": {"status": "observed"}}
    return {"success": True, "runs": {"smoke": 1, "interruption": 2, "upgrade": 3},
            "smoke": success(1, 11, "i-a1", 1),
            "interruption_target": {"job": target, "spot": {"lifecycle": "spot", "instance_id": "i-b1"}},
            "interruption_recovery": {"original": original, "result": success(2, 22, "i-b2", 6)},
            "upgrade_result": success(3, 31, "i-c1", 12)}


class ManifestTests(unittest.TestCase):
    def test_terraform_allowlisted_resources(self):
        binding, state = installation()
        resources = extract_resources(binding, state, ["snap-b2"])
        self.assertEqual(resources["snapshot_ids"], ["snap-a1", "snap-b2"])
        self.assertEqual(resources["root_disk_gib"], 30)
        self.assertTrue(resources["public_worker_ipv4"])
        self.assertEqual(resources["api_ids"], ["example123", "example456"])
        self.assertEqual(len(resources["lambda_functions"]), 3)
        self.assertNotIn("do-not-emit", json.dumps(resources))

    def test_cross_account_and_incomplete_state_rejected(self):
        binding, state = installation()
        state["resources"][0]["instances"][0]["attributes"]["arn"] = "arn:aws:autoscaling:us-east-1:999999999999:resource/fixture"
        with self.assertRaisesRegex(ValueError, "foreign"):
            extract_resources(binding, state)
        binding, state = installation()
        state["resources"][0]["instances"][0]["deposed"] = "old"
        with self.assertRaisesRegex(ValueError, "unsettled"):
            extract_resources(binding, state)

    def test_success_and_interrupted_attempts(self):
        result = extract_attempts([demo()], BEGIN, END, confirmed=True)
        self.assertTrue(result["complete"], result["missing"])
        self.assertEqual(result["successful_jobs"], 3)
        self.assertEqual(len(result["attempts"]), 4)
        self.assertEqual(result["attempts"][1]["outcome"], "interrupted")
        self.assertFalse(extract_attempts([demo()], BEGIN, END)["complete"])

    def test_capped_queue_terminal_records(self):
        evidence = demo()
        evidence["runs"]["queue-holder"] = 4
        evidence["queue_results"] = [success(4, 41, "i-d1", 15)]
        result = extract_attempts([evidence], BEGIN, END, confirmed=True)
        self.assertTrue(result["complete"], result["missing"])
        self.assertEqual(result["successful_jobs"], 4)

    def test_rollout_without_terminal_record_is_incomplete(self):
        evidence = demo()
        evidence.pop("upgrade_result")
        evidence["upgrade"] = {"active_job": {"id": 31, "run_id": 3}}
        result = extract_attempts([evidence], BEGIN, END, confirmed=True)
        self.assertFalse(result["complete"])
        self.assertIn("dispatched", " ".join(result["missing"]))
        self.assertEqual(result["successful_jobs"], 2)

    def test_observation_boundary_cannot_claim_complete(self):
        result = extract_attempts([demo()], utc("2026-12-18T00:01:30Z"), END, confirmed=True)
        self.assertFalse(result["complete"])
        self.assertIn("boundary", " ".join(result["missing"]))


if __name__ == "__main__":
    unittest.main()
