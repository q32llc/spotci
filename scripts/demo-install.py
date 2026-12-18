#!/usr/bin/env python3
"""Exercise a verified release against a dedicated, independently configured project."""
import datetime as dt
import json
import os
from pathlib import Path
import subprocess
import signal
import tempfile
import time
import uuid
import zipfile

ROOT = Path(__file__).resolve().parent.parent
ENV = os.environ.copy()
PROJECT = ENV['DEMO_INSTALL_PROJECT']
REGION = ENV['REGION']
if PROJECT == ENV.get('PROJECT') or PROJECT == ENV.get('RELEASE_PUBLISHER_PROJECT'):
    raise SystemExit('Use a separate dedicated verification project')
REPO = ENV['GITHUB_REPOSITORY']
GCLOUD = ENV.get('GCLOUD', 'gcloud')
OUT = Path(ENV['DEMO_ARTIFACTS']).resolve()
OUT.mkdir(mode=0o700, parents=True, exist_ok=True)
if ROOT in OUT.parents or OUT == ROOT:
    raise SystemExit('Save private evidence outside the source tree')
ENV.update(PROJECT=PROJECT, REUSE_FOUNDATION='0', ENABLE_REMOTE_MCP=ENV.get('ENABLE_REMOTE_MCP', '0'))
KEY = ENV['RELEASE_PUBLIC_KEY']
FINGERPRINT = ENV['RELEASE_KEY_FINGERPRINT']
BUNDLE = ENV['RELEASE_BUNDLE']
UPGRADE = ENV['UPGRADE_BUNDLE']
RUNS = []
EVIDENCE = {}
START = dt.datetime.now(dt.timezone.utc)


def run(*args, env=ENV, timeout=1800, check=True):
    result = subprocess.run(args, env=env, check=False, text=True, capture_output=True, timeout=timeout)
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
    (OUT / 'result.json').write_text(json.dumps(EVIDENCE, indent=2) + '\n')


def release_args(command, bundle, destination):
    args = ['python3', str(ROOT / 'scripts/release.py'), command, '--bundle', bundle,
            '--public-key', KEY, '--fingerprint', FINGERPRINT]
    if command != 'verify':
        args += ['--project', PROJECT, '--region', REGION, '--destination', str(destination)]
    return args


def apply(command, bundle, workspace, *, foundation=False, retention=None):
    dest = workspace / uuid.uuid4().hex
    args = release_args(command, bundle, dest)
    if retention:
        args += ['--retention', retention]
    env = dict(ENV, FOUNDATION_ONLY='1' if foundation else '0')
    result = run(*args, env=env)
    (OUT / f'{command}-{dest.name}.log').write_text(result.stdout + result.stderr)
    return dest, result.stdout


def dispatch(workflow, title):
    request = 'install-' + uuid.uuid4().hex
    gh('workflow', 'run', workflow, '--ref', 'main', '-f', 'request_id=' + request)
    def find():
        runs = json.loads(gh('run', 'list', '--workflow', workflow, '--event', 'workflow_dispatch',
                             '--limit', '50', '--json', 'displayTitle,databaseId').stdout)
        return next((r['databaseId'] for r in runs if r['displayTitle'] == f'{title} ({request})'), None)
    rid = poll(find, 300)
    RUNS.append(rid)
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


def idle():
    groups = json.loads(cloud('compute', 'instance-groups', 'managed', 'list', '--format=json').stdout)
    workers = [group for group in groups if group['name'].startswith('spotci-workers')]
    assert workers
    def clean():
        for group in workers:
            name = group['name']
            region = group['region'].rsplit('/', 1)[-1]
            target = cloud('compute', 'instance-groups', 'managed', 'describe', name,
                           '--region='+region, '--format=value(targetSize)').stdout.strip()
            members = json.loads(cloud('compute', 'instance-groups', 'managed', 'list-instances', name,
                                       '--region='+region, '--format=json').stdout)
            if target != '0' or members:
                return False
        return not json.loads(cloud('compute', 'disks', 'list', '--filter=name~^spotci-worker-', '--format=json').stdout)
    poll(clean, 600)


def manifest(bundle):
    return json.loads(run(*release_args('verify', bundle, None)).stdout)


def healthy_revision(revision):
    data = json.loads(cloud('storage', 'cat', f'gs://{PROJECT}-spotci-tfstate/releases/healthy.json').stdout)
    assert data['revision'] == revision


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
    regenerated = json.loads(run(str(cli), 'diagnostics', 'regenerate', '--archive', str(archive),
                                 '--exclude', 'job.json', '--output', str(reviewed)).stdout)
    assert regenerated['sha256'] != inspected['sha256'] and 'job.json' not in regenerated['files']
    record(offline_collection=True, reviewed_checksum=regenerated['sha256'])


def main(workspace):
    original = manifest(BUNDLE)
    upgraded = manifest(UPGRADE)
    assert original['revision'] != upgraded['revision']
    # Reject a running installation. The acceptance project is dedicated to this test.
    services = cloud('run', 'services', 'list', '--region='+REGION, '--format=json', check=False)
    if services.returncode == 0:
        assert not any(s['metadata']['name'].startswith('spotci-') for s in json.loads(services.stdout))
    start = time.monotonic()
    # Interrupt setup before infrastructure changes, then resume the same target.
    interrupted_dest = workspace / 'interrupted'
    pending = subprocess.Popen(release_args('install', BUNDLE, interrupted_dest), cwd=ROOT,
                               env=dict(ENV, FOUNDATION_ONLY='1'), stdout=subprocess.DEVNULL,
                               stderr=subprocess.DEVNULL, start_new_session=True)
    time.sleep(1)
    if pending.poll() is None:
        os.killpg(pending.pid, signal.SIGTERM)
        try:
            pending.wait(timeout=30)
        except subprocess.TimeoutExpired:
            os.killpg(pending.pid, signal.SIGKILL)
            pending.wait(timeout=30)
    apply('install', BUNDLE, workspace, foundation=True)
    seed_credentials()
    dest, _ = apply('install', BUNDLE, workspace)
    healthy_revision(original['revision'])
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
    apply('upgrade', UPGRADE, workspace)
    healthy_revision(upgraded['revision'])
    success(queued)
    idle()
    apply('rollback', BUNDLE, workspace)
    healthy_revision(original['revision'])
    success(dispatch('smoke.yml', 'Smoke'))
    idle()
    _, output = apply('uninstall', BUNDLE, workspace, retention='archive')
    marker = output.rfind('\n{')
    retained = json.loads(output[marker+1:])
    assert retained['runtime_removed'] and retained['retention'] == 'archive'
    services = json.loads(cloud('run', 'services', 'list', '--region='+REGION, '--format=json').stdout)
    assert not any(s['metadata']['name'].startswith('spotci-') for s in services)
    for bucket in retained['retained']['buckets']:
        cloud('storage', 'buckets', 'describe', 'gs://' + bucket)
    record(upgrade_during_work=True, rollback=True, uninstall=True, retention=retained,
           signed_revision=original['revision'], upgraded_revision=upgraded['revision'],
           latency_target_met=elapsed <= 900)
    assert elapsed <= 900, 'First successful job exceeded the 15-minute target'
    record(passed=True)


if __name__ == '__main__':
    try:
        with tempfile.TemporaryDirectory() as tmp:
            main(Path(tmp))
    finally:
        for rid in RUNS:
            state = gh('run', 'view', str(rid), '--json', 'status', '--jq', '.status', check=False)
            if state.returncode == 0 and state.stdout.strip() != 'completed':
                gh('run', 'cancel', str(rid), check=False)
