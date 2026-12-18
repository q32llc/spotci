#!/usr/bin/env python3
"""Exercise a verified release against a dedicated, independently configured project."""
import datetime as dt
import hashlib
import json
import os
from pathlib import Path
import subprocess
import signal
import tempfile
import time
import uuid
import zipfile

os.umask(0o077)
ROOT = Path(__file__).resolve().parent.parent
ENV = os.environ.copy()
PROJECT = ENV['DEMO_INSTALL_PROJECT']
REGION = ENV['REGION']
if PROJECT == ENV.get('PROJECT') or PROJECT == ENV.get('RELEASE_PUBLISHER_PROJECT'):
    raise SystemExit('Use a separate dedicated verification project')
REPO = ENV['GITHUB_REPOSITORY']
GCLOUD = ENV.get('GCLOUD', 'gcloud')
OUT = Path(ENV['DEMO_ARTIFACTS']).resolve()
if ROOT in OUT.parents or OUT == ROOT:
    raise SystemExit('Save private evidence outside the source tree')
OUT.mkdir(mode=0o700, parents=True, exist_ok=True)
OUT.chmod(0o700)
ENV.update(PROJECT=PROJECT, REUSE_FOUNDATION='0', ENABLE_REMOTE_MCP=ENV.get('ENABLE_REMOTE_MCP', '0'))
KEY = ENV['RELEASE_PUBLIC_KEY']
FINGERPRINT = ENV['RELEASE_KEY_FINGERPRINT']
BUNDLE = ENV['RELEASE_BUNDLE']
UPGRADE = ENV['UPGRADE_BUNDLE']
RUNS = {}
CLEANUP_ALLOWED = False
FOUNDATION_ATTEMPTED = False
RUNTIME_ATTEMPTED = False
CLEANUP_BUNDLE = None
UNINSTALLED = False
EVIDENCE = {}
START = dt.datetime.now(dt.timezone.utc)


def stop_process(process):
    if process.poll() is not None:
        return
    try:
        os.killpg(process.pid, signal.SIGTERM)
    except ProcessLookupError:
        return
    try:
        process.wait(timeout=30)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        process.wait(timeout=30)


def interrupted(signum, frame):
    raise InterruptedError('Installation demo interrupted')


signal.signal(signal.SIGTERM, interrupted)


def run(*args, env=ENV, timeout=1800, check=True):
    process = subprocess.Popen(args, env=env, text=True, stdout=subprocess.PIPE,
                               stderr=subprocess.PIPE, start_new_session=True)
    try:
        stdout, stderr = process.communicate(timeout=timeout)
    except BaseException:
        stop_process(process)
        raise
    result = subprocess.CompletedProcess(args, process.returncode, stdout, stderr)
    if check and result.returncode:
        raise RuntimeError(f'{args[0]} {args[1]} failed with status {result.returncode}')
    return result


def cloud(*args, **kwargs):
    return run(GCLOUD, *args, '--project=' + PROJECT, **kwargs)


def gh(*args, **kwargs):
    return run('gh', *args, '-R', REPO, **kwargs)


def poll(fn, timeout=900):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = fn()
        if value:
            return value
        time.sleep(5)
    raise RuntimeError('Timed out waiting for verified live result')


def record(**data):
    EVIDENCE.update(data)
    temporary = OUT / '.result.tmp'
    temporary.write_text(json.dumps(EVIDENCE, indent=2) + '\n')
    temporary.replace(OUT / 'result.json')


def release_args(command, bundle, destination):
    args = ['python3', str(ROOT / 'scripts/release.py'), command, '--bundle', bundle,
            '--public-key', KEY, '--fingerprint', FINGERPRINT]
    if command != 'verify':
        args += ['--project', PROJECT, '--region', REGION, '--destination', str(destination)]
    return args


PRESERVED_OPTIONS = ('ZONE', 'SECONDARY_REGION', 'SECONDARY_ZONE', 'PRIMARY_REGION_LIMIT', 'SECONDARY_REGION_LIMIT', 'GITHUB_ORG', 'GITHUB_REPOSITORY', 'GITHUB_APP_ID',
                     'GITHUB_INSTALLATION_ID', 'GITHUB_RUNNER_GROUP_ID', 'VIEWER_MEMBER',
                     'OPERATOR_MEMBER', 'ADDITIONAL_OPERATOR_MEMBERS', 'ADDITIONAL_VIEWER_MEMBERS',
                     'SPOTCI_RECONCILE_QUEUE_NAME', 'MAX_CAPACITY', 'MACHINE_TYPE', 'SPOTCI_PREWARM_BUDGET_MICROS',
                     'SPOTCI_PREWARM_MINUTES', 'SPOTCI_SIZE_RATES', 'ENABLE_REMOTE_MCP',
                     'SPOTCI_CONTAINER_CONFIG', 'SPOTCI_CONTAINER_HOST_IMAGE', 'SPOTCI_CONTAINER_HOST_IMAGE_ID')


