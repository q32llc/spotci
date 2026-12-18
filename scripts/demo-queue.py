"""Live queue demo driver, invoked by demo-queue.sh."""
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
request = env["DEMO_REQUEST"]
artifacts = pathlib.Path(env["DEMO_ARTIFACTS"])
binary = env["DEMO_SPOTCI"]
run_id = None
dispatched = False
timings = {}
started = time.monotonic()


def interrupted(signum, frame):
    raise InterruptedError("Queue demo interrupted")


signal.signal(signal.SIGTERM, interrupted)
signal.signal(signal.SIGINT, interrupted)


def command(*args, input_text=None, timeout=60, credentials=env):
    result = subprocess.run(args, input=input_text, text=True, capture_output=True,
                            timeout=timeout, env=credentials)
    if result.returncode:
        # Authentication output can contain sensitive values.
        raise RuntimeError(f"{args[0]} {args[1]} exited {result.returncode}")
    return result.stdout.strip()


def gh(*args):
    return command("gh", *args)


def cli(*args):
    return json.loads(command(binary, *args, "--json", credentials=cli_env))


assert urllib.parse.urlsplit(remote).scheme == "https" and remote.endswith("/mcp"), "Require deployed HTTPS MCP URL"
assert urllib.parse.urlsplit(console).scheme == "https", "Require deployed HTTPS console origin"
if env.get("SPOTCI_ID_TOKEN_FILE"):
    console_token = pathlib.Path(env["SPOTCI_ID_TOKEN_FILE"]).read_text().strip()
elif env.get("SPOTCI_ID_TOKEN"):
    console_token = env["SPOTCI_ID_TOKEN"].strip()
else:
    token_args = [env["SPOTCI_GCLOUD"], "auth", "print-identity-token", "--quiet"]
    if env.get("SPOTCI_ACCOUNT"):
        token_args.append("--account=" + env["SPOTCI_ACCOUNT"])
    console_token = command(*token_args)
remote_token = pathlib.Path(env["SPOTCI_MCP_ACCESS_TOKEN_FILE"]).read_text().strip()
assert console_token and remote_token, "Missing actual user credentials"
cli_env = env.copy()
cli_env["SPOTCI_ID_TOKEN"] = console_token
env.pop("SPOTCI_ID_TOKEN", None)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


opener = urllib.request.build_opener(NoRedirect())


def http(url, token, data=None, expect=(200,)):
    headers = {"Accept": "application/json, text/event-stream"}
    if token:
        headers["Authorization"] = "Bearer " + token
    if data is not None:
        headers.update({"Content-Type": "application/json", "MCP-Protocol-Version": "2025-06-18"})
        data = json.dumps(data).encode()
    req = urllib.request.Request(url, data=data, headers=headers)
    try:
        response = opener.open(req, timeout=25)
    except urllib.error.HTTPError as error:
        if error.code in expect:
            return None, dict(error.headers)
        raise RuntimeError(f"{urllib.parse.urlsplit(url).path} returned HTTP {error.code}") from None
    with response:
        assert response.status in expect, f"Unexpected HTTP {response.status}"
        raw = response.read(4 << 20)
        if not raw:
            return None, dict(response.headers)
        if "text/event-stream" in response.headers.get("Content-Type", ""):
            raw = next(line[6:].encode() for line in raw.decode().splitlines() if line.startswith("data: "))
        return json.loads(raw), dict(response.headers)


def api(path):
    return http(console + path, console_token)[0]


def rpc(method, params=None, id=1):
    value = {"jsonrpc": "2.0", "method": method, "params": params or {}}
    if id is not None:
        value["id"] = id
    return value


initialize = {"protocolVersion": "2025-06-18", "capabilities": {},
              "clientInfo": {"name": "queue-demo", "version": "1"}}
explain = {"name": "explain_job", "arguments": {}}


def remote_call(method, params=None, id=1):
    response, _ = http(remote, remote_token, rpc(method, params, id), expect=(202,) if id is None else (200,))
    if id is None:
        return None
    assert "error" not in response and response.get("id") == id, f"Remote MCP {method} failed"
    result = response["result"]
    assert not result.get("isError"), f"Remote MCP {method} tool failed"
    return result


