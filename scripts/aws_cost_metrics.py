"""Read-only CloudWatch evidence for a specifically scoped SpotCI installation."""
import datetime as dt
import json
import re
import subprocess


class AWSFailure(RuntimeError):
    pass


class AWS:
    def __init__(self, profile, region):
        self.prefix = ["aws", "--profile", profile, "--region", region,
                       "--output", "json", "--no-cli-pager"]

    def call(self, service, operation, *args):
        command = self.prefix + [service, operation, *args]
        try:
            result = subprocess.run(command, capture_output=True, text=True, timeout=120)
        except subprocess.TimeoutExpired as exc:
            raise AWSFailure(f"{service} {operation}: timeout") from exc
        if result.returncode:
            match = re.search(r"\b(?:An error occurred \(([^)]+)\)|\[ERROR\])", result.stderr)
            code = match.group(1) if match and match.group(1) else f"exit {result.returncode}"
            raise AWSFailure(f"{service} {operation}: {code}")
        return json.loads(result.stdout or "{}")


def utc(value):
    parsed = dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
    if parsed.utcoffset() is None:
        raise ValueError("timestamp must have an explicit timezone")
    return parsed.astimezone(dt.timezone.utc)


def stamp(value):
    return value.isoformat().replace("+00:00", "Z")


def metric(namespace, name, dimensions, statistic="Sum"):
    return {"Namespace": namespace, "MetricName": name,
            "Dimensions": [{"Name": key, "Value": value} for key, value in dimensions.items()],
            "statistic": statistic}


def metric_definitions(resources):
    definitions = {}

    def add(key, namespace, name, dimensions, statistic="Sum"):
        definitions[key] = metric(namespace, name, dimensions, statistic)

    for name in resources.get("lambda_functions", []):
        dim = {"FunctionName": name}
        add(f"lambda/{name}/invocations", "AWS/Lambda", "Invocations", dim)
        add(f"lambda/{name}/duration_ms", "AWS/Lambda", "Duration", dim)
    for name in resources.get("queue_names", []):
        dim = {"QueueName": name}
        for metric_name in ("NumberOfMessagesSent", "NumberOfMessagesReceived",
                            "NumberOfMessagesDeleted", "NumberOfEmptyReceives"):
            add(f"sqs/{name}/{metric_name}", "AWS/SQS", metric_name, dim)
    for table in resources.get("dynamodb_tables", []):
        dim = {"TableName": table}
        add(f"dynamo/{table}/writes", "AWS/DynamoDB", "ConsumedWriteCapacityUnits", dim)
        add(f"dynamo/{table}/reads", "AWS/DynamoDB", "ConsumedReadCapacityUnits", dim)
    for name in resources.get("log_groups", []):
        dim = {"LogGroupName": name}
        add(f"logs/{name}/incoming_bytes", "AWS/Logs", "IncomingBytes", dim)
    for api in resources.get("api_ids", []):
        add(f"api/{api}/count", "AWS/ApiGateway", "Count", {"ApiId": api})
    for name in resources.get("asg_names", []):
        dim = {"AutoScalingGroupName": name}
        for metric_name in ("GroupTotalInstances", "GroupInServiceInstances",
                            "GroupPendingInstances", "GroupTerminatingInstances", "GroupDesiredCapacity"):
            add(f"asg/{name}/{metric_name}", "AWS/AutoScaling", metric_name, dim, "Maximum")
    return definitions


def get_metrics(aws, definitions, start, end, period):
    """Capture emitted measurements; absent or incomplete data is unknown."""
    result = {}
    ordered = list(definitions.items())
    for offset in range(0, len(ordered), 100):
        chunk = ordered[offset:offset + 100]
        ids = {f"m{i}": key for i, (key, _) in enumerate(chunk)}
        queries = []
        for i, (_, definition) in enumerate(chunk):
            specification = {k: v for k, v in definition.items() if k != "statistic"}
            queries.append({"Id": f"m{i}", "MetricStat": {
                "Metric": specification, "Period": period,
                "Stat": definition["statistic"]}, "ReturnData": True})
        try:
            data = aws.call("cloudwatch", "get-metric-data", "--start-time", stamp(start),
                            "--end-time", stamp(end), "--metric-data-queries",
                            json.dumps(queries), "--scan-by", "TimestampAscending")
        except AWSFailure as exc:
            for key, definition in chunk:
                result[key] = {"status": "unknown", "reason": str(exc), "definition": definition}
            continue
        for key, definition in chunk:
            result[key] = {"status": "unknown", "reason": "no returned metric", "definition": definition}
        by_id = {}
        for datum in data.get("MetricDataResults", []):
            by_id.setdefault(datum["Id"], []).append(datum)
        for identifier, segments in by_id.items():
            key = ids.get(identifier)
            if key is None:
                continue
            points = {}
            consistent = not data.get("NextToken")
            for datum in segments:
                timestamps, values = datum.get("Timestamps", []), datum.get("Values", [])
                if datum.get("StatusCode") != "Complete" or len(values) != len(timestamps):
                    consistent = False
                for timestamp, value in zip(timestamps, values):
                    instant = utc(timestamp)
                    if instant in points and points[instant] != value:
                        consistent = False
                    points[instant] = value
            record = {"status": "unknown", "definition": definitions[key],
                      "period_seconds": period, "points": len(points),
                      "expected_periods": int((end - start).total_seconds() / period)}
            if consistent and points:
                values = list(points.values())
                record.update(status="observed", sum=sum(values), maximum=max(values),
                              minimum=min(values))
                # Unique period starts, not merely point count, prove continuous zero.
                record["complete_periods"] = set(points) == {
                    start + dt.timedelta(seconds=i * period)
                    for i in range(record["expected_periods"])}
            else:
                record["reason"] = "no samples or incomplete CloudWatch response"
            result[key] = record
    return result


def sum_metric(metrics, keys, field="sum"):
    if not keys:
        return None
    values = [metrics.get(key, {}) for key in keys]
    if any(v.get("status") != "observed" for v in values):
        return None
    return sum(v[field] for v in values)


REPORT = re.compile(r"Billed Duration:\s*([0-9.]+)\s*ms.*?Memory Size:\s*([0-9.]+)\s*MB")


def lambda_billed(aws, resources, metrics, start, end):
    """Read only platform REPORT summaries. Discard all messages and IDs."""
    result = {}
    for name in resources.get("lambda_functions", []):
        log = f"/aws/lambda/{name}"
        invocations = metrics.get(f"lambda/{name}/invocations", {})
        if log not in resources.get("log_groups", []):
            result[name] = {"status": "unknown", "reason": "named Lambda report log group not supplied"}
            continue
        try:
            response = aws.call("logs", "filter-log-events", "--log-group-name", log,
                                "--start-time", str(int(start.timestamp() * 1000)),
                                "--end-time", str(int(end.timestamp() * 1000)),
                                "--filter-pattern", '"REPORT RequestId"')
        except AWSFailure as exc:
            result[name] = {"status": "unknown", "reason": str(exc)}
            continue
        readings = [REPORT.search(event.get("message", "")) for event in response.get("events", [])]
        total = len(readings)
        if (response.get("nextToken") or any(reading is None for reading in readings)
                or invocations.get("status") != "observed" or invocations["sum"] != total):
            result[name] = {"status": "unknown", "reports": total,
                            "reason": "billed duration summaries do not cover observed invocations"}
            continue
        result[name] = {"status": "observed", "reports": total,
                        "gb_seconds": sum(float(r[1]) / 1000 * float(r[2]) / 1024 for r in readings)}
    return result
