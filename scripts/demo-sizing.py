"""C4 deployed sizing acceptance; never writes credentials or private job identifiers to evidence."""
import json
import os
from pathlib import Path
import statistics
import subprocess
import signal
import time
import urllib.error
import urllib.request

env = os.environ.copy()
artifacts = Path(env['DEMO_ARTIFACTS'])
binary = env['DEMO_SPOTCI']
batch = env['DEMO_REQUEST']
result = {'commit': subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip(),
          'reproduce': 'make demo-sizing', 'replay': True, 'live': False}
required = ('PROJECT', 'REGION', 'GITHUB_REPOSITORY', 'SPOTCI_URL', 'SPOTCI_MCP_URL', 'SPOTCI_MCP_WRITE_TOKEN_FILE', 'SPOTCI_SIZING_MIGS')
missing = [name for name in required if not env.get(name)]
if missing:
    result['blocked'] = 'Missing sandbox configuration: ' + ', '.join(missing)
    (artifacts / 'result.json').write_text(json.dumps(result, indent=2) + '\n')
    print(result['blocked'])
    raise SystemExit(1)

repo, project, region = env['GITHUB_REPOSITORY'], env['PROJECT'], env['REGION']
workflow = env.get('SPOTCI_SIZING_WORKFLOW', 'sizing-demo.yml')
ref = env.get('SPOTCI_SIZING_REF', 'main')
migs = json.loads(env['SPOTCI_SIZING_MIGS'])
if not isinstance(migs, list) or not migs or any(not isinstance(x, str) or not x for x in migs):
    raise ValueError('SPOTCI_SIZING_MIGS must be a JSON list of dedicated worker groups')
remote = env['SPOTCI_MCP_URL']
if not remote.startswith('https://') or not remote.endswith('/mcp') or not env['SPOTCI_URL'].startswith('https://'):
    raise ValueError('Authenticated HTTPS installation URLs required')
remote_token = Path(env['SPOTCI_MCP_WRITE_TOKEN_FILE']).read_text().strip()
cli_env = env.copy()
if env.get('SPOTCI_ID_TOKEN_FILE'):
    cli_env['SPOTCI_ID_TOKEN'] = Path(env['SPOTCI_ID_TOKEN_FILE']).read_text().strip()
runs = {}
fixture_jobs = []
pinned_job = None
sequence = 0
hard_limit = 0


def interrupt(*_):
    raise KeyboardInterrupt


signal.signal(signal.SIGTERM, interrupt)


def command(*args, credentials=env, timeout=60, expected=0):
    proc = subprocess.run(args, text=True, capture_output=True, env=credentials, timeout=timeout)
    if expected == 'failure':
        if proc.returncode == 0:
            raise AssertionError('Invalid operator action was accepted')
        return ''
    if proc.returncode != expected:
        raise RuntimeError(f'{args[0]} command exited {proc.returncode}')
    return proc.stdout.strip()


def cli(*args, expected=0):
    output = command(binary, *map(str, args), '--json', credentials=cli_env, expected=expected)
    return json.loads(output) if output else None


def gh(*args):
    return command('gh', *args)


def poll(action, message, timeout=300, interval=5):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = action()
        if value:
            return value
        time.sleep(interval)
    raise TimeoutError(message)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        return None


opener = urllib.request.build_opener(NoRedirect())


def mcp(name, arguments):
    payload = {'jsonrpc': '2.0', 'id': 1, 'method': 'tools/call', 'params': {'name': name, 'arguments': arguments}}
    headers = {'Authorization': 'Bearer ' + remote_token, 'Content-Type': 'application/json',
               'Accept': 'application/json, text/event-stream', 'MCP-Protocol-Version': '2025-06-18'}
    request = urllib.request.Request(remote, headers=headers, data=json.dumps(payload).encode())
    with opener.open(request, timeout=30) as response:
        raw = response.read(4 << 20)
        if 'text/event-stream' in response.headers.get('Content-Type', ''):
            raw = next(line[6:].encode() for line in raw.decode().splitlines() if line.startswith('data: '))
        message = json.loads(raw)
    assert 'error' not in message and not message['result'].get('isError'), 'MCP sizing operation failed'
    return message['result']['structuredContent']


def pool():
    value = cli('fleet')
    assert value['health'] == 'healthy', 'Installation observations are degraded'
    return value['pool']


def groups_idle():
    for group in migs:
        target = int(command(env['GCLOUD'], 'compute', 'instance-groups', 'managed', 'describe',
                             group, '--region', region, '--project', project, '--format=value(targetSize)'))
        if target != 0:
            return False
        rows = json.loads(command(env['GCLOUD'], 'compute', 'instance-groups', 'managed', 'list-instances',
                                  group, '--region', region, '--project', project, '--format=json'))
        if rows:
            return False
    return True


