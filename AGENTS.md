# SpotCI build queue

Execute this file in order. Start at the earliest outcome missing from the checkout or failing its demo. Read [SPEC.md](SPEC.md) for behavior and performance targets. Use your judgment on layout and implementation. Keep the common path short enough to demonstrate without instructions.

## Execution loop

1. Reproduce the last working demo. Pick up partial work in place. Build the next outcome through its real entry points, including infrastructure, UI, CLI, API, MCP, tests and deployment as applicable.
2. Implement each listed `make demo-*` target with its phase. These are target names to build. Run unattended against an isolated test installation. Each target sets up its own fixtures, exercises the shipped path, asserts the outcome, exits nonzero on failure and cleans up temporary resources even on failure. Reruns must be safe.
3. Save a short recording or screenshots, redacted structured results, commit SHA and reproduction command in the run's artifacts. Include timings and a link to the running experience where available. Keep private job data out of public artifacts. Fixtures can test edge cases. They cannot substitute for a required live run.
4. Run regression checks, fix failures and ship the whole phase together. Commit directly to main where permitted. If branch rules require a PR, use one complete phase per PR with automatic checks and auto-merge where available. Keep scaffolding, schema changes and UI wiring in the same delivery. Proceed immediately to the next phase without a review pause.
5. If an external dependency is unavailable, record the exact failing command and missing capability, continue independent work and retry when available. Never mark a blocked demo complete. Keep runtime permissions and customer consent intact.

## C1 · Watch SpotCI build itself

Build `make bootstrap` first. From a clean checkout and an explicit target, an agent can manually run CI/CD with zero SpotCI workers. Test the selected trusted revision, build immutable artifacts, deploy, check service health and roll back a failed update to the last healthy release. Print the revision and deployed digests. Use this same command for the initial deployment and emergency fixes. The GitHub-hosted recovery workflow calls it via manual dispatch. Keep normal builds automatic and independent of manual dispatch.

Deliver a working private-repo workflow using `runs-on: [self-hosted, spotci]`. From the GitHub job, open a branded SpotCI page showing queued, booting, running and finished with elapsed times. Show the dog mark, a clear result and a link back to GitHub.

Build the minimum installable GCP stack with Terraform, a Go controller and supervisor, signed webhook admission, durable demand, reconciliation and single-use JIT workers. Start at zero, cap at one. Keep cloud SDK calls behind the operations actually needed. Protect the page with Google identity. Render real events from the same API consumed by CLI and MCP job lookup.

**Run `make demo-job`.** Dispatch a real workflow, correlate the GitHub job with its VM and timeline, verify success and observe zero instances, disks attributable to the job and stale registrations after cleanup. Replay delivery, simulate lost dispatch and reject a wrong installation. Verify no duplicate capacity or leaked credentials.

**Switch immediately after the first successful disposable job.** Before polishing the console or starting C2, run the core build and test suite on SpotCI for every trusted push to main. While the pilot admits only private repositories, use a trusted private workflow to fetch the exact public main commit and report its check back to that SHA. Verify the SHA against upstream main before execution. Keep dispatch and check-writing credentials off workers. Keep untrusted PRs on GitHub-hosted runners. Never execute fork code via a privileged trigger.

**Run `make demo-selfhost`.** Prove that an ordinary main push automatically triggers the suite. Match the GitHub check, tested SHA, runner identity, SpotCI timeline and final cleanup. Exercise a failing test in an isolated fixture and verify a failed check. Keep an independent GitHub-hosted bootstrap workflow able to build and restore the controller and runner image with SpotCI offline. Demonstrate recovery and a subsequent green self-hosted build. Record the execution backend on each check so fallback cannot count as self-hosting.

Use these runs as regression evidence for every later phase. Track queue wait, boot time, duration, failures and estimated cost per successful build. Reuse the measurements for C4.

## C2 · Ask an agent why a job is waiting

Show a fast Overview with current work, the oldest wait and recent jobs. Open the waiting job in one action. Connect a fresh client through the installation's MCP URL with Google sign-in or locally with existing gcloud credentials. Ship the discoverable tools, resources, prompts, configuration and agent guide from the spec.

**Run `make demo-queue`.** Hold one worker busy and queue another job. Ask “Why is my oldest job waiting?” through both clients. Assert that the console, CLI and agent identify the same job, limiting pool and evidence. Release the worker and watch the answer change. Exercise stale data, revoked identity and the console-offline path. Capture mobile and desktop views and measure the spec's latency targets.

## C3 · Resolve a backlog and recover from worker loss

Make the explanation actionable. Ship temporary scale, drain, pause, resume and run cancellation across all interfaces. Show affected jobs, expiry and audit history. Recover eligible interrupted work within a bounded retry policy. Distinguish infrastructure loss, test failure, cancellation and missing evidence.

**Run `make demo-recovery`.** Lift a test pool cap temporarily, observe the waiting job start, interrupt its disposable worker and follow recovery to completion. Verify expiry, idempotent replay, stale-generation rejection, viewer denial and no revival of deliberately canceled work. Exercise a workflow with siblings and show exactly which jobs ran again.

## C4 · Watch the fleet learn

Run the same workflow unchanged across cold starts, recurring bursts and memory-heavy jobs. Show automatic sizing and prewarming decisions in job details. Let operators inspect evidence, pin a size, undo a change or return to automatic mode. Keep the first run configuration-free.

**Run `make demo-sizing`.** Replay identical workloads against fixed and adaptive policies. Report wait, cost per success, failures and size reversals. Demonstrate a real subsequent job on the selected size, regression rollback, insufficient-data fallback and hard cap enforcement. Assert zero speculative spend under defaults.

## C5 · Install, diagnose and upgrade from a release

Deliver signed binaries, pinned images, Terraform and an installer that works in a second clean project without developer credentials. Include offline diagnosis, inspectable scoped exports, upgrade, rollback and teardown with explicit retention choices.

**Run `make demo-install`.** Time a clean install through first successful job against the 15-minute target. Interrupt and resume setup. Disable the console and controller, collect and inspect a redacted bundle with seeded secrets and unrelated jobs excluded. Restore service, upgrade during work, roll back and uninstall. Compare surviving resources with the retention manifest.

## C6 · Keep a queue moving across regions

Expose a second region as an optional pool setting. Show placement, failover cause and recovery in the existing timeline. Preserve single-region defaults and enforce allowed locations and aggregate capacity limits.

**Run `make demo-regions`.** Exhaust capacity in the preferred test region, complete a job in an allowed second region and restore the first. Prove restricted jobs stay put and no work runs twice. Run the same lifecycle suite with a simulated alternate provider using different identities, delayed scaling and duplicate loss events. Keep provider details out of GitHub workflows and MCP inputs.

## C7 · Choose a cheaper execution mode and see the result

Ship opt-in isolated container pools alongside disposable VMs. Show resource use, test timing, cost estimates and the reason a job needs a VM. Keep workload isolation and deployment credentials scoped to the intended job.

**Run `make demo-executors`.** Run a test matrix on shared capacity and a Docker build on a disposable VM. Show per-job results and cost assumptions. Stop one slot while its neighbor finishes. Verify isolation, cleanup and correct attribution.
