#!/usr/bin/env python3
"""Exercise an isolated, real GitHub/EC2 SpotCI installation."""
import argparse
import base64
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import tempfile
import time

from aws_demo_support import Installation, command, poll
from aws_demo_queue import QueueScenario
from aws_demo_github import configure_webhook, restore_webhook

ROOT = Path(__file__).resolve().parent.parent
RELEASE_FIELDS = ("bundle", "public-key", "fingerprint", "ami-reference", "ami-public-key", "ami-fingerprint")


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True, type=Path, help="AWS installer JSON")
    parser.add_argument("--destination", required=True, type=Path, help="Dedicated installation state directory")
    parser.add_argument("--artifacts", required=True, type=Path, help="Private evidence directory outside the repo")
    parser.add_argument("--existing", action="store_true", help="Verify an already deployed idle installation")
    parser.add_argument("--smoke-only", action="store_true", help="Run a partial smoke test without interruption")
    parser.add_argument("--rollout-only", action="store_true", help="Verify signed upgrade and rollback on an existing installation")
    parser.add_argument("--queue", action="store_true", help="Exercise a two-worker hard cap, waiting job and targeted drain")
    parser.add_argument("--resume-install", action="store_true", help="Resume a deliberately interrupted partial installation and verify resource identity")
    parser.add_argument("--cli", type=Path, help="Matching CLI executable for existing installation")
    parser.add_argument("--aws-profile")
    parser.add_argument("--ref", default="main")
    parser.add_argument("--upgrade-config", type=Path, help="Alternate signed release/AMI inputs JSON for upgrade and rollback")
    parser.add_argument("--retention", choices=("retain-data", "purge"), help="Explicit cleanup policy for a demo-created installation")
    parser.add_argument("--github-key-file")
    parser.add_argument("--webhook-secret-file")
    for field in RELEASE_FIELDS:
        parser.add_argument("--" + field)
    args = parser.parse_args()
    if args.rollout_only and (not args.existing or not args.upgrade_config):
        parser.error("--rollout-only requires --existing and --upgrade-config")
    if args.rollout_only and (args.smoke_only or args.queue or args.resume_install):
        parser.error("--rollout-only cannot be combined with smoke-only, queue or resume-install")
    if args.existing and not args.cli:
        parser.error("--existing requires the matching --cli executable")
    if not args.existing and not args.retention:
        parser.error("A fresh installation requires an explicit retention policy")
    if not args.existing or args.upgrade_config:
        if any(not getattr(args, name.replace("-", "_")) for name in RELEASE_FIELDS):
            parser.error("Signed release and AMI references are required for installation, upgrade and rollback")
    if not args.existing and (not args.github_key_file or not args.webhook_secret_file):
        parser.error("A fresh installation requires private GitHub App credential files")
    if args.smoke_only and (args.upgrade_config or args.queue):
        parser.error("A smoke-only run cannot exercise upgrades or capped queues")
    if args.resume_install and args.existing:
        parser.error("Resume-install requires a partial installation, not an existing running fleet")
    return args


