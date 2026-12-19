#!/usr/bin/env python3
"""Reconcile preserved busy and idle AWS cost evidence entirely offline."""
import argparse
import copy
import math
from pathlib import Path
import sys

from aws_cost_metrics import stamp, utc
from aws_cost_usage import load, update_worksheet, validate, write_private


def evidence_window(evidence, resources, kind):
    if (evidence.get("kind") != kind or evidence.get("resources") != resources
            or evidence.get("account_id") != resources["account_id"]
            or evidence.get("region") != resources["region"]):
        raise ValueError(f"{kind} evidence does not match named AWS installation scope")
    start, end = utc(evidence["start"]), utc(evidence["end"])
    hours = (end - start).total_seconds() / 3600
    if hours <= 0 or hours > 14 * 24 or not math.isclose(evidence.get("hours", 0), hours, abs_tol=1e-8):
        raise ValueError(f"{kind} evidence window duration is invalid")
    if utc(evidence["observed_at"]) < end:
        raise ValueError(f"{kind} observation was recorded before the window ended")
    count = evidence.get("successful_jobs")
    if type(count) is not int or (kind == "idle" and count != 0) or (kind == "busy" and count <= 0):
        raise ValueError(f"{kind} evidence successful-job count is invalid")
    if not evidence.get("success_source"):
        raise ValueError(f"{kind} evidence successful-job source is missing")
    if kind == "idle" and hours < 24:
        raise ValueError("idle evidence must span at least 24 hours")
    return start, end


def validate_attempts(attempts, start, end, successes):
    if not attempts or attempts.get("complete") is not True or not attempts.get("source"):
        raise ValueError("replay requires complete preserved worker attempt evidence")
    if (utc(attempts["start"]) != start or utc(attempts["end"]) != end
            or attempts.get("successful_jobs") != successes):
        raise ValueError("attempt manifest observation window or successful-job count differs from busy evidence")
    records = attempts.get("attempts")
    if not isinstance(records, list) or sum(a.get("outcome") == "success" for a in records) != successes:
        raise ValueError("attempt manifest successful executions do not match busy evidence")
    for attempt in records:
        lower, upper = utc(attempt["started_at"]), utc(attempt["finished_at"])
        if not start <= lower < upper <= end:
            raise ValueError("attempt timing extends outside the busy observation window")


def replay(worksheet, busy_evidence, idle_evidence, attempts, allow_snapshot_change=False):
    """Apply both preserved windows without making API calls or mutating inputs."""
    busy_resources = busy_evidence.get("resources")
    idle_resources = idle_evidence.get("resources")
    if not isinstance(busy_resources, dict) or not isinstance(idle_resources, dict):
        raise ValueError("busy or idle evidence lacks a named-resource manifest")
    validate(busy_resources)
    validate(idle_resources)
    # An immutable image rollout may replace retained AMI snapshots while the
    # installation and worker shape remain identical. Every other resource
    # field still has to agree exactly across the observed intervals.
    busy_scope = {k: v for k, v in busy_resources.items() if k != "snapshot_ids"}
    idle_scope = {k: v for k, v in idle_resources.items() if k != "snapshot_ids"}
    if busy_scope != idle_scope:
        raise ValueError("idle and busy evidence installation scope differs outside snapshots")
    old_snapshots = set(busy_resources["snapshot_ids"])
    new_snapshots = set(idle_resources["snapshot_ids"])
    snapshots_changed = old_snapshots != new_snapshots
    if snapshots_changed:
        if not allow_snapshot_change:
            raise ValueError("retained snapshot scope changed; use --allow-snapshot-change to acknowledge image turnover")
        root_disk = busy_resources.get("root_disk_gib")
        public_ip = busy_resources.get("public_worker_ipv4")
        if type(root_disk) is not int or root_disk <= 0 or type(public_ip) is not bool:
            raise ValueError("snapshot turnover requires verified matching root disk and public IPv4 settings")
    busy_start, busy_end = evidence_window(busy_evidence, busy_resources, "busy")
    idle_start, idle_end = evidence_window(idle_evidence, idle_resources, "idle")
    if busy_end > idle_start and idle_end > busy_start:
        raise ValueError("idle and busy observation windows overlap")
    validate_attempts(attempts, busy_start, busy_end, busy_evidence["successful_jobs"])

    result = copy.deepcopy(worksheet)
    busy = copy.deepcopy(busy_evidence)
    idle = copy.deepcopy(idle_evidence)
    # Use idle-period retained-resource snapshots for recurring costs. Busy
    # evidence may predate the idle observation by days; do not overwrite
    # monthly storage estimates with its older point-in-time inventory.
    update_worksheet(result, idle_resources, idle, "idle", None, None)
    update_worksheet(result, busy_resources, busy, "busy", idle, attempts, include_inventory=False)
    return result, {
        "mode": "offline_replay", "resources": idle_resources,
        "busy_resources": copy.deepcopy(busy_resources), "idle_resources": copy.deepcopy(idle_resources),
        "snapshot_turnover": {
            "changed": snapshots_changed, "removed_ids": sorted(old_snapshots - new_snapshots),
            "added_ids": sorted(new_snapshots - old_snapshots),
            "note": "Recurring retained-image estimate uses the idle window snapshot inventory. Historical busy compute retains its original image scope.",
        },
        "busy": busy, "idle": idle,
        "attempt_source": attempts["source"], "successful_jobs": busy["successful_jobs"],
        "busy_start": stamp(busy_start), "busy_end": stamp(busy_end),
        "idle_start": stamp(idle_start), "idle_end": stamp(idle_end),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--busy-evidence", required=True, type=Path)
    parser.add_argument("--idle-evidence", required=True, type=Path)
    parser.add_argument("--attempts", required=True, type=Path)
    parser.add_argument("--worksheet", required=True, type=Path,
                        help="preserved cost worksheet with rates and operator estimates")
    parser.add_argument("--allow-snapshot-change", action="store_true",
                        help="acknowledge immutable image turnover between otherwise identical scopes")
    parser.add_argument("--output", required=True, type=Path, help="new private output directory")
    args = parser.parse_args()
    result, evidence = replay(load(args.worksheet), load(args.busy_evidence),
                              load(args.idle_evidence), load(args.attempts), args.allow_snapshot_change)
    if args.output.resolve().is_relative_to(Path(__file__).resolve().parent.parent):
        raise ValueError("private cost evidence must be outside the public repository checkout")
    args.output.mkdir(parents=True, mode=0o700, exist_ok=False)
    write_private(args.output / "evidence.json", evidence)
    write_private(args.output / "cost-inputs.json", result)
    print("Replayed preserved busy and idle evidence offline. Unknown inputs remain unset.")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, KeyError, TypeError) as exc:
        print(str(exc), file=sys.stderr)
        sys.exit(1)
