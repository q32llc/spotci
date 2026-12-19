"""Estimate worker allocations from scoped Auto Scaling and EC2 observations."""
import collections
import re

from aws_cost_metrics import AWSFailure, stamp, utc

INSTANCE = re.compile(r"\bi-[0-9a-f]+\b")


def scoped_group(aws, account, region, name):
    response = aws.call("autoscaling", "describe-auto-scaling-groups",
                        "--auto-scaling-group-names", name)
    groups = response.get("AutoScalingGroups", [])
    if len(groups) != 1 or response.get("NextToken"):
        raise AWSFailure("named Auto Scaling group inventory incomplete")
    group = groups[0]
    arn = group["AutoScalingGroupARN"].split(":")
    tags = {t["Key"]: t["Value"] for t in group.get("Tags", [])}
    if arn[3:5] != [region, account] or tags.get("spotci:managed") != "true" or tags.get("spotci:pool") != name:
        raise AWSFailure("Auto Scaling group identity mismatch")
    return group


def active_seconds(start, end, lower, upper):
    return max(0, (min(end, upper) - max(start, lower)).total_seconds())


def spot_integral(rows, lower, upper):
    """Integrate prices across the allocation interval, in USD and hours."""
    points = sorted((utc(row["Timestamp"]), float(row["SpotPrice"])) for row in rows)
    active = [point for point in points if point[0] <= lower]
    if not active:
        return None
    rate = active[-1][1]
    cursor = lower
    value = 0.0
    for timestamp, next_rate in points:
        if timestamp <= lower:
            continue
        if timestamp >= upper:
            break
        value += (timestamp - cursor).total_seconds() / 3600 * rate
        cursor, rate = timestamp, next_rate
    hours = (upper - lower).total_seconds() / 3600
    value += (upper - cursor).total_seconds() / 3600 * rate
    return value, hours


def group_lifetimes(aws, account, region, group_name, start, end):
    group = scoped_group(aws, account, region, group_name)
    created = utc(group["CreatedTime"])
    activities = aws.call("autoscaling", "describe-scaling-activities", "--auto-scaling-group-name", group_name)
    if activities.get("NextToken"):
        raise AWSFailure("Auto Scaling activities were not fully paginated")
    instances = aws.call("ec2", "describe-instances", "--filters",
                         f"Name=tag:spotci:pool,Values={group_name}",
                         "Name=tag:spotci:managed,Values=true")
    if instances.get("NextToken"):
        raise AWSFailure("EC2 inventory was not fully paginated")
    metadata = {row["InstanceId"]: row for reservation in instances.get("Reservations", [])
                for row in reservation["Instances"]}
    launches, terminations = {}, {}
    for activity in activities.get("Activities", []):
        if activity.get("AutoScalingGroupName") != group_name or activity.get("StatusCode") != "Successful":
            continue
        description = activity.get("Description", "")
        match = INSTANCE.search(description)
        if not match or not activity.get("StartTime") or not activity.get("EndTime"):
            continue
        identifier = match.group()
        if "launching" in description.lower():
            launches[identifier] = activity
        elif "terminating" in description.lower():
            terminations[identifier] = activity
    worker_ids = set(metadata) | set(launches) | set(terminations)
    workers, unknown = [], []
    for identifier in sorted(worker_ids):
        current = metadata.get(identifier, {})
        launch, retirement = launches.get(identifier, {}), terminations.get(identifier, {})
        # A verified terminal activity before the window excludes this
        # instance even when EC2 no longer retains its metadata or ASG has
        # dropped an earlier launch from activity history.
        if retirement and utc(retirement["EndTime"]) <= start:
            continue
        if not current.get("LaunchTime") and not launch:
            unknown.append(f"{identifier}: missing launch timestamp")
            continue
        begin = utc(current.get("LaunchTime") or launch["StartTime"])
        if begin >= end:
            continue
        if retirement:
            finish = utc(retirement["EndTime"])
        elif current.get("State", {}).get("Name") in ("pending", "running"):
            finish = end
        else:
            unknown.append(f"{identifier}: missing termination timestamp")
            continue
        if finish <= start:
            continue
        if current.get("InstanceLifecycle") != "spot" or not current.get("InstanceType") or not current.get("Placement", {}).get("AvailabilityZone"):
            unknown.append(f"{identifier}: missing Spot instance type/AZ evidence")
            continue
        lower, upper = max(begin, start), min(finish, end)
        if upper <= lower:
            continue
        result = aws.call("ec2", "describe-spot-price-history", "--instance-types", current["InstanceType"],
                          "--availability-zone", current["Placement"]["AvailabilityZone"],
                          "--product-descriptions", "Linux/UNIX", "--start-time", stamp(lower),
                          "--end-time", stamp(upper))
        rows = result.get("SpotPriceHistory", [])
        if result.get("NextToken") or spot_integral(rows, lower, upper) is None:
            unknown.append(f"{identifier}: incomplete regional Spot prices")
            continue
        value, hours = spot_integral(rows, lower, upper)
        workers.append({"instance_id": identifier, "instance_type": current["InstanceType"],
                        "availability_zone": current["Placement"]["AvailabilityZone"],
                        "launch_at": stamp(begin), "end_at": stamp(finish),
                        "start_in_window": stamp(lower), "end_in_window": stamp(upper),
                        "allocated_hours_estimate": hours, "spot_cost_estimate_usd": value,
                        "price_history": [{"Timestamp": r["Timestamp"], "SpotPrice": r["SpotPrice"]}
                                          for r in rows],
                        "source": "EC2 LaunchTime and ASG termination activity EndTime; billing duration estimated"})
    return {"group": group_name, "group_created_at": stamp(created),
            "current_desired_capacity": group["DesiredCapacity"],
            "current_instance_count": len(group.get("Instances", [])),
            "workers": workers, "unknown": unknown,
            "root_disk_metadata": [{"instance_id": row["InstanceId"],
                                    "root_device_name": row.get("RootDeviceName"),
                                    "volume_ids": [mapping["Ebs"]["VolumeId"]
                                                   for mapping in row.get("BlockDeviceMappings", [])
                                                   if "Ebs" in mapping]}
                                   for row in metadata.values()]}


