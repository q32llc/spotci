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