def apply(command, bundle, workspace, *, foundation=False, retention=None, preserve=False):
    global FOUNDATION_ATTEMPTED, RUNTIME_ATTEMPTED, CLEANUP_BUNDLE
    dest = workspace / uuid.uuid4().hex
    args = release_args(command, bundle, dest)
    if retention:
        args += ['--retention', retention]
    env = dict(ENV, FOUNDATION_ONLY='1' if foundation else '0')
    if preserve:
        for key in PRESERVED_OPTIONS:
            env.pop(key, None)
    if command != 'uninstall':
        FOUNDATION_ATTEMPTED = True
        if not foundation:
            RUNTIME_ATTEMPTED = True
            if CLEANUP_BUNDLE is None or command == 'upgrade':
                CLEANUP_BUNDLE = bundle
    result = run(*args, env=env, check=False)
    (OUT / f'{command}-{dest.name}.log').write_text(result.stdout + result.stderr)
    if result.returncode:
        raise RuntimeError(f'{command} failed with status {result.returncode}')
    return dest, result.stdout


def find_run(request, workflow, title):
    runs = json.loads(gh('run', 'list', '--workflow', workflow, '--event', 'workflow_dispatch',
                         '--limit', '50', '--json', 'displayTitle,databaseId').stdout)
    return next((r['databaseId'] for r in runs if r['displayTitle'] == f'{title} ({request})'), None)


def dispatch(workflow, title):
    request = 'install-' + uuid.uuid4().hex
    RUNS[request] = (workflow, title, None)
    gh('workflow', 'run', workflow, '--ref', 'main', '-f', 'request_id=' + request)
    rid = poll(lambda: find_run(request, workflow, title), 300)
    RUNS[request] = (workflow, title, rid)
    return rid


def jobs(rid):
    return json.loads(run('gh', 'api', f'repos/{REPO}/actions/runs/{rid}/jobs?filter=latest').stdout)['jobs']


def success(rid):
    def finished():
        state = json.loads(gh('run', 'view', str(rid), '--json', 'status,conclusion').stdout)
        if state['status'] == 'completed':
            assert state['conclusion'] == 'success', state['conclusion']
            return jobs(rid)
    result = poll(finished)
    own = [job for job in result if 'spotci' in job['labels']]
    assert own and all(j['runner_name'] and j['conclusion'] == 'success' for j in own)
    return own


def worker_groups():
    groups = json.loads(cloud('compute', 'instance-groups', 'managed', 'list', '--format=json').stdout)
    config = json.loads(ENV.get('SPOTCI_CONTAINER_CONFIG') or '{}')
    configured = (config.get('managed_pool') or {}).get('name')
    return [group for group in groups
            if group['name'] in ('spotci-workers', configured) or group['name'].startswith('spotci-workers-')]


def worker_disks():
    return json.loads(cloud('compute', 'disks', 'list', '--filter=name~"^spotci-(worker|container-host)-"', '--format=json').stdout)


def clean_workers(require_groups=False):
    groups = worker_groups()
    if require_groups and not groups:
        return False
    for group in groups:
        name = group['name']
        region = group['region'].rsplit('/', 1)[-1]
        target = cloud('compute', 'instance-groups', 'managed', 'describe', name,
                       '--region='+region, '--format=value(targetSize)').stdout.strip()
        members = json.loads(cloud('compute', 'instance-groups', 'managed', 'list-instances', name,
                                   '--region='+region, '--format=json').stdout)
        if target != '0' or members:
            return False
    return not worker_disks()


def idle(require_groups=True):
    poll(lambda: clean_workers(require_groups), 600)


def manifest(bundle):
    return json.loads(run(*release_args('verify', bundle, None)).stdout)


def healthy_revision(revision):
    data = json.loads(cloud('storage', 'cat', f'gs://{PROJECT}-spotci-tfstate/releases/healthy.json').stdout)
    assert data['revision'] == revision
    return data.get('installation_settings')


def seed_credentials():
    for name, filevar in [('spotci-github-app-key', 'DEMO_APP_KEY_FILE'),
                          ('spotci-github-webhook-secret', 'DEMO_WEBHOOK_SECRET_FILE')]:
        exists = cloud('secrets', 'versions', 'list', name, '--filter=state=ENABLED', '--format=value(name)', '--limit=1').stdout.strip()
        if not exists:
            cloud('secrets', 'versions', 'add', name, '--data-file=' + ENV[filevar])


