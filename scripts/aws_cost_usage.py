#!/usr/bin/env python3
"""Collect cost evidence for named AWS SpotCI resources without modifying them."""
import argparse
import datetime as dt
import json
import os
from pathlib import Path
import re
import sys

from aws_cost_metrics import AWS, AWSFailure, get_metrics, lambda_billed, metric_definitions, stamp, sum_metric, utc
from aws_cost_workers import categorize_workers, group_lifetimes, scoped_group

RESOURCE_LISTS = ("asg_names", "lambda_functions", "queue_names", "dynamodb_tables",
                  "log_groups", "snapshot_ids", "api_ids", "secret_ids", "artifact_buckets")


def load(path):
    return json.loads(path.read_text())


def validate(resources):
    if not re.fullmatch(r"[0-9]{12}", resources.get("account_id", "")) or not resources.get("region"):
        raise ValueError("resource manifest requires account_id and region")
    for key in RESOURCE_LISTS:
        values = resources.get(key)
        if not isinstance(values, list) or any(not isinstance(v, str) or not v.strip() for v in values):
            raise ValueError(f"resource manifest requires explicit {key} list")
        if len(values) != len(set(values)):
            raise ValueError(f"duplicate named resources in {key}")
    if not resources["asg_names"]:
        raise ValueError("at least one worker ASG name is required")


def write_private(path, value):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as handle:
        json.dump(value, handle, indent=2, sort_keys=True, allow_nan=False)
        handle.write("\n")


def query(aws, errors, label, service, operation, *args):
    try:
        return aws.call(service, operation, *args)
    except AWSFailure as exc:
        errors[label] = str(exc)
        return None


def inventory(aws, resources, errors):
    """Capture numeric metadata only; never read secret contents or log bodies."""
    observed = {"tables": {}, "logs": {}, "secrets": {}, "snapshots": {}, "volumes": {},
                "artifact_buckets": {}}
    for name in resources["dynamodb_tables"]:
        data = query(aws, errors, f"table/{name}", "dynamodb", "describe-table", "--table-name", name)
        if data:
            table = data["Table"]
            observed["tables"][name] = {"size_bytes": table.get("TableSizeBytes"),
                "billing_mode": table.get("BillingModeSummary", {}).get("BillingMode"),
                "secondary_indexes": len(table.get("GlobalSecondaryIndexes", []))}
    for name in resources["log_groups"]:
        data = query(aws, errors, f"log/{name}", "logs", "describe-log-groups", "--log-group-name-prefix", name)
        if data:
            exact = [group for group in data.get("logGroups", []) if group["logGroupName"] == name]
            if len(exact) == 1:
                observed["logs"][name] = {"stored_bytes": exact[0].get("storedBytes")}
    for name in resources["secret_ids"]:
        data = query(aws, errors, "secret metadata", "secretsmanager", "describe-secret", "--secret-id", name)
        if data:
            arn = data.get("ARN", "").split(":")
            if len(arn) > 5 and arn[3:5] == [resources["region"], resources["account_id"]]:
                observed["secrets"][name] = {"pending_deletion": bool(data.get("DeletedDate"))}
            else:
                errors["secret metadata"] = "secret ownership mismatch"
    if resources["snapshot_ids"]:
        data = query(aws, errors, "snapshots", "ec2", "describe-snapshots",
                     "--snapshot-ids", *resources["snapshot_ids"], "--owner-ids", resources["account_id"])
        if data:
            for snapshot in data.get("Snapshots", []):
                if snapshot.get("OwnerId") == resources["account_id"]:
                    observed["snapshots"][snapshot["SnapshotId"]] = {
                        "logical_volume_gib": snapshot.get("VolumeSize"),
                        "full_snapshot_bytes": snapshot.get("FullSnapshotSizeInBytes"),
                        "state": snapshot["State"]}
    for group in resources["asg_names"]:
        data = query(aws, errors, f"volumes/{group}", "ec2", "describe-volumes", "--filters",
                     f"Name=tag:spotci:pool,Values={group}", "Name=tag:spotci:managed,Values=true")
        if data and not data.get("NextToken"):
            observed["volumes"][group] = [{"size_gib": v["Size"], "type": v["VolumeType"],
                                           "state": v["State"]} for v in data.get("Volumes", [])]
    for name in resources["artifact_buckets"]:
        data = query(aws, errors, f"bucket/{name}", "s3api", "get-bucket-location", "--bucket", name,
                     "--expected-bucket-owner", resources["account_id"])
        if data is not None:
            region = data.get("LocationConstraint") or "us-east-1"
            if region == resources["region"]:
                observed["artifact_buckets"][name] = {"region": region}
                # The standard installer bucket is unversioned. List just
                # sizes and storage classes, never object keys or contents.
                version = query(aws, errors, f"bucket-versioning/{name}", "s3api",
                                "get-bucket-versioning", "--bucket", name,
                                "--expected-bucket-owner", resources["account_id"])
                if version is not None and not version.get("Status"):
                    sizes = query(aws, errors, f"bucket-sizes/{name}", "s3api",
                                  "list-objects-v2", "--bucket", name,
                                  "--expected-bucket-owner", resources["account_id"],
                                  "--query", "Contents[].{size:Size,storage_class:StorageClass}")
                    if isinstance(sizes, list) and all(row.get("storage_class") == "STANDARD" for row in sizes):
                        observed["artifact_buckets"][name]["current_standard_object_bytes"] = sum(row["size"] for row in sizes)

            else:
                errors[f"bucket/{name}"] = "bucket region mismatch"
    return observed


