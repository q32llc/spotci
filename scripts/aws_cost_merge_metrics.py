#!/usr/bin/env python3
"""Refresh delayed AWS service meters without discarding preserved worker evidence."""
import argparse
import copy
import math
from pathlib import Path
import sys

from aws_cost_metrics import metric_definitions, utc
from aws_cost_replay import evidence_window
from aws_cost_usage import load, metric_totals, validate, write_private

SERVICE_PREFIXES = ("lambda/", "api/", "logs/", "dynamo/", "sqs/")


def finite_count(value):
    return type(value) in (int, float) and math.isfinite(value) and value >= 0


def observed_metric(record, definition, seconds):
    if record.get("status") != "observed":
        return False
    period, points = record.get("period_seconds"), record.get("points")
    if (record.get("definition") != definition or type(period) is not int or period <= 0
            or seconds % period or type(points) is not int or points <= 0
            or record.get("expected_periods") != seconds // period or points > seconds // period
            or not all(finite_count(record.get(key)) for key in ("sum", "minimum", "maximum"))
            or record["minimum"] > record["maximum"] or record["sum"] < record["maximum"]
            or (record.get("complete_periods") is True and points != seconds // period)):
        raise ValueError("observed CloudWatch metric does not match its definition and window")
    return True


def improvement(prior, current):
    """Conservatively prefer later coverage and nondecreasing reported totals."""
    if prior.get("status") != "observed":
        return True
    if current["period_seconds"] != prior["period_seconds"]:
        return False
    if current["points"] < prior["points"] or current["sum"] < prior["sum"]:
        return False
    if prior.get("complete_periods") and not current.get("complete_periods"):
        return False
    # Sparse services can emit additional usage in already-observed minutes.
    return (current["points"] > prior["points"] or current["sum"] > prior["sum"]
            or bool(current.get("complete_periods")) > bool(prior.get("complete_periods")))


def billed_matches(record, invocations):
    return (record.get("status") == "observed" and invocations.get("status") == "observed"
            and type(record.get("reports")) is int and record["reports"] == invocations.get("sum")
            and finite_count(record.get("gb_seconds")))


def merge(original, later):
    resources = original.get("resources")
    if not isinstance(resources, dict):
        raise ValueError("original busy evidence lacks named resources")
    validate(resources)
    begin, finish = evidence_window(original, resources, "busy")
    if evidence_window(later, resources, "busy") != (begin, finish):
        raise ValueError("later meter observation must describe the identical busy window")
    if later["successful_jobs"] != original["successful_jobs"]:
        raise ValueError("later meter observation successful-job count differs")
    prior_observation = original.get("service_meter_refresh", {}).get("later_observed_at", original["observed_at"])
    if utc(later["observed_at"]) <= utc(prior_observation):
        raise ValueError("meter refresh must come from a later observation")

    result = copy.deepcopy(original)
    refresh = {"original_observed_at": original["observed_at"],
               "previous_meter_observed_at": prior_observation,
               "later_observed_at": later["observed_at"],
               "replaced_metrics": [], "replaced_lambda_reports": [],
               "unmatched_lambda_reports": [], "retained_conflicting_metrics": []}
    duration = int((finish - begin).total_seconds())
    definitions = metric_definitions(resources)
    for key, definition in definitions.items():
        if not key.startswith(SERVICE_PREFIXES):
            continue
        prior = original.get("metrics", {}).get(key, {})
        current = later.get("metrics", {}).get(key, {})
        observed_metric(prior, definition, duration)
        if not observed_metric(current, definition, duration):
            continue
        if improvement(prior, current):
            result["metrics"][key] = copy.deepcopy(current)
            refresh["replaced_metrics"].append(key)
        elif prior.get("status") == "observed" and current != prior:
            refresh["retained_conflicting_metrics"].append(key)

    # Billed duration is useful only when REPORT count matches the invocation
    # total selected above. A newer invocation count may invalidate a previously
    # matched report collection until matching logs arrive.
    for function in resources["lambda_functions"]:
        old = original.get("lambda_billed", {}).get(function, {})
        new = later.get("lambda_billed", {}).get(function, {})
        invoked = result["metrics"].get(f"lambda/{function}/invocations", {})
        old_matches = billed_matches(old, invoked)
        new_matches = billed_matches(new, invoked)
        if new_matches and not old_matches:
            result["lambda_billed"][function] = copy.deepcopy(new)
            refresh["replaced_lambda_reports"].append(function)
        elif old.get("status") == "observed" and not old_matches:
            result["lambda_billed"][function] = {
                "status": "unknown", "reports": old.get("reports"),
                "reason": "preserved REPORT count does not match refreshed invocation total",
            }
            refresh["unmatched_lambda_reports"].append(function)
    # Recompute from merged raw meters and preserved original resource metadata.
    # Neither a later derived aggregate nor later EC2 inventory is authoritative
    # for the original busy window.
    result["metric_totals"] = metric_totals(result, resources)
    result["service_meter_refresh"] = refresh
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--original", required=True, type=Path)
    parser.add_argument("--later", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path, help="new private merged evidence file")
    args = parser.parse_args()
    if args.output.resolve().is_relative_to(Path(__file__).resolve().parent.parent):
        raise ValueError("private cost evidence must be outside the public repository checkout")
    result = merge(load(args.original), load(args.later))
    write_private(args.output, result)
    refresh = result["service_meter_refresh"]
    print(f"Refreshed {len(refresh['replaced_metrics'])} service meters and "
          f"{len(refresh['replaced_lambda_reports'])} Lambda report collections. Original worker evidence preserved.")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, KeyError, TypeError) as exc:
        print(str(exc), file=sys.stderr)
        sys.exit(1)
