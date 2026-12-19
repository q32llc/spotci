# Calculate the total cost of CI

The cost report works offline and accounts for the complete monthly investment in an installation. It accepts measured usage and operator estimates, keeps the original evidence on each line and marks incomplete prices or quantities explicitly.

## Prepare an AWS estimate

```sh
spotci costs template --provider aws --region us-east-1 > costs.json
spotci costs report --input costs.json
spotci costs report --input costs.json --json
```

The template contains categories for EC2 Spot execution, boot and shutdown, failed and interrupted attempts, idle workers, EBS volumes and additional provisioned disk resources, AMI snapshots, registry and artifact storage, public IPv4, NAT, data transfer, CloudWatch, SQS, DynamoDB, Secrets Manager, Lambda, API Gateway, Cognito, operator time, support, setup and other recurring or job-dependent costs.

Choose the applicable regional rate, record its source and date, and fill in usage. Public AWS pricing references are provided in the worksheet. Regional Spot rates vary with instance type, availability zone and time. For actual workloads, use charged usage and effective rates from your account where available. Enter rates in US dollars per worksheet unit. For example, a request price quoted per million requests must be divided by one million before entering it.

Fill `monthly_successes` with the forecast count of successful jobs. Use a positive `monthly_hours` value appropriate to your estimate. The default is 730 hours. Enter `usage.quantity` for each category:

- With `evidence: "estimate"`, supply a monthly total for fixed monthly items, or a per-success quantity for usage-dependent items. Include the cost of failed and interrupted attempts apportioned across successful jobs.
- With `evidence: "measured"`, supply the total measured quantity. Set `window_hours` for monthly items or `window_successes` for usage-dependent items. The report normalizes the observation to a monthly or per-success figure.
- For an unused resource, enter a zero quantity and explain its absence in `usage.source`. No price is required for that entry.
- When using another instance type or storage tier, add a new rate and cost item with a unique ID. Retain the original categories with sourced zero quantities when they do not apply. This keeps omissions visible.

A price record includes `usd_per_unit`, `unit`, `source` and an ISO date in `as_of`. A missing value never becomes a zero-dollar charge.

## Compare against your existing bill

Under `baseline`, fill in the current monthly bill and document its source and date. The report compares that bill against the projected installation cost.

To estimate break-even, enter the baseline's fixed monthly cost, marginal cost per successful job, and applicable monthly credit. Include the equivalent workflow duration and retry overhead in the baseline calculation. If credits or allowances are tiered, calculate the effective marginal price for the workload range being compared and document the assumption.

The report provides fixed monthly investment, variable cost per successful job, estimated total cost per success, monthly and annual savings and the first successful-job count at which estimated savings begin. When input is incomplete, it reports the known monthly subtotal and lists missing evidence. A zero-workload month can still incur an infrastructure bill.

## Measure installation usage

Use a representative busy period and a separate idle observation of at least 24 hours. Record observation start and end timestamps, successful jobs, all attempted jobs, allocated runner time, boot and retirement durations, interruption time and usage from the relevant AWS billing meters. The idle observation should include scheduled reconciliation, retained storage and networking resources. Actual charges can arrive after the observation ends.

Keep the measured idle and busy input files and their report JSON outputs. A forecast may use idle-period measurements for recurring costs and busy-period measurements for marginal usage. Isolate account-level shared charges, credits, tiered rates or discounts and record the allocation method. The report treats these as sourced usage and rate inputs, allowing teams to choose how much of a shared bill belongs to CI.

## Configure adaptive-sizing prices

For AWS or another provider, define approved execution shapes in `SPOTCI_WORKER_SHAPES` and map them to physical worker pools using `SPOTCI_SIZE_POOLS`. A shape's CPU count, memory in MiB, architecture and boot disk capacity are explicit. Shapes available to the same adaptive policy have the same architecture, boot disk and VM execution mode.

```json
[
  {"id":"small","vcpu":2,"memory_mib":4096,"architecture":"x86_64","disk_gib":30,"execution_mode":"disposable_vm"},
  {"id":"large","vcpu":4,"memory_mib":8192,"architecture":"x86_64","disk_gib":30,"execution_mode":"disposable_vm"}
]
```