def idle():
    value = pool()
    return value['worker_count'] == 0 and value['queued'] == 0 and value['running'] == 0 and groups_idle()


def locate(correlation):
    rows = json.loads(gh('run', 'list', '-R', repo, '--workflow', workflow, '--event', 'workflow_dispatch',
                         '--limit', '50', '--json', 'databaseId,displayTitle'))
    return next((row['databaseId'] for row in rows if row['displayTitle'] == 'sizing-' + correlation), None)


def dispatch(scenario):
    global sequence
    sequence += 1
    correlation = batch + '-' + str(sequence)
    runs[correlation] = None
    gh('workflow', 'run', workflow, '-R', repo, '--ref', ref, '-f', 'correlation=' + correlation, '-f', 'batch=' + batch, '-f', 'scenario=' + scenario)
    run = poll(lambda: locate(correlation), 'Dispatched sizing fixture not found', 180)
    runs[correlation] = run
    return run


def watch(run, scenario):
    peak = 0
    queued = False
    def status():
        nonlocal peak, queued
        current = pool()
        peak = max(peak, current['worker_count'])
        queued = queued or current['queued'] > 0
        assert current['worker_count'] <= hard_limit, 'Observed worker count exceeded hard cap'
        data = json.loads(gh('run', 'view', str(run), '-R', repo, '--json', 'status,conclusion,jobs,headSha'))
        return data if data['status'] == 'completed' else None
    outcome = poll(status, 'Sizing fixture did not complete', 900)
    assert outcome['conclusion'] == 'success', 'Sizing fixture failed'
    expected_name = f'sizing-{scenario}-{batch}'
    jobs = [j for j in outcome['jobs'] if j['name'].startswith(expected_name) and j['conclusion'] != 'skipped']
    expected = 3 if scenario == 'burst' else 1
    assert len(jobs) == expected, 'Expected fixture job count not observed'
    return outcome['headSha'], [j['databaseId'] for j in jobs], peak, queued


def observed(job_id):
    try:
        data = cli('jobs', 'sizing', job_id)
    except RuntimeError:
        return None
    if data.get('measurement_complete') and data.get('observation_sequence', 0) > 0 and data.get('actual_size') and data.get('estimated_cost_micros') is not None:
        return data
    return None


def run_one(scenario):
    run = dispatch(scenario)
    revision, ids, peak, queued = watch(run, scenario)
    details = []
    for job_id in ids:
        data = poll(lambda: observed(job_id), 'Complete worker measurements and sizing ingestion not observed', 180)
        job = cli('jobs', 'get', job_id)
        assert job['conclusion'] == 'success' and data['requested_size'] == data['actual_size']
        assert data.get('prewarm_rule') == 'disabled', 'Default speculative spend must remain disabled'
        details.append({'job_id': job_id, 'revision': revision, 'data': data,
                        'queue_seconds': cli('jobs', 'explain', job_id)['job'].get('wait_seconds'),
                        'peak_workers': peak, 'queue_observed': queued})
        fixture_jobs.append(job_id)
    poll(idle, 'Fixture did not return to zero capacity', 600)
    return details


def decision(job_id, kind, size=None):
    args = {'target': str(job_id)}
    if size:
        args['size'] = size
    preview = mcp(kind, args)
    assert preview.get('sizing_decision'), 'Sizing preview missing its decision'
    committed = cli('operations', 'commit', preview['id'], '--idempotency-key', batch + '-' + kind + '-' + str(sequence), '--confirm')
    assert committed['id'] == preview['id'] and committed['status'] == 'succeeded'
    return committed['sizing_decision']


def public_observation(entry):
    data = entry['data']
    return {'requested_size': data['requested_size'], 'actual_size': data['actual_size'], 'decision': data['decision']['rule'],
            'next_decision': data['next_decision']['rule'], 'measurement_complete': data['measurement_complete'],
            'cost_micros': data['estimated_cost_micros'], 'duration_millis': data['metrics']['duration_millis'],
            'peak_memory_bytes': data['metrics']['peak_memory_bytes'], 'queue_seconds': entry['queue_seconds'],
            'prewarm_rule': data['prewarm_rule'], 'peak_workers': entry['peak_workers']}


def cleanup():
    global pinned_job
    if pinned_job is not None:
        try:
            decision(pinned_job, 'auto_size')
        except Exception:
            result['cleanup_pin'] = 'requires attention'
    for correlation, run in runs.items():
        try:
            if run is None:
                run = locate(correlation)
            if run is not None:
                status = json.loads(gh('run', 'view', str(run), '-R', repo, '--json', 'status'))['status']
                if status != 'completed':
                    gh('run', 'cancel', str(run), '-R', repo)
        except Exception:
            result['cleanup_runs'] = 'requires attention'
    if runs:
        try:
            poll(idle, 'Fixture cleanup incomplete', 600)
        except Exception:
            result['cleanup_capacity'] = 'requires attention'


