import importlib.util
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock

from aws_demo_support import Installation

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


if __name__ == "__main__":
    unittest.main()