def diagnostic(cli, job):
    archive = OUT / 'offline.zip'
    reviewed = OUT / 'reviewed.zip'
    run(str(cli), 'diagnostics', 'collect', '--source', 'datastore', '--project', PROJECT,
        '--installation-id', ENV['GITHUB_INSTALLATION_ID'], '--repository', REPO,
        '--job', str(job), '--since', START.isoformat(), '--until', dt.datetime.now(dt.timezone.utc).isoformat(),
        '--output', str(archive))
    inspected = json.loads(run(str(cli), 'diagnostics', 'inspect', '--archive', str(archive)).stdout)
    assert inspected['manifest']['scope']['job_id'] == job
    assert inspected['manifest']['source'] == 'datastore'
    with zipfile.ZipFile(archive) as zipped:
        assert set(zipped.namelist()) == {'manifest.json', 'job.json', 'timeline.json'}
        summary = json.loads(zipped.read('job.json'))
        assert summary['id'] == job
        assert set(summary) <= {'id', 'run_id', 'attempt', 'status', 'conclusion',
                                'instance_id', 'runner_id', 'generation'}
        timeline = json.loads(zipped.read('timeline.json'))
        assert timeline and all(set(event) == {'kind', 'at', 'source'} for event in timeline)
    regenerated = json.loads(run(str(cli), 'diagnostics', 'regenerate', '--archive', str(archive),
                                 '--exclude', 'job.json', '--output', str(reviewed)).stdout)
    assert regenerated['sha256'] != inspected['sha256'] and 'job.json' not in regenerated['files']
    record(offline_collection=True, reviewed_checksum=regenerated['sha256'])


def main(workspace):
    global CLEANUP_ALLOWED, FOUNDATION_ATTEMPTED, UNINSTALLED, CLEANUP_BUNDLE
    original = manifest(BUNDLE)
    upgraded = manifest(UPGRADE)
    assert original['revision'] != upgraded['revision']
    # Reject a running installation. The acceptance project is dedicated to this test.
    services = json.loads(cloud('run', 'services', 'list', '--region='+REGION, '--format=json').stdout)
    assert not any(s['metadata']['name'].startswith('spotci-') for s in services)
    assert not worker_groups() and not worker_disks(), 'Dedicated verification project already contains runtime workers'
    CLEANUP_ALLOWED = True
    start = time.monotonic()
    # Interrupt setup before infrastructure changes, then resume the same target.
    interrupted_dest = workspace / 'interrupted'
    FOUNDATION_ATTEMPTED = True
    CLEANUP_BUNDLE = BUNDLE
    pending = subprocess.Popen(release_args('install', BUNDLE, interrupted_dest), cwd=ROOT,
                               env=dict(ENV, FOUNDATION_ONLY='1'), stdout=subprocess.DEVNULL,
                               stderr=subprocess.DEVNULL, start_new_session=True)
    try:
        time.sleep(1)
    finally:
        stop_process(pending)
    apply('install', BUNDLE, workspace, foundation=True)
    seed_credentials()
    dest, _ = apply('install', BUNDLE, workspace)
    initial_settings = healthy_revision(original['revision'])
    cli = dest / 'bin' / 'spotci-linux-amd64'
    first = success(dispatch('smoke.yml', 'Smoke'))
    elapsed = time.monotonic() - start
    record(first_job_seconds=round(elapsed, 2), first_job_id=first[0]['id'], resumed=True)
    idle()
    # Delete only the two services in this idle verification project; recover from the release.
    try:
        for service in ('spotci-console', 'spotci-controller'):
            cloud('run', 'services', 'delete', service, '--region='+REGION, '--quiet')
            assert cloud('run', 'services', 'describe', service, '--region='+REGION, check=False).returncode != 0
        diagnostic(cli, first[0]['id'])
    finally:
        apply('install', BUNDLE, workspace)
    healthy_revision(original['revision'])
    queued = dispatch('queue-demo.yml', 'Queue')
    poll(lambda: any(j['status'] == 'in_progress' and 'spotci' in j['labels'] for j in jobs(queued)))
    apply('upgrade', UPGRADE, workspace, preserve=initial_settings is not None)
    upgraded_settings = healthy_revision(upgraded['revision'])
    if initial_settings is not None:
        assert upgraded_settings == initial_settings, 'Upgrade reset installation settings'
    success(queued)
    idle()
    apply('rollback', BUNDLE, workspace, preserve=initial_settings is not None)
    rolled_back_settings = healthy_revision(original['revision'])
    if initial_settings is not None:
        assert rolled_back_settings == initial_settings, 'Rollback reset installation settings'
    success(dispatch('smoke.yml', 'Smoke'))
    idle()
    _, output = apply('uninstall', BUNDLE, workspace, retention='archive')
    marker = output.rfind('\n{')
    retained = json.loads(output[marker+1:])
    assert retained['runtime_removed'] and retained['retention'] == 'archive'
    services = json.loads(cloud('run', 'services', 'list', '--region='+REGION, '--format=json').stdout)
    assert not any(s['metadata']['name'].startswith('spotci-') for s in services)
    assert not worker_groups() and not worker_disks()
    UNINSTALLED = True
    assert not retained['retained']['foundation_network_and_queue']
    assert {'(default)', 'spotci-mcp-auth'} <= set(retained['retained']['databases'])
    for database in retained['retained']['databases']:
        cloud('firestore', 'databases', 'describe', '--database=' + database)
    for bucket in retained['retained']['buckets']:
        cloud('storage', 'buckets', 'describe', 'gs://' + bucket)
    for secret in retained['retained']['secrets']:
        cloud('secrets', 'describe', secret)
    cloud('artifacts', 'repositories', 'describe', retained['retained']['registry'], '--location='+REGION)
    networks = json.loads(cloud('compute', 'networks', 'list', '--format=json').stdout)
    assert not any(network['name'] == 'spotci' for network in networks)
    queues = json.loads(cloud('tasks', 'queues', 'list', '--location='+REGION, '--format=json').stdout)
    assert not any(queue['name'].rsplit('/', 1)[-1] == initial_settings.get('reconcile_queue_name', 'spotci-reconcile') for queue in queues)
    record(upgrade_during_work=True, rollback=True, uninstall=True, retention=retained,
           signed_revision=original['revision'], upgraded_revision=upgraded['revision'],
           settings_preserved=(initial_settings is not None and upgraded_settings == initial_settings and rolled_back_settings == initial_settings),
           settings_checksum=(hashlib.sha256(json.dumps(initial_settings, sort_keys=True).encode()).hexdigest() if initial_settings is not None else None),
           latency_target_met=elapsed <= 900)
    assert elapsed <= 900, 'First successful job exceeded the 15-minute target'
    record(passed=True)