Supply verified total hourly worker costs with `SPOTCI_SIZE_PRICES`. Each map entry is a rate with `unit: "worker-hour"`, regional effective USD price including allocated disk and network-address cost, a source and date. Unknown rates disable cost-based downsizing and prewarming for those shapes. Existing GCP installations continue to support `SPOTCI_SIZE_RATES` and the default Iowa estimates.

Installation-wide adaptive pricing and the monthly cost report serve distinct purposes. The per-allocation rate drives bounded sizing decisions. The monthly report accounts for the full bill and team overhead.

## Collect AWS usage from a named installation

The source checkout includes a read-only collector. Prepare an explicit resource manifest using the outputs of the installed Terraform release. The example below uses fictional names and IDs.

```json
{
  "account_id": "123456789012",
  "region": "us-east-1",
  "asg_names": ["spotci"],
  "lambda_functions": ["spotci-controller", "spotci-webhook", "spotci-gateway"],
  "queue_names": ["spotci-reconcile", "spotci-reconcile-dlq"],
  "dynamodb_tables": ["spotci-state"],
  "log_groups": ["/aws/lambda/spotci-controller", "/aws/lambda/spotci-webhook", "/aws/lambda/spotci-gateway"],
  "snapshot_ids": ["snap-0123456789abcdef0"],
  "api_ids": ["exampleapi1", "exampleapi2"],
  "secret_ids": ["spotci/github-private-key", "spotci/github-webhook-secret"],
  "artifact_buckets": ["spotci-artifacts-123456789012-us-east-1"],
  "root_disk_gib": 30,
  "public_worker_ipv4": true
}
```

Use a renewable AWS profile with read-only access to these named resources, CloudWatch metrics, Lambda platform report logs, and EC2 Spot price history. The collector verifies the AWS account and ASG ownership tags before gathering metrics. Secret requests retrieve metadata only.

Prepare a worksheet with rates using the template above. Collect the idle interval after it has ended, allowing time for metrics to arrive.

```sh
python3 scripts/aws_cost_usage.py --resources resources.json --profile my-read-only-profile \
  --start 2026-12-17T00:00:00Z --end 2026-12-18T00:00:00Z \
  --kind idle --successful-jobs 0 --success-source "Observed empty CI queue throughout interval" \
  --worksheet costs.json --output ../private-cost-evidence/idle

spotci costs report --input ../private-cost-evidence/idle/cost-inputs.json --json
```

Use aligned whole-minute UTC windows no longer than 14 days. A full idle day can establish zero worker occupancy when ASG group metrics are continuously emitted at zero. A current zero-instance inventory by itself cannot establish an entire historical idle period.

For the busy interval provide the successful-job count and a curated attempt manifest from the installation's actual job timelines. Include all worker executions, including failures and interrupted attempts, with exact worker IDs and observed times. An incomplete manifest must set `complete` to false. The collector then preserves allocation classifications as unknown.

```json
{
  "complete": true,
  "source": "Verified SpotCI job timelines for the entire observation window",
  "attempts": [
    {"instance_id": "i-0123456789abcdef0", "started_at": "2026-12-18T10:00:30Z", "finished_at": "2026-12-18T10:09:00Z", "outcome": "success"}
  ]
}
```

```sh
python3 scripts/aws_cost_usage.py --resources resources.json --profile my-read-only-profile \
  --start 2026-12-18T10:00:00Z --end 2026-12-18T10:15:00Z \
  --kind busy --successful-jobs 1 --success-source "Verified job timeline" \
  --attempts attempts.json --idle-evidence ../private-cost-evidence/idle/evidence.json \
  --worksheet ../private-cost-evidence/idle/cost-inputs.json \
  --output ../private-cost-evidence/busy

spotci costs report --input ../private-cost-evidence/busy/cost-inputs.json --json
```

