"""Verify installed regional capacity and placement using isolated private jobs."""
import json
import os
from pathlib import Path
import signal
import subprocess
import time

env = os.environ.copy()
artifacts = Path(env['DEMO_ARTIFACTS'])
batch = env['DEMO_REQUEST']
result = {'commit': subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip(), 'reproduce': 'make demo-regions', 'simulated_provider': True, 'live': False}
required = ('PROJECT', 'GITHUB_REPOSITORY', 'SPOTCI_URL', 'SPOTCI_PRIMARY_REGION', 'SPOTCI_SECOND_REGION', 'SPOTCI_REGION_MIGS')
missing = [key for key in required if not env.get(key)]
if missing:
    result['blocked'] = 'Missing isolated deployment configuration: ' + ', '.join(missing)
    (artifacts / 'result.json').write_text(json.dumps(result, indent=2) + '\n')
    print(result['blocked'])
    raise SystemExit(1)
primary, secondary = env['SPOTCI_PRIMARY_REGION'], env['SPOTCI_SECOND_REGION']
regions = json.loads(env['SPOTCI_REGION_MIGS'])
assert primary != secondary and set(regions) == {primary, secondary} and all(isinstance(value, list) and value for value in regions.values())
assert env['SPOTCI_URL'].startswith('https://')
repo = env['GITHUB_REPOSITORY']
workflow = env.get('SPOTCI_REGION_WORKFLOW', 'regions-demo.yml')
ref = env.get('SPOTCI_REGION_REF', 'main')
hold_seconds = int(env.get('SPOTCI_REGION_HOLD_SECONDS', '420'))
assert 60 <= hold_seconds <= 600
binary = env['DEMO_SPOTCI']
cli_env = env.copy()
if env.get('SPOTCI_ID_TOKEN_FILE'):
    cli_env['SPOTCI_ID_TOKEN'] = Path(env['SPOTCI_ID_TOKEN_FILE']).read_text().strip()
runs = {}
peak = 0
hard = 0
scale_operation = None


def interrupt(*_):
    raise KeyboardInterrupt


signal.signal(signal.SIGTERM, interrupt)


def command(*args, credentials=env):
    response = subprocess.run(args, text=True, capture_output=True, env=credentials, timeout=60)
    if response.returncode:
        raise RuntimeError(f'{args[0]} command exited {response.returncode}')
    return response.stdout.strip()


def cli(*args):
    return json.loads(command(binary, *map(str, args), '--json', credentials=cli_env))


def gh(*args):
    return command('gh', *args)


def poll(action, message, timeout=300):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        current = action()
        if current:
            return current
        time.sleep(5)
    raise TimeoutError(message)


def fleet():
    global peak
    value = cli('fleet')
    assert value['health'] == 'healthy'
    pool = value['pool']
    peak = max(peak, pool['worker_count'])
    if hard:
        assert pool['worker_count'] <= hard, 'Aggregate hard cap exceeded'
    return pool


def idle():
    value = fleet()
    if value['running'] or value['queued'] or value['worker_count']:
        return False
    for region, names in regions.items():
        for group in names:
            target = int(command(env['GCLOUD'], 'compute', 'instance-groups', 'managed', 'describe',
                                 group, '--region', region, '--project', env['PROJECT'], '--format=value(targetSize)'))
            if target != 0:
                return False
            members = json.loads(command(env['GCLOUD'], 'compute', 'instance-groups', 'managed', 'list-instances',
                                         group, '--region', region, '--project', env['PROJECT'], '--format=json'))
            if members:
                return False
    return True


def locate(correlation):
    rows = json.loads(gh('run', 'list', '-R', repo, '--workflow', workflow, '--event', 'workflow_dispatch',
                         '--limit', '50', '--json', 'databaseId,displayTitle'))
    return next((row['databaseId'] for row in rows if row['displayTitle'] == 'regions-' + correlation), None)


def dispatch(scenario):
    correlation = batch + '-' + str(len(runs) + 1)
    runs[correlation] = None
    gh('workflow', 'run', workflow, '-R', repo, '--ref', ref, '-f', 'correlation=' + correlation,
       '-f', 'scenario=' + scenario, '-f', 'hold_seconds=' + str(hold_seconds))
    run = poll(lambda: locate(correlation), 'Dispatched regional fixture not found', 180)
    runs[correlation] = run
    def lookup():
        values = json.loads(gh('run', 'view', str(run), '-R', repo, '--json', 'jobs'))['jobs']
        return next((job['databaseId'] for job in values if job['name'] == 'regional-' + scenario), None)
    return run, poll(lookup, 'Fixture job not observed', 180)


def read_job(job):
    try:
        return cli('jobs', 'get', job)
    except RuntimeError:
        return None