def collect(aws, resources, start, end):
    identity = aws.call("sts", "get-caller-identity")
    if identity.get("Account") != resources["account_id"]:
        raise ValueError("AWS account does not match resource manifest")
    for group in resources["asg_names"]:
        scoped_group(aws, resources["account_id"], resources["region"], group)
    period = 60
    age = dt.datetime.now(dt.timezone.utc) - start
    if age > dt.timedelta(days=63):
        period = 3600
    elif age > dt.timedelta(days=15):
        period = 300
    if start.timestamp() % period or end.timestamp() % period:
        raise ValueError(f"window must align to {period}-second CloudWatch periods")
    evidence = {"account_id": resources["account_id"], "region": resources["region"],
                "start": stamp(start), "end": stamp(end), "hours": (end-start).total_seconds()/3600,
                "observed_at": stamp(dt.datetime.now(dt.timezone.utc)), "errors": {}}
    evidence["metrics"] = get_metrics(aws, metric_definitions(resources), start, end, period)
    evidence["lambda_billed"] = lambda_billed(aws, resources, evidence["metrics"], start, end)
    evidence["inventory"] = inventory(aws, resources, evidence["errors"])
    groups = []
    for group in resources["asg_names"]:
        try:
            groups.append(group_lifetimes(aws, resources["account_id"], resources["region"], group, start, end))
        except AWSFailure as exc:
            evidence["errors"][f"asg/{group}"] = str(exc)
    evidence["workers"] = groups
    return evidence


def metric_totals(evidence, resources):
    metrics = evidence["metrics"]
    billed = evidence["lambda_billed"]
    billed_seconds = None
    if resources["lambda_functions"] and all(billed.get(name, {}).get("status") == "observed"
                                             for name in resources["lambda_functions"]):
        billed_seconds = sum(billed[name]["gb_seconds"] for name in resources["lambda_functions"])
    inv = evidence["inventory"]["tables"]
    # Global secondary indexes need their own separate consumed-unit metrics.
    tables_ok = all(inv.get(name, {}).get("billing_mode") == "PAY_PER_REQUEST"
                    and inv[name].get("secondary_indexes") == 0 for name in resources["dynamodb_tables"])
    logs = sum_metric(metrics, [f"logs/{name}/incoming_bytes" for name in resources["log_groups"]])
    return {
        "lambda_compute": billed_seconds,
        "lambda_invocations": sum_metric(metrics, [f"lambda/{name}/invocations" for name in resources["lambda_functions"]]),
        "dynamo_read": sum_metric(metrics, [f"dynamo/{name}/reads" for name in resources["dynamodb_tables"]]) if tables_ok else None,
        "dynamo_write": sum_metric(metrics, [f"dynamo/{name}/writes" for name in resources["dynamodb_tables"]]) if tables_ok else None,
        "log_ingest": logs / (1024**3) if logs is not None else None,
        "api_requests": sum_metric(metrics, [f"api/{name}/count" for name in resources["api_ids"]]),
    }


def set_usage(worksheet, key, amount, source, evidence=None, basis="monthly", measured=False):
    if amount is None:
        return
    item = next((i for i in worksheet["items"] if i["id"] == key), None)
    if not item or item["basis"] != basis:
        raise ValueError(f"worksheet missing expected {key} {basis} item")
    usage = {"quantity": amount, "source": source, "evidence": "measured" if measured else "estimate"}
    if measured:
        usage["window_hours"] = evidence["hours"]
        usage["window_successes"] = evidence.get("successful_jobs")
    item["usage"] = usage


