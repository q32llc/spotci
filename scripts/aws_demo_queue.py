"""Capped-queue and generation-specific drain acceptance for an isolated AWS pool."""
from aws_demo_support import poll


class QueueScenario:
    def __init__(self, demo):
        self.demo = demo
        self.i = demo.installation
        self.scale_intent = None
        self.scale = None
        self.restored = False

    def preview(self, kind, target, *options):
        value = poll(lambda: self.i.cli("operations", "preview", kind, target, *options),
                     "Operation preview unavailable", 120)
        if (value["kind"] != kind or value["target"] != target or value["status"] != "previewed" or
                value["project"] != self.i.config["account_id"] or
                value["installation_id"] != self.i.config["github_installation_id"]):
            raise RuntimeError("Operator preview is not bound to this installation")
        return value

    def commit(self, intent, label, status):
        key = self.demo.request + "-" + label
        value = poll(lambda: self.i.cli("operations", "commit", intent["id"],
                                        "--idempotency-key", key, "--confirm"),
                     "Operation commit unavailable", 120)
        if value["id"] != intent["id"] or value["status"] != status:
            raise RuntimeError("Operator commitment returned unexpected status")
        return value

    def step_status(self, operation, status):
        value = self.i.cli("operations", "get", operation["id"])
        if value["status"] == "failed":
            raise RuntimeError("Operator operation failed")
        return value if value["status"] == status else None

    def run(self):
        i = self.i
        cap = i.config.get("max_capacity", 2)
        pool = i.cli("fleet")["pool"]
        # The acceptance workload is explicitly scoped to a two-worker
        # verification pool. Refuse to overwrite another operator's policy.
        if cap != 2 or pool["hard_limit"] != cap:
            raise RuntimeError("The capped queue demo requires max_capacity=2")
        if pool["limit"] != pool["base_limit"] or pool.get("scale_expires_at"):
            raise RuntimeError("The capped queue demo requires the base capacity policy")
        if not i.idle(self.demo.runners):
            raise RuntimeError("The capped queue demo requires an idle pool")
        self.scale_intent = self.preview("scale_pool", i.pool, "--limit", str(cap),
                                         "--duration-seconds", "1800")
        self.scale = self.commit(self.scale_intent, "queue-scale", "succeeded")
        self.demo.save(queue_scale=self.scale)

        holders = [self.demo.dispatch("queue-holder-" + str(index), 600) for index in range(1, cap + 1)]

        def both_running():
            values = [self.demo.running(run, 1) for run, _ in holders]
            if not all(values):
                return None
            group = i.group()
            instances = {value[1]["instance_id"] for value in values}
            if len(instances) != cap:
                raise RuntimeError("Concurrent jobs share a disposable worker")
            if group["DesiredCapacity"] != cap or len(group["Instances"]) != cap:
                return None
            if instances != {member["InstanceId"] for member in group["Instances"]}:
                return None
            return values

        active = poll(both_running, "Both capped workers never ran concurrently", 900)
        waiting_run, waiting_request = self.demo.dispatch("queue-waiting", 90)

        def capped():
            current = both_running()
            if not current:
                return None
            raw = i.jobs(waiting_run, 1)
            if not raw or raw["status"] != "queued":
                return None
            fleet = i.cli("fleet")
            if (fleet["running"] != cap or fleet["queued"] != 1 or
                    fleet["pool"]["limit"] != cap or fleet["pool"]["hard_limit"] != cap or
                    (fleet.get("oldest_waiting") or {}).get("id") != raw["id"]):
                return None
            explanation = i.cli("jobs", "explain", str(raw["id"]))
            agent = i.mcp("explain_job", {"job_id": raw["id"]})
            if not queue_explanation(explanation, agent, raw["id"], cap):
                return None
            return {"github_job": raw, "fleet": fleet, "explanation": explanation,
                    "mcp_explanation": agent, "holders": [value[1] for value in current],
                    "spot_workers": [value[2] for value in current]}

        evidence = poll(capped, "Third GitHub job was not observed held by the hard pool cap", 180)
        self.demo.save(capped_queue=evidence)

        target = evidence["holders"][0]
        drain = self.preview("drain_runner", target["runner_name"], "--generation", str(target["generation"]))
        if target["id"] not in drain["affected_jobs"]:
            raise RuntimeError("Drain preview is not scoped to the running job")
        committed = self.commit(drain, "queue-drain", "pending")
        self.demo.save(queue_drain=committed)

        # The selected running job finishes naturally. The waiting job can
        # only acquire fresh capacity after a holder stops occupying a slot.
        def released():
            next_job = self.demo.running(waiting_run, 1)
            if not next_job:
                return None
            previous = [i.jobs(run, 1) for run, _ in holders]
            if not any(job and job["status"] == "completed" and job["conclusion"] == "success" for job in previous):
                return None
            return next_job

        next_job = poll(released, "Waiting job never acquired capacity after a holder finished", 1200)
        if next_job[1]["id"] != evidence["github_job"]["id"] or next_job[1]["instance_id"] in {
                value[1]["instance_id"] for value in active}:
            raise RuntimeError("Waiting job reused an occupied worker or changed identity")
        self.demo.save(queue_released={"job": next_job[1], "spot": next_job[2]})
        completed = []
        for run, request in holders + [(waiting_run, waiting_request)]:
            terminal = poll(lambda: self.demo.terminal(run, request, 1),
                            "Capped queue workload did not finish", 1200)
            if terminal["github_job"]["run_id"] != run or terminal["timeline"]["run_id"] != run:
                raise RuntimeError("Capped queue terminal run identity changed")
            completed.append(terminal)
            self.demo.save(queue_results=list(completed))
        drained = poll(lambda: self.step_status(committed, "succeeded"),
                       "Selected drain did not complete", 600)
        idle = poll(lambda: i.idle(self.demo.runners), "Capped queue worker cleanup incomplete", 600)
        self.demo.save(queue_results=completed, queue_drain_completed=drained, queue_cleanup=idle)
        self.restore()
        self.demo.save(verified_capped_queue=True)

    def restore(self):
        if self.restored or not self.scale_intent:
            return
        i = self.i
        scale = poll(lambda: i.cli("operations", "get", self.scale_intent["id"]),
                     "Cannot determine temporary capacity operation", 120)
        pool = i.cli("fleet")["pool"]
        if scale["status"] == "previewed":
            # The request was never committed.
            self.restored = True
            return
        if scale["status"] == "expired" and pool["limit"] == pool["base_limit"] and not pool.get("scale_expires_at"):
            self.restored = True
            return
        if scale["status"] != "succeeded" or pool.get("scale_expires_at") != scale.get("scale_expires_at"):
            raise RuntimeError("Capacity policy changed after queue demo; refusing to overwrite it")
        restore = self.preview("scale_pool", i.pool, "--limit", str(pool["base_limit"]),
                               "--duration-seconds", "30")
        committed = self.commit(restore, "queue-restore", "succeeded")
        expired = poll(lambda: self.step_status(committed, "expired"),
                       "Base capacity restoration did not expire", 180)
        final = i.cli("fleet")["pool"]
        if final["limit"] != final["base_limit"] or final.get("scale_expires_at"):
            raise RuntimeError("Temporary capacity limit remains")
        self.demo.save(queue_policy_restore=expired)
        self.restored = True


def queue_explanation(cli, mcp, job_id, cap):
    """Both agent interfaces must identify the same queued job and hard cap."""
    return all(value.get("reason") == "pool_limit" and value.get("job", {}).get("id") == job_id and
               value.get("job", {}).get("status") == "queued" and value.get("pool", {}).get("limit") == cap and
               value.get("pool", {}).get("hard_limit") == cap for value in (cli, mcp))