def match(job, status, location=None):
    value = read_job(job)
    if not value or value['status'] != status:
        return None
    if location and value.get('placement', {}).get('actual_location') != location:
        return None
    return value


def completed(run, job, location):
    def ready():
        fleet()
        value = match(job, 'completed', location)
        if value:
            assert value['conclusion'] == 'success'
            confirmation = json.loads(gh('run', 'view', str(run), '-R', repo, '--json', 'status,conclusion'))
            if confirmation['status'] == 'completed':
                assert confirmation['conclusion'] == 'success'
                return value
        return None
    return poll(ready, 'Expected regional job did not complete in its location', 900)


def mutation(kind, target, **fields):
    args = []
    for name, value in fields.items():
        args += ['--' + name.replace('_', '-'), str(value)]
    intent = cli('operations', 'preview', kind, target, *args)
    return cli('operations', 'commit', intent['id'], '--idempotency-key', batch + '-' + kind + '-' + str(len(runs)) + '-' + str(time.time_ns()), '--confirm')


try:
    assert json.loads(gh('repo', 'view', repo, '--json', 'visibility'))['visibility'] == 'PRIVATE'
    pool = fleet()
    pool_id = pool['id']
    hard = pool['hard_limit']
    assert hard >= 2
    assert any(location['location'] == primary and location['limit'] == 1 for location in pool['locations']), 'Primary test region must have a one-worker limit'
    assert any(location['location'] == secondary for location in pool['locations'])
    poll(idle, 'Sandbox must start idle', 120)
    if pool['limit'] < 2:
        scale_operation = mutation('scale_pool', pool_id, limit=2, duration_seconds=900)
        assert scale_operation['status'] == 'succeeded'
    hold_run, hold_job = dispatch('hold')
    poll(lambda: match(hold_job, 'in_progress', primary), 'Primary hold did not start', 600)
    unrestricted_run, unrestricted = dispatch('unrestricted')
    restricted_run, restricted = dispatch('restricted')
    def placed_secondary():
        fleet()
        hold = match(hold_job, 'in_progress', primary)
        restricted_state = read_job(restricted)
        if restricted_state and restricted_state['status'] == 'in_progress':
            raise AssertionError('Region-restricted job started while primary was occupied')
        state = read_job(unrestricted)
        if hold and restricted_state and restricted_state['status'] == 'queued' and state and state.get('placement', {}).get('actual_location') == secondary:
            return state
        return None
    moved = poll(placed_secondary, 'No safe regional failover observed while the restricted job waited', 300)
    assert moved['placement']['rule'] == 'regional_failover'
    assert moved['placement'].get('reason')
    completed(unrestricted_run, unrestricted, secondary)
    completed(hold_run, hold_job, primary)
    restricted_value = completed(restricted_run, restricted, primary)
    assert restricted_value['placement']['allowed_locations'] == [primary]
    poll(idle, 'Both worker groups did not settle to zero', 600)
    restored_run, restored_job = dispatch('unrestricted')
    restored = completed(restored_run, restored_job, primary)
    assert restored['placement']['rule'] in ('preferred_location', 'preferred_location_recovered')
    poll(idle, 'Both regions did not return to zero', 600)
    result.update({'live': True, 'preferred_region_exhausted': True, 'secondary_completed': True,
                   'restricted_stayed_put': True, 'preferred_restored': True, 'peak_workers': peak,
                   'aggregate_cap': hard, 'zero_idle': True})
except BaseException as error:
    result['blocked'] = type(error).__name__ + ': regional acceptance did not complete'
    raise
finally:
    for correlation, run in runs.items():
        try:
            run = run or locate(correlation)
            if run and json.loads(gh('run', 'view', str(run), '-R', repo, '--json', 'status'))['status'] != 'completed':
                gh('run', 'cancel', str(run), '-R', repo)
        except Exception:
            result['cleanup_runs'] = 'requires attention'
    if scale_operation:
        try:
            value = fleet()
            if value['limit'] > value['base_limit'] and value.get('scale_expires_at') == scale_operation.get('scale_expires_at'):
                mutation('scale_pool', pool_id, limit=value['base_limit'], duration_seconds=30)
        except Exception:
            result['cleanup_scale'] = 'requires attention'
    if runs:
        try:
            poll(idle, 'Regional cleanup incomplete', 600)
        except Exception:
            result['cleanup_capacity'] = 'requires attention'
    if any(key.startswith('cleanup_') for key in result):
        result['live'] = False
    (artifacts / 'result.json').write_text(json.dumps(result, indent=2) + '\n')
if not result['live']:
    raise SystemExit(1)
print('Provider-neutral simulation and deployed regional acceptance passed.')