def estimate_storage(worksheet, resources, evidence):
    inv = evidence["inventory"]
    observed = evidence["observed_at"]
    for key, records, names, field in (
        ("log_storage", inv["logs"], resources["log_groups"], "stored_bytes"),
    ):
        if names and all(records.get(name, {}).get(field) is not None for name in names):
            size = sum(records[name][field] for name in names) / (1024**3)
            set_usage(worksheet, key, size, f"Point-in-time retained storage estimate at {observed}; backups and historical daily average require billing data")
    if resources["dynamodb_tables"] and all(inv["tables"].get(name, {}).get("size_bytes") is not None for name in resources["dynamodb_tables"]):
        size = sum(inv["tables"][name]["size_bytes"] for name in resources["dynamodb_tables"]) / (1024**3)
        evidence["dynamodb_table_gib_snapshot"] = size
        # The template combines DynamoDB data and retained backups. PITR and
        # backup storage are not included in DescribeTable.TableSizeBytes.
    if resources["artifact_buckets"] and all(inv.get("artifact_buckets",{}).get(name,{}).get("current_standard_object_bytes") is not None for name in resources["artifact_buckets"]):
        size = sum(inv["artifact_buckets"][name]["current_standard_object_bytes"] for name in resources["artifact_buckets"]) / (1024**3)
        set_usage(worksheet, "artifact_storage", size,
                  f"Unversioned standard S3 object byte inventory at {observed}; point-in-time estimate")
    snapshots = inv.get("snapshots", {})
    required = resources["snapshot_ids"]
    if required and all(snapshots.get(identifier, {}).get("state") == "completed" for identifier in required):
        sizes = []
        full_count = 0
        logical_count = 0
        for identifier in required:
            snapshot = snapshots[identifier]
            full = snapshot.get("full_snapshot_bytes")
            logical = snapshot.get("logical_volume_gib")
            if type(full) is int and full >= 0:
                sizes.append(full / (1024**3))
                full_count += 1
            elif type(logical) is int and logical > 0:
                sizes.append(logical)
                logical_count += 1
            else:
                break
        if len(sizes) == len(required):
            total = sum(sizes)
            evidence["retained_snapshot_storage_estimate"] = {
                "upper_bound_gib": total, "full_snapshot_count": full_count,
                "logical_capacity_fallback_count": logical_count,
                "actual_billed_incremental_gib": None,
            }
            set_usage(worksheet, "ami_snapshots", total,
                      f"Conservative retained-image upper bound at {observed}: "
                      f"{full_count} completed full snapshot sizes and {logical_count} logical disk-capacity fallbacks. "
                      "Actual billed incremental storage remains unknown; sharing may reduce charges.")
    if resources["secret_ids"] and set(inv["secrets"]) == set(resources["secret_ids"]):
        count = sum(not entry["pending_deletion"] for entry in inv["secrets"].values())
        set_usage(worksheet, "secret_storage", count, f"Named Secrets Manager metadata at {observed}, active secrets projected for month")
    if set(inv["volumes"]) == set(resources["asg_names"]):
        volumes = [v for group in inv["volumes"].values() for v in group]
        if all(v["type"] == "gp3" for v in volumes):
            size = sum(v["size_gib"] for v in volumes if v["state"] == "available")
            set_usage(worksheet, "retained_ebs", size, f"Tagged available gp3 volumes at {observed}; point-in-time retained-disk estimate")