try:
    assert json.loads(gh('repo', 'view', repo, '--json', 'visibility'))['visibility'] == 'PRIVATE', 'A dedicated private sandbox repository is required'
    current = pool()
    default = current['default_size']
    hard_limit = current['hard_limit']
    assert default and len(current['configured_sizes']) >= 2 and hard_limit >= 1 and not current['paused']
    poll(idle, 'Sandbox pool must start idle', 120)
    cli('operations', 'preview', 'scale_pool', current['id'], '--limit', hard_limit + 1, '--duration-seconds', 60, expected='failure')
    training = []
    target = None
    for _ in range(int(env.get('SPOTCI_SIZING_MAX_TRAINING_RUNS', '10'))):
        sample = run_one('small')[0]
        training.append(sample)
        data = sample['data']
        assert data['actual_size'] == default, 'Training must begin from the configured default'
        if len(training) == 1:
            assert data['decision']['rule'] == 'cold_start'
        if data['next_decision']['rule'] == 'downsize_trial':
            target = data['next_decision']['size']['id']
            break
    assert target and target != default, 'Complete comparable observations did not select a smaller trial'
    adaptive = run_one('small')[0]
    assert adaptive['data']['actual_size'] == target, 'Subsequent real job did not run on the selected trial size'
    keys = {entry['data']['workload_key'] for entry in training + [adaptive]}
    revisions = {entry['revision'] for entry in training + [adaptive]}
    assert len(keys) == len(revisions) == 1, 'Training workload identity changed'
    anchor = adaptive['job_id']
    parity = mcp('get_sizing', {'job_id': anchor})
    assert parity['requested_size'] == target and parity['actual_size'] == target and parity['next_decision'] == adaptive['data']['next_decision']
    cli('operations', 'preview', 'pin_size', anchor, '--size', 'outside-configured-range', expected='failure')
    automatic_size = parity['next_decision']['size']['id']
    pin = default if automatic_size != default else target
    pinned = decision(anchor, 'pin_size', pin)
    pinned_job = anchor
    assert pinned['size']['id'] == pin
    actual_pin = run_one('small')[0]
    assert actual_pin['data']['actual_size'] == pin and actual_pin['data']['decision']['rule'] == 'pinned'
    undone = decision(anchor, 'undo_size')
    pinned_job = None
    assert undone['size']['id'] == automatic_size
    decision(anchor, 'pin_size', pin)
    pinned_job = anchor
    automatic = decision(anchor, 'auto_size')
    pinned_job = None
    assert automatic['rule'] == 'automatic' and automatic['size']['id'] == automatic_size
    memory = run_one('memory')[0]
    assert memory['data']['actual_size'] == default and memory['data']['workload_key'] not in keys
    assert memory['data']['decision']['rule'] == 'cold_start'
    burst = run_one('burst')
    assert max(entry['peak_workers'] for entry in burst) <= hard_limit
    if hard_limit < len(burst):
        assert any(entry['queue_observed'] for entry in burst), 'Expected a capped burst queue'
    poll(idle, 'Default idle capacity was not zero', 120)
    assert all(entry['queue_seconds'] is not None for entry in training + [adaptive]), 'Missing measured queue duration'
    result.update({'live': True, 'training_count': len(training), 'fixed': [public_observation(entry) for entry in training],
                   'adaptive': public_observation(adaptive), 'pin': public_observation(actual_pin),
                   'memory_fallback': public_observation(memory), 'burst': [public_observation(entry) for entry in burst],
                   'cost_per_success_micros': {'fixed': statistics.mean(entry['data']['estimated_cost_micros'] for entry in training), 'adaptive': adaptive['data']['estimated_cost_micros']},
                   'mean_queue_seconds':{'fixed':statistics.mean(entry['queue_seconds'] for entry in training),'adaptive':adaptive['queue_seconds']},
                   'failures': 0, 'size_reversals': int(adaptive['data']['next_decision']['rule'] == 'regression_revert'),
                   'pin_undo_auto': True, 'hard_cap_rejected': True, 'invalid_pin_rejected': True,
                   'idle_zero_workers_and_provider_instances': True})
except BaseException as error:
    result['blocked'] = type(error).__name__ + ': sizing acceptance did not complete'
    raise
finally:
    cleanup()
    if any(key.startswith('cleanup_') for key in result):
        result['live'] = False
    (artifacts / 'result.json').write_text(json.dumps(result, indent=2) + '\n')
if not result['live']:
    raise SystemExit(1)
print('Sizing replay and deployed sandbox acceptance passed.')
