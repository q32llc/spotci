"""Exercise the deployed C3 control plane using the isolated private fixture."""
import json
import os
import pathlib
import signal
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request

env = os.environ.copy()
repo = env["GITHUB_REPOSITORY"]
project = env["PROJECT"]
region = env["REGION"]
console = env["SPOTCI_URL"].rstrip("/")
remote = env["SPOTCI_MCP_URL"]
request_id = env["DEMO_REQUEST"]
artifacts = pathlib.Path(env["DEMO_ARTIFACTS"])
binary = env["DEMO_SPOTCI"]
pool_name = "spotci-workers"
fixtures = {}
runners = set()
evidence = {}
started = time.monotonic()
scale = None
pause = None


def interrupted(signum, frame):
    raise InterruptedError("Recovery demo interrupted")


signal.signal(signal.SIGTERM, interrupted)
signal.signal(signal.SIGINT, interrupted)


def command(*args, input_text=None, timeout=60, credentials=env):
    result = subprocess.run(args, input=input_text, text=True, capture_output=True,
                            timeout=timeout, env=credentials)
    if result.returncode:
        raise RuntimeError(f"{args[0]} {args[1]} exited {result.returncode}")
    return result.stdout.strip()


def gh(*args):
    return command("gh", *args)


def gcloud(*args, timeout=60):
    return command(env["GCLOUD"], *args, timeout=timeout)


def cli(*args):
    return json.loads(command(binary, *args, "--json", credentials=cli_env))


assert urllib.parse.urlsplit(console).scheme == "https" and urllib.parse.urlsplit(remote).scheme == "https"
assert remote.endswith("/mcp")
if env.get("SPOTCI_ID_TOKEN_FILE"):
    token = pathlib.Path(env["SPOTCI_ID_TOKEN_FILE"]).read_text().strip()
elif env.get("SPOTCI_ID_TOKEN"):
    token = env["SPOTCI_ID_TOKEN"].strip()
else:
    args = [env["SPOTCI_GCLOUD"], "auth", "print-identity-token", "--quiet"]
    if env.get("SPOTCI_ACCOUNT"):
        args.append("--account=" + env["SPOTCI_ACCOUNT"])
    token = command(*args)
remote_token = pathlib.Path(env["SPOTCI_MCP_WRITE_TOKEN_FILE"]).read_text().strip()
assert token and remote_token
cli_env = env.copy()
cli_env["SPOTCI_ID_TOKEN"] = token
env.pop("SPOTCI_ID_TOKEN", None)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


opener = urllib.request.build_opener(NoRedirect())


class HTTPStatus(RuntimeError):
    def __init__(self, status, path):
        super().__init__(f"{path} returned HTTP {status}")
        self.status = status


def http(url, credential, body=None, expected=200):
    headers = {"Accept": "application/json, text/event-stream", "Authorization": "Bearer " + credential}
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        headers.update({"Content-Type": "application/json", "MCP-Protocol-Version": "2025-06-18"})
    req = urllib.request.Request(url, data=data, headers=headers)
    try:
        response = opener.open(req, timeout=35)
    except urllib.error.HTTPError as error:
        if error.code == expected:
            return None
        raise HTTPStatus(error.code, urllib.parse.urlsplit(url).path) from None
    with response:
        assert response.status == expected
        raw = response.read(4 << 20)
        if not raw:
            return None
        if "text/event-stream" in response.headers.get("Content-Type", ""):
            raw = next(line[6:].encode() for line in raw.decode().splitlines() if line.startswith("data: "))
        return json.loads(raw)


def api(path, body=None, expected=200):
    return http(console + path, token, body, expected)


def rpc(name, arguments):
    return {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
            "params": {"name": name, "arguments": arguments}}


def mcp_result(response):
    assert "error" not in response and not response["result"].get("isError"), "MCP operation failed"
    return response["result"]["structuredContent"]