def assert_discovery(tools, prompts, resources):
    names = {t["name"] for t in tools["tools"]}
    assert {"whoami", "fleet_summary", "explain_job", "get_timeline", "list_jobs",
            "list_runners", "get_runner", "list_pools", "get_pool", "doctor"} <= names
    assert "queue_diagnosis" in {p["name"] for p in prompts["prompts"]}
    assert "spotci://status" in {r["uri"] for r in resources["resources"]}


def local_calls():
    requests = [rpc("initialize", initialize), rpc("notifications/initialized", id=None),
                rpc("tools/list", id=2), rpc("prompts/list", id=3), rpc("resources/list", id=4),
                rpc("tools/call", {"name": "whoami", "arguments": {}}, id=5),
                rpc("tools/call", explain, id=6)]
    incoming = "\n".join(json.dumps(r) for r in requests) + "\n"
    output = command(binary, "mcp", "serve", "--stdio", input_text=incoming, credentials=cli_env)
    responses = {r["id"]: r for r in map(json.loads, output.splitlines())}
    assert set(responses) == {1, 2, 3, 4, 5, 6}
    for response in responses.values():
        assert "error" not in response and not response["result"].get("isError")
    assert_discovery(responses[2]["result"], responses[3]["result"], responses[4]["result"])
    return responses[5]["result"]["structuredContent"], responses[6]["result"]["structuredContent"]


def matching_explanation(value, waiting_id, baseline):
    assert value["job"]["id"] == waiting_id
    assert value["reason"] == "pool_limit"
    assert value["pool"]["limit"] == 1 and value["pool"]["id"] == baseline["pool"]["id"]
    assert value["job"]["console_url"].endswith("/jobs/" + str(waiting_id))
    # Heartbeat and reconciliation timestamps can advance between clients.
    def facts(x):
        return {(e["kind"], e["at"], e["source"], e.get("detail", ""))
                for e in x["evidence"] if e["kind"] in ("running", "queued")}
    stable = facts(baseline)
    assert {"running", "queued"} <= {e[0] for e in stable}
    assert facts(value) == stable, "Interfaces disagree on queue/running lifecycle evidence"
    assert value.get("observed_at")


def time_call(name, function):
    before = time.monotonic()
    result = function()
    timings[name] = round((time.monotonic() - before) * 1000)
    return result