def worker_metrics(worksheet, resources, evidence, attempts, kind):
    metrics = evidence["metrics"]
    workers = evidence["workers"]
    # Continuous group-total zero confirms a genuinely idle fleet. A current
    # inventory of zero cannot establish the historical idle interval.
    counts = [metrics.get(f"asg/{group}/GroupTotalInstances", {}) for group in resources["asg_names"]]
    if kind == "idle" and counts and all(c.get("complete_periods") and c["maximum"] == 0 for c in counts):
        set_usage(worksheet, "idle_compute", 0, "Continuous ASG GroupTotalInstances zero samples", evidence, measured=True)
        return
    if len(workers) != len(resources["asg_names"]) or any(utc(group["group_created_at"]) > utc(evidence["start"]) for group in workers):
        evidence["worker_cost_status"] = "unknown: incomplete group or installation not present for whole window"
        return
    breakdown, reason = categorize_workers(workers, attempts, utc(evidence["start"]), utc(evidence["end"]))
    evidence["worker_cost_estimate"] = breakdown
    if reason:
        evidence["worker_cost_status"] = reason
        return
    successes = evidence.get("successful_jobs")
    if kind == "busy" and successes and sum(a["outcome"] == "success" for a in attempts["attempts"]) != successes:
        evidence["worker_cost_status"] = "unknown: successful attempt count mismatch"
        return
    for key, amount in breakdown.items():
        if kind == "idle" and key != "idle_compute" or kind == "busy" and key == "idle_compute":
            continue
        factor = worksheet["monthly_hours"] / evidence["hours"] if kind == "idle" else 1 / successes
        basis = "monthly" if kind == "idle" else "per_success"
        if amount["hours"]:
            rate_id = key + "_observed_spot"
            worksheet["rates"][rate_id] = {
                "usd_per_unit": amount["usd"] / amount["hours"], "unit": "worker-hour",
                "source": "Time-weighted EC2 Spot price history across identified worker segments; allocation timing estimated",
                "as_of": evidence["end"][:10],
                "reference": "https://aws.amazon.com/ec2/spot/pricing/"}
            for item in worksheet["items"]:
                if item["id"] == key:
                    item["rate"] = rate_id
        set_usage(worksheet, key, amount["hours"] * factor,
                  "Estimated EC2 LaunchTime/ASG activity lifetime and supplied complete job attempt windows",
                  basis=basis)
    if kind == "busy" and breakdown["idle_compute"]["hours"] > 0:
        amount = breakdown["idle_compute"]
        key = "busy_idle_worker_compute"
        rate_id = key + "_observed_spot"
        worksheet["rates"][rate_id] = {
            "usd_per_unit": amount["usd"] / amount["hours"], "unit": "worker-hour",
            "source": "Time-weighted EC2 Spot prices during estimated unassigned worker allocation",
            "as_of": evidence["end"][:10], "reference": "https://aws.amazon.com/ec2/spot/pricing/"}
        if not any(item["id"] == key for item in worksheet["items"]):
            worksheet["items"].append({"id": key, "label": "Unassigned workers during busy period",
                                       "basis": "per_success", "rate": rate_id})
        set_usage(worksheet, key, amount["hours"] / successes,
                  "Estimated unassigned worker hours in busy window; conservative full allocation to successful jobs",
                  basis="per_success")
    if kind == "idle" and breakdown["idle_compute"]["hours"] > 0:
        idle_hours = breakdown["idle_compute"]["hours"] * worksheet["monthly_hours"] / evidence["hours"]
        if resources.get("public_worker_ipv4") is True:
            existing = next(item for item in worksheet["items"] if item["id"] == "idle_ipv4")["usage"].get("quantity")
            if existing is not None:
                set_usage(worksheet, "idle_ipv4", existing + idle_hours,
                          "Estimated idle worker public IPv4 allocation plus prior configured idle addresses")
        if resources.get("root_disk_gib"):
            existing = next(item for item in worksheet["items"] if item["id"] == "retained_ebs")["usage"].get("quantity")
            if existing is not None:
                set_usage(worksheet, "retained_ebs", existing + idle_hours * resources["root_disk_gib"] / worksheet["monthly_hours"],
                          "Retained gp3 volumes plus estimated idle worker disk allocation")
    if kind == "busy" and resources.get("root_disk_gib"):
        worker_hours = sum(v["hours"] for v in breakdown.values()) / successes
        set_usage(worksheet, "worker_ebs", worker_hours * resources["root_disk_gib"] / worksheet["monthly_hours"],
                  "Estimated allocated hours × configured gp3 root volume capacity", basis="per_success")
        if resources.get("public_worker_ipv4") is True:
            set_usage(worksheet, "worker_ipv4", worker_hours,
                      "Estimated allocated hours × configured public worker IPv4", basis="per_success")


