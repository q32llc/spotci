#!/usr/bin/env python3
"""Build a private, pinned SpotCI EC2 worker AMI from a committed revision."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import re
import shlex
import signal
import subprocess
import sys
import tarfile
import tempfile
import time
import hashlib

from journal import Journal
from resources import BuilderResources, absent
from status import status_url, read_status

ROOT = Path(__file__).resolve().parents[2]
FILES = ('provision.sh', 'sanitize.sh', 'runner.env', 'spotci-supervisor.service',
         'spotci-worker-isolate', 'install-rootless-docker.sh')
CANONICAL = '099720109477'


def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


class AWS:
    def __init__(self, region):
        self.region = region

    def call(self, *args, output='json'):
        result = run('aws', '--region', self.region, '--no-cli-pager', '--output', output,
                     *args, capture_output=True, text=True)
        return json.loads(result.stdout) if output == 'json' and result.stdout.strip() else result.stdout.strip()


def build_bundle(revision, directory):
    source = directory / 'source'
    source.mkdir()
    archive = directory / 'source.tar'
    with archive.open('wb') as stream:
        run('git', '-C', str(ROOT), 'archive', revision, stdout=stream)
    with tarfile.open(archive) as tar:
        tar.extractall(source, filter='data')
    return build_bundle_from_source(source, directory)


def build_bundle_from_source(source, directory):
    binary = directory / 'spotci-supervisor'
    env = dict(os.environ, CGO_ENABLED='0', GOOS='linux', GOARCH='amd64')
    run('go', 'build', '-trimpath', '-buildvcs=false', '-o', str(binary),
        './cmd/supervisor', cwd=source, env=env)
    bundle = directory / 'bundle.tar.gz'
    with tarfile.open(bundle, 'w:gz') as tar:
        for name in FILES:
            tar.add(source / 'image' / name, arcname=name)
        tar.add(binary, arcname=binary.name)
    return bundle, source / 'image/aws/builder-startup.sh'


def released_bundle(args, directory):
    """Verify the original signed archive and extract its immutable worker payload."""
    sys.path.insert(0, str(ROOT / 'scripts'))
    from release import ARCHIVE, MANIFEST, SIGNATURE, digest, extract, verify
    import shutil
    signed = directory / 'signed'
    signed.mkdir()
    for name in (ARCHIVE, MANIFEST, SIGNATURE):
        shutil.copyfile(Path(args.release_bundle) / name, signed / name)
    manifest = verify(signed, Path(args.release_public_key), args.release_fingerprint)
    if manifest.get('provider') != 'aws':
        raise ValueError('Select a signed AWS release bundle')
    payload = directory / 'payload'
    payload.mkdir()
    extract(signed, payload)
    bundle = payload / 'image/aws/worker-bundle.tar.gz'
    startup = payload / 'image/aws/builder-startup.sh'
    if digest(bundle) != manifest['worker_bundle_sha256'] or digest(startup) != manifest['builder_startup_sha256']:
        raise ValueError('Worker bundle or startup script does not match the signed release')
    return manifest['revision'], bundle, startup


def validate_base(aws, image_id):
    images = aws.call('ec2', 'describe-images', '--image-ids', image_id,
                      '--owners', CANONICAL)['Images']
    if len(images) != 1:
        raise ValueError('Pinned base AMI must belong to Canonical')
    image = images[0]
    if (image['Architecture'] != 'x86_64' or image['RootDeviceType'] != 'ebs' or
            image['State'] != 'available' or 'ubuntu-noble-24.04-amd64-server-' not in image['Name']):
        raise ValueError('Pinned base AMI must be an available Ubuntu 24.04 x86-64 EBS image')
    return image['RootDeviceName']


def wait_until(description, timeout, check, interval=5):
    deadline = time.monotonic() + timeout
    while True:
        result = check()
        if result:
            return result
        if time.monotonic() >= deadline:
            raise TimeoutError(description)
        time.sleep(interval)


def wait_for_builder(aws, instance, sha, observe_status=None):
    marker = 'SPOTCI_IMAGE_BUILD_SUCCESS ' + sha
    stopped_at = None
    last_step = ''
    durable_seen = False
    durable_success = False
    transient_codes = ('InvalidInstanceID.NotFound', 'IncorrectInstanceState', 'RequestLimitExceeded',
                       'Throttling', 'ServiceUnavailable', 'InternalError')

    def transient(exc):
        return any(absent(exc, code) for code in transient_codes)

    def check():
        nonlocal stopped_at, last_step, durable_seen, durable_success
        try:
            state = aws.call('ec2', 'describe-instances', '--instance-ids', instance,
                             '--query', 'Reservations[0].Instances[0].State.Name', output='text')
        except subprocess.CalledProcessError as exc:
            if transient(exc):
                return False
            raise
        if state in ('shutting-down', 'terminated'):
            raise RuntimeError('Builder terminated before image capture')
        if state == 'stopped' and stopped_at is None:
            stopped_at = time.monotonic()
        if observe_status is not None:
            observed = observe_status()
            if observed is not None:
                durable_seen = True
                if observed['step'] != last_step:
                    last_step = observed['step']
                    print('Worker image build: ' + last_step, file=sys.stderr, flush=True)
                if observed['state'] == 'failed':
                    diagnostics = [re.sub(r'https?://\S+', '<url>', line)[:200] for line in observed.get('diagnostics', [])[-12:]]
                    raise RuntimeError('Worker provisioning failed in ' + observed['step'] +
                                       f" (exit {observed.get('exit_code')})" +
                                       ('\n' + '\n'.join(diagnostics) if diagnostics else ''))
                durable_success = observed['state'] == 'success'
        if durable_success:
            # The matching durable completion marker takes precedence over
            # stale serial output. EC2 must still report the builder stopped.
            return state == 'stopped'
        try:
            console = aws.call('ec2', 'get-console-output', '--latest', '--instance-id', instance,
                               '--query', 'Output', output='text')
        except subprocess.CalledProcessError as exc:
            if transient(exc):
                return False
            raise
        steps = re.findall(r'SPOTCI_IMAGE_BUILD_STEP ([a-z_]+)', console)
        if not durable_seen and steps and steps[-1] != last_step:
            last_step = steps[-1]
            print('Worker image build: ' + last_step, file=sys.stderr, flush=True)
        failure = re.search(r'SPOTCI_IMAGE_BUILD_FAILED(?: step=([a-z_]+) status=(\d+))?', console)
        if failure and (not durable_seen or not failure[1] or failure[1] == last_step):
            diagnostics = re.findall(r'SPOTCI_IMAGE_BUILD_ERROR ([^\r\n]*)', console)
            safe = [re.sub(r'https?://\S+', '<url>', line)[:200] for line in diagnostics[-12:]]
            detail = f' in {failure[1]} (exit {failure[2]})' if failure[1] else ''
            raise RuntimeError('Worker provisioning failed' + detail + ('\n' + '\n'.join(safe) if safe else ''))
        if not durable_seen and state == 'stopped' and marker in console:
            return True
        if not durable_seen and re.search(r'Failed to run module scripts_user|Running module scripts_user .* failed', console):
            raise RuntimeError('cloud-init user script failed' + (f' during {last_step}' if last_step else ''))
        if re.search(r'spotci-image-builder\.service: Failed with result|Failed to start .*spotci-image-builder', console):
            raise RuntimeError('Detached image builder service failed' + (f' during {last_step}' if last_step else ''))
        if stopped_at is not None and time.monotonic() - stopped_at >= 90:
            raise RuntimeError('Builder stopped without a matching success marker')
        return False

    wait_until('Builder failed to stop with a matching successful build marker', 1200, check)


def cleanup_instance(aws, token):
    # Client token and unique ownership tag also cover a lost RunInstances response.
    data = aws.call('ec2', 'describe-instances', '--filters',
                    'Name=client-token,Values=' + token,
                    'Name=tag:spotci-build,Values=' + token,
                    'Name=instance-state-name,Values=pending,running,stopping,stopped,shutting-down')
    instances = [i['InstanceId'] for reservation in data['Reservations'] for i in reservation['Instances']]
    if instances:
        aws.call('ec2', 'terminate-instances', '--instance-ids', *instances)
        aws.call('ec2', 'wait', 'instance-terminated', '--instance-ids', *instances)


def cleanup_bundle(aws, account, bucket, key, version):
    args = ['s3api', 'delete-object', '--bucket', bucket, '--key', key,
            '--expected-bucket-owner', account]
    try:
        if version is not None:
            aws.call(*args, '--version-id', version)
            return
        versions = aws.call('s3api', 'list-object-versions', '--bucket', bucket, '--prefix', key,
                            '--expected-bucket-owner', account)
        owned = [v for v in versions.get('Versions', []) + versions.get('DeleteMarkers', []) if v['Key'] == key]
        if owned:
            for v in owned:
                aws.call(*args, '--version-id', v['VersionId'])
        else:
            aws.call(*args)
    except subprocess.CalledProcessError as exc:
        if not absent(exc, 'NoSuchBucket'):
            raise


def cleanup_image(aws, token):
    images = aws.call('ec2', 'describe-images', '--owners', 'self', '--filters',
                      'Name=tag:spotci-build,Values=' + token,
                      'Name=name,Values=spotci-worker-' + token)['Images']
    for image in images:
        aws.call('ec2', 'deregister-image', '--image-id', image['ImageId'])
    snapshots = aws.call('ec2', 'describe-snapshots', '--owner-ids', 'self', '--filters',
                         'Name=tag:spotci-build,Values=' + token)['Snapshots']
    for snapshot in snapshots:
        BuilderResources(aws, '', token).delete_dependency('delete-snapshot', '--snapshot-id', snapshot['SnapshotId'])


def create_image(aws, instance, token, revision):
    data = aws.call('ec2', 'create-image', '--instance-id', instance,
                    '--name', 'spotci-worker-' + token, '--no-reboot',
                    '--tag-specifications',
                    f'ResourceType=image,Tags=[{{Key=spotci-build,Value={token}}},{{Key=spotci-revision,Value={revision}}}]',
                    f'ResourceType=snapshot,Tags=[{{Key=spotci-build,Value={token}}}]')
    image_id = data['ImageId']
    wait_for_image(aws, image_id, token, revision)
    return image_id


def wait_for_image(aws, image_id, token, revision):
    """Wait for snapshot completion under an explicit, longer deadline."""
    last_state = ''
    transient_codes = ('InvalidAMIID.NotFound', 'RequestLimitExceeded', 'Throttling',
                       'ServiceUnavailable', 'InternalError', 'RequestTimeout')

    def check():
        nonlocal last_state
        try:
            images = aws.call('ec2', 'describe-images', '--owners', 'self',
                              '--image-ids', image_id)['Images']
        except subprocess.CalledProcessError as exc:
            if any(absent(exc, code) for code in transient_codes):
                return False
            raise
        if not images:
            return False
        if len(images) != 1 or images[0]['ImageId'] != image_id:
            raise RuntimeError('EC2 returned an unexpected image identity')
        image = images[0]
        state = image['State']
        tags = {tag['Key']: tag['Value'] for tag in image.get('Tags', [])}
        expected = {'spotci-build': token, 'spotci-revision': revision}
        if any(key in tags and tags[key] != value for key, value in expected.items()):
            raise RuntimeError('EC2 image ownership tags do not match the current build')
        if state != last_state:
            last_state = state
            print(f'Worker AMI {image_id}: {state}', file=sys.stderr, flush=True)
        if state == 'available':
            return all(tags.get(key) == value for key, value in expected.items())
        if state in ('pending', 'transient'):
            return False
        reason = image.get('StateReason', {}).get('Code', '')
        raise RuntimeError(f'EC2 image {image_id} entered terminal state {state}' +
                           (f' ({reason})' if reason else ''))

    wait_until(f'EC2 image {image_id} did not become available within 60 minutes',
               3600, check, interval=15)


def cleanup_build(aws, args, journal):
    state = journal.data
    resources = BuilderResources(aws, args.account, journal.token)
    bucket = args.bucket or resources.bucket_name
    key = 'spotci-build/' + journal.token + '/bundle.tar.gz'
    try:
        if state['imaging'] and not state['signed']:
            cleanup_image(aws, journal.token)
            journal.mark(imaging=False)
    finally:
        try:
            if state['launched']:
                cleanup_instance(aws, journal.token)
                journal.mark(launched=False)
        finally:
            try:
                if state['uploaded']:
                    cleanup_bundle(aws, args.account, bucket, key, state.get('version'))
                    journal.mark(uploaded=False)
                if state.get('status'):
                    cleanup_bundle(aws, args.account, bucket, 'spotci-build/' + journal.token + '/status.json', None)
                    journal.mark(status=False)
                if state['bucket']:
                    resources.cleanup_bucket()
                    journal.mark(bucket=False)
            finally:
                if state['network']:
                    resources.cleanup_network()
                    journal.mark(network=False)
    journal.mark(cleaned=True)


def signed_image(aws, args, destination, revision):
    # A successful prior build can be reused only after checking the detached
    # signature against the selected signing key and current AMI ownership.
    from verify import validate_image, verify
    with tempfile.TemporaryDirectory() as temp:
        public = Path(temp) / 'public.pem'
        run('openssl', 'pkey', '-in', args.signing_key, '-pubout', '-out', str(public))
        encoded = run('openssl', 'pkey', '-pubin', '-in', str(public), '-outform', 'DER',
                      capture_output=True).stdout
        manifest = verify(destination, public, hashlib.sha256(encoded).hexdigest(),
                          args.account, args.region, revision)
    validate_image(aws, manifest)
    return manifest['image_id']


def make_userdata(startup, url, sha, put_url):
    # Cloud-init only schedules a detached service. It never opens the serial
    # tty or owns the process running apt and image provisioning.
    script = startup.read_text().split('\n', 1)[1]
    body = ('#!/bin/bash\nset -euo pipefail\numask 077\n'
            "cat >/run/spotci-image-builder.sh <<'SPOTCI_IMAGE_BUILD_EOF'\n#!/bin/bash\n"
            'BUNDLE_URL=' + shlex.quote(url) + '\nBUNDLE_SHA=' + shlex.quote(sha) +
            '\nSTATUS_PUT_URL=' + shlex.quote(put_url) + '\n' + script +
            '\nSPOTCI_IMAGE_BUILD_EOF\n'
            'chmod 0700 /run/spotci-image-builder.sh\n'
            'systemd-run --unit=spotci-image-builder --property=Type=oneshot '
            '--property=TimeoutStartSec=1800 --property=StandardOutput=journal+console '
            '--property=StandardError=journal+console --no-block /bin/bash /run/spotci-image-builder.sh\n')
    if len(body.encode()) > 16384:
        raise ValueError('Builder user data exceeds the EC2 size limit')
    return body


def provision(aws, args, destination, revision, root_device, journal, released=None):
    token = journal.token
    resources = BuilderResources(aws, args.account, token)
    key = 'spotci-build/' + token + '/bundle.tar.gz'
    with tempfile.TemporaryDirectory() as temp:
        directory = Path(temp)
        bundle, startup = released or build_bundle(revision, directory)
        with bundle.open('rb') as stream:
            sha = hashlib.file_digest(stream, 'sha256').hexdigest()
        try:
            if args.subnet:
                resources.validate_network(args.subnet, args.security_group)
                subnet, group = args.subnet, args.security_group
            else:
                journal.mark(network=True)
                subnet, group = resources.create_network()
            if args.bucket:
                bucket = args.bucket
            else:
                resources.check_bucket_absent()
                journal.mark(bucket=True)
                bucket = resources.create_bucket()
            journal.mark(uploaded=True)
            upload = aws.call('s3api', 'put-object', '--bucket', bucket, '--key', key,
                              '--body', str(bundle), '--server-side-encryption', 'AES256',
                              '--expected-bucket-owner', args.account)
            journal.mark(version=upload.get('VersionId'))
            url = aws.call('s3', 'presign', f's3://{bucket}/{key}',
                           '--expires-in', '3600', output='text')
            status_key = 'spotci-build/' + token + '/status.json'
            journal.mark(status=True)
            put_url = status_url(aws, bucket, status_key)
            userdata = directory / 'userdata.sh'
            userdata.write_text(make_userdata(startup, url, sha, put_url))
            mapping = [{'DeviceName': root_device, 'Ebs': {
                'VolumeSize': 20, 'VolumeType': 'gp3', 'Encrypted': True, 'DeleteOnTermination': True}}]
            journal.mark(launched=True)
            data = aws.call('ec2', 'run-instances', '--image-id', args.base_image,
                            '--instance-type', 'm6i.large', '--count', '1',
                            '--subnet-id', subnet, '--security-group-ids', group,
                            '--associate-public-ip-address', '--client-token', token,
                            '--instance-initiated-shutdown-behavior', 'stop',
                            '--metadata-options', 'HttpTokens=required,HttpPutResponseHopLimit=1,HttpProtocolIpv6=disabled',
                            '--block-device-mappings', json.dumps(mapping),
                            '--user-data', 'file://' + str(userdata),
                            '--tag-specifications',
                            f'ResourceType=instance,Tags=[{{Key=spotci-build,Value={token}}}]')
            instance = data['Instances'][0]['InstanceId']
            def observe():
                observed = read_status(aws, args.account, bucket, status_key, directory / 'status.json', sha)
                if observed is not None:
                    (destination / 'builder-status.json').write_text(json.dumps(observed, indent=2) + '\n')
                return observed

            wait_for_builder(aws, instance, sha, observe)
            journal.mark(imaging=True)
            image_id = create_image(aws, instance, token, revision)
            if args.retain_ami:
                manifest = {'schema': 1, 'provider': 'aws', 'account_id': args.account,
                            'region': args.region, 'image_id': image_id, 'base_image_id': args.base_image,
                            'revision': revision, 'bundle_sha256': sha}
                reference = destination / 'ami-reference.json'
                reference.write_text(json.dumps(manifest, indent=2, sort_keys=True) + '\n')
                run('openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', args.signing_key, '-in', str(reference),
                    '-out', str(destination / 'ami-reference.sig'))
                journal.mark(signed=True)
            else:
                journal.mark(discarded=True)
        finally:
            cleanup_build(aws, args, journal)
    if args.retain_ami:
        print(image_id)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('account', 'region', 'base-image', 'signing-key', 'output'):
        parser.add_argument('--' + name, required=True)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument('--revision')
    source.add_argument('--release-bundle')
    parser.add_argument('--release-public-key')
    parser.add_argument('--release-fingerprint')
    parser.add_argument('--subnet')
    parser.add_argument('--security-group')
    parser.add_argument('--bucket')
    parser.add_argument('--resume', action='store_true')
    retention = parser.add_mutually_exclusive_group()
    retention.add_argument('--retain-ami', dest='retain_ami', action='store_true', default=True,
                           help='Retain the signed AMI and its snapshots for deployment (default)')
    retention.add_argument('--discard-ami', dest='retain_ami', action='store_false',
                           help='Validate the build, then remove the generated AMI and snapshots')
    args = parser.parse_args()
    if bool(args.subnet) != bool(args.security_group):
        parser.error('Specify both --subnet and --security-group, or let the builder create a temporary network')
    if not re.fullmatch(r'\d{12}', args.account):
        raise ValueError('Specify the expected AWS account ID')
    if not re.fullmatch(r'ami-[0-9a-f]+', args.base_image):
        raise ValueError('Specify an immutable base AMI ID')
    if args.release_bundle and not (args.release_public_key and args.release_fingerprint):
        parser.error('Released worker bundle requires --release-public-key and --release-fingerprint')
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as temp:
        if args.release_bundle:
            revision, bundle, startup = released_bundle(args, Path(temp))
            run_build(args, revision, (bundle, startup))
        else:
            revision = run('git', '-C', str(ROOT), 'rev-parse', '--verify', args.revision + '^{commit}',
                           capture_output=True, text=True).stdout.strip()
            run_build(args, revision, None)


def run_build(args, revision, released):
    aws = AWS(args.region)
    caller = aws.call('sts', 'get-caller-identity')
    if caller['Account'] != args.account:
        raise ValueError('AWS credentials do not match the selected account')
    destination = Path(args.output).resolve()
    destination.mkdir(parents=True, exist_ok=args.resume)
    with (destination / 'build.lock').open('a') as lock:
        fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        target = {'account': args.account, 'region': args.region, 'revision': revision,
                  'base_image': args.base_image, 'subnet': args.subnet, 'security_group': args.security_group,
                  'bucket': args.bucket, 'retain_ami': args.retain_ami}
        if released:
            target['released_payload'] = [hashlib.sha256(path.read_bytes()).hexdigest() for path in released]
        journal = Journal(destination, target, args.resume)
        if args.resume:
            # Verify a retained image before treating it as a completed build.
            if journal.data['signed']:
                if not journal.data['cleaned']:
                    cleanup_build(aws, args, journal)
                image = signed_image(aws, args, destination, revision)
                print(image)
                return
            if not journal.data['cleaned']:
                cleanup_build(aws, args, journal)
            if journal.data['discarded']:
                return
            for name in ('ami-reference.json', 'ami-reference.sig'):
                (destination / name).unlink(missing_ok=True)
            journal.reset()
        root_device = validate_base(aws, args.base_image)
        provision(aws, args, destination, revision, root_device, journal, released)


def terminate_build(_signum, _frame):
    raise KeyboardInterrupt


if __name__ == '__main__':
    signal.signal(signal.SIGTERM, terminate_build)
    main()
