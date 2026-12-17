# Operating SpotCI

Design for someone who wants to run a job, see whether it worked and fix a delay. Use the shortest path that meets that goal. The examples below illustrate outcomes. Layouts, navigation, counts and command names can evolve. Treat credentials, permissions, spending limits and audit guarantees as requirements.

## Defaults before settings

Detect the signed-in account and available projects. Show the target and estimated resource footprint before provisioning. Ask only for missing choices or consequential consent. A new user should run a job with `runs-on: [self-hosted, spotci]` without choosing a machine type, writing rules or configuring a warm schedule.

Use the [SpotCI dog](spotci.png) in the website and console identity, installation experience and favicon. Preserve its cobalt eye patch, asymmetric ears and friendly expression at small sizes. Pair it with crisp type, generous spacing, aligned job rows and restrained color. Give failures plain, direct language. Keep sales prompts on the public website.

For every new control, try the task with defaults first. If most people can finish without the control, put it in the relevant detail view. Apply this to agents too. A single explanation call should usually answer a queue question. Require confirmation in proportion to impact.

## Capacity that learns

Start with a general-purpose worker, scale from zero on demand and retire idle capacity. Learn locally by repository, workflow and job from complete CPU, peak memory, duration, queue and concurrency observations. Keep materially different workloads separate. Learn recurring bursts to prewarm within a configured cost allowance. Default speculative spending to zero.

Once enough consistent evidence exists, try a better-fitting size on a future run within the allowed range. Never downsize on missing measurements or recent memory failures. Revert on regression and wait for fresh evidence before another change. Respect pinned sizes, concurrency caps and budget limits. Leave running jobs alone.

In job details, explain decisions in one line, for example “Moved to 8 GB after two memory failures.” Expand for measurements, confidence, cost assumptions and the winning rule. Let operators pin, undo or restore automatic sizing here. Test cold starts, bursts, sparse samples, changed workloads and conflicting rules with replayed histories. Verify stable sizing and bounded spend.

## Cloud portability

Ship Google Cloud first. Keep scheduling, learning, GitHub integration, recovery and operator views expressed in jobs, worker generations, capacity and lifecycle events. Isolate cloud SDK calls, identity verification, provisioning, queues, storage and interruption signals in provider implementations. Keep native IDs and console links available for drill-down.

Use the same behavior tests with a deterministic fake and the GCP implementation. Before adding AWS, prove that a simulated provider with different instance IDs, delayed scaling and duplicate loss events can run the same job lifecycle without changing scheduler logic, workflows or MCP tools. Implement each boundary when a real operation needs it.

## First five minutes after install

Show the selected target, a copyable workflow snippet and a smoke test. Link to the console and agent setup. Report the first failing prerequisite with a repair command. Target 15 minutes from installation start with prerequisites satisfied to a completed job.

The console opens on **Overview**. Make the current installation and account clear. Keep **Connect agent** easy to find.

| First screen | Example |
| --- | --- |
| Health and freshness | Healthy · Updated 4s ago |
| Current work | 3 running · 1 queued · Oldest wait 42s |
| Attention, only when needed | 1 job waiting at pool limit · View job |
| Recent jobs, up to eight | Build / unit tests · acme/api · main · Running · 58s |

Use a single ordered list with the most actionable issue first. Collapse additional issues behind a count. Show a clean zero state with the workflow snippet before the first job. After that, an idle fleet shows recent results. Keep infrastructure IDs, logs, charts, billing, and raw payloads in detail views. Link directly to GitHub and preserve filters, scroll and selection on return.

Selecting a queued job opens its explanation in one action. Show what is happening, how long it has waited, evidence and a next step. For example, “Both workers are busy. The pool limit is 2. Oldest running job started 6m ago.” Link to the pool and offer authorized actions. A timeline expands from receipt through capacity request, boot, registration, execution, interruption and outcome. Show missing observations explicitly. Keep attempt history when a job runs again.

## Responsiveness and finish

- Measure on a warm service with 10,000 historical jobs, 100 active jobs, 80 ms round-trip latency and a midrange laptop. Across 100 signed-in visits target p95 under 2 seconds to usable Overview and under 500 ms for in-app job detail. Record cold starts separately. Give visible interaction feedback within 100 ms.
- Render the initial viewport from one bounded summary request. Paginate history. Refresh active views within five seconds of a persisted change and keep existing rows visible during refresh. After 30 seconds without a successful refresh, label the last observation stale and disable actions that depend on fresh state. A failed request must never display a healthy empty fleet.
- Use cobalt #0041F8 for primary actions, ink #0F0C17 and warm white #FBF7F6 for surfaces and type. Pair every status color with text and an icon. Verify keyboard navigation, visible focus, reduced motion, readable contrast and layouts at 390 and 1440 pixels. Test loading, empty, degraded, denied and offline views.

