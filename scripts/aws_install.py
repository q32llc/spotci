#!/usr/bin/env python3
"""Install, upgrade, roll back and remove a signed SpotCI AWS release."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tempfile

from release import ARCHIVE, MANIFEST, SIGNATURE, digest, extract, verify

REQUIRED = ('account_id', 'region', 'pool', 'github_org', 'github_repository', 'github_app_id',
            'github_installation_id', 'github_runner_group_id', 'operator_trusted_principal_arn', 'operator_email')
OPTIONAL = ('instance_types', 'max_capacity', 'root_volume_gib', 'budget_email', 'budget_limit_usd',
            'existing_controller_api_id')
BINDING = ('account_id', 'region', 'pool', 'github_org', 'github_repository', 'github_app_id', 'github_installation_id',
           'github_runner_group_id')


class InstallerInterrupted(Exception):
    """An interrupted installer has waited for its active command to exit."""


class ChildCommands:
    def __init__(self):
        self.active = None
        self.interrupted = False
        self.forwarded = False

    def interrupt(self, signum, frame):
        # Repeated Ctrl-C can make Terraform abandon state persistence.
        # Capture the first signal and deliver one gentle interrupt only.
        self.interrupted = True
        self.forward_interrupt()

    def forward_interrupt(self):
        if self.active is not None and not self.forwarded and self.active.poll() is None:
            self.forwarded = True
            try:
                # Signal Terraform itself, not its provider process group.
                # Terraform owns provider shutdown and the state transaction.
                self.active.send_signal(signal.SIGINT)
            except ProcessLookupError:
                pass

    def check(self):
        if self.interrupted:
            raise InstallerInterrupted()

    def run(self, *args, capture=False):
        self.check()
        # Isolate commands from terminal SIGINT. The wrapper handles the
        # signal and waits for Terraform's graceful state save before exit.
        self.forwarded = False
        process = subprocess.Popen(args, text=True, start_new_session=True,
                                   stdout=subprocess.PIPE if capture else None)
        self.active = process
        if self.interrupted:
            # Catch interruption between the pre-spawn check and Popen.
            self.forward_interrupt()
        try:
            stdout, _ = process.communicate()
        finally:
            self.active = None
        self.check()
        if process.returncode:
            raise subprocess.CalledProcessError(process.returncode, args)
        return stdout.strip() if capture else None


commands = ChildCommands()


def call(*args, capture=False):
    return commands.run(*args, capture=capture)


def aws(config, *args, output='json'):
    result = call('aws', '--no-cli-pager', '--region', config['region'], '--output', output, *args, capture=True)
    return json.loads(result) if output == 'json' and result else result


def load_config(args):
    config = json.loads(Path(args.config).read_text())
    unknown = set(config) - set(REQUIRED) - set(OPTIONAL)
    if unknown:
        raise ValueError('Unknown installation configuration properties: ' + ', '.join(sorted(unknown)))
    for name, value in (('region', args.region), ('github_org', args.github_org)):
        if value is not None:
            if name in config and config[name] != value:
                raise ValueError(f'Command line {name} disagrees with installation configuration')
            config[name] = value
    if any(not config.get(key) for key in REQUIRED):
        raise ValueError('Required configuration fields: ' + ', '.join(REQUIRED))
    if not re.fullmatch(r'\d{12}', config['account_id']) or not re.fullmatch(r'[a-z][a-z0-9-]{1,30}', config['pool']):
        raise ValueError('Invalid AWS account or pool')
    if not config['github_repository'].lower().startswith(config['github_org'].lower()+'/'):
        raise ValueError('GitHub repository must belong to configured organization')
    for key in ('github_installation_id', 'github_runner_group_id'):
        if type(config[key]) is not int or config[key] <= 0:
            raise ValueError(f'{key} must be a positive integer')
    config.setdefault('max_capacity', 2)
    config.setdefault('instance_types', ['m6i.large', 'm6a.large', 'm5.large'])
    config.setdefault('root_volume_gib', 30)
    if type(config['max_capacity']) is not int or not 1 <= config['max_capacity'] <= 20:
        raise ValueError('max_capacity must be between 1 and 20')
    if type(config['instance_types']) is not list or not config['instance_types'] or not all(re.fullmatch(r'[a-z0-9]+\.[a-z0-9]+', value) for value in config['instance_types']):
        raise ValueError('Specify eligible instance type names')
    if config.get('existing_controller_api_id') and not re.fullmatch(r'[a-z0-9]{10}', config['existing_controller_api_id']):
        raise ValueError('Invalid existing controller API ID')
    return config


def check_account(config):
    caller = aws(config, 'sts', 'get-caller-identity')
    if caller['Account'] != config['account_id']:
        raise ValueError('AWS credentials do not match the configured account')
    print(f"AWS account {config['account_id']}, region {config['region']}, pool {config['pool']}", flush=True)


def preflight(config):
    types = aws(config, 'ec2', 'describe-instance-types', '--instance-types', *config['instance_types'])['InstanceTypes']
    if set(t['InstanceType'] for t in types) != set(config['instance_types']):
        raise ValueError('Instance type not available in selected region')
    sizes = {(t['VCpuInfo']['DefaultVCpus'], t['MemoryInfo']['SizeInMiB']) for t in types}
    if len(sizes) != 1 or any('x86_64' not in t['ProcessorInfo']['SupportedArchitectures'] for t in types):
        raise ValueError('Worker instance types must be equivalent x86-64 shapes')
    zones = aws(config, 'ec2', 'describe-availability-zones', '--filters', 'Name=state,Values=available',
                'Name=zone-type,Values=availability-zone')['AvailabilityZones']
    if len(zones) < 2:
        raise ValueError('Select a region with at least two eligible availability zones')
    offers = aws(config, 'ec2', 'describe-instance-type-offerings', '--location-type', 'availability-zone',
                 '--filters', 'Name=instance-type,Values=' + ','.join(config['instance_types']))['InstanceTypeOfferings']
    enabled = {z['ZoneName'] for z in zones}
    eligible = {o['Location'] for o in offers if o['Location'] in enabled}
    if len(eligible.intersection(sorted(enabled)[:3])) < 2:
        raise ValueError('Worker instance shapes must be offered across at least two configured zones')
    vcpus, memory = next(iter(sizes))
    # The default general-purpose M family uses the standard Spot vCPU quota.
    if all(t.startswith(('a', 'c', 'd', 'h', 'i', 'm', 'r', 't', 'z')) for t in config['instance_types']):
        quota = aws(config, 'service-quotas', 'get-service-quota', '--service-code', 'ec2',
                    '--quota-code', 'L-34B43A08')['Quota']['Value']
        if vcpus * config['max_capacity'] > quota:
            raise ValueError('Requested capacity exceeds the standard Spot vCPU quota')
    print(f"Spot only; {vcpus} vCPU, {memory} MiB RAM per worker, hard cap {config['max_capacity']}, idle target 0.", flush=True)
    ipv4_monthly = config['max_capacity'] * 730 * 0.005
    print(f'Network estimate: public IPv4 at $0.005 per worker-hour, plus regional egress '
          f'(up to ${ipv4_monthly:.2f}/month for IPv4 at continuous full capacity). '
          'No NAT gateway or permanently allocated worker IPv4. Retained AMI snapshots, Secrets Manager, '
          'DynamoDB, API Gateway, Lambda, SQS, logs and S3 usage incur applicable regional rates.', flush=True)


def bind_installation(config, directory, apply):
    binding = {key: config[key] for key in BINDING}
    if config.get('existing_controller_api_id'):
        binding['existing_controller_api_id'] = config['existing_controller_api_id']
    marker = directory / 'installation.json'
    if marker.exists():
        if json.loads(marker.read_text()) != binding:
            raise ValueError('Installation directory is bound to a different account, region, pool or GitHub App')
    elif (directory / 'terraform.tfstate').exists():
        raise ValueError('Existing Terraform state has no matching installation identity')
    elif apply:
        marker.write_text(json.dumps(binding, indent=2, sort_keys=True)+'\n')
        marker.chmod(0o600)


def verify_controller_adoption(config, bound):
    api_id = config.get('existing_controller_api_id')
    if not api_id:
        return
    api = aws(config, 'apigatewayv2', 'get-api', '--api-id', api_id)
    tags = api.get('Tags', {})
    if (api['ApiId'] != api_id or api['ProtocolType'] != 'HTTP' or
            api['Name'] != config['pool'] + '-controller' or api.get('DisableExecuteApiEndpoint') or
            tags.get('spotci:managed') != 'true' or tags.get('spotci:pool') != config['pool']):
        raise ValueError('Reserved controller API does not match the selected SpotCI installation')
    if not bound:
        routes = aws(config, 'apigatewayv2', 'get-routes', '--api-id', api_id)
        stages = aws(config, 'apigatewayv2', 'get-stages', '--api-id', api_id)
        if routes.get('Items') or stages.get('Items'):
            raise ValueError('Initial adoption requires an empty reserved HTTP API with no routes or stages')


def put_secret(config, identifier, filename):
    versions = aws(config, 'secretsmanager', 'list-secret-version-ids', '--secret-id', identifier)
    if any('AWSCURRENT' in version.get('VersionStages', ()) for version in versions['Versions']):
        return
    if not filename:
        raise ValueError('Supply the GitHub App private key and webhook secret files for first installation')
    path = Path(filename).resolve(strict=True)
    if not path.is_file() or not 0 < path.stat().st_size <= 65536:
        raise ValueError('Invalid Secrets Manager input file')
    aws(config, 'secretsmanager', 'put-secret-value', '--secret-id', identifier,
        '--secret-string', 'file://' + str(path))


class Terraform:
    def __init__(self, root, state, values, work):
        self.root = root
        self.values = work / 'variables.json'
        self.plan_file = work / 'deployment.tfplan'
        self.values.write_text(json.dumps(values))
        (root / 'local_state_override.tf').write_text('terraform {\n  backend "local" {}\n}\n')
        self.call('init', '-input=false', '-reconfigure', '-backend-config=path=' + str(state))

    def call(self, *args, capture=False):
        return call(os.environ.get('TF', 'terraform'), '-chdir=' + str(self.root), *args, capture=capture)

    def plan(self, apply, *args, update_only=False):
        self.call('plan', '-input=false', '-var-file=' + str(self.values), '-out=' + str(self.plan_file), *args)
        if update_only:
            document = json.loads(self.call('show', '-json', str(self.plan_file), capture=True))
            for resource in document.get('resource_changes', []):
                actions = resource['change']['actions']
                if resource['mode'] == 'managed' and actions not in (['no-op'], ['update']):
                    raise ValueError('Purge preparation cannot create, replace or delete resources. Refresh the installation state and retry.')
        if apply:
            self.call('apply', '-input=false', str(self.plan_file))

    def outputs(self):
        result = json.loads(self.call('output', '-json', capture=True))
        return {key: value['value'] for key, value in result.items()}


def verify_ami(args, config, payload, revision):
    command = [sys.executable, str(payload / 'image/aws/verify.py'), '--bundle', args.ami_reference,
               '--public-key', args.ami_public_key, '--fingerprint', args.ami_fingerprint,
               '--account', config['account_id'], '--region', config['region'], '--revision', revision]
    if args.command == 'uninstall':
        command.append('--offline')
    return call(*command, capture=True)


def purge_targets(state):
    # Only these existing resources require configuration changes before
    # deletion. A retry must never recreate resources already removed.
    candidates = {
        'module.foundation.aws_dynamodb_table.pool',
        'module.foundation.aws_s3_bucket.artifacts',
        'module.foundation.aws_secretsmanager_secret.github_key',
        'module.foundation.aws_secretsmanager_secret.webhook',
    }
    resources = json.loads(state.read_text()).get('resources', [])
    existing = {f"{resource.get('module')}.{resource['type']}.{resource['name']}"
                for resource in resources if resource['mode'] == 'managed' and resource.get('instances')}
    return ['-target=' + address for address in sorted(candidates & existing)]


def install(args, config, payload, manifest, directory, work):
    image = verify_ami(args, config, payload, manifest['revision'])
    values = dict(config, worker_ami=image, controller_zip=str(payload / 'controller.zip'),
                  gateway_zip=str(payload / 'gateway.zip'))
    if args.command == 'uninstall' and args.retention == 'purge':
        values.update(protect_state=False, force_destroy_artifacts=True, secret_recovery_days=0)
    tf = Terraform(payload / 'terraform/aws', directory / 'terraform.tfstate', values, work)
    if args.command == 'uninstall':
        if args.retention == 'retain-data':
            tf.plan(args.apply, '-destroy', '-target=module.workers', '-target=module.runtime')
        else:
            state = directory / 'terraform.tfstate'
            targets = purge_targets(state)
            # Refresh only the protected resources that still need preparation.
            # Refreshing the whole partially deleted graph could evaluate
            # runtime configuration referring to roles already removed.
            if args.apply and targets:
                tf.plan(True, '-refresh-only', *targets)
                targets = purge_targets(state)
            if targets:
                tf.plan(args.apply, *targets, update_only=True)
            tf.plan(args.apply, '-destroy')
        if args.apply:
            print('Remaining Terraform-managed resources:', flush=True)
            tf.call('state', 'list')
        return
    if not args.apply:
        tf.plan(False)
        return
    tf.plan(True, '-target=module.foundation')
    outputs = tf.outputs()
    put_secret(config, outputs['github_key_secret_arn'], args.github_key_file)
    put_secret(config, outputs['webhook_secret_arn'], args.webhook_secret_file)
    tf.plan(True)
    outputs = tf.outputs()
    print(json.dumps(outputs, indent=2), flush=True)
    print('Configure the selected private GitHub App webhook URL:', outputs['webhook_url'], flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('command', choices=('install', 'upgrade', 'rollback', 'uninstall'))
    for name in ('config', 'bundle', 'public-key', 'fingerprint', 'destination', 'ami-reference', 'ami-public-key', 'ami-fingerprint'):
        parser.add_argument('--' + name, required=True)
    parser.add_argument('--region')
    parser.add_argument('--github-org')
    parser.add_argument('--aws-profile')
    parser.add_argument('--github-key-file')
    parser.add_argument('--webhook-secret-file')
    parser.add_argument('--apply', action='store_true', help='Apply the displayed Terraform plan')
    parser.add_argument('--retention', choices=('retain-data', 'purge'))
    args = parser.parse_args()
    if args.command == 'uninstall' and args.retention is None:
        parser.error('uninstall requires --retention retain-data or purge')
    os.umask(0o077)
    if args.aws_profile:
        os.environ['AWS_PROFILE'] = args.aws_profile
    os.environ['TF_IN_AUTOMATION'] = '1'
    config = load_config(args)
    check_account(config)
    if args.command != 'uninstall':
        preflight(config)
    directory = Path(args.destination).resolve()
    directory.mkdir(parents=True, exist_ok=True, mode=0o700)
    with (directory / 'install.lock').open('a') as lock:
        try:
            fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise ValueError('Another installer is using this installation directory') from exc
        execute(args, config, directory)
        commands.check()


def validate_existing_state(directory):
    state = directory / 'terraform.tfstate'
    if not state.exists():
        return
    try:
        value = json.loads(state.read_text())
        if not isinstance(value, dict) or not isinstance(value.get('version'), int):
            raise ValueError('invalid Terraform state document')
    except (ValueError, OSError) as error:
        raise ValueError('Existing Terraform state is empty or unreadable. Recover its managed resource identities before resuming.') from error


def execute(args, config, directory):
    validate_existing_state(directory)
    if args.command != 'uninstall':
        verify_controller_adoption(config, (directory / 'installation.json').exists())
    bind_installation(config, directory, args.apply)
    if args.command != 'install' and not (directory / 'terraform.tfstate').is_file():
        raise ValueError('No existing installation Terraform state')
    with tempfile.TemporaryDirectory(prefix='spotci-aws-') as temp:
        work = Path(temp)
        bundle = work / 'bundle'
        bundle.mkdir()
        for name in (ARCHIVE, MANIFEST, SIGNATURE):
            shutil.copyfile(Path(args.bundle) / name, bundle / name)
        manifest = verify(bundle, Path(args.public_key), args.fingerprint)
        if manifest.get('provider') != 'aws':
            raise ValueError('Select an AWS release bundle')
        payload = work / 'payload'
        payload.mkdir()
        extract(bundle, payload)
        for name in ('controller', 'gateway'):
            if digest(payload / (name + '.zip')) != manifest[name + '_zip_sha256']:
                raise ValueError('Lambda artifact digest does not match release manifest')
        install(args, config, payload, manifest, directory, work)


if __name__ == '__main__':
    signal.signal(signal.SIGINT, commands.interrupt)
    signal.signal(signal.SIGTERM, commands.interrupt)
    try:
        main()
    except InstallerInterrupted:
        print('Installation interrupted after active command shutdown. Rerun with the same installation directory to resume.',
              file=sys.stderr, flush=True)
        raise SystemExit(130) from None