The collector estimates worker allocation duration from EC2 launch time and ASG termination activity, integrates historical Spot rates across the observed lifetime, and uses the supplied job attempt windows to split execution and overhead. It captures the original evidence separately from modeled costs. For Lambda, it extracts billed duration and memory from platform REPORT summaries when the report count matches observed invocations. It discards source log messages. For other control-plane services it records the available CloudWatch usage meters and subtracts a prorated idle baseline from the busy interval.

An absent metric is unknown even when the current resource is idle. SQS message counters cannot determine billable requests. For a complete named snapshot inventory, the collector estimates a conservative storage upper bound by summing completed snapshots’ full sizes, using logical volume capacity only when full-size metadata is unavailable. Actual billed incremental storage remains unknown because snapshot sharing may reduce charges. Some charges and shared account allowances are available only in billing data. Fill the remaining worksheet fields using the invoice and observed operator time before drawing a conclusion about monthly savings.

Evidence includes resource identifiers and timing. Keep its output directory outside the public checkout and review it before sharing.

### Generate manifests from verified installation evidence

The installer preserves an account/region/pool binding and a local Terraform state file. Generate the resource manifest without contacting AWS:

```sh
python3 scripts/aws_cost_manifest.py resources \
  --installation ../private-installation-state \
  --output ../private-cost-evidence/resources.json
```

The generator verifies the account, region and expected resource identities and writes only the names required for measurement. It obtains the current worker's backing snapshot IDs from the installed AMI data source. To include additional retained snapshots, such as a rollback image, pass `--retained-snapshot-id SNAPSHOT_ID` for each identified snapshot. Retain image inventory evidence for these extra IDs.

For the acceptance demo, extract observed worker executions from its private evidence file:

```sh
python3 scripts/aws_cost_manifest.py attempts \
  --evidence ../private-demo-evidence/evidence.json \
  --start 2026-12-18T10:00:00Z --end 2026-12-18T11:00:00Z \
  --confirm-complete-window \
  --output ../private-cost-evidence/attempts.json
```

The generator checks terminal GitHub/SpotCI identity and timing, recovery loss observations, capped-queue terminal records, and coverage of all declared demo runs. Add `--confirm-complete-window` when you have established that no unrelated worker execution occurred during the selected interval. Incomplete rollout records, absent terminal evidence, and attempts crossing the selected boundaries keep the manifest incomplete. Additional demo files can be supplied with repeated `--evidence` flags.

Use the resulting attempt manifest's `successful_jobs` and `source` values as the collector's successful-job count and source for that exact window. Both manifest commands operate offline and create private files with mode 0600.

### Preserve busy evidence before terminated workers disappear

EC2 may stop returning terminated instance details before a full idle day is available. Collect the busy evidence as soon as its window has ended, omitting `--idle-evidence` while the comparison window is still pending. This preserves the instance lifetimes, Spot prices and available service meters. The initial worksheet will leave incremental service costs unknown.

After measuring a separate idle day, combine both observations offline:

```sh
python3 scripts/aws_cost_replay.py \
  --busy-evidence ../private-cost-evidence/busy-preliminary/evidence.json \
  --idle-evidence ../private-cost-evidence/idle/evidence.json \
  --attempts ../private-cost-evidence/attempts.json \
  --worksheet costs.json \
  --output ../private-cost-evidence/replayed

spotci costs report --input ../private-cost-evidence/replayed/cost-inputs.json --json
```

Use the preserved original worksheet or its preliminary busy output for `--worksheet`. The replay recomputes observed service totals from both original evidence files, applies the idle baseline, and uses the idle-period retained-resource snapshot for recurring costs. It validates account, region, named resources, non-overlapping windows, a full idle day and matching complete attempt coverage. Neither original evidence file is modified. This command makes no AWS requests.

If an immutable worker image was upgraded or removed between the busy and idle observations, pass `--allow-snapshot-change` to acknowledge the difference in retained snapshot IDs. Account, region, worker disk and public IPv4 settings, and every other named-resource field must still match. The replay preserves both scopes and records the removed and added snapshot IDs. Recurring image storage is estimated from the later idle-period inventory, while historical busy compute uses its captured worker lifetimes and prices.
