import datetime as dt
import unittest

from aws_cost_metrics import get_metrics, lambda_billed, metric, sum_metric, utc
from aws_cost_usage import collect, update_worksheet
from aws_cost_workers import categorize_workers, spot_integral

START = utc("2026-12-18T00:00:00Z")
END = utc("2026-12-18T00:02:00Z")


class FakeAWS:
    def __init__(self, responses):
        self.responses = responses
        self.calls = []

    def call(self, service, operation, *args):
        self.calls.append((service, operation))
        return self.responses[(service, operation)]


class MetricTests(unittest.TestCase):
    def test_unknown_and_observed_zero(self):
        aws = FakeAWS({("cloudwatch", "get-metric-data"): {"MetricDataResults": [
            {"Id": "m0", "StatusCode": "Complete", "Timestamps": ["2026-12-18T00:00:00Z"], "Values": [0]},
            {"Id": "m0", "StatusCode": "Complete", "Timestamps": ["2026-12-18T00:01:00Z"], "Values": [0]},
            {"Id": "m1", "StatusCode": "Complete", "Timestamps": [], "Values": []},
            {"Id": "m2", "StatusCode": "PartialData", "Timestamps": ["2026-12-18T00:00:00Z"], "Values": [5]},
        ]}})
        definitions = {key: metric("test", key, {}) for key in ("zero", "missing", "partial")}
        output = get_metrics(aws, definitions, START, END, 60)
        self.assertEqual(output["zero"]["sum"], 0)
        self.assertTrue(output["zero"]["complete_periods"])
        self.assertEqual(output["missing"]["status"], "unknown")
        self.assertEqual(output["partial"]["status"], "unknown")
        self.assertIsNone(sum_metric(output, ["zero", "missing"]))

    def test_lambda_exact_billed_duration(self):
        aws = FakeAWS({("logs", "filter-log-events"): {"events": [
            {"message": "REPORT RequestId: hidden Duration: 100.00 ms Billed Duration: 200 ms Memory Size: 256 MB"},
            {"message": "REPORT RequestId: hidden Duration: 250.00 ms Billed Duration: 300 ms Memory Size: 512 MB"},
        ]}})
        resources = {"lambda_functions": ["worker"], "log_groups": ["/aws/lambda/worker"]}
        metrics = {"lambda/worker/invocations": {"status": "observed", "sum": 2}}
        output = lambda_billed(aws, resources, metrics, START, END)
        self.assertAlmostEqual(output["worker"]["gb_seconds"], .2)
        self.assertNotIn("hidden", str(output))
        metrics["lambda/worker/invocations"]["sum"] = 3
        self.assertEqual(lambda_billed(aws, resources, metrics, START, END)["worker"]["status"], "unknown")

    def test_wrong_account_stops_before_resource_read(self):
        aws = FakeAWS({("sts", "get-caller-identity"): {"Account": "999999999999"}})
        with self.assertRaisesRegex(ValueError, "account"):
            collect(aws, {"account_id": "123456789012"}, START, END)
        self.assertEqual(aws.calls, [("sts", "get-caller-identity")])


class WorkerTests(unittest.TestCase):
    def test_spot_integral_price_changes(self):
        rows = [{"Timestamp": "2026-12-18T00:00:00Z", "SpotPrice": ".04"},
                {"Timestamp": "2026-12-18T00:01:00Z", "SpotPrice": ".08"}]
        value, hours = spot_integral(rows, START, END)
        self.assertAlmostEqual(hours, 2 / 60)
        self.assertAlmostEqual(value, .002)
        self.assertIsNone(spot_integral(rows[1:], START, END))

    def test_worker_attempt_accounting(self):
        rows = [{"Timestamp": "2026-12-18T00:00:00Z", "SpotPrice": ".06"}]
        groups = [{"unknown": [], "workers": [{
            "instance_id": "i-1", "launch_at": "2026-12-18T00:00:00Z",
            "end_at": "2026-12-18T00:02:00Z",
            "start_in_window": "2026-12-18T00:00:00Z",
            "end_in_window": "2026-12-18T00:02:00Z", "price_history": rows}]}]
        attempts = {"complete": True, "source": "test timeline", "attempts": [
            {"instance_id": "i-1", "started_at": "2026-12-18T00:00:10Z",
             "finished_at": "2026-12-18T00:00:40Z", "outcome": "interrupted"},
            {"instance_id": "i-1", "started_at": "2026-12-18T00:01:00Z",
             "finished_at": "2026-12-18T00:01:40Z", "outcome": "success"}]}
        result, error = categorize_workers(groups, attempts, START, END)
        self.assertIsNone(error)
        self.assertAlmostEqual(result["successful_compute"]["hours"], 40 / 3600)
        self.assertAlmostEqual(result["failed_and_interrupted_compute"]["hours"], 30 / 3600)
        self.assertAlmostEqual(result["boot_and_retire"]["hours"], 50 / 3600)
        self.assertAlmostEqual(sum(item["usd"] for item in result.values()), .002)
        attempts["complete"] = False
        self.assertIsNone(categorize_workers(groups, attempts, START, END)[0])