def cleanup(workspace):
    if not CLEANUP_ALLOWED or UNINSTALLED:
        return
    errors = []
    for request, (workflow, title, rid) in RUNS.items():
        try:
            if rid is None:
                rid = poll(lambda: find_run(request, workflow, title), 45)
            state = gh('run', 'view', str(rid), '--json', 'status', '--jq', '.status')
            if state.stdout.strip() != 'completed':
                gh('run', 'cancel', str(rid))
                poll(lambda: gh('run', 'view', str(rid), '--json', 'status', '--jq', '.status').stdout.strip() == 'completed', 300)
        except Exception as error:
            errors.append(str(error))
    if FOUNDATION_ATTEMPTED and not UNINSTALLED:
        try:
            # Terraform state is in the verification project's private bucket.
            # If setup failed before creating it, there is no managed runtime.
            bucket = cloud('storage', 'buckets', 'describe', f'gs://{PROJECT}-spotci-tfstate', check=False)
            if bucket.returncode == 0:
                if RUNTIME_ATTEMPTED and not clean_workers():
                    controller = cloud('run', 'services', 'describe', 'spotci-controller',
                                       '--region='+REGION, '--format=json', check=False)
                    if controller.returncode != 0 or not any(
                            item.get('type') == 'Ready' and item.get('status') == 'True'
                            for item in json.loads(controller.stdout).get('status', {}).get('conditions', [])):
                        apply('install', CLEANUP_BUNDLE or BUNDLE, workspace)
                    idle(require_groups=False)
                apply('uninstall', CLEANUP_BUNDLE or BUNDLE, workspace, retention='archive')
                assert not worker_groups() and not worker_disks()
                record(cleanup_archive=True)
            else:
                if worker_groups() or worker_disks():
                    raise RuntimeError('Cannot inspect installation state bucket with remaining workers')
                services = json.loads(cloud('run', 'services', 'list', '--region='+REGION, '--format=json').stdout)
                assert not any(s['metadata']['name'].startswith('spotci-') for s in services)
                if '404' in bucket.stderr or 'not found' in bucket.stderr.lower():
                    record(cleanup_no_state=True)
                else:
                    record(cleanup_state_unavailable=True)
                    errors.append('Installation state bucket unavailable; verify retained foundation resources')
        except Exception as error:
            errors.append(str(error))
    if errors:
        record(cleanup_errors=errors)
        raise RuntimeError('Fixture cleanup incomplete; private evidence contains the failing stage')


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as tmp:
        workspace = Path(tmp)
        failed = False
        try:
            main(workspace)
        except BaseException as error:
            failed = True
            record(passed=False, failed_stage=str(error))
            raise
        finally:
            try:
                cleanup(workspace)
            except Exception as error:
                if not failed:
                    raise
                print(f"Cleanup did not finish: {error}", flush=True)