def remote_mcp(name, arguments):
    return mcp_result(http(remote, remote_token, rpc(name, arguments)))


def local_mcp(name, arguments):
    return mcp_result(json.loads(command(binary, "mcp", "serve", "--stdio",
                                        input_text=json.dumps(rpc(name, arguments)) + "\n",
                                        credentials=cli_env)))


def poll(fn, description, timeout, interval=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            result = fn()
            if result:
                return result
        except HTTPStatus as error:
            if error.status not in (502, 503, 504):
                raise
        time.sleep(interval)
    raise RuntimeError(description)


def save(**values):
    evidence.update(values)
    (artifacts / "private-evidence.json").write_text(json.dumps(evidence, indent=2) + "\n")


def fleet():
    return api("/v1/fleet")


def members():
    return json.loads(gcloud("compute", "instance-groups", "managed", "list-instances",
                             pool_name, "--project=" + project, "--region=" + region, "--format=json"))


def target_size():
    return int(gcloud("compute", "instance-groups", "managed", "describe", pool_name,
                      "--project=" + project, "--region=" + region, "--format=value(targetSize)"))


def clean_pool():
    if target_size() != 0 or members():
        return False
    disks = json.loads(gcloud("compute", "disks", "list", "--project=" + project,
                              "--filter=name~^spotci-worker-", "--format=json"))
    registrations = gh("api", "--paginate", f"orgs/{repo.split('/')[0]}/actions/runners?per_page=100",
                       "--jq", ".runners[].name").splitlines()
    return not disks and not any(name in registrations for name in runners)


def find_fixture(correlation):
    values = json.loads(gh("run", "list", "-R", repo, "--workflow", "recovery-demo.yml",
                           "--event", "workflow_dispatch", "--limit", "50", "--json", "databaseId,displayTitle"))
    return next((r["databaseId"] for r in values if r["displayTitle"] == f"Recovery ({correlation})"), None)


def dispatch(scenario):
    correlation = f"{request_id}-{scenario}"
    fixtures[correlation] = None
    gh("workflow", "run", "recovery-demo.yml", "-R", repo, "--ref", "main",
       "-f", f"request_id={correlation}", "-f", f"scenario={scenario}")
    run = poll(lambda: find_fixture(correlation), "Dispatched recovery fixture not found", 180)
    fixtures[correlation] = run
    return run


def run_state(run):
    return json.loads(gh("api", f"repos/{repo}/actions/runs/{run}"))


def jobs(run, attempt=1):
    payload = json.loads(gh("api", f"repos/{repo}/actions/runs/{run}/attempts/{attempt}/jobs?per_page=100"))
    assert payload["total_count"] <= 100
    for job in payload["jobs"]:
        if job.get("runner_name") and "spotci" in job["labels"]:
            runners.add(job["runner_name"])
    return {job["name"]: job for job in payload["jobs"]}


def capped(run):
    values = jobs(run)
    hold = values.get("Hold original SpotCI worker", {})
    waiting = values.get("Recoverable SpotCI worker", {})
    if hold.get("status") != "in_progress" or waiting.get("status") != "queued":
        return None
    current = fleet()
    if (current.get("oldest_waiting") or {}).get("id") != waiting["id"]:
        return None
    explanation = api(f"/v1/jobs/{waiting['id']}/explain")
    if explanation["reason"] != "pool_limit":
        return None
    return hold, waiting, explanation


def preview_after_reconciliation(kind, target):
    # Idle pools can briefly have stale observations during rollout or
    # reconciliation. A rejected preview changes no capacity; obtain a fresh
    # observation and a new intent rather than bypassing the backend guard.
    def ready():
        current = fleet()
        if current["health"] != "healthy":
            return None
        try:
            return api("/v1/operations/preview", {"kind": kind, "target": target})
        except HTTPStatus as error:
            if error.status == 409:
                return None
            raise
    return poll(ready, "Fresh reconciliation required for operator preview", 300, interval=5)


def get_operation(op):
    return api("/v1/operations/" + op["id"])


def commit_body(op, label):
    return {"intent_id": op["id"], "idempotency_key": f"{request_id}-{label}", "confirm": True}


def commit(op, label):
    return poll(lambda: api("/v1/operations/commit", commit_body(op, label)),
                "Operation commit unavailable", 45, interval=2)


def wait_operation(op, status, timeout):
    def read():
        value = get_operation(op)
        if value["status"] == status:
            return value
        if value["status"] == "failed":
            raise RuntimeError("Operation outcome unsuccessful or uncertain")
        return None
    return poll(read, f"Operation did not reach {status}", timeout)


def interrupt_correlated_worker(run, job_id):
    current = api(f"/v1/jobs/{job_id}")
    assert current["id"] == job_id and current["run_id"] == run and current["repository"].lower() == repo.lower()
    assert current["status"] == "in_progress" and current["generation"] == 1
    instance = current["instance_id"]
    assert instance and current["runner_name"] == f"spotci-{instance}-1"
    matches = []
    for member in members():
        if member.get("currentAction") != "NONE":
            continue
        path = urllib.parse.urlsplit(member["instance"]).path.split("/")
        # Confirm scope from the actual managed-instance URI, then independently
        # match the immutable instance ID before issuing a targeted deletion.
        position = path.index("projects")
        member_project, zone, name = path[position+1], path[position+3], path[position+5]
        assert member_project == project and zone.startswith(region + "-") and name.startswith("spotci-worker-")
        detail = json.loads(gcloud("compute", "instances", "describe", name,
                                   "--project=" + project, "--zone=" + zone, "--format=json"))
        if str(detail["id"]) == instance and detail["status"] == "RUNNING":
            matches.append((name, zone))
    assert len(matches) == 1, "Could not uniquely correlate disposable instance"
    assert target_size() == 2, "Expected two active pilot pool workers"
    check = jobs(run)["Recoverable SpotCI worker"]
    assert check["id"] == job_id and check["status"] == "in_progress" and check["runner_name"] == current["runner_name"]
    name, zone = matches[0]
    save(interruption={"job": current, "instance_name": name, "zone": zone, "group": pool_name})
    # Regional group deletion reduces target size, avoids arbitrary VM selection,
    # and affects only the verified disposable fixture instance.
    gcloud("compute", "instance-groups", "managed", "delete-instances", pool_name,
           "--instances=" + name, "--region=" + region, "--project=" + project,
           "--no-graceful-shutdown", "--quiet", timeout=180)


def cleanup():
    for correlation, run in fixtures.items():
        try:
            if run is None:
                run = poll(lambda: find_fixture(correlation), "Cannot find dispatched fixture", 45)
            if run_state(run)["status"] != "completed":
                gh("run", "cancel", str(run), "-R", repo)
                poll(lambda: run_state(run)["status"] == "completed", "Cancellation not observed", 300)
            for attempt in range(1, run_state(run)["run_attempt"] + 1):
                jobs(run, attempt)
        except Exception as error:
            print(f"Fixture cleanup requires attention: {error}", flush=True)
    if fixtures:
        try:
            poll(clean_pool, "Fixture capacity or registration cleanup incomplete", 600)
        except Exception as error:
            print(f"Capacity cleanup requires attention: {error}", flush=True)
    try:
        current = fleet()["pool"]
        if pause and current["paused"] and current["version"] == pause["version"] + 1:
            commit(api("/v1/operations/preview", {"kind": "resume_pool", "target": pool_name}), "cleanup-resume")
        if scale and current.get("scale_expires_at") == scale.get("scale_expires_at") and current["limit"] > 1:
            commit(api("/v1/operations/preview", {"kind": "scale_pool", "target": pool_name,
                                                  "limit": 1, "duration_seconds": 30}), "cleanup-cap")
    except Exception as error:
        print(f"Pool setting cleanup requires attention: {error}", flush=True)


try:
    identity = cli("whoami")
    remote_identity = remote_mcp("whoami", {})
    assert identity["role"] == remote_identity["role"] == "operator"
    assert "spotci.write" in identity["scopes"] and "spotci.write" in remote_identity["scopes"]
    assert identity["account"].lower() == remote_identity["account"].lower()
    assert identity["project"] == remote_identity["project"] == project
    current = fleet()
    assert current["pool"]["id"] == pool_name and current["pool"]["limit"] == 1
    assert current["pool"]["hard_limit"] >= 2 and not current["pool"]["paused"]
    assert current["queued"] == current["running"] == 0 and clean_pool(), "Require idle isolated pilot pool"
    viewer_test = False
    if env.get("SPOTCI_MCP_ACCESS_TOKEN_FILE"):
        read_token = pathlib.Path(env["SPOTCI_MCP_ACCESS_TOKEN_FILE"]).read_text().strip()
        read_identity = mcp_result(http(remote, read_token, rpc("whoami", {})))
        assert "spotci.write" not in read_identity["scopes"]
        http(remote, read_token, rpc("scale_pool", {"target": pool_name, "limit": 2, "duration_seconds": 300}), expected=403)
        viewer_test = True

    resume_evidence = env.get("SPOTCI_RECOVERY_RESUME_EVIDENCE")
    if resume_evidence:
        # Resume only a completed, correlated interruption whose real scale,
        # drain and interruption evidence was captured by this same driver.
        previous = json.loads(pathlib.Path(resume_evidence).read_text())
        run = previous["run_id"]
        second = previous["second_running"]
        scale = previous["scale_commit"]
        drain = previous["drain"]
        observed_run = run_state(run)
        assert observed_run["status"] == "completed" and observed_run["run_attempt"] == 2
        assert observed_run["repository"]["full_name"].lower() == repo.lower()
        assert observed_run["display_title"].startswith("Recovery (recovery-") and observed_run["display_title"].endswith("-recovery)")
        assert observed_run["path"].startswith(".github/workflows/recovery-demo.yml")
        assert second["run_id"] == run and second["repository"].lower() == repo.lower()
        interrupted = previous["interruption"]["job"]
        assert interrupted["id"] == second["id"] and interrupted["instance_id"] == second["instance_id"]
        assert interrupted["status"] == "in_progress" and previous["interruption"]["group"] == pool_name
        assert previous["initial_explanation"]["reason"] == "pool_limit"
        assert previous["abandoned_preview"]["status"] == "previewed"
        assert previous["scale_preview"]["id"] == scale["id"] == previous["scale_replay"]["id"]
        assert scale["status"] == previous["scale_replay"]["status"] == "succeeded"
        assert previous["scale_preview"]["target"] == pool_name and previous["scale_preview"]["limit"] == 2
        assert drain["status"] == "pending" and drain["kind"] == "drain_runner"
        assert get_operation(scale)["status"] == "expired" and get_operation(drain)["status"] == "succeeded"
        evidence.update(previous)
        save(resumed_from_completed_interruption=True)
        print("Verified previously completed correlated interruption; resuming terminal proof and cancellation", flush=True)
    else:
        print("Dispatching recovery fixture and waiting for genuine capped queue", flush=True)
        run = dispatch("recovery")
        hold, waiting, before = poll(lambda: capped(run), "Capped recovery queue not observed", 600)
        save(run_id=run, initial_explanation=before)
        # Preview alone must not change persisted capacity.
        abandoned = local_mcp("scale_pool", {"target": pool_name, "limit": 2, "duration_seconds": 300})
        assert abandoned["status"] == "previewed" and fleet()["pool"]["limit"] == 1
        intent = cli("operations", "preview", "scale_pool", pool_name, "--limit", "2", "--duration-seconds", "300")
        assert waiting["id"] in intent["affected_jobs"]
        # Commit via remote MCP, then retry the exact operation through the console API.
        def remote_commit():
            response = http(remote, remote_token, rpc("commit_operation", commit_body(intent, "scale")))
            result = response.get("result", {})
            if result.get("isError"):
                # A lease holder or a timed-out controller can make the first response
                # ambiguous. Retry the identical intent and key during a short window.
                return None
            return mcp_result(response)

        scale = poll(remote_commit, "Remote commit was not confirmed", 45, interval=2)
        replay = commit(intent, "scale")
        assert scale["id"] == replay["id"] == intent["id"] and scale["status"] == replay["status"] == "succeeded"
        save(scale_preview=intent, scale_commit=scale, scale_replay=replay, abandoned_preview=abandoned)
        print("Temporary capacity applied. Waiting for the second disposable worker", flush=True)

        def second_running():
            values = jobs(run)
            second = values.get("Recoverable SpotCI worker", {})
            original = values.get("Hold original SpotCI worker", {})
            if original.get("status") != "in_progress" or second.get("status") != "in_progress":
                return None
            job = api(f"/v1/jobs/{second['id']}")
            if job["status"] == "in_progress" and job.get("instance_id") and job.get("runner_name") != original.get("runner_name"):
                return job, original
            return None

        second, original = poll(second_running, "Second worker did not start while first was busy", 300)
        original_job = api(f"/v1/jobs/{original['id']}")
        assert original_job["generation"] == 1 and original_job["runner_name"]
        api("/v1/operations/preview", {"kind": "drain_runner", "target": original_job["runner_name"],
                                      "generation": 2}, expected=409)
        drain_intent = local_mcp("drain_runner", {"target": original_job["runner_name"], "generation": 1})
        drain = commit(drain_intent, "drain")
        assert drain["status"] == "pending"
        save(second_running=second, drain=drain)

        print("Interrupting the verified second disposable VM", flush=True)
        interrupt_correlated_worker(run, second["id"])
        expired = wait_operation(scale, "expired", 600)
        assert fleet()["pool"]["limit"] == 1
        drained = wait_operation(drain, "succeeded", 900)
        save(scale_expired=expired, drain_completed=drained)

    print("Waiting for GitHub's observed job-specific recovery and dependent result", flush=True)
    def recovered():
        current_run = run_state(run)
        old = api(f"/v1/jobs/{second['id']}")
        recovery = old.get("recovery") or {}
        if recovery.get("status") in ("suppressed", "expired"):
            save(interrupted_job=old)
            raise RuntimeError("Interrupted job recovery was not eligible or did not complete")
        if current_run["status"] == "completed" and current_run["run_attempt"] == 2 and recovery.get("status") == "observed":
            return current_run, old
        return None

    current_run, old = poll(recovered, "GitHub recovery attempt not observed", 1800, interval=10)
    assert current_run["conclusion"] == "success" and old["outcome"] == "infrastructure_loss"
    assert old["recovery"]["retry_attempt"] == 2
    first_jobs, second_jobs = jobs(run, 1), jobs(run, 2)
    assert first_jobs["Hold original SpotCI worker"]["conclusion"] == "success"
    assert first_jobs["Unrelated sibling"]["conclusion"] == "success"
    # GitHub can copy successful job rows into the later attempt with new
    # IDs. The execution timestamps, runner identity and conclusion must be
    # unchanged for those rows; only target and dependent may execute again.
    expected = {"Recoverable SpotCI worker", "Dependent result"}
    assert expected <= set(second_jobs)
    assert all(job["conclusion"] == "success" for job in second_jobs.values())
    copied = set(second_jobs) - expected
    assert copied <= set(first_jobs)
    for name in copied:
        original, copied_job = first_jobs[name], second_jobs[name]
        assert original["conclusion"] == "success"
        for field in ("started_at", "completed_at", "runner_name", "runner_id", "conclusion"):
            assert original[field] == copied_job[field], f"Unrelated job execution changed: {name}"
    for name in expected:
        assert second_jobs[name]["id"] != first_jobs[name]["id"]
        assert second_jobs[name]["started_at"] != first_jobs[name]["started_at"]
        assert second_jobs[name]["completed_at"] != first_jobs[name]["completed_at"]
    # The API links the job IDs reported for the entire observed attempt.
    assert set(old["recovery"]["rerun_job_ids"]) == {job["id"] for job in second_jobs.values()}
    assert second_jobs["Recoverable SpotCI worker"]["runner_name"] != second["runner_name"]
    poll(clean_pool, "Recovery fixture did not release capacity", 600)
    save(interrupted_job=old, first_attempt=first_jobs, second_attempt=second_jobs,
         reexecuted_job_names=sorted(expected), copied_job_names=sorted(copied))

    print("Pausing pool, verifying queued demand, then resuming and canceling a separate run", flush=True)
    pause = commit(preview_after_reconciliation("pause_pool", pool_name), "pause")
    assert fleet()["pool"]["paused"]
    cancel_run = dispatch("cancel")

    def paused_demand():
        values = jobs(cancel_run)
        original = values.get("Hold original SpotCI worker", {})
        current = fleet()
        return original if original.get("status") == "queued" and current["queued"] > 0 else None

    paused_job = poll(paused_demand, "Paused queued demand not observed", 180)
    assert clean_pool()
    resumed = commit(preview_after_reconciliation("resume_pool", pool_name), "resume")
    assert not fleet()["pool"]["paused"]
    pause = None
    holding, queued, explanation = poll(lambda: capped(cancel_run), "Resumed fixture queue not observed", 600)
    cancel_intent = local_mcp("cancel_run", {"target": str(cancel_run)})
    assert {holding["id"], queued["id"]} <= set(cancel_intent["affected_jobs"])
    cancelled = commit(cancel_intent, "cancel")
    cancelled = wait_operation(cancelled, "succeeded", 600)
    poll(clean_pool, "Canceled fixture did not release capacity", 600)
    # Observe an actual reconciliation interval after cleanup to catch revival.
    end = time.monotonic() + 125
    while time.monotonic() < end:
        state = run_state(cancel_run)
        assert state["run_attempt"] == 1 and state["status"] == "completed" and state["conclusion"] == "cancelled"
        assert fleet()["queued"] == 0 and fleet()["running"] == 0
        time.sleep(10)
    assert clean_pool()
    save(pause_job=paused_job, resume=resumed, cancellation_intent=cancel_intent,
         cancellation=cancelled, cancellation_run=run_state(cancel_run))

    audit = api("/v1/audit?limit=100")["events"]
    scale_events = [entry for entry in audit if entry["operation_id"] == scale["id"]]
    assert [entry["status"] for entry in scale_events].count("succeeded") == 1
    assert [entry["status"] for entry in scale_events].count("expired") == 1
    save(audit=audit)
    result = {"revision": command("git", "rev-parse", "HEAD"), "backend": "SpotCI",
              "pool_limit_restored": 1, "instances": 0, "disks": 0, "stale_registrations": 0,
              "idempotent_commit": True, "stale_generation_denied": True, "scope_denied_live": viewer_test,
              "recovery_attempt": 2, "rerun_job_count": len(expected), "copied_job_rows": len(copied), "unrelated_sibling_rerun": False,
              "resumed_from_completed_interruption": bool(resume_evidence),
              "cancellation_attempt": 1, "canceled_run_revived": False,
              "interfaces": ["console_api", "cli", "local_mcp", "remote_mcp"],
              "elapsed_seconds": round(time.monotonic() - started), "reproduction": "make demo-recovery"}
    (artifacts / "result.json").write_text(json.dumps(result, indent=2) + "\n")
    print(f"Recovery demo succeeded. Private evidence at {artifacts}", flush=True)
finally:
    cleanup()
