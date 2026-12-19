#!/usr/bin/env python3
"""Derive private AWS cost manifests offline from installation and demo evidence."""
import argparse
import json
from pathlib import Path
import re
import sys
from urllib.parse import urlsplit

from aws_cost_metrics import stamp, utc
from aws_cost_usage import validate, write_private

BASE = Path(__file__).resolve().parent.parent
INSTANCE_ID = re.compile(r"i-[a-f0-9]+")
SNAPSHOT_ID = re.compile(r"snap-[a-f0-9]+")


def read(path):
    return json.loads(path.read_text())


def state_resource(state, module, resource_type, name, mode="managed"):
    matches = [r for r in state.get("resources", []) if
               (r.get("module"), r.get("mode"), r.get("type"), r.get("name")) ==
               (module, mode, resource_type, name)]
    if len(matches) != 1:
        raise ValueError(f"installation state lacks unique {module}.{resource_type}.{name}")
    instances = matches[0].get("instances", [])
    if any(i.get("deposed") is not None or i.get("status") == "tainted" for i in instances):
        raise ValueError(f"installation state has unsettled {resource_type}.{name}")
    return {i.get("index_key"): i["attributes"] for i in instances}


def require_keys(instances, expected, label):
    if set(instances) != set(expected):
        raise ValueError(f"installation state does not match expected {label} instances")
    return instances


def arn_identity(arn, account, region, service):
    parts = str(arn).split(":")
    if len(parts) < 6 or parts[0] != "arn" or parts[2:5] != [service, region, account]:
        raise ValueError(f"installation contains a foreign {service} resource")


def named(attributes, field, expected, account=None, region=None, service=None):
    if attributes.get(field) != expected:
        raise ValueError(f"installation resource name does not match expected {field}")
    if service is not None:
        arn_identity(attributes.get("arn"), account, region, service)
    return expected


def singleton(state, module, kind, name, mode="managed"):
    return require_keys(state_resource(state, module, kind, name, mode), [None], kind)[None]


def block_ebs(mapping):
    ebs = mapping.get("ebs")
    if isinstance(ebs, dict):
        return ebs
    if isinstance(ebs, list) and len(ebs) == 1:
        return ebs[0]
    return {}


def extract_resources(binding, state, extra_snapshots=()):
    account, region, pool = (binding.get(k) for k in ("account_id", "region", "pool"))
    if not re.fullmatch(r"[0-9]{12}", str(account)) or not re.fullmatch(r"[a-z0-9-]+", str(region)) or not re.fullmatch(r"[a-z][a-z0-9-]{2,39}", str(pool)):
        raise ValueError("invalid installation binding")
    if state.get("version") != 4:
        raise ValueError("unsupported Terraform state version")
    outputs = state.get("outputs", {})
    if outputs.get("pool_name", {}).get("value") != pool:
        raise ValueError("Terraform output pool does not match installation binding")
    asg = singleton(state, "module.workers", "aws_autoscaling_group", "worker")
    group = named(asg, "name", pool, account, region, "autoscaling")

    services = require_keys(state_resource(state, "module.runtime", "aws_lambda_function", "service"),
                            ["controller", "webhook"], "Lambda service")
    services["gateway"] = singleton(state, "module.runtime", "aws_lambda_function", "gateway")
    functions = [named(services[key], "function_name", f"{pool}-{key}", account, region, "lambda")
                 for key in sorted(services)]
    logs = require_keys(state_resource(state, "module.runtime", "aws_cloudwatch_log_group", "service"),
                        ["controller", "gateway", "webhook"], "Lambda log")
    log_groups = [named(logs[key], "name", f"/aws/lambda/{pool}-{key}", account, region, "logs")
                  for key in sorted(logs)]
    queues = []
    for key, suffix in (("reconcile", "reconcile"), ("dead_letter", "reconcile-dlq")):
        queue = singleton(state, "module.foundation", "aws_sqs_queue", key)
        queues.append(named(queue, "name", f"{pool}-{suffix}", account, region, "sqs"))
    table = singleton(state, "module.foundation", "aws_dynamodb_table", "pool")
    table_name = named(table, "name", f"{pool}-state", account, region, "dynamodb")

    apis = []
    for key in ("controller", "gateway"):
        api = singleton(state, "module.runtime", "aws_apigatewayv2_api", key)
        named(api, "name", f"{pool}-{key}")
        identifier = api.get("id")
        if not re.fullmatch(r"[a-z0-9]{10}", str(identifier)):
            raise ValueError("invalid installed API identifier")
        host = urlsplit(outputs.get(f"{key}_url", {}).get("value", "")).hostname
        suffix = "amazonaws.com.cn" if region.startswith("cn-") else "amazonaws.com"
        if host != f"{identifier}.execute-api.{region}.{suffix}":
            raise ValueError("API endpoint does not match Terraform resource/account region")
        apis.append(identifier)

    secrets = []
    for key, suffix in (("github_key", "github-private-key"), ("webhook", "github-webhook-secret")):
        secret = singleton(state, "module.foundation", "aws_secretsmanager_secret", key)
        # Only name and ARN are read; secret values and all other state fields
        # are deliberately excluded from the generated manifest.
        secrets.append(named(secret, "name", f"{pool}/{suffix}", account, region, "secretsmanager"))
    bucket = singleton(state, "module.foundation", "aws_s3_bucket", "artifacts")
    bucket_name = named(bucket, "bucket", f"{pool}-artifacts-{account}-{region}")

    image = singleton(state, "module.workers", "aws_ami", "worker", "data")
    if image.get("owner_id") != account:
        raise ValueError("worker AMI owner differs from installation account")
    template = singleton(state, "module.workers", "aws_launch_template", "worker")
    if template.get("image_id") != image.get("id") or not re.fullmatch(r"ami-[a-f0-9]+", str(image.get("id"))):
        raise ValueError("worker launch template does not match installed AMI")
    mappings = image.get("block_device_mappings") or []
    snapshots = {block_ebs(mapping).get("snapshot_id") for mapping in mappings}
    snapshots.discard(None)
    snapshots.discard("")
    snapshots.update(extra_snapshots)
    if not snapshots or any(not SNAPSHOT_ID.fullmatch(str(s)) for s in snapshots):
        raise ValueError("supply identified retained EBS snapshots from the verified AMI evidence")
    root = [block_ebs(mapping) for mapping in template.get("block_device_mappings", [])
            if mapping.get("device_name") == image.get("root_device_name")]
    if len(root) != 1 or root[0].get("volume_type") != "gp3":
        raise ValueError("installed root volume does not match gp3 cost model")
    gib = root[0].get("volume_size")
    if type(gib) is not int or gib <= 0:
        raise ValueError("installed root volume size is unknown")
    interfaces = template.get("network_interfaces", [])
    if len(interfaces) != 1 or interfaces[0].get("associate_public_ip_address") not in (True, False, "true", "false"):
        raise ValueError("installed worker IPv4 allocation mode is unknown")

    manifest = {"account_id": account, "region": region, "asg_names": [group],
                "lambda_functions": functions, "queue_names": queues,
                "dynamodb_tables": [table_name], "log_groups": log_groups,
                "snapshot_ids": sorted(snapshots), "api_ids": apis, "secret_ids": secrets,
                "artifact_buckets": [bucket_name], "root_disk_gib": gib,
                "public_worker_ipv4": interfaces[0]["associate_public_ip_address"] in (True, "true")}
    validate(manifest)
    return manifest


