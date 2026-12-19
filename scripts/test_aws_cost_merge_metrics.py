import copy
import unittest

from aws_cost_merge_metrics import merge
from aws_cost_metrics import metric_definitions
from test_aws_cost_usage import fixture


def sample():
    resources, _, original = fixture()
    resources["log_groups"] = ["/aws/lambda/worker"]
    resources["api_ids"] = ["api"]
    original.update(kind="busy", resources=resources, account_id=resources["account_id"],
                    region=resources["region"], successful_jobs=2,
                    success_source="verified fixture jobs", hours=2 / 60,
                    start="2026-12-18T00:00:00Z", end="2026-12-18T00:02:00Z",
                    observed_at="2026-12-18T00:03:00Z")
    definitions = metric_definitions(resources)

    def record(key, points, total):
        return {"status": "observed", "definition": definitions[key],
                "period_seconds": 60, "expected_periods": 2, "points": points,
                "sum": total, "maximum": total, "minimum": 0,
                "complete_periods": points == 2}

    invocation = "lambda/worker/invocations"
    logs = "logs//aws/lambda/worker/incoming_bytes"
    api = "api/api/count"
    original["metrics"] = {
        invocation: record(invocation, 1, 2),
        api: record(api, 2, 5),
        logs: {"status": "unknown", "definition": definitions[logs]},
        "asg/pool/GroupTotalInstances": {"status": "observed", "sum": 1},
    }
    original["lambda_billed"] = {"worker": {"status": "observed", "reports": 2, "gb_seconds": .5}}
    original["workers"] = [{"unknown": [], "workers": [{"instance_id": "i-preserved"}]}]
    original["worker_cost_estimate"] = {"hours": 1}
    original["inventory"]["logs"] = {"/aws/lambda/worker": {"stored_bytes": 10}}
    original["metric_totals"] = {"stale": 1}
    later = copy.deepcopy(original)
    later["observed_at"] = "2026-12-18T01:00:00Z"
    later["metrics"].update({
        invocation: record(invocation, 2, 3),
        api: record(api, 2, 4),  # conflicting lower count; preserve the first
        logs: record(logs, 1, 1024**3),
        "asg/pool/GroupTotalInstances": {"status": "observed", "sum": 99},
    })
    later["lambda_billed"] = {"worker": {"status": "observed", "reports": 3, "gb_seconds": .75}}
    later["workers"] = []
    later["worker_cost_estimate"] = None
    later["inventory"]["logs"]["/aws/lambda/worker"]["stored_bytes"] = 999
    later["metric_totals"] = {"later_stale": 8}
    return original, later


class MergeTests(unittest.TestCase):
    def test_refresh_only_improved_service_evidence(self):
        original, later = sample()
        before = copy.deepcopy((original, later))
        result = merge(original, later)
        self.assertEqual(result["metric_totals"]["lambda_invocations"], 3)
        self.assertEqual(result["metric_totals"]["lambda_compute"], .75)
        self.assertEqual(result["metric_totals"]["api_requests"], 5)
        self.assertEqual(result["metric_totals"]["log_ingest"], 1)
        self.assertEqual(result["workers"], original["workers"])
        self.assertEqual(result["worker_cost_estimate"], original["worker_cost_estimate"])
        self.assertEqual(result["inventory"], original["inventory"])
        self.assertEqual(result["observed_at"], original["observed_at"])
        self.assertEqual(result["metrics"]["asg/pool/GroupTotalInstances"], original["metrics"]["asg/pool/GroupTotalInstances"])
        refresh = result["service_meter_refresh"]
        self.assertIn("api/api/count", refresh["retained_conflicting_metrics"])
        self.assertEqual(refresh["replaced_lambda_reports"], ["worker"])
        self.assertEqual((original, later), before)

    def test_refresh_does_not_use_mismatched_billed_reports(self):
        original, later = sample()
        later["lambda_billed"]["worker"] = {"status": "unknown", "reports": 2}
        result = merge(original, later)
        self.assertIsNone(result["metric_totals"]["lambda_compute"])
        self.assertEqual(result["lambda_billed"]["worker"]["status"], "unknown")
        self.assertEqual(result["service_meter_refresh"]["unmatched_lambda_reports"], ["worker"])

    def test_scope_window_count_and_observation_mismatch(self):
        original, later = sample()
        later["resources"]["snapshot_ids"] = ["snap-b2"]
        with self.assertRaisesRegex(ValueError, "scope"):
            merge(original, later)
        original, later = sample()
        later["start"] = "2026-12-18T00:01:00Z"
        later["hours"] = 1 / 60
        with self.assertRaisesRegex(ValueError, "identical busy window"):
            merge(original, later)
        original, later = sample()
        later["successful_jobs"] = 3
        with self.assertRaisesRegex(ValueError, "count"):
            merge(original, later)
        original, later = sample()
        later["observed_at"] = original["observed_at"]
        with self.assertRaisesRegex(ValueError, "later"):
            merge(original, later)

    def test_metric_definition_mismatch(self):
        original, later = sample()
        later["metrics"]["lambda/worker/invocations"]["definition"]["Dimensions"][0]["Value"] = "foreign"
        with self.assertRaisesRegex(ValueError, "definition"):
            merge(original, later)


if __name__ == "__main__":
    unittest.main()
