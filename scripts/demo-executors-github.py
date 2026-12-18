"""Live C7 acceptance, using an explicitly reviewed private GitHub fixture."""
from datetime import datetime
import json
import os
import pathlib
import re
import signal
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request

env = os.environ.copy()
project, region = env["PROJECT"], env["REGION"]
repo, console = env["GITHUB_REPOSITORY"], env["SPOTCI_URL"].rstrip("/")
request_id = env["DEMO_REQUEST"]
artifacts = pathlib.Path(env["DEMO_ARTIFACTS"])
binary = env["DEMO_SPOTCI"]
workflow = env.get("SPOTCI_EXECUTOR_WORKFLOW", "executor-demo.yml")
config = json.loads(pathlib.Path(env["SPOTCI_CONTAINER_CONFIG_FILE"]).read_text())
assert urllib.parse.urlsplit(console).scheme == "https", "Use deployed authenticated HTTPS console"
assert re.fullmatch(r"[A-Za-z0-9._-]+\.ya?ml", workflow), "Use a workflow filename"
run_id = None
dispatched = False
scale = None
runner_names = set()
evidence = {}
started = time.monotonic()
resume_run = env.get("DEMO_RESUME_RUN_ID")


def interrupted(signum, frame):
    raise InterruptedError("Executor demo interrupted")


signal.signal(signal.SIGTERM, interrupted)
signal.signal(signal.SIGINT, interrupted)


def command(*args, input_text=None, timeout=60, credentials=env):
    result = subprocess.run(args, env=credentials, input=input_text, text=True,
                            capture_output=True, timeout=timeout)
    if result.returncode:
        raise RuntimeError(f"{args[0]} {args[1]} exited {result.returncode}")
    return result.stdout.strip()


def gh(*args):
    return command("gh", *args)


def cloud(*args, timeout=60):
    return command(env["GCLOUD"], *args, "--project=" + project, timeout=timeout)


def save(**values):
    evidence.update(values)
    path = artifacts / "private-evidence.json"
    temp = artifacts / ".private-evidence.tmp"
    temp.write_text(json.dumps(evidence, indent=2) + "\n")
    temp.replace(path)


if env.get("SPOTCI_ID_TOKEN_FILE"):
    token = pathlib.Path(env["SPOTCI_ID_TOKEN_FILE"]).read_text().strip()
elif env.get("SPOTCI_ID_TOKEN"):
    token = env["SPOTCI_ID_TOKEN"].strip()
else:
    args = [env["SPOTCI_GCLOUD"], "auth", "print-identity-token", "--quiet"]
    if env.get("SPOTCI_ACCOUNT"):
        args.append("--account=" + env["SPOTCI_ACCOUNT"])
    token = command(*args)
assert token
cli_env = env.copy()
cli_env["SPOTCI_ID_TOKEN"] = token
env.pop("SPOTCI_ID_TOKEN", None)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


opener = urllib.request.build_opener(NoRedirect())


class HTTPStatus(RuntimeError):
    def __init__(self, path, status):
        super().__init__(f"{path} returned HTTP {status}")
        self.status = status


def api(path, body=None):
    headers = {"Accept": "application/json", "Authorization": "Bearer " + token}
    data = None
    if body is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(body).encode()
    request = urllib.request.Request(console + path, data=data, headers=headers)
    try:
        with opener.open(request, timeout=35) as response:
            return json.loads(response.read(4 << 20))
    except urllib.error.HTTPError as error:
        raise HTTPStatus(path, error.code) from None


def cli_job(job_id):
    return json.loads(command(binary, "jobs", "get", str(job_id), "--json", credentials=cli_env))


def mcp_job(job_id):
    rpc = {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
           "params": {"name": "get_timeline", "arguments": {"job_id": job_id}}}
    output = json.loads(command(binary, "mcp", "serve", "--stdio", input_text=json.dumps(rpc) + "\n",
                                credentials=cli_env))
    assert "error" not in output and not output["result"].get("isError"), "Local MCP timeline unavailable"
    return output["result"]["structuredContent"]["job"]