def event_time(timeline, kind, after=None):
    values = [utc(event["at"]) for event in timeline.get("events", [])
              if event.get("kind") == kind and event.get("at")]
    if after is not None:
        values = [value for value in values if value > after]
    return min(values, default=None)


def terminal_attempt(value):
    github, timeline = value.get("github_job", {}), value.get("timeline", {})
    if (not github or not timeline or github.get("id") != timeline.get("id")
            or github.get("run_id") != timeline.get("run_id")
            or github.get("runner_name") != timeline.get("runner_name")
            or github.get("runner_id") != timeline.get("runner_id")
            or github.get("status") != "completed" or timeline.get("status") != "completed"
            or github.get("conclusion") != "success" or timeline.get("conclusion") != "success"):
        raise ValueError("terminal fixture lacks matching successful job identity")
    identifier = timeline.get("instance_id")
    if (not INSTANCE_ID.fullmatch(str(identifier)) or not github.get("started_at") or not github.get("completed_at")
            or type(github.get("id")) is not int or type(github.get("run_id")) is not int
            or not github.get("runner_id") or not github.get("runner_name")
            or not {"self-hosted", "spotci"}.issubset(github.get("labels", []))
            or github["runner_name"] != f"spotci-{identifier}-{timeline.get('generation')}"):

        raise ValueError("terminal fixture lacks worker/timing evidence")
    start, end = utc(github["started_at"]), utc(github["completed_at"])
    if end <= start:
        raise ValueError("terminal fixture has invalid timing")
    return {"instance_id": identifier, "started_at": stamp(start), "finished_at": stamp(end),
            "outcome": "success", "job_id": timeline["id"], "run_id": timeline["run_id"],
            "source": "Matched GitHub completed job and SpotCI worker timeline"}


