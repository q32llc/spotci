import copy
import unittest

from aws_cost_metrics import utc
from aws_cost_replay import replay
from aws_cost_workers import group_lifetimes
from test_aws_cost_usage import FakeAWS, fixture


def replay_fixture():
    resources, worksheet, idle = fixture()
    resources["log_groups"] = ["fixture-logs"]
    resources.update(root_disk_gib=30, public_worker_ipv4=True)
    worksheet["items"].append({"id": "log_storage", "basis": "monthly",
                               "usage": {"quantity": None}})
    idle.update(kind="idle", resources=resources, account_id=resources["account_id"],
                region=resources["region"], success_source="verified idle day")
    idle["inventory"]["logs"]["fixture-logs"] = {"stored_bytes": 2 * 1024**3}
    busy = copy.deepcopy(idle)
    busy.update(kind="busy", hours=2, successful_jobs=5, success_source="verified busy jobs",
                start="2026-12-17T00:00:00Z", end="2026-12-17T02:00:00Z",
                observed_at="2026-12-17T02:01:00Z")
    busy["metrics"]["lambda/worker/invocations"]["sum"] = 340
    busy["inventory"]["logs"]["fixture-logs"]["stored_bytes"] = 1024**3
    busy["busy_service_cost_status"] = "stale preliminary estimate"
    # Derived totals are deliberately wrong to verify replay uses raw meters.
    idle["metric_totals"] = {"lambda_invocations": 999999}
    busy["metric_totals"] = {"lambda_invocations": 0}
    attempts = {"complete": True, "source": "fixture complete timelines",
                "start": busy["start"], "end": busy["end"], "successful_jobs": 5,
                "attempts": [{"instance_id": f"i-{i}", "outcome": "success",
                              "started_at": "2026-12-17T00:10:00Z",
                              "finished_at": "2026-12-17T00:20:00Z"} for i in range(5)]}
    return worksheet, busy, idle, attempts