def poll(fn, description, timeout, interval=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = fn()
        if result:
            return result
        time.sleep(interval)
    raise RuntimeError(description)


def pool_clean():
    gcloud = env["GCLOUD"]
    common = ["--project=" + project, "--region=" + region]
    target = command(gcloud, "compute", "instance-groups", "managed", "describe",
                     "spotci-workers", *common, "--format=value(targetSize)")
    members = json.loads(command(gcloud, "compute", "instance-groups", "managed", "list-instances",
                                 "spotci-workers", *common, "--format=json"))
    disks = json.loads(command(gcloud, "compute", "disks", "list", "--project=" + project,
                               "--filter=name~^spotci-worker-", "--format=json"))
    return target == "0" and not members and not disks


def job_records():
    result = json.loads(gh("api", f"repos/{repo}/actions/runs/{run_id}/jobs?filter=latest"))
    return {job["name"]: job for job in result["jobs"]}


def find_run():
    runs = json.loads(gh("run", "list", "-R", repo, "--workflow", "queue-demo.yml", "--event",
                         "workflow_dispatch", "--limit", "50", "--json", "databaseId,displayTitle"))
    return next((r["databaseId"] for r in runs if r["displayTitle"] == f"Queue ({request})"), None)


def run_state():
    return json.loads(gh("run", "view", str(run_id), "-R", repo, "--json", "status,conclusion"))


def cleanup_fixture():
    global run_id
    if not dispatched:
        return
    if run_id is None:
        try:
            run_id = poll(find_run, "Fixture not found for cleanup", 45)
        except Exception as error:
            print(f"Fixture cleanup requires attention: {error}", flush=True)
            return
    try:
        if run_state()["status"] != "completed":
            gh("run", "cancel", str(run_id), "-R", repo)
            poll(lambda: run_state()["status"] == "completed", "Canceled fixture did not settle", 180)
            poll(pool_clean, "Canceled fixture did not return to idle pool", 600)
    except Exception as error:
        print(f"Fixture cleanup requires attention: {error}", flush=True)


try:
    print("Checking deployed operator and remote MCP identities", flush=True)
    cli_identity = cli("whoami")
    api_identity = api("/v1/whoami")
    remote_call("initialize", initialize)
    remote_call("notifications/initialized", id=None)
    assert_discovery(remote_call("tools/list"), remote_call("prompts/list"), remote_call("resources/list"))
    remote_identity = remote_call("tools/call", {"name": "whoami", "arguments": {}})["structuredContent"]
    identities = (cli_identity, api_identity, remote_identity)
    assert all(identity["project"] == project for identity in identities)
    assert len({identity["account"].lower() for identity in identities}) == 1
    _, headers = http(remote, "", rpc("tools/list"), expect=(401,))
    assert "resource_metadata" in next((v for k, v in headers.items() if k.lower() == "www-authenticate"), "")
    http(remote, "invalid-demo-token", rpc("tools/list"), expect=(401,))
    http(console + "/v1/fleet", "invalid-demo-token", expect=(302, 401, 403))
    fleet = api("/v1/fleet")
    assert fleet["pool"]["limit"] == 1 and fleet["queued"] == 0 and fleet["running"] == 0, "Use an idle test installation"
    assert pool_clean(), "Pool is not clean before dispatch"

    print("Dispatching bounded queue fixture", flush=True)
    dispatched = True
    gh("workflow", "run", "queue-demo.yml", "-R", repo, "--ref", "main", "-f", f"request_id={request}")
    run_id = poll(find_run, "Dispatched workflow not found", 180)

    def capped():
        jobs = job_records()
        holding = jobs.get("Hold SpotCI worker", {})
        waiting = jobs.get("Wait for SpotCI worker", {})
        if holding.get("status") != "in_progress" or waiting.get("status") != "queued":
            return None
        fleet = api("/v1/fleet")
        attention = fleet.get("attention", [])
        if (fleet.get("oldest_waiting") or {}).get("id") == waiting["id"] and attention and attention[0].get("reason") == "pool_limit":
            return holding, waiting, fleet
        return None

    holding, waiting, fleet = poll(capped, "No live capped queue observed", 600)
    waiting_id, hold_id = waiting["id"], holding["id"]
    baseline = time_call("console_api_detail", lambda: api(f"/v1/jobs/{waiting_id}/explain"))
    matching_explanation(baseline, waiting_id, baseline)
    matching_explanation(fleet["attention"][0], waiting_id, baseline)
    assert str(hold_id) in baseline["message"]
    via_cli = time_call("cli_oldest_explain", lambda: cli("jobs", "explain"))
    matching_explanation(via_cli, waiting_id, baseline)
    local_identity, via_local = time_call("local_mcp_discover_and_explain", local_calls)
    assert local_identity["account"].lower() == api_identity["account"].lower()
    matching_explanation(via_local, waiting_id, baseline)
    via_remote = time_call("remote_mcp_explain", lambda: remote_call("tools/call", explain)["structuredContent"])
    matching_explanation(via_remote, waiting_id, baseline)
    (artifacts / "private-evidence.json").write_text(json.dumps({
        "fixture": request, "run_id": run_id, "held_job_id": hold_id, "waiting_job_id": waiting_id,
        "baseline": baseline, "console_fleet": fleet, "cli": via_cli, "local_mcp": via_local,
        "remote_mcp": via_remote,
    }, indent=2) + "\n")
    print("Console API, CLI, local MCP and remote MCP agree on job and evidence", flush=True)

    route = "/v1/jobs?" + urllib.parse.urlencode({"run_id": run_id, "limit": 1})
    first = api(route)
    assert len(first["jobs"]) == 1 and first.get("next_cursor")
    second = api(route + "&cursor=" + urllib.parse.quote(first["next_cursor"], safe=""))
    assert len(second["jobs"]) == 1
    assert {first["jobs"][0]["id"], second["jobs"][0]["id"]} == {hold_id, waiting_id}

    # Simulate the local client's console being unreachable, while directly exercising remote MCP.
    offline_env = cli_env.copy()
    offline_env["SPOTCI_URL"] = "http://127.0.0.1:1"
    offline_env.pop("SPOTCI_PROFILE", None)
    offline = json.loads(command(binary, "mcp", "serve", "--stdio",
                                 input_text=json.dumps(rpc("tools/call", explain)) + "\n",
                                 credentials=offline_env))
    assert offline["result"]["isError"], "Offline local MCP returned a healthy result"
    matching_explanation(remote_call("tools/call", explain)["structuredContent"], waiting_id, baseline)

    print("Waiting for bounded hold to release and queued job to complete", flush=True)
    def released():
        explanation = api(f"/v1/jobs/{waiting_id}/explain")
        return explanation if explanation["reason"] != "pool_limit" else None

    changed = poll(released, "Queue diagnosis did not change after worker release", 600)

    def complete():
        state = run_state()
        return state if state["status"] == "completed" else None

    final_run = poll(complete, "Queue workflow did not complete", 600)
    assert final_run["conclusion"] == "success", "Queue workflow failed"
    jobs = job_records()
    hold_job, waiting_job = jobs["Hold SpotCI worker"], jobs["Wait for SpotCI worker"]
    assert hold_job["conclusion"] == waiting_job["conclusion"] == "success"
    assert hold_job["runner_name"] and waiting_job["runner_name"]
    assert hold_job["runner_name"] != waiting_job["runner_name"], "Disposable worker identity reused"
    assert "spotci" in hold_job["labels"] and "spotci" in waiting_job["labels"]

    def torn_down():
        if not pool_clean():
            return None
        registrations = gh("api", "--paginate", f"orgs/{repo.split('/')[0]}/actions/runners?per_page=100",
                           "--jq", ".runners[].name").splitlines()
        if hold_job["runner_name"] in registrations or waiting_job["runner_name"] in registrations:
            return None
        timelines = [api(f"/v1/jobs/{job_id}") for job_id in (hold_id, waiting_id)]
        for timeline in timelines:
            if timeline["status"] != "completed" or timeline.get("conclusion") != "success":
                return None
            if not {"queued", "running", "finished", "retired"} <= {e["kind"] for e in timeline["events"]}:
                return None
        return timelines

    timelines = poll(torn_down, "Pool teardown or terminal timeline not observed", 600)
    after = api(f"/v1/jobs/{waiting_id}/explain")
    assert after["reason"] == "completed"
    assert api("/v1/fleet")["pool"]["worker_count"] == 0

    evidence = {
        "fixture": request, "run_id": run_id, "held_job_id": hold_id, "waiting_job_id": waiting_id,
        "baseline": baseline, "console_fleet": fleet, "cli": via_cli, "local_mcp": via_local,
        "remote_mcp": via_remote, "after_release": changed, "after_completion": after, "timelines": timelines,
    }
    (artifacts / "private-evidence.json").write_text(json.dumps(evidence, indent=2) + "\n")
    redacted = {
        "revision": command("git", "rev-parse", "HEAD"), "backend": "SpotCI",
        "verified_interfaces": ["console_api", "cli", "local_mcp", "remote_mcp"],
        "initial_reason": "pool_limit", "after_release_reason": changed["reason"], "final_reason": "completed",
        "pool_limit": 1, "target_size": 0, "instances": 0, "job_disks": 0, "stale_registrations": 0,
        "denied_invalid_token": True, "local_offline_simulation": True,
        "elapsed_seconds": round(time.monotonic() - started), "live_request_ms": timings,
        "reproduction": "make demo-queue",
    }
    (artifacts / "result.json").write_text(json.dumps(redacted, indent=2) + "\n")
    print(f"Queue demo succeeded. Private evidence at {artifacts}", flush=True)
finally:
    cleanup_fixture()