def update_worksheet(worksheet, resources, evidence, kind, idle, attempts, include_inventory=True):
    if worksheet["provider"] != "aws" or worksheet["region"] != resources["region"]:
        raise ValueError("worksheet provider/region differs from resource manifest")
    totals = metric_totals(evidence, resources)
    evidence["metric_totals"] = totals
    for key, value in totals.items():
        if value is None:
            continue
        source = {
            "lambda_compute": "Lambda REPORT billed duration × memory, all reports matched CloudWatch Invocations",
            "lambda_invocations": "CloudWatch Lambda Invocations sum",
            "dynamo_read": "CloudWatch on-demand DynamoDB ConsumedReadCapacityUnits sum",
            "dynamo_write": "CloudWatch on-demand DynamoDB ConsumedWriteCapacityUnits sum",
            "log_ingest": "CloudWatch Logs IncomingBytes sum converted to GiB",
            "api_requests": "CloudWatch API Gateway Count; billing may differ for payloads exceeding request-size unit",
        }[key]
        if kind == "idle":
            set_usage(worksheet, f"idle_{key}" if key != "log_ingest" else "idle_log_ingest",
                      value, source, evidence, measured=True)
        elif idle is not None:
            idle_value = idle.get("metric_totals", {}).get(key)
            if idle_value is not None:
                adjusted = max(0, value - idle_value * evidence["hours"] / idle["hours"])
                set_usage(worksheet, "job_" + key, adjusted,
                          source + "; subtract prorated observed idle activity, clamped at zero",
                          evidence, basis="per_success", measured=True)
    if include_inventory:
        estimate_storage(worksheet, resources, evidence)
    worker_metrics(worksheet, resources, evidence, attempts, kind)
    if kind == "busy":
        if idle is None:
            evidence["busy_service_cost_status"] = "idle evidence required to isolate incremental service consumption"
        else:
            evidence["busy_service_cost_status"] = "incremental usage derived where both busy and idle meters are observed"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--resources", required=True, type=Path)
    parser.add_argument("--profile", required=True)
    parser.add_argument("--start", required=True, help="UTC ISO timestamp, whole minute")
    parser.add_argument("--end", required=True, help="UTC ISO timestamp, whole minute")
    parser.add_argument("--kind", required=True, choices=("idle", "busy"))
    parser.add_argument("--successful-jobs", required=True, type=int)
    parser.add_argument("--success-source", required=True, help="source for successful job count")
    parser.add_argument("--worksheet", required=True, type=Path)
    parser.add_argument("--attempts", type=Path, help="curated complete worker attempt evidence")
    parser.add_argument("--idle-evidence", type=Path, help="previously collected idle evidence")
    parser.add_argument("--output", required=True, type=Path, help="new private output directory")
    args = parser.parse_args()
    resources, worksheet = load(args.resources), load(args.worksheet)
    validate(resources)
    start, end = utc(args.start), utc(args.end)
    if not start < end <= dt.datetime.now(dt.timezone.utc) or (end-start)>dt.timedelta(days=14):
        raise ValueError("window must be in the past, positive and no longer than 14 days")
    if args.kind == "idle" and args.successful_jobs != 0 or args.kind == "busy" and args.successful_jobs <= 0:
        raise ValueError("idle requires zero successful jobs; busy requires positive count")
    idle = load(args.idle_evidence) if args.idle_evidence else None
    if idle and (idle.get("kind")!="idle" or idle.get("account_id")!=resources["account_id"]
                 or idle.get("region")!=resources["region"] or idle.get("resources")!=resources
                 or idle.get("hours",0)<24):
        raise ValueError("idle evidence must cover at least 24 hours with the same named resources")
    attempts = load(args.attempts) if args.attempts else None
    if attempts and attempts.get("complete") is True:
        if ((attempts.get("start") and utc(attempts["start"]) != start)
                or (attempts.get("end") and utc(attempts["end"]) != end)
                or (attempts.get("successful_jobs") is not None
                    and attempts["successful_jobs"] != args.successful_jobs)):
            raise ValueError("attempt manifest observation window or successful-job count differs from collector")
    evidence = collect(AWS(args.profile, resources["region"]), resources, start, end)
    evidence.update(kind=args.kind, resources=resources, successful_jobs=args.successful_jobs,
                    success_source=args.success_source)
    update_worksheet(worksheet, resources, evidence, args.kind, idle, attempts)
    if args.output.resolve().is_relative_to(Path(__file__).resolve().parent.parent):
        raise ValueError("private cost evidence must be outside the public repository checkout")
    args.output.mkdir(parents=True, mode=0o700, exist_ok=False)
    write_private(args.output / "evidence.json", evidence)
    write_private(args.output / "cost-inputs.json", worksheet)
    print("Collected scoped cost evidence. Unknown inputs remain unset in the worksheet.")


if __name__ == "__main__":
    try:
        main()
    except (AWSFailure, ValueError, OSError) as exc:
        print(str(exc), file=sys.stderr)
        sys.exit(1)