class Demo:
    def __init__(self, args, work):
        self.args = args
        self.work = Path(work)
        self.env = os.environ.copy()
        if args.aws_profile:
            self.env["AWS_PROFILE"] = args.aws_profile
        self.config = json.loads(args.config.read_text())
        self.artifacts = args.artifacts.resolve()
        if self.artifacts.is_relative_to(ROOT.parent):
            raise ValueError("Evidence must be outside the repository workspace")
        self.artifacts.mkdir(parents=True, exist_ok=True, mode=0o700)
        if self.artifacts.stat().st_mode & 0o077:
            raise ValueError("Evidence directory must be private (0700)")
        if any(self.artifacts.iterdir()):
            raise ValueError("Evidence directory must be empty")
        self.request = "aws-" + time.strftime("%Y%m%d%H%M%S", time.gmtime()) + "-" + secrets.token_hex(4)
        self.runs = {}
        self.runners = set()
        self.evidence = {"request": self.request, "revision": command("git", "-C", str(ROOT), "rev-parse", "HEAD"),
                         "scope": "existing-installation" if args.existing else "fresh-installation",
                         "smoke_only": args.smoke_only, "rollout_only": args.rollout_only}
        self.started = time.monotonic()
        self.installation = None
        self.created = False
        self.webhook_change = None
        self.queue_scenario = None

    def save(self, **values):
        self.evidence.update(values)
        temporary = self.artifacts / "evidence.tmp"
        temporary.write_text(json.dumps(self.evidence, indent=2, sort_keys=True) + "\n")
        temporary.replace(self.artifacts / "evidence.json")

    def release_arguments(self):
        return {field: getattr(self.args, field.replace("-", "_")) for field in RELEASE_FIELDS}

    def verify_release(self, values, label):
        destination = self.work / label
        command(sys.executable, str(ROOT / "scripts/release.py"), "extract-aws",
                "--bundle", values["bundle"], "--public-key", values["public-key"],
                "--fingerprint", values["fingerprint"], "--destination", str(destination), timeout=180)
        binary = destination / "bin/spotci-linux-amd64"
        if not binary.is_file():
            raise RuntimeError("Signed AWS bundle does not contain Linux x86-64 CLI")
        return binary

    def install(self, binary, operation, values, label, retention=None):
        args = [str(binary), operation, "--provider", "aws", "--config", str(self.args.config.resolve()),
                "--destination", str(self.args.destination.resolve()), "--apply"]
        for k in RELEASE_FIELDS:
            value = values[k]
            if k not in ("fingerprint", "ami-fingerprint"):
                value = str(Path(value).resolve())
            args.extend(["--" + k, value])
        if self.args.aws_profile:
            args.extend(["--aws-profile", self.args.aws_profile])
        if operation == "install":
            args.extend(["--github-key-file", str(Path(self.args.github_key_file).resolve()),
                         "--webhook-secret-file", str(Path(self.args.webhook_secret_file).resolve())])
        if retention:
            args.extend(["--retention", retention])
        with (self.artifacts / (label + ".log")).open("w") as log:
            subprocess.run(args, env=self.env, stdout=log, stderr=log, check=True, timeout=1800)

    def outputs(self):
        state = self.args.destination / "terraform.tfstate"
        output = json.loads(command("terraform", "output", "-state=" + str(state.resolve()), "-json", env=self.env))
        return {key: entry["value"] for key, entry in output.items()}

    def verify_binding(self):
        state = json.loads((self.args.destination / "installation.json").read_text())
        keys = ("account_id", "region", "pool", "github_org", "github_repository",
                "github_app_id", "github_installation_id", "github_runner_group_id")
        expected = {key: self.config[key] for key in keys}
        if self.config.get("existing_controller_api_id"):
            expected["existing_controller_api_id"] = self.config["existing_controller_api_id"]
        if state != expected:
            raise RuntimeError("State binding does not match requested verification installation")

    def ensure_identity(self):
        i = self.installation
        self.verify_binding()
        if i.aws("sts", "get-caller-identity")["Account"] != self.config["account_id"]:
            raise RuntimeError("AWS credentials target wrong account")
        repo = json.loads(i.gh("api", f"repos/{i.repo}"))
        if not repo["private"] or repo["full_name"].lower() != i.repo.lower():
            raise RuntimeError("Verification fixture requires a private selected repository")
        identity, fleet = poll(lambda: (i.cli("whoami"), i.cli("fleet")),
                               "Operator identity unavailable after installation", 180)
        who = identity
        if who["role"] != "operator" or fleet["project"] != self.config["account_id"] or fleet["installation_id"] != self.config["github_installation_id"] or fleet["pool"]["id"] != i.pool:
            raise RuntimeError("CLI identity or fleet binding mismatch")
        if fleet["pool"]["paused"] or not i.idle(set()):
            raise RuntimeError("Verification installation must start idle")
        self.save(initial_identity=who, initial_pool=fleet["pool"])

    def dispatch(self, label, seconds):
        i = self.installation
        request = self.request + "-" + label
        self.runs[request] = None
        i.gh("workflow", "run", "verify.yml", "-R", i.repo, "--ref", self.args.ref,
             "-f", "request_id=" + request, "-f", "hold_seconds=" + str(seconds))
        run = poll(lambda: i.find_run(request), "Dispatched fixture not found", 180)
        self.runs[request] = run
        i.verify_run(run, request)
        self.save(runs=self.runs)
        return run, request

    def running(self, run, attempt):
        i = self.installation
        raw = i.jobs(run, attempt)
        if not raw or raw["status"] != "in_progress":
            return None
        timeline = i.correlation(run, raw)
        if not timeline or timeline["status"] != "in_progress":
            return None
        self.runners.add(timeline["runner_name"])
        spot = i.check_instance(timeline["instance_id"], live=True)
        if not spot:
            return None
        return raw, timeline, spot

    def terminal(self, run, request, attempt):
        i = self.installation
        state = i.verify_run(run, request)
        if state["run_attempt"] != attempt or state["status"] != "completed":
            return None
        if state["conclusion"] != "success":
            raise RuntimeError("Verification workflow did not succeed")
        raw = i.jobs(run, attempt)
        if not raw:
            return None
        timeline = i.correlation(run, raw)
        if not timeline:
            return None
        self.runners.add(timeline["runner_name"])
        return i.verify_terminal(run, raw, timeline)

    def smoke(self, label="smoke"):
        run, request = self.dispatch(label, 60)
        raw, timeline, spot = poll(lambda: self.running(run, 1), "Spot worker never correlated while running", 900)
        self.save(**{label + "_running": spot})
        final = poll(lambda: self.terminal(run, request, 1), "Successful job timeline incomplete", 900)
        idle = poll(lambda: self.installation.idle(self.runners), "Worker or registration leaked", 600)
        self.save(**{label: final, label + "_cleanup": idle})

    def interrupt(self):
        i = self.installation
        run, request = self.dispatch("interruption", 600)
        raw, timeline, spot = poll(lambda: self.running(run, 1), "Interruption fixture never started", 900)
        if i.group()["DesiredCapacity"] != 1:
            raise RuntimeError("Expected exactly one active verification worker")
        # Immediately re-check assignment and immutable EC2 identity before
        # causing a targeted loss. Never terminate unrelated pool members.
        check = i.jobs(run, 1)
        if not check or check["status"] != "in_progress" or check["id"] != raw["id"] or check["runner_name"] != raw["runner_name"] or not i.check_instance(timeline["instance_id"], live=True):
            raise RuntimeError("Interruption target changed before termination")
        self.save(interruption_target={"job": timeline, "spot": spot})
        i.aws("autoscaling", "terminate-instance-in-auto-scaling-group",
              "--instance-id", timeline["instance_id"], "--should-decrement-desired-capacity")
        def retried():
            state = i.verify_run(run, request)
            if state["run_attempt"] > 2:
                raise RuntimeError("Recovery exceeds the single-retry policy")
            return state if state["run_attempt"] == 2 else None
        poll(retried, "Controller did not automatically retry after worker loss", 1200)
        # A second attempt may be too short to poll while running. EC2 retains
        # recently terminated instance records; inspect the actual assigned ID.
        final = poll(lambda: self.terminal(run, request, 2), "Recovered job did not finish", 1200)
        new = final["timeline"]
        if new["instance_id"] == timeline["instance_id"] or new["id"] == timeline["id"]:
            raise RuntimeError("Recovery reused original worker/job identity")
        recovered_spot = poll(lambda: i.check_instance(new["instance_id"]), "Missing recovered worker Spot evidence", 120)
        def original():
            before = i.cli("jobs", "get", str(raw["id"]))
            recovery = before.get("recovery", {})
            if recovery.get("retry_attempt") != 2 or recovery.get("status") != "observed":
                return None
            if not {"worker_lost", "recovery_requested", "recovery_observed"}.issubset({e["kind"] for e in before["events"]}):
                return None
            return before
        original = poll(original, "Original job lacks durable retry attribution", 600)
        idle = poll(lambda: i.idle(self.runners), "Recovery cleanup incomplete", 600)
        self.save(interruption_recovery={"original": original, "result": final, "spot": recovered_spot, "cleanup": idle})

    def rollout(self, baseline):
        i = self.installation
        upgraded = json.loads(self.args.upgrade_config.read_text())
        # Require a distinct signed revision, not a restaged same-release artifact.
        if set(upgraded) != set(RELEASE_FIELDS):
            raise ValueError("Upgrade JSON must contain exactly the signed release/AMI fields")
        alternate = self.verify_release(upgraded, "upgrade-release")
        before_manifest = json.loads((Path(self.args.bundle) / "manifest.json").read_text())
        after_manifest = json.loads((Path(upgraded["bundle"]) / "manifest.json").read_text())
        if before_manifest["revision"] == after_manifest["revision"]:
            raise ValueError("Upgrade requires an alternate release revision")
        initial = self.release_versions(self.release_arguments())
        run, request = self.dispatch("upgrade", 900)
        _, timeline, spot = poll(lambda: self.running(run, 1), "Upgrade fixture never started", 900)
        restart_window_start = int(time.time() * 1000)
        self.install(alternate, "upgrade", upgraded, "upgrade")
        changed = self.release_versions(upgraded)
        if initial == changed:
            raise RuntimeError("Upgrade did not change a Lambda alias version")
        # Exercise the new controller alias while the original worker/job is
        # still running. A new Lambda version has independent environments.
        observed = poll(lambda: self.running(run, 1), "Active job not observed by upgraded controller", 60)
        if observed[1]["id"] != timeline["id"] or observed[1]["instance_id"] != timeline["instance_id"]:
            raise RuntimeError("Upgraded controller lost active worker identity")
        restart_window_end = int(time.time() * 1000)
        if changed["controller"]["version"] == initial["controller"]["version"]:
            raise RuntimeError("Controller did not start a new published Lambda version")
        self.save(upgrade={"before": initial, "after": changed, "active_job": timeline, "spot": spot,
                           "post_upgrade_active_job": observed[1]})
        self.install(baseline, "rollback", self.release_arguments(), "rollback")
        reverted = self.release_versions(self.release_arguments())
        if reverted == changed:
            raise RuntimeError("Rollback did not change a Lambda alias version")
        if i.verify_run(run, request)["status"] == "completed":
            raise RuntimeError("Upgrade fixture ended before rollback completed")
        self.save(rollback={"after": reverted, "active_job": timeline})
        result = poll(lambda: self.terminal(run, request, 1), "Active job did not survive upgrade and rollback", 1200)
        if (result["timeline"]["id"] != timeline["id"] or
                result["timeline"]["instance_id"] != timeline["instance_id"]):
            raise RuntimeError("Rollout terminal job differs from the active worker")
        self.save(upgrade_result=result)
        poll(lambda: i.idle(self.runners), "Rollout cleanup incomplete", 600)
        restart = poll(lambda: i.controller_cold_start(changed["controller"]["version"],
                                                      restart_window_start, restart_window_end),
                       "No Lambda Init Duration evidence for upgraded controller while job was active", 180)
        self.save(controller_cold_restart=restart, verified_controller_cold_restart=True)
        self.smoke("post_rollback")

    def release_versions(self, values):
        i = self.installation
        manifest = json.loads((Path(values["bundle"]) / "manifest.json").read_text())
        image = json.loads((Path(values["ami-reference"]) / "ami-reference.json").read_text())
        versions = {}
        for mode in ("controller", "webhook", "gateway"):
            value = i.aws("lambda", "get-function-configuration", "--function-name", i.pool + "-" + mode,
                          "--qualifier", "live")
            digest = manifest["gateway_zip_sha256" if mode == "gateway" else "controller_zip_sha256"]
            expected = base64.b64encode(bytes.fromhex(digest)).decode()
            if value["CodeSha256"] != expected:
                raise RuntimeError("Deployed Lambda code differs from verified release")
            versions[mode] = {"version": value["Version"], "code_sha256": digest}
        launch = i.group()["MixedInstancesPolicy"]["LaunchTemplate"]["LaunchTemplateSpecification"]
        result = i.aws("ec2", "describe-launch-template-versions",
                       "--launch-template-id", launch["LaunchTemplateId"], "--versions", launch["Version"])
        template = result["LaunchTemplateVersions"][0]
        if template["LaunchTemplateData"]["ImageId"] != image["image_id"]:
            raise RuntimeError("Worker launch template AMI differs from verified release")
        versions["worker"] = {"ami": image["image_id"], "template_version": template["VersionNumber"]}
        return versions

    def cleanup(self, baseline):
        errors = []
        i = self.installation
        if i:
            for request, run in self.runs.items():
                try:
                    run = run or poll(lambda: i.find_run(request), "Cannot locate dispatched run", 60)
                    data = i.verify_run(run, request)
                    if data["status"] != "completed":
                        i.gh("run", "cancel", str(run), "-R", i.repo)
                        poll(lambda: i.run_state(run)["status"] == "completed", "Cancellation not observed", 300)
                    for attempt in range(1, i.run_state(run)["run_attempt"] + 1):
                        raw = i.jobs(run, attempt)
                        if raw and raw.get("runner_name"):
                            self.runners.add(raw["runner_name"])
                except Exception as error:
                    errors.append(str(error))
            try:
                self.save(final_idle=poll(lambda: i.idle(self.runners), "Residual workers or jobs remain", 600))
            except Exception as error:
                errors.append(str(error))
        if self.queue_scenario:
            try:
                self.queue_scenario.restore()
            except Exception as error:
                errors.append(str(error))
        if self.created:
            try:
                self.install(baseline, "uninstall", self.release_arguments(), "uninstall", self.args.retention)
                state = json.loads((self.args.destination / "terraform.tfstate").read_text())
                residual = [r["module"] + "." + r["type"] + "." + r["name"] for r in state.get("resources", [])
                            if r["mode"] == "managed"]
                if self.args.retention == "purge" and residual:
                    raise RuntimeError("Purge left Terraform-managed resources")
                if self.args.retention == "retain-data" and any(not r.startswith("module.foundation.") for r in residual):
                    raise RuntimeError("Runtime or worker infrastructure remains")
                self.save(retention=self.args.retention, residual_resources=residual)
                if self.webhook_change:
                    restored = restore_webhook(self.config, self.webhook_change["previous_url"],
                                               self.args.github_key_file, self.args.webhook_secret_file)
                    self.save(external_github_app={"id": self.webhook_change["app_id"],
                                                   "previous_webhook_restored": restored})
            except Exception as error:
                errors.append(str(error))
        if errors:
            self.save(cleanup_errors=errors)
            raise RuntimeError("Verification cleanup incomplete")

    def execute(self):
        baseline = self.args.cli.resolve() if self.args.cli else None
        if not self.args.existing or self.args.upgrade_config:
            baseline = self.verify_release(self.release_arguments(), "baseline-release")
        try:
            if not self.args.existing:
                state_path = self.args.destination / "terraform.tfstate"
                before = None
                if self.args.resume_install:
                    self.verify_binding()
                    before = partial_installation(state_path)
                    self.save(installer_resume_before=before)
                elif state_path.exists():
                    raise ValueError("Use --existing for an existing installation or --resume-install for partial state")
                started = time.monotonic()
                self.created = True
                self.install(baseline, "install", self.release_arguments(), "install")
                self.save(install_seconds=round(time.monotonic() - started, 2))
                if before is not None:
                    after = resource_inventory(state_path)
                    if any(after.get(address) != identifier for address, identifier in before.items()):
                        raise RuntimeError("Resuming installation replaced existing managed resources")
                    essentials = ("aws_autoscaling_group.worker", 'aws_lambda_alias.service["controller"]',
                                  'aws_lambda_alias.service["webhook"]', "aws_lambda_alias.gateway",
                                  "aws_dynamodb_table.pool", "aws_sqs_queue.reconcile")
                    if any(not any(name in address for address in after) for name in essentials):
                        raise RuntimeError("Resumed installation lacks required runtime or worker resources")
                    self.save(installer_resume_after=after, verified_installer_resume=True)
            self.installation = Installation(self.config, self.outputs(), baseline, self.env)
            self.ensure_identity()
            if self.created:
                self.webhook_change = configure_webhook(self.config, self.installation.outputs,
                                                        self.args.github_key_file, self.args.webhook_secret_file)
                self.save(webhook=self.webhook_change)
            if not self.args.rollout_only:
                self.smoke()
                if not self.args.smoke_only:
                    if self.args.queue:
                        self.queue_scenario = QueueScenario(self)
                        self.queue_scenario.run()
                    self.interrupt()
            if self.args.upgrade_config:
                self.rollout(baseline)
            self.save(verified_smoke=not self.args.rollout_only,
                      verified_recovery=not (self.args.smoke_only or self.args.rollout_only),
                      verified_capped_queue=self.args.queue,
                      verified_installer_resume=self.args.resume_install,
                      verified_upgrade_rollback=bool(self.args.upgrade_config),
                      verified_controller_cold_restart=bool(self.args.upgrade_config),
                      elapsed_seconds=round(time.monotonic()-self.started, 2))
        finally:
            self.cleanup(baseline)
        self.save(success=True, verified_fresh_install=self.created)