class ReplayTests(unittest.TestCase):
    def test_replay_uses_preserved_meters_and_later_storage(self):
        worksheet, busy, idle, attempts = replay_fixture()
        original = copy.deepcopy((worksheet, busy, idle, attempts))
        result, evidence = replay(worksheet, busy, idle, attempts)
        values = {item["id"]: item["usage"] for item in result["items"]}
        self.assertEqual(values["idle_lambda_invocations"]["quantity"], 1440)
        self.assertEqual(values["job_lambda_invocations"]["quantity"], 220)
        self.assertEqual(values["job_lambda_invocations"]["window_successes"], 5)
        self.assertEqual(values["log_storage"]["quantity"], 2)
        self.assertIsNone(values["job_lambda_compute"]["quantity"])
        self.assertEqual(evidence["mode"], "offline_replay")
        self.assertNotEqual(evidence["busy"]["busy_service_cost_status"], "stale preliminary estimate")
        self.assertEqual((worksheet, busy, idle, attempts), original)

    def test_explicit_snapshot_turnover_uses_later_retained_inventory(self):
        worksheet, busy, idle, attempts = replay_fixture()
        worksheet["items"].append({"id": "ami_snapshots", "basis": "monthly", "usage": {"quantity": None}})
        busy["resources"]["snapshot_ids"] = ["snap-a1", "snap-b2"]
        idle["resources"]["snapshot_ids"] = ["snap-b2", "snap-c3"]
        busy["inventory"]["snapshots"] = {
            "snap-a1": {"state": "completed", "full_snapshot_bytes": 100 * 1024**3},
            "snap-b2": {"state": "completed", "full_snapshot_bytes": 10 * 1024**3},
        }
        idle["inventory"]["snapshots"] = {
            "snap-b2": {"state": "completed", "full_snapshot_bytes": 10 * 1024**3},
            "snap-c3": {"state": "completed", "full_snapshot_bytes": 11 * 1024**3},
        }
        with self.assertRaisesRegex(ValueError, "snapshot scope changed"):
            replay(worksheet, busy, idle, attempts)
        result, evidence = replay(worksheet, busy, idle, attempts, allow_snapshot_change=True)
        snapshot = next(i["usage"] for i in result["items"] if i["id"] == "ami_snapshots")
        self.assertEqual(snapshot["quantity"], 21)
        self.assertEqual(snapshot["evidence"], "estimate")
        self.assertEqual(evidence["snapshot_turnover"]["removed_ids"], ["snap-a1"])
        self.assertEqual(evidence["snapshot_turnover"]["added_ids"], ["snap-c3"])
        self.assertEqual(evidence["busy_resources"]["snapshot_ids"], ["snap-a1", "snap-b2"])
        self.assertEqual(evidence["idle_resources"]["snapshot_ids"], ["snap-b2", "snap-c3"])
        self.assertIsNone(evidence["idle"]["retained_snapshot_storage_estimate"]["actual_billed_incremental_gib"])
        idle["resources"]["root_disk_gib"] = 40
        with self.assertRaisesRegex(ValueError, "scope"):
            replay(worksheet, busy, idle, attempts, allow_snapshot_change=True)
        busy["resources"].pop("root_disk_gib")
        idle["resources"].pop("root_disk_gib")
        with self.assertRaisesRegex(ValueError, "root disk"):
            replay(worksheet, busy, idle, attempts, allow_snapshot_change=True)

    def test_scope_and_window_mismatch(self):
        worksheet, busy, idle, attempts = replay_fixture()
        idle["resources"]["log_groups"] = ["foreign"]
        with self.assertRaisesRegex(ValueError, "scope"):
            replay(worksheet, busy, idle, attempts)
        worksheet, busy, idle, attempts = replay_fixture()
        idle["start"] = "2026-12-18T01:00:00Z"
        idle["hours"] = 23
        with self.assertRaisesRegex(ValueError, "24 hours"):
            replay(worksheet, busy, idle, attempts)
        worksheet, busy, idle, attempts = replay_fixture()
        idle["start"], idle["end"] = "2026-12-17T01:00:00Z", "2026-12-18T01:00:00Z"
        with self.assertRaisesRegex(ValueError, "overlap"):
            replay(worksheet, busy, idle, attempts)

    def test_attempt_success_count_and_window_mismatch(self):
        worksheet, busy, idle, attempts = replay_fixture()
        attempts["successful_jobs"] = 4
        with self.assertRaisesRegex(ValueError, "count"):
            replay(worksheet, busy, idle, attempts)
        worksheet, busy, idle, attempts = replay_fixture()
        attempts["attempts"][0]["finished_at"] = "2026-12-17T03:00:00Z"
        with self.assertRaisesRegex(ValueError, "timing"):
            replay(worksheet, busy, idle, attempts)


class HistoricalLifetimeTests(unittest.TestCase):
    def test_pre_window_retirement_does_not_require_expired_metadata(self):
        account, region, pool = "123456789012", "us-east-1", "fixture"
        group = {"AutoScalingGroupARN": f"arn:aws:autoscaling:{region}:{account}:group",
                 "Tags": [{"Key": "spotci:managed", "Value": "true"},
                          {"Key": "spotci:pool", "Value": pool}],
                 "CreatedTime": "2026-12-16T00:00:00Z", "DesiredCapacity": 0, "Instances": []}
        activity = {"AutoScalingGroupName": pool, "StatusCode": "Successful",
                    "Description": "Terminating EC2 instance: i-a1",
                    "StartTime": "2026-12-17T00:00:00Z", "EndTime": "2026-12-17T00:01:00Z"}
        aws = FakeAWS({
            ("autoscaling", "describe-auto-scaling-groups"): {"AutoScalingGroups": [group]},
            ("autoscaling", "describe-scaling-activities"): {"Activities": [activity]},
            ("ec2", "describe-instances"): {"Reservations": []},
        })
        start, end = utc("2026-12-18T00:00:00Z"), utc("2026-12-19T00:00:00Z")
        value = group_lifetimes(aws, account, region, pool, start, end)
        self.assertEqual(value["unknown"], [])
        self.assertEqual(value["workers"], [])
        activity["EndTime"] = "2026-12-18T00:01:00Z"
        value = group_lifetimes(aws, account, region, pool, start, end)
        self.assertEqual(len(value["unknown"]), 1)


if __name__ == "__main__":
    unittest.main()