def fixture():
    resources = {"account_id": "123456789012", "region": "us-east-1", "asg_names": ["pool"],
                 "lambda_functions": ["worker"], "queue_names": [], "dynamodb_tables": [],
                 "log_groups": [], "snapshot_ids": [], "api_ids": [], "secret_ids": [],
                 "artifact_buckets": []}
    keys = {"idle_compute": "monthly", "idle_lambda_invocations": "monthly",
            "idle_lambda_compute": "monthly", "job_lambda_invocations": "per_success",
            "job_lambda_compute": "per_success", "retained_ebs": "monthly"}
    worksheet = {"provider": "aws", "region": "us-east-1", "monthly_hours": 730,
                 "items": [{"id": k, "basis": b, "usage": {"quantity": None}} for k,b in keys.items()]}
    evidence = {"hours": 24, "start": "2026-12-18T00:00:00Z", "end": "2026-12-19T00:00:00Z",
                "observed_at": "2026-12-19T00:01:00Z", "successful_jobs": 0,
                "metrics": {"asg/pool/GroupTotalInstances": {"complete_periods": True, "maximum": 0},
                            "lambda/worker/invocations": {"status": "observed", "sum": 1440}},
                "lambda_billed": {"worker": {"status": "unknown"}},
                "inventory": {"tables": {}, "logs": {}, "secrets": {}, "volumes": {}},
                "workers": []}
    return resources, worksheet, evidence


class WorksheetTests(unittest.TestCase):
    def test_idle_zero_and_missing_billed_duration(self):
        resources, worksheet, evidence = fixture()
        update_worksheet(worksheet, resources, evidence, "idle", None, None)
        by_id = {item["id"]: item["usage"] for item in worksheet["items"]}
        self.assertEqual(by_id["idle_compute"]["quantity"], 0)
        self.assertEqual(by_id["idle_compute"]["evidence"], "measured")
        self.assertEqual(by_id["idle_lambda_invocations"]["quantity"], 1440)
        self.assertIsNone(by_id["idle_lambda_compute"]["quantity"])
        self.assertIsNone(by_id["retained_ebs"]["quantity"])

    def test_snapshot_upper_bound_and_incomplete_inventory(self):
        resources, worksheet, evidence = fixture()
        resources["snapshot_ids"] = ["snap-a1", "snap-b2"]
        worksheet["items"].append({"id": "ami_snapshots", "basis": "monthly", "usage": {"quantity": None}})
        evidence["inventory"]["snapshots"] = {
            "snap-a1": {"state": "completed", "full_snapshot_bytes": 10 * 1024**3, "logical_volume_gib": 20},
            "snap-b2": {"state": "completed", "full_snapshot_bytes": None, "logical_volume_gib": 20},
        }
        update_worksheet(worksheet, resources, evidence, "idle", None, None)
        snapshot = next(i["usage"] for i in worksheet["items"] if i["id"] == "ami_snapshots")
        self.assertEqual(snapshot["quantity"], 30)
        self.assertEqual(snapshot["evidence"], "estimate")
        self.assertIn("upper bound", snapshot["source"])
        self.assertEqual(evidence["retained_snapshot_storage_estimate"]["logical_capacity_fallback_count"], 1)
        self.assertIsNone(evidence["retained_snapshot_storage_estimate"]["actual_billed_incremental_gib"])
        resources, worksheet, incomplete = fixture()
        resources["snapshot_ids"] = ["snap-a1", "snap-b2"]
        worksheet["items"].append({"id": "ami_snapshots", "basis": "monthly", "usage": {"quantity": None}})
        incomplete["inventory"]["snapshots"] = {
            "snap-a1": {"state": "completed", "full_snapshot_bytes": 10 * 1024**3},
            "snap-b2": {"state": "pending", "logical_volume_gib": 20},
        }
        update_worksheet(worksheet, resources, incomplete, "idle", None, None)
        snapshot = next(i["usage"] for i in worksheet["items"] if i["id"] == "ami_snapshots")
        self.assertIsNone(snapshot["quantity"])

    def test_busy_subtracts_idle_and_does_not_infer_from_sparse_metrics(self):
        resources, worksheet, idle = fixture()
        update_worksheet(worksheet, resources, idle, "idle", None, None)
        _, _, busy = fixture()
        busy["hours"], busy["successful_jobs"] = 2, 5
        busy["metrics"]["lambda/worker/invocations"]["sum"] = 340
        update_worksheet(worksheet, resources, busy, "busy", idle, None)
        by_id = {item["id"]: item["usage"] for item in worksheet["items"]}
        self.assertEqual(by_id["job_lambda_invocations"]["quantity"], 220)
        self.assertEqual(by_id["job_lambda_invocations"]["window_successes"], 5)
        self.assertIsNone(by_id["job_lambda_compute"]["quantity"])
        self.assertEqual(by_id["idle_lambda_invocations"]["quantity"], 1440)


if __name__ == "__main__":
    unittest.main()