def interrupted_attempt(original, target):
    identifier = original.get("instance_id")
    if (not INSTANCE_ID.fullmatch(str(identifier)) or target.get("job", {}).get("id") != original.get("id")
            or target.get("job", {}).get("instance_id") != identifier
            or target.get("job", {}).get("run_id") != original.get("run_id")
            or target.get("spot", {}).get("instance_id") != identifier
            or target.get("spot", {}).get("lifecycle") != "spot"
            or original.get("recovery", {}).get("status") != "observed"
            or type(original.get("id")) is not int or type(original.get("run_id")) is not int):
        raise ValueError("interruption fixture lacks matching verified worker/recovery identity")
    start = event_time(original, "running")
    end = event_time(original, "worker_lost", start) if start is not None else None
    if start is None or end is None:
        raise ValueError("interruption fixture lacks running/loss observations")
    return {"instance_id": identifier, "started_at": stamp(start), "finished_at": stamp(end),
            "outcome": "interrupted", "job_id": original["id"], "run_id": original["run_id"],
            "source": "SpotCI running and durable worker_lost events; loss observation may follow actual termination"}


def extract_attempts(evidences, start, end, confirmed=False):
    records, issues, runs = {}, [], set()
    for index, evidence in enumerate(evidences):
        if evidence.get("success") is not True:
            issues.append(f"demo {index+1}: acceptance did not complete")
        declared = evidence.get("runs", {})
        for run in declared.values():
            if type(run) is int:
                runs.add(run)
            else:
                issues.append(f"demo {index+1}: dispatched run identity missing")
        candidates = []
        for label in ("smoke", "post_rollback", "upgrade_result"):
            if label in evidence:
                candidates.append((label, lambda label=label: terminal_attempt(evidence[label])))
        queue = evidence.get("queue_results", [])
        for item_index, result in enumerate(queue):
            candidates.append((f"queue result {item_index+1}", lambda result=result: terminal_attempt(result)))
        recovery = evidence.get("interruption_recovery")
        if recovery:
            candidates.extend((
                ("interrupted", lambda: interrupted_attempt(recovery["original"], evidence.get("interruption_target", {}))),
                ("recovered", lambda: terminal_attempt(recovery["result"]))))
        for label, parse in candidates:
            try:
                attempt = parse()
            except (KeyError, TypeError, ValueError):
                issues.append(f"demo {index+1}: incomplete {label} worker attempt")
                continue
            key = (attempt["run_id"], attempt["job_id"])
            if key in records and records[key] != attempt:
                issues.append("conflicting worker attempt records")
                continue
            records[key] = attempt
    # Every dispatched verification workflow needs at least one terminal
    # success or interruption record. An active rollout snapshot is not one.
    observed_runs = {attempt["run_id"] for attempt in records.values()}
    unresolved = sorted(runs - observed_runs)
    if unresolved:
        issues.append(f"{len(unresolved)} dispatched run(s) lack completed worker timing evidence")
    if observed_runs - runs:
        issues.append("extracted attempt is not linked to a declared verification run")
    included = []
    for attempt in records.values():
        lower, upper = utc(attempt["started_at"]), utc(attempt["finished_at"])
        if upper <= start or lower >= end:
            continue
        if lower < start or upper > end:
            issues.append("worker attempt overlaps observation window boundary")
        included.append(attempt)
    included.sort(key=lambda a: (a["started_at"], a["instance_id"]))
    if not confirmed:
        issues.append("whole-window attempt coverage has not been confirmed by operator")
    if not included:
        issues.append("no worker attempts observed in busy window")
    return {"complete": not issues, "source": "Verified SpotCI AWS demo evidence and operator-confirmed isolation" if confirmed else "Partial SpotCI AWS demo evidence",
            "start": stamp(start), "end": stamp(end), "successful_jobs": sum(a["outcome"] == "success" for a in included),
            "attempts": included, "missing": issues}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    resources = commands.add_parser("resources")
    resources.add_argument("--installation", required=True, type=Path)
    resources.add_argument("--retained-snapshot-id", action="append", default=[])
    resources.add_argument("--output", required=True, type=Path)
    attempts = commands.add_parser("attempts")
    attempts.add_argument("--evidence", required=True, action="append", type=Path)
    attempts.add_argument("--start", required=True)
    attempts.add_argument("--end", required=True)
    attempts.add_argument("--confirm-complete-window", action="store_true",
                          help="Assert no unrecorded worker attempts occurred in the selected window")
    attempts.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    if args.output.resolve().is_relative_to(BASE):
        raise ValueError("private cost manifests must be outside the public repository checkout")
    if args.command == "resources":
        result = extract_resources(read(args.installation / "installation.json"),
                                   read(args.installation / "terraform.tfstate"), args.retained_snapshot_id)
    else:
        start, end = utc(args.start), utc(args.end)
        if not start < end:
            raise ValueError("positive observation window required")
        result = extract_attempts([read(p) for p in args.evidence], start, end, args.confirm_complete_window)
    write_private(args.output, result)
    print("Wrote private resource manifest" if args.command == "resources" else
          f"Wrote attempt manifest: {len(result['attempts'])} observed executions, complete={result['complete']}")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, KeyError, TypeError) as exc:
        # Terraform/evidence data may contain sensitive fields. Do not print
        # raw dictionaries or exception context outside our expected labels.
        print(str(exc), file=sys.stderr)
        sys.exit(1)