def resource_inventory(path):
    managed = {}
    for resource in json.loads(path.read_text()).get("resources", []):
        if resource.get("mode") != "managed":
            continue
        address = ".".join(filter(None, (resource.get("module"), resource["type"], resource["name"])))
        for instance in resource.get("instances", []):
            if instance.get("deposed"):
                raise ValueError("Partial installation contains a deposed resource")
            key = address
            if "index_key" in instance:
                key += "[" + json.dumps(instance["index_key"]) + "]"
            identifier = instance.get("attributes", {}).get("id")
            if not identifier:
                raise ValueError("Terraform resource identity is missing")
            managed[key] = identifier
    return managed


def partial_installation(path):
    inventory = resource_inventory(path)
    if not inventory or not any(address.startswith("module.foundation.") for address in inventory):
        raise ValueError("Resume evidence requires persisted, partial foundation resources")
    worker = any("aws_autoscaling_group.worker" in address for address in inventory)
    gateway = any("aws_lambda_alias.gateway" in address for address in inventory)
    if worker and gateway:
        raise ValueError("Installation state already includes workers and gateway; use --existing")
    return inventory


def main():
    args = parse_args()
    os.umask(0o077)
    def interrupted(signum, frame):
        raise InterruptedError("Verification interrupted")
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGINT, interrupted)
    with tempfile.TemporaryDirectory(prefix="spotci-demo-aws-") as work:
        Demo(args, work).execute()


if __name__ == "__main__":
    main()