def categorize_workers(groups, attempts, start, end):
    """Allocate observed lifetime segments to execution, overhead and idle estimates.

    A complete attempt manifest comes from the job timeline and requires
    explicit coverage. Partial classifications never imply free execution.
    """
    if not attempts or attempts.get("complete") is not True or not attempts.get("source"):
        return None, "complete worker attempt evidence required"
    if any(group.get("unknown") for group in groups):
        return None, "worker lifecycle inventory incomplete"
    entries = collections.defaultdict(list)
    for attempt in attempts.get("attempts", []):
        begin, finish = utc(attempt["started_at"]), utc(attempt["finished_at"])
        if finish <= begin or attempt.get("outcome") not in ("success", "failed", "interrupted", "canceled"):
            return None, "invalid attempt interval"
        entries[attempt["instance_id"]].append((begin, finish, attempt["outcome"]))
    workers = [worker for group in groups for worker in group["workers"]]
    worker_ids = {worker["instance_id"] for worker in workers}
    if any(identifier not in worker_ids for identifier in entries):
        return None, "attempt references a worker absent from inventory"
    breakdown = {key: {"hours": 0.0, "usd": 0.0} for key in
                 ("successful_compute", "failed_and_interrupted_compute", "boot_and_retire", "idle_compute")}
    for worker in workers:
        lower, upper = utc(worker["start_in_window"]), utc(worker["end_in_window"])
        prices = worker["price_history"]
        intervals = sorted(entries[worker["instance_id"]])
        cursor = lower

        def add(category, lo, hi):
            if hi <= lo:
                return
            dollars, hours = spot_integral(prices, lo, hi)
            breakdown[category]["hours"] += hours
            breakdown[category]["usd"] += dollars

        if not intervals:
            add("idle_compute", lower, upper)
            continue
        for begin, finish, outcome in intervals:
            begin, finish = max(begin, lower), min(finish, upper)
            if finish <= begin:
                continue
            if begin < cursor:
                return None, "overlapping attempt intervals"
            add("boot_and_retire", cursor, begin)
            add("successful_compute" if outcome == "success" else "failed_and_interrupted_compute",
                begin, finish)
            cursor = finish
        add("boot_and_retire", cursor, upper)
        if utc(worker["launch_at"]) >= start and utc(worker["end_at"]) <= end:
            seconds = (upper - lower).total_seconds()
            if seconds < 60:
                # Conservative per-instance minimum billing estimate. Check
                # the bill for interruption-specific treatment and rounding.
                last_rate = sorted((utc(r["Timestamp"]),float(r["SpotPrice"])) for r in prices if utc(r["Timestamp"])<=upper)[-1][1]
                extra_hours = (60-seconds)/3600
                breakdown["boot_and_retire"]["hours"] += extra_hours
                breakdown["boot_and_retire"]["usd"] += extra_hours * last_rate
    return breakdown, None
