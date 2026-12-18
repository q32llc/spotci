# Phase C1 self-host and outage evidence

Run the same demo from a checkout of the core or enterprise repository.
The enterprise target uses a sibling core checkout by default. Set
`CORE_DIR` if it is elsewhere.

The demo accepts the exact SHA from each repository's trusted automatic
main-push check. It finds those checks and the associated private core relay,
requires successful execution by real SpotCI runners, and matches both jobs to
their durable lifecycle and retirement records. It verifies that the capped
pool, job disks and registrations are empty before exercising hosted recovery.

The automatic public main check uses a separate private GitHub App installed
on the private relay repository only, with repository Actions write and
Metadata read permissions. Configure `SPOTCI_RELAY_CLIENT_ID` as a repository
variable and `SPOTCI_RELAY_PRIVATE_KEY` as a repository secret in
`q32llc/spotci`. The GitHub-hosted dispatcher mints and revokes a scoped
installation token for each run. Private relay workers receive neither the
App key nor the installation token.

For a full unattended outage drill, configure the hosted recovery environment
described in the enterprise CI documentation. Use the dedicated pilot project
with no active fleet or workflow runs. Set `RUN_RECOVERY_DRILL=1` explicitly
to authorize deletion of the pilot's controller service. The demo verifies the
recovery environment targets the selected installation before deletion, then
dispatches the independent GitHub-hosted recovery workflow. It confirms the
restored controller, deployed revision and a subsequent green SpotCI relay
with complete retirement evidence. It then dispatches an isolated,
intentionally failing smoke fixture on the restored installation and verifies
the failed step and teardown.

```sh
make demo-selfhost \
  CORE_SHA="$CORE_MAIN_SHA" ENTERPRISE_SHA="$ENTERPRISE_MAIN_SHA" \
  PROJECT=spotci REGION=us-central1 GITHUB_REPOSITORY=q32llc/spotci-enterprise \
  SPOTCI_URL="$CONSOLE_ORIGIN" GCLOUD=gcloud-erik \
  RUN_RECOVERY_DRILL=1
```

To repeat the verification with a previous live outage, supply the absolute
path to that run's `outage.json` in `RECOVERY_EVIDENCE` and leave
`RUN_RECOVERY_DRILL` unset. The demo rechecks the referenced hosted recovery
and subsequent SpotCI relay, and runs a new isolated failing smoke fixture.
Set `RECOVERY_CORE_SHA` if the previous recovery deployed another trusted core
main SHA. All control-plane lookups use the authenticated CLI.

Artifacts are written under `artifacts/selfhost-*` in the core checkout or
the directory in `DEMO_ARTIFACTS`. They include private run and worker
identifiers, event types and times, check conclusions, cleanup counts and
outage observation times. Keep those artifacts within the pilot's private
evidence store.
