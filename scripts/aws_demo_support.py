"""Shared command and evidence helpers for the live AWS acceptance demo."""
import json
import os
import re
from pathlib import Path
import subprocess
import time


class CommandError(RuntimeError):
    pass


def command(*args, input_text=None, timeout=60, env=None):
    result = subprocess.run(args, input=input_text, text=True, capture_output=True,
                            timeout=timeout, env=env)
    if result.returncode:
        # Command arguments or output may contain installation details.
        raise CommandError(f"{Path(args[0]).name} exited {result.returncode}")
    return result.stdout.strip()


def poll(fn, description, timeout, interval=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            value = fn()
        except CommandError:
            value = None
        if value:
            return value
        time.sleep(interval)
    raise RuntimeError(description)


class Installation:
    def __init__(self, config, outputs, binary, env):
        self.config = config
        self.outputs = outputs
        self.binary = str(binary)
        self.env = env
        self.pool = config["pool"]
        self.repo = config["github_repository"]
        self.org = self.repo.split("/", 1)[0]
        self.region = config["region"]

    def aws(self, *args):
        value = command("aws", "--no-cli-pager", "--region", self.region,
                        "--output", "json", *args, env=self.env)
        return json.loads(value) if value else None

    def gh(self, *args):
        return command("gh", *args, env=self.env)

    def cli_flags(self):
        return ("--provider", "aws", "--aws-region", self.region,
                "--aws-role", self.outputs["operator_role_arn"],
                "--url", self.outputs["controller_url"])

    def cli(self, *args):
        return json.loads(command(self.binary, *args, *self.cli_flags(), "--json", env=self.env))

    def mcp(self, name, args):
        req = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
               "params": {"name": name, "arguments": args}}
        response = json.loads(command(self.binary, "mcp", "serve", "--stdio", *self.cli_flags(),
                                      input_text=json.dumps(req) + "\n", env=self.env))
        if "error" in response or response["result"].get("isError"):
            raise RuntimeError("MCP tool call failed")
        return response["result"]["structuredContent"]

    def group(self):
        groups = self.aws("autoscaling", "describe-auto-scaling-groups",
                          "--auto-scaling-group-names", self.pool)["AutoScalingGroups"]
        if len(groups) != 1:
            raise RuntimeError("Expected dedicated verification group")
        group = groups[0]
        arn = group["AutoScalingGroupARN"].split(":")
        tags = {t["Key"]: t["Value"] for t in group["Tags"]}
        if arn[3] != self.region or arn[4] != self.config["account_id"] or tags.get("spotci:managed") != "true" or tags.get("spotci:pool") != self.pool:
            raise RuntimeError("Worker group ownership check failed")
        dist = group["MixedInstancesPolicy"]["InstancesDistribution"]
        if dist["OnDemandBaseCapacity"] or dist["OnDemandPercentageAboveBaseCapacity"]:
            raise RuntimeError("Worker group admits on-demand capacity")
        if group["MinSize"] != 0 or group["MaxSize"] != self.config.get("max_capacity", 2):
            raise RuntimeError("Unexpected worker capacity policy")
        if not 0 <= group["DesiredCapacity"] <= group["MaxSize"] or len(group["Instances"]) > group["MaxSize"]:
            raise RuntimeError("Worker capacity exceeds configured cap")
        return group

    def volumes(self):
        return self.aws("ec2", "describe-volumes", "--filters",
                        f"Name=tag:spotci:pool,Values={self.pool}",
                        "Name=tag:spotci:managed,Values=true")["Volumes"]

    def instances(self):
        result = self.aws("ec2", "describe-instances", "--filters",
                          f"Name=tag:spotci:pool,Values={self.pool}",
                          "Name=tag:spotci:managed,Values=true")
        return [i for r in result["Reservations"] for i in r["Instances"]]

    def registered(self):
        return self.gh("api", "--paginate", f"orgs/{self.org}/actions/runners?per_page=100",
                       "--jq", ".runners[].name").splitlines()

    def idle(self, runners):
        group = self.group()
        registrations = self.registered()
        instances = self.instances()
        if group["DesiredCapacity"] or group["Instances"] or self.volumes():
            return None
        if any(i.get("InstanceLifecycle") != "spot" for i in instances):
            raise RuntimeError("Tagged verification pool contains an on-demand worker")
        if any(i["State"]["Name"] != "terminated" for i in instances):
            return None
        names = runners | {f"spotci-{i['InstanceId']}-1" for i in instances}
        if names.intersection(registrations):
            return None
        fleet = self.cli("fleet")
        if fleet["queued"] or fleet["running"] or fleet["pool"]["worker_count"]:
            return None
        return {"target_size": 0, "instances": 0, "worker_disks": 0, "stale_registrations": 0}

    def check_instance(self, instance_id, live=False):
        results = [i for i in self.instances() if i["InstanceId"] == instance_id]
        if len(results) != 1:
            return None
        instance = results[0]
        if instance.get("InstanceLifecycle") != "spot":
            raise RuntimeError("Correlated worker was not a Spot instance")
        if live:
            if instance["State"]["Name"] != "running":
                return None
            group = self.group()
            if instance_id not in {i["InstanceId"] for i in group["Instances"]}:
                return None
        return {"instance_id": instance_id, "lifecycle": "spot", "state": instance["State"]["Name"],
                "type": instance["InstanceType"], "launch_time": instance["LaunchTime"]}

    def run_state(self, run):
        return json.loads(self.gh("api", f"repos/{self.repo}/actions/runs/{run}"))

    def jobs(self, run, attempt):
        payload = json.loads(self.gh("api", f"repos/{self.repo}/actions/runs/{run}/attempts/{attempt}/jobs?per_page=100"))
        if payload["total_count"] == 0:
            return None
        if payload["total_count"] != 1 or payload["jobs"][0]["name"] != "Verify SpotCI worker":
            raise RuntimeError("Unexpected verification workflow jobs")
        return payload["jobs"][0]

    def find_run(self, request):
        values = json.loads(self.gh("run", "list", "-R", self.repo, "--workflow", "verify.yml",
                                  "--event", "workflow_dispatch", "--limit", "50", "--json", "databaseId,displayTitle"))
        matches = [r["databaseId"] for r in values if r["displayTitle"] == f"AWS verification ({request})"]
        if len(matches) > 1:
            raise RuntimeError("Duplicate verification workflow dispatch")
        return matches[0] if matches else None

    def verify_run(self, run, request):
        data = self.run_state(run)
        if (data["display_title"] != f"AWS verification ({request})" or
                data["repository"]["full_name"].lower() != self.repo.lower() or
                data["event"] != "workflow_dispatch" or data["path"].split("@")[0] != ".github/workflows/verify.yml"):
            raise RuntimeError("Run identity does not match verification fixture")
        return data

    def correlation(self, run, raw):
        if raw["status"] not in ("in_progress", "completed") or not raw.get("runner_name"):
            return None
        if not {"self-hosted", "spotci"}.issubset(raw["labels"]):
            raise RuntimeError("Verification job ran with unexpected labels")
        timeline = self.cli("jobs", "get", str(raw["id"]))
        if timeline["run_id"] != run or timeline["repository"].lower() != self.repo.lower() or timeline["id"] != raw["id"]:
            raise RuntimeError("SpotCI job identity does not match GitHub")
        instance = timeline.get("instance_id")
        if not instance or not timeline.get("runner_name") or not timeline.get("runner_id"):
            return None
        if raw["runner_name"] != timeline["runner_name"] or raw["runner_id"] != timeline["runner_id"] or timeline["runner_name"] != f"spotci-{instance}-1" or timeline["generation"] != 1:
            raise RuntimeError("GitHub runner identity does not match EC2 worker")
        return timeline

    def verify_terminal(self, run, raw, timeline):
        if raw["status"] != "completed" or raw["conclusion"] != "success":
            return None
        if timeline["status"] != "completed" or timeline["conclusion"] != "success":
            return None
        if (raw.get("run_id") != run or timeline.get("run_id") != run or
                raw.get("id") != timeline.get("id") or raw.get("runner_id") != timeline.get("runner_id") or
                raw.get("runner_name") != timeline.get("runner_name") or not raw.get("started_at") or
                not raw.get("completed_at")):
            raise RuntimeError("Terminal fixture is missing worker attribution or timing evidence")
        if not {"queued", "booting", "running", "finished", "retired"}.issubset({e["kind"] for e in timeline["events"]}):
            return None
        explanation = self.cli("jobs", "explain", str(raw["id"]))
        agent = self.mcp("get_timeline", {"job_id": raw["id"]})
        if explanation["job"]["id"] != raw["id"] or explanation["reason"] != "completed":
            raise RuntimeError("CLI explanation does not match successful workflow")
        if agent.get("id", agent.get("job", {}).get("id")) != raw["id"]:
            raise RuntimeError("MCP timeline does not match successful workflow")
        return {"github_job": raw, "timeline": timeline, "explanation": explanation,
                "mcp": agent}

    def controller_cold_start(self, version, start_ms, end_ms):
        output = self.aws("logs", "filter-log-events", "--log-group-name", f"/aws/lambda/{self.pool}-controller",
                          "--start-time", str(start_ms), "--end-time", str(end_ms))
        return cold_start_evidence(output["events"], version, start_ms, end_ms)


def cold_start_evidence(events, version, start_ms, end_ms):
    """Return only structured AWS runtime evidence of a new Lambda environment."""
    starts = {}
    reports = {}
    for event in events:
        at = event["timestamp"]
        if not start_ms <= at <= end_ms:
            continue
        message = event["message"]
        started = re.search(r"START RequestId:\s+(\S+)\s+Version:\s+(\S+)", message)
        if started and started[2] == str(version):
            starts[started[1]] = at
        reported = re.search(r"REPORT RequestId:\s+(\S+).*?Init Duration:\s+([0-9.]+)\s+ms", message, re.S)
        if reported:
            reports[reported[1]] = (at, float(reported[2]))
    for request_id, started in sorted(starts.items(), key=lambda row: row[1]):
        reported = reports.get(request_id)
        if reported and reported[0] >= started:
            return {"request_id": request_id, "function_version": str(version), "start_ms": started,
                    "report_ms": reported[0], "init_duration_ms": reported[1]}
    return None