## One identity and installation

Browser users sign in through Google IAP. The CLI uses the selected gcloud identity and installation profile. Show the resolved account, project, installation and role in `spotci whoami`. On a mismatch, show the conflicting identities and require an explicit selection. Support multiple profiles without changing global gcloud configuration.

Every interface calls the same versioned operations API. Verify identity and audience at the service boundary, then check viewer, operator or administrator permissions for the target installation and repository on every request. Bind each worker operation to the instance ID and generation. Keep raw cloud credentials, JIT payloads and App secrets out of responses, agent configuration, logs and diagnostics.

## Connect an agent

The customer hosts the MCP endpoint. **Connect agent** offers a URL, copyable client configuration, a local command, and a connection test. Generate real values from the selected installation. An example for a remote client follows.

```json
{
  "mcpServers": {
    "spotci": {
      "type": "streamable-http",
      "url": "https://ci.example.org/mcp"
    }
  }
}
```

- **Remote** — Serve Streamable HTTP at `/mcp`. Provide OAuth protected resource metadata and authorization server discovery. Support authorization code with PKCE, Google sign-in, consent showing installation and scopes, expiry, refresh and revocation. Issue audience-bound SpotCI tokens. Keep protocol discovery reachable by clients without a browser session. Reject wrong-resource tokens and cross-installation access. [MCP authorization](https://modelcontextprotocol.io/specification/latest/basic/authorization)
- **Local** — Run `spotci mcp serve --stdio --profile dev`. Use the profile's gcloud identity through the same authenticated CLI client. Keep stdout protocol-only. Expose a repair command when sign-in expires. A client with working gcloud access needs no pasted token or separate SpotCI password.
- **Verify** — Show the server version, identity, role, project, granted scopes and latest observation. Offer a first prompt, “Why is my oldest job waiting?” Include a distributable MCP manifest, agent guide, SKILL.md and client-specific setup examples with each release.

### MCP contract

| Capability | Tool examples | Required behavior |
| --- | --- | --- |
| Discover | `whoami`, `doctor`, `fleet_summary` | Report target, permissions, health and observation age. |
| Diagnose | `list_jobs`, `explain_job`, `get_timeline`, `list_runners`, `get_runner`, `list_pools`, `get_pool` | Filter by repo, run, attempt, status and pool. Return bounded evidence, stable IDs, timestamps, uncertainty and console links. |
| Operate | `drain_runner`, `pause_pool`, `resume_pool`, `scale_pool`, `cancel_run`, `get_operation` | Preview impact, distinguish run cancellation from drain, show siblings and expiry, track outcomes. |
| Investigate | `list_audit_events`, `collect_diagnostics`, `inspect_diagnostics` | Scope by subject and time. Keep export customer-controlled. Separate explicit submission approval bound to the reviewed checksum. |

Register typed input and output schemas, accurate read-only, destructive and idempotency annotations, concise text and structured results, cursor pagination, actionable error codes and retry timing. Expose resources for status definitions, routing rules and recovery policy. Include prompts for queue diagnosis, interrupted jobs and safe drain. Treat job names, refs and diagnostic text as untrusted data.

Start with read access. A write requires granted scope and server authorization. Preview returns a short-lived intent bound to actor, installation, target version and parameters. Require explicit confirmation for disruption, reject changed targets and use an idempotency key on commit. Record intent before dispatch and audit the observed result. An intentional stop suppresses automatic recovery. Keep support submission outside unattended execution.

## Release tests

1. Start with a fresh client, connect using only the generated URL and Google sign-in, discover tools, resources and prompts, and diagnose a capped queue. Repeat with local stdio and existing gcloud credentials. Compare job ID, reason, freshness and evidence links with the CLI and console.
2. Run the same checks with the console offline. Verify expired sessions, revoked access, wrong project, pagination, duplicate delivery, stale workers and missing observations. A viewer cannot mutate via a direct tool call.
3. Preview and confirm a temporary capacity increase. Repeat the commit after a simulated timeout. Verify one action, one audit chain, a running job and automatic expiry. Confirm a canceled preview causes no change.
4. Maintain one operation catalog across API, console, CLI and MCP. Fail CI for missing mappings or differing permission checks. Document local-only bootstrap and offline recovery separately. Build and test core in a clean public checkout with no private dependencies.