def poll(function, reason, timeout, interval=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            value = function()
            if value:
                return value
        except HTTPStatus as error:
            if error.status not in (502, 503, 504):
                raise
        time.sleep(interval)
    raise RuntimeError(reason)


def group_inventory():
    groups = json.loads(cloud("compute", "instance-groups", "managed", "list", "--format=json"))
    groups = [g for g in groups if g["name"] == host_pool["name"] or
              g["name"] == "spotci-workers" or g["name"].startswith("spotci-workers-")]
    assert len([g for g in groups if g["name"] == host_pool["name"]]) == 1
    observed = []
    for group in groups:
        location = group["region"].rsplit("/", 1)[-1]
        name = group["name"]
        target = int(cloud("compute", "instance-groups", "managed", "describe", name,
                           "--region=" + location, "--format=value(targetSize)"))
        members = json.loads(cloud("compute", "instance-groups", "managed", "list-instances", name,
                                  "--region=" + location, "--format=json"))
        observed.append({"name": name, "region": location, "target": target, "members": members})
    return observed


def group_state():
    inventory = group_inventory()
    shared = next(g for g in inventory if g["name"] == host_pool["name"])
    vm = [g for g in inventory if g is not shared]
    assert shared["region"] == host_pool["region"] and shared["target"] <= 1 and len(shared["members"]) <= 1
    return inventory, shared, vm


def idle():
    inventory, _, _ = group_state()
    if any(g["target"] or g["members"] for g in inventory):
        return False
    for prefix in ("spotci-worker-", "spotci-container-host-"):
        for resource in ("instances", "disks"):
            if json.loads(cloud("compute", resource, "list", "--filter=name~^" + prefix, "--format=json")):
                return False
    registered = gh("api", "--paginate", f"orgs/{repo.split('/')[0]}/actions/runners?per_page=100",
                    "--jq", ".runners[].name").splitlines()
    return not runner_names.intersection(registered)


def find_run():
    runs = json.loads(gh("run", "list", "-R", repo, "--workflow", workflow,
                         "--event", "workflow_dispatch", "--limit", "50", "--json", "databaseId,displayTitle"))
    return next((r["databaseId"] for r in runs if r["displayTitle"] == f"Executors ({request_id})"), None)


def run_state():
    return json.loads(gh("api", f"repos/{repo}/actions/runs/{run_id}"))


def jobs():
    response = json.loads(gh("api", f"repos/{repo}/actions/runs/{run_id}/attempts/1/jobs?per_page=100"))
    assert response["total_count"] <= 100
    values = response["jobs"]
    for job in values:
        if job.get("runner_name") and ("spotci" in job["labels"] or
                                       any(label.startswith("spotci-container-demo-") for label in job["labels"])):
            runner_names.add(job["runner_name"])
    return values


def matrix_jobs():
    values = jobs()
    found = {}
    for slot, route in routes.items():
        label = f"{route['route_prefix']}-{run_id}-1"
        candidates = [job for job in values if label in job["labels"]]
        assert len(candidates) <= 1, "A route label must identify exactly one approved job"
        if candidates:
            job = candidates[0]
            assert job["name"] == route["approval"]["job"], "GitHub job name differs from reviewed route"
            found[slot] = job
    return found


def assert_group_approval():
    group = json.loads(gh("api", f"orgs/{repo.split('/')[0]}/actions/runner-groups/{config['runner_group_id']}"))
    assert group["id"] == config["runner_group_id"]
    assert group["visibility"] == "selected" and group["restricted_to_workflows"] and not group["allows_public_repositories"]
    allowed = {route["workflow_ref"] for route in config["routes"]}
    assert set(group["selected_workflows"]) == allowed
    repositories = json.loads(gh("api", f"orgs/{repo.split('/')[0]}/actions/runner-groups/{config['runner_group_id']}/repositories?per_page=2"))
    assert repositories["total_count"] == 1 and len(repositories["repositories"]) == 1
    selected = repositories["repositories"][0]
    assert selected["private"] and selected["full_name"].lower() == repo.lower()


def preflight():
    global routes, host_pool, hard_limit, reviewed_head, installation_id
    assert config["enabled"] and config["max_slots"] >= 2, "Two opted-in container slots required"
    host_pool = config["managed_pool"]
    assert host_pool and host_pool["name"] != "spotci-workers"
    host = host_pool["host"]
    assert host["max_slots"] >= 2 and host["hourly_cost_micros"] > 0
    routes = {}
    for slot in ("alpha", "beta"):
        prefix = "spotci-container-demo-" + slot
        matches = [r for r in config["routes"] if r["route_prefix"] == prefix]
        assert len(matches) == 1, f"Missing reviewed matrix route {prefix}"
        routes[slot] = matches[0]
    assert routes["alpha"]["approval"]["job"] != routes["beta"]["approval"]["job"]
    for resource in ("cpu_millis", "memory_mib", "workspace_mib"):
        assert sum(route["approval"]["limits"][resource] for route in routes.values()) <= host[resource]
    repo_info = json.loads(gh("api", f"repos/{repo}"))
    assert repo_info["private"], "Only the selected private repository may run the fixture"
    head = gh("api", f"repos/{repo}/git/ref/heads/main", "--jq", ".object.sha")
    assert re.fullmatch(r"[a-f0-9]{40}", head)
    reviewed_head = head
    for route in routes.values():
        approval = route["approval"]
        assert approval["repository"].lower() == repo.lower()
        assert approval["workflow"] == f".github/workflows/{workflow}" and approval["variant"] == head
        assert re.fullmatch(r".+@sha256:[a-f0-9]{64}", approval["image"])
        prefix, sha = route["workflow_ref"].rsplit("@", 1)
        assert prefix == repo + "/.github/workflows/executor-slot.yml" and re.fullmatch(r"[a-f0-9]{40}", sha)
    assert routes["alpha"]["workflow_ref"] == routes["beta"]["workflow_ref"]
    assert_group_approval()
    identity = api("/v1/whoami")
    assert identity["project"] == project and identity["role"] == "operator" and "spotci.write" in identity["scopes"]
    installation_id = identity["installation_id"]
    fleet = api("/v1/fleet")
    hard_limit = fleet["pool"]["hard_limit"]
    assert hard_limit>=2 and fleet["pool"]["base_limit"]==fleet["pool"]["limit"]==1 and not fleet["pool"]["paused"], "Use the default one-slot test pool with hard cap at least two"
    assert fleet["running"] == fleet["queued"] == 0 and idle(), "Require an idle dedicated verification installation"


def actual_host_id(shared):
    assert shared["target"] == 1 and len(shared["members"]) == 1
    member = shared["members"][0]
    instance_url = member["instance"]
    path = urllib.parse.urlsplit(instance_url).path.split("/")
    position = path.index("projects")
    member_project, zone, instance = path[position+1], path[position+3], path[position+5]
    assert member_project == project and zone.startswith(shared["region"] + "-")
    assert instance.startswith("spotci-container-host-")
    detail = json.loads(cloud("compute", "instances", "describe", instance, "--zone=" + zone, "--format=json"))
    assert detail["status"] == "RUNNING"
    return str(detail["id"])


def both_running():
    found = matrix_jobs()
    if set(found) != {"alpha", "beta"} or any(job["status"] != "in_progress" for job in found.values()):
        return None
    observed = {slot: api(f"/v1/jobs/{job['id']}") for slot, job in found.items()}
    for slot, job in observed.items():
        execution = job.get("execution") or {}
        if job["status"] != "in_progress" or not execution.get("slot_id"):
            return None
        assert execution["mode"] == "container", "Fixture fell back to disposable VM"
        assert execution["route_label"] == f"{routes[slot]['route_prefix']}-{run_id}-1"
        assert execution["cpu_limit_millis"] == routes[slot]["approval"]["limits"]["cpu_millis"]
        assert execution["memory_limit_mib"] == routes[slot]["approval"]["limits"]["memory_mib"]
    target, neighbor = observed["alpha"], observed["beta"]
    assert target["execution"]["host_id"] == neighbor["execution"]["host_id"]
    assert target["execution"]["slot_id"] != neighbor["execution"]["slot_id"]
    assert target["execution"]["generation"] != neighbor["execution"]["generation"]
    assert target["runner_name"] != neighbor["runner_name"]
    inventory, shared, vm = group_state()
    assert sum(g["target"] for g in vm) == 0, "Container work unexpectedly consumed VM capacity"
    assert actual_host_id(shared) == target["execution"]["host_id"], "Slot host does not match managed instance"
    fleet=api("/v1/fleet")
    assert fleet["pool"]["limit"]==2 and fleet["running"]==2, "Observed logical slot count exceeds or differs from temporary pool limit"
    return target, neighbor, inventory


def stop_one(target):
    execution = target["execution"]
    operation = api("/v1/operations/preview", {"kind": "stop_slot",
                     "target": execution["slot_id"], "generation": execution["generation"]})
    assert operation["kind"] == "stop_slot" and operation["target"] == execution["slot_id"]
    assert operation["generation"] == execution["generation"]
    assert operation["affected_jobs"] == [target["id"]], "Stop preview must affect only the exact fixture slot"
    body = {"intent_id": operation["id"], "idempotency_key": request_id + "-stop-alpha", "confirm": True}
    committed = poll(lambda: api("/v1/operations/commit", body), "Stop commit unavailable", 45, interval=2)
    replay = poll(lambda: api("/v1/operations/commit", body), "Stop replay unavailable", 45, interval=2)
    assert committed["id"] == replay["id"] == operation["id"]
    assert committed["status"] in ("pending", "succeeded", "committed")
    save(stop_preview=operation, stop_commit=committed, stop_replay=replay)
    return committed


def confirm_timelines(alpha, beta, docker):
    records = {}
    for key, gh_job in (("alpha", alpha), ("beta", beta), ("docker", docker)):
        job_id = gh_job["id"]
        direct = api(f"/v1/jobs/{job_id}")
        alternative = cli_job(job_id)
        mcp = mcp_job(job_id)
        assert direct["id"] == alternative["id"] == mcp["id"] == job_id
        assert direct["execution"] == alternative["execution"] == mcp["execution"]
        assert direct["status"] == "completed" and direct["conclusion"] == gh_job["conclusion"]
        assert direct["runner_name"] == gh_job["runner_name"]
        assert {"queued", "running", "finished", "retired"} <= {e["kind"] for e in direct["events"]}
        records[key] = direct
    a, b, vm = records["alpha"], records["beta"], records["docker"]
    assert a["execution"]["mode"] == b["execution"]["mode"] == "container"
    assert a["execution"]["host_id"] == b["execution"]["host_id"]
    assert a["execution"]["slot_id"] != b["execution"]["slot_id"]
    assert a["execution"]["outcome"] == "canceled" and b["execution"]["outcome"] == "success"
    assert a["conclusion"] != "success" and b["conclusion"] == "success"
    for record in (a, b):
        execution = record["execution"]
        assert execution["duration_millis"] > 0 and execution["cpu_time_millis"] > 0
        assert execution["peak_memory_mib"] > 0 and execution["estimated_cost_micros"] > 0
        assert execution["cost_assumption"]
    assert vm["execution"]["mode"] == "disposable_vm" and vm["conclusion"] == "success"
    assert vm["instance_id"] and vm["instance_id"] != a["execution"]["host_id"]
    sizing = vm.get("sizing") or {}
    assert sizing.get("requested_size") and sizing.get("actual_size") and sizing.get("metrics")
    assert sizing["metrics"]["duration_millis"] > 0 and sizing["metrics"]["peak_memory_bytes"] > 0
    return records


def marker(job_id, expected):
    log = gh("run", "view", "--job", str(job_id), "--log", "-R", repo)
    assert re.search(r"(?:^|[\t ])" + re.escape(expected) + r"\s*$", log, re.MULTILINE), f"Missing execution evidence marker {expected}"


def restore_cap():
    if scale is None:
        return
    pool = api("/v1/fleet")["pool"]
    if pool["limit"] == 1:
        return
    if pool.get("scale_expires_at") != scale.get("scale_expires_at"):
        raise RuntimeError("Pool settings changed externally; demo will not override the new setting")
    intent = api("/v1/operations/preview", {"kind": "scale_pool", "target": pool["id"],
                                          "limit": 1, "duration_seconds": 30})
    body = {"intent_id": intent["id"], "idempotency_key": request_id + "-restore-cap", "confirm": True}
    restored = poll(lambda: api("/v1/operations/commit", body), "Unable to restore base cap", 45, interval=2)
    assert restored["status"] == "succeeded" and api("/v1/fleet")["pool"]["limit"] == 1
    save(cap_restored=restored)


def cleanup():
    global run_id
    try:
        if dispatched:
            if run_id is None:
                run_id = poll(find_run, "Could not locate dispatched fixture for cleanup", 45)
            current = run_state()
            if current["status"] != "completed":
                gh("run", "cancel", str(run_id), "-R", repo)
                poll(lambda: run_state()["status"] == "completed", "Canceled fixture did not settle", 300)
            jobs()
            poll(idle, "Fixture did not clean up all managed groups, slots and disks", 600)
    finally:
        restore_cap()


def checked_run():
    current = run_state()
    assert current["id"] == run_id and current["run_attempt"] == 1, "Unexpected or revived GitHub run"
    assert current["repository"]["full_name"].lower() == repo.lower()
    assert current["head_sha"] == reviewed_head and current["head_branch"] == "main"
    assert current["event"] == "workflow_dispatch"
    assert current["display_title"] == f"Executors ({request_id})", "GitHub dispatch identity differs"
    return current


def validate_running_evidence(target, neighbor, inventory):
    # Correlate the original simultaneous slot observation with the same
    # reviewed workflow, exact jobs and provider host. Resume cannot recreate
    # this historical observation from terminal jobs alone.
    for slot, job in (("alpha", target), ("beta", neighbor)):
        execution = job["execution"]
        approval = routes[slot]["approval"]
        assert job["status"] == "in_progress" and job["attempt"] == 1 and job["run_id"] == run_id
        assert job["installation_id"] == installation_id and job["repository"].lower() == repo.lower()
        assert job["sha"] == reviewed_head and job["name"] == approval["job"]
        assert {"queued", "running"} <= {e["kind"] for e in job["events"]}
        assert execution["mode"] == "container" and execution["route_label"] == f"{routes[slot]['route_prefix']}-{run_id}-1"
        assert execution["cpu_limit_millis"] == approval["limits"]["cpu_millis"]
        assert execution["memory_limit_mib"] == approval["limits"]["memory_mib"]
        assert execution["slot_id"] and execution["generation"] == job["generation"]
        assert execution["host_id"] == job["instance_id"]
    a, b = target["execution"], neighbor["execution"]
    assert target["id"] != neighbor["id"] and target["runner_name"] != neighbor["runner_name"]
    assert a["host_id"] == b["host_id"] and a["slot_id"] != b["slot_id"] and a["generation"] != b["generation"]
    hosts = [g for g in inventory if g["name"] == host_pool["name"]]
    assert len(hosts) == 1
    host = hosts[0]
    assert host["region"] == host_pool["region"] and host["target"] == 1 and len(host["members"]) == 1
    member = host["members"][0]
    assert str(member["id"]) == a["host_id"] and member["instanceStatus"] == "RUNNING"
    assert all(g["target"] == 0 and not g["members"] for g in inventory if g is not host)


def validate_stop(target, terminal):
    preview, commit, replay = (evidence[key] for key in ("stop_preview", "stop_commit", "stop_replay"))
    execution = target["execution"]
    for operation in (preview, commit, replay, terminal):
        assert operation["id"] == preview["id"] and operation["kind"] == "stop_slot"
        assert operation["target"] == execution["slot_id"] and operation["generation"] == execution["generation"]
        assert operation["affected_jobs"] == [target["id"]]
        assert operation["project"] == project and operation["installation_id"] == installation_id
        assert operation["actor"] == preview["actor"] and operation["created_at"] == preview["created_at"]
    assert preview["status"] == "previewed"
    assert commit["status"] in ("pending", "committed", "succeeded")
    assert replay["status"] in ("pending", "committed", "succeeded")
    assert terminal["status"] == "succeeded"


def validate_scale():
    recorded = evidence["scale"]
    observed = api("/v1/operations/" + recorded["id"])
    for op in (recorded, observed):
        assert op["id"] == recorded["id"] and op["kind"] == "scale_pool"
        assert op["project"] == project and op["installation_id"] == installation_id
        assert op["target"] == api("/v1/fleet")["pool"]["id"] and op["limit"] == 2
        assert op["duration_seconds"] == 600
        assert op["actor"] == recorded["actor"] and op["created_at"] == recorded["created_at"]
        assert op["scale_expires_at"] == recorded["scale_expires_at"]
    assert recorded["status"] == "succeeded"
    assert observed["status"] in ("succeeded", "expired")
    if observed["status"] == "expired":
        expires = datetime.fromisoformat(observed["scale_expires_at"])
        updated = datetime.fromisoformat(observed["updated_at"])
        assert updated >= expires, "Temporary cap expired before its approved deadline"
        assert api("/v1/fleet")["pool"]["limit"] == 1


def finalized_jobs(target, neighbor):
    final_run = checked_run()
    assert final_run["status"] == "completed" and final_run["conclusion"] not in (None, "", "success")
    found = matrix_jobs()
    assert set(found) == {"alpha", "beta"}
    docker_jobs = [job for job in jobs() if job["name"] == "Rootless Docker on disposable VM"]
    assert len(docker_jobs) == 1
    docker = docker_jobs[0]
    for slot, previous in (("alpha", target), ("beta", neighbor)):
        job = found[slot]
        assert job["id"] == previous["id"] and job["runner_name"] == previous["runner_name"]
        assert job["runner_id"] == previous["runner_id"] and job["status"] == "completed"
    assert docker["status"] == "completed" and found["alpha"]["conclusion"] not in ("", None, "success")
    assert found["beta"]["conclusion"] == docker["conclusion"] == "success"
    return final_run, found, docker


def finalize(target, neighbor, inventory):
    validate_running_evidence(target, neighbor, inventory)
    final_run, found, docker = finalized_jobs(target, neighbor)
    stop = evidence["stop_commit"]
    terminal_stop = poll(lambda: (op if (op := api("/v1/operations/" + stop["id"]))["status"] == "succeeded" else None),
                         "Exact slot stop was not observed", 300)
    validate_stop(target, terminal_stop)
    validate_scale()
    poll(idle, "Executor fixture resources did not return to zero", 600)
    records = confirm_timelines(found["alpha"], found["beta"], docker)
    # A forcibly stopped runner may lose its buffered logs. Its independently
    # observed live slot, measured usage, exact stop operation and GitHub
    # terminal non-success together prove execution and cancellation.
    for slot, previous in (("alpha", target), ("beta", neighbor)):
        current = records[slot]
        for field in ("id", "installation_id", "repository", "run_id", "attempt", "sha",
                      "instance_id", "generation", "runner_id", "runner_name"):
            assert current[field] == previous[field], f"Terminal slot changed identity: {slot}, {field}"
        for field in ("host_id", "slot_id", "generation", "route_label"):
            assert current["execution"][field] == previous["execution"][field]
    assert {"cancellation_requested", "worker_exit", "finished", "retired"} <= {e["kind"] for e in records["alpha"]["events"]}
    marker(found["beta"]["id"], "SPOTCI_ISOLATED_SLOT_OK beta")
    marker(docker["id"], "SPOTCI_ROOTLESS_BUILD_OK")
    save(records=records, stop_observed=terminal_stop, github_run=final_run["conclusion"],
         alpha_execution_evidence="observed_live_slot_measured_usage_exact_stop_terminal_non_success")
    # Observe two reconciliation intervals to assert intentional slot stop
    # did not trigger an automatic attempt or speculative resource revival.
    end = time.monotonic() + 125
    while time.monotonic() < end:
        assert checked_run()["status"] == "completed"
        fleet = api("/v1/fleet")
        assert fleet["running"] == 0 and fleet["queued"] == 0
        assert idle(), "Fixture resources revived"
        time.sleep(10)
    assert idle()
    if not resume_run:
        restore_cap()
    assert api("/v1/fleet")["pool"]["limit"] == 1
    result = {
        "revision": command("git", "rev-parse", "HEAD"), "passed": True,
        "run_id": run_id, "resumed": bool(resume_run),
        "container_jobs": 2, "distinct_slots": True, "same_verified_host": True,
        "target_stop_confirmed": True, "neighbor_completed": True,
        "rootless_vm_docker_build": True, "metadata_denial_verified": True,
        "vm_capacity_during_shared_slots": 0, "managed_host_target_during_shared_slots": 1,
        "temporary_logical_cap":2,"base_cap_restored":True,
        "final_group_targets": 0, "instances": 0, "disks": 0, "fixture_registrations": 0,
        "stopped_job_run_attempt": 1, "slot_measurements_complete": {
            name: records[name]["execution"]["measurements_complete"] for name in ("alpha", "beta")},
        "slot_cost_estimate_micros": {
            name: records[name]["execution"]["estimated_cost_micros"] for name in ("alpha", "beta")},
        "vm_cost_estimate_micros": records["docker"]["sizing"].get("estimated_cost_micros"),
        "interfaces": ["console_api", "cli", "local_mcp"],
        "elapsed_seconds": round(time.monotonic() - started), "reproduction": "make demo-executors",
    }
    if resume_run:
        result["deployed_revision"] = env["DEMO_RESUME_RUNTIME_REVISION"]
        result["reproduction"] = f"DEMO_RESUME_RUN_ID={run_id} DEMO_RESUME_RUNTIME_REVISION={result['deployed_revision']} make demo-executors"
    (artifacts / "result.json").write_text(json.dumps(result, indent=2) + "\n")
    print(f"Live executor demo passed. Private evidence at {artifacts}", flush=True)


def resume():
    global request_id, run_id, evidence
    evidence = json.loads((artifacts / "private-evidence.json").read_text())
    run_id = int(resume_run)
    assert evidence["run_id"] == run_id, "Resume run differs from original evidence"
    target, neighbor, inventory = (evidence[key] for key in ("target", "neighbor", "shared_inventory"))
    request_id = evidence.get("request_id")
    if request_id is None:
        title = re.fullmatch(r"Executors \((executors-[0-9]{14}-[0-9]+)\)", target["workflow"])
        assert title, "Original dispatch identity missing"
        request_id = title.group(1)
        assert neighbor["workflow"] == target["workflow"]
    assert re.fullmatch(r"executors-[0-9]{14}-[0-9]+", request_id)
    runner_names.update((target["runner_name"], neighbor["runner_name"]))
    preflight()
    revision = env["DEMO_RESUME_RUNTIME_REVISION"]
    assert re.fullmatch(r"[a-f0-9]{40}", revision)
    deployed = json.loads(cloud("storage", "cat", f"gs://{project}-spotci-tfstate/releases/healthy.json"))
    assert deployed["revision"] == revision, "Current deployment differs from run's expected runtime revision"
    print("Revalidating completed fixture, exact stop, live cleanup, and successful neighbor and VM log markers", flush=True)
    finalize(target, neighbor, inventory)


def run():
    global scale, dispatched, run_id
    print("Checking reviewed private workflow, group restrictions, operator and idle capacity", flush=True)
    preflight()
    current_pool=api("/v1/fleet")["pool"]["id"]
    scale_intent=api("/v1/operations/preview", {"kind":"scale_pool","target":current_pool,
                                                 "limit":2,"duration_seconds":600})
    scale_body={"intent_id":scale_intent["id"],"idempotency_key":request_id+"-scale", "confirm":True}
    scale=poll(lambda:api("/v1/operations/commit",scale_body),"Temporary logical cap unavailable",45,interval=2)
    assert scale["status"]=="succeeded" and api("/v1/fleet")["pool"]["limit"]==2
    save(scale=scale)
    dispatched = True
    gh("workflow", "run", workflow, "-R", repo, "--ref", "main", "-f", f"request_id={request_id}")
    run_id = poll(find_run, "Dispatched executor workflow not found", 180)
    checked_run()
    print("Waiting for both matrix jobs to enter distinct isolated slots on the same host", flush=True)
    target, neighbor, shared_inventory = poll(both_running, "Concurrent approved container slots not observed", 600)
    save(run_id=run_id, request_id=request_id, target=target, neighbor=neighbor, shared_inventory=shared_inventory)
    time.sleep(15)
    found = matrix_jobs()
    assert all(found.get(slot, {}).get("status") == "in_progress" for slot in ("alpha", "beta"))
    stop_one(target)
    assert matrix_jobs()["beta"]["status"] == "in_progress", "Neighbor did not continue after slot stop"
    print("Waiting for the stopped job, successful neighbor and subsequent Docker build", flush=True)
    poll(lambda: checked_run()["status"] == "completed", "Fixture workflow did not complete", 1200, interval=10)
    finalize(target, neighbor, shared_inventory)


failed = False
try:
    if resume_run:
        resume()
    else:
        run()
except BaseException as error:
    failed = True
    if resume_run:
        (artifacts / "resume-failure.json").write_text(json.dumps({"error": str(error)}) + "\n")
    else:
        save(failed_stage=str(error))
    raise
finally:
    if not resume_run:
        try:
            cleanup()
        except Exception as error:
            save(cleanup_error=str(error))
            if not failed:
                raise
            print(f"Fixture cleanup incomplete: {error}", flush=True)
