#!/usr/bin/env python3
"""Create and verify a signed SpotCI release without developer credentials."""
import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parent.parent
ARCHIVE = 'spotci.tar.gz'
MANIFEST = 'manifest.json'
SIGNATURE = 'manifest.sig'
SERVICE_PATTERN = r'[a-z0-9-]+-docker\.pkg\.dev/[a-z0-9-]+/[a-z0-9-]+/[a-z0-9-]+@sha256:[a-f0-9]{64}'
RUNNER_PATTERN = r'https://www\.googleapis\.com/compute/v1/projects/[a-z0-9-]+/global/images/[a-z0-9-]+'


def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def digest(path):
    with path.open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def fingerprint(key):
    encoded = run('openssl', 'pkey', '-pubin', '-in', str(key), '-outform', 'DER', capture_output=True).stdout
    return hashlib.sha256(encoded).hexdigest()


def validate(manifest):
    if manifest.get("provider") == "aws":
        from aws_release import validate_aws
        return validate_aws(manifest)
    if manifest['schema'] != 1 or not re.fullmatch(r'[a-f0-9]{40}', manifest['revision']):
        raise ValueError('Unsupported release manifest')
    if not re.fullmatch(r'v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?', manifest['version']):
        raise ValueError('Invalid release version')
    if not re.fullmatch(SERVICE_PATTERN, manifest['service_image']):
        raise ValueError('Service image must be pinned by digest')
    if not re.fullmatch(RUNNER_PATTERN, manifest['runner_image']) or not re.fullmatch(r'[0-9]+', manifest['runner_image_id']):
        raise ValueError('Runner image must have an immutable numeric identity')
    host_image = manifest.get('container_host_image')
    host_id = manifest.get('container_host_image_id')
    if 'container_host_image' in manifest or 'container_host_image_id' in manifest:
        if (not isinstance(host_image, str) or not isinstance(host_id, str)
                or not re.fullmatch(RUNNER_PATTERN, host_image)
                or not re.fullmatch(r'[0-9]+', host_id)
                or host_image == manifest['runner_image'] or host_id == manifest['runner_image_id']):
            raise ValueError('Container host requires a distinct immutable image and numeric identity')
    if not re.fullmatch(r'[a-f0-9]{64}', manifest['archive_sha256']):
        raise ValueError('Invalid archive digest')


def neutral_metadata(member):
    member.uid = member.gid = 0
    member.uname = member.gname = ''
    member.mode = 0o755 if member.mode & 0o111 else 0o644
    return member


def package(args):
    destination = Path(args.output).resolve()
    destination.mkdir(parents=True, exist_ok=True)
    if any(destination.iterdir()):
        raise ValueError('Choose a new empty release staging directory')
    revision = run('git', '-C', str(ROOT), 'rev-parse', '--verify', args.revision + '^{commit}', capture_output=True, text=True).stdout.strip()
    with tempfile.TemporaryDirectory() as temp:
        workspace = Path(temp)
        source = workspace / 'source'
        source.mkdir()
        archive = workspace / 'source.tar'
        with archive.open('wb') as stream:
            run('git', '-C', str(ROOT), 'archive', revision, stdout=stream)
        with tarfile.open(archive) as tar:
            tar.extractall(source, filter='data')
        payload = workspace / 'release'
        payload.mkdir()
        for name in ('LICENSE', 'spotci.png'):
            shutil.copy2(source / name, payload / name)
        for name in ('foundation', 'runtime', 'recovery'):
            target = payload / 'terraform' / name
            target.mkdir(parents=True)
            for tf in (source / 'terraform' / name).glob('*.tf'):
                shutil.copy2(tf, target / tf.name)
            lock = source / 'terraform' / name / '.terraform.lock.hcl'
            if lock.is_file():
                shutil.copy2(lock, target / lock.name)
        (payload / 'scripts').mkdir()
        for name in ('bootstrap.sh', 'register-github-app.py', 'setup-recovery.sh', 'teardown.sh', 'runtime-settings.sh'):
            script = source / 'scripts' / name
            if name == 'runtime-settings.sh' and not script.is_file():
                continue  # Older verified releases did not require this helper.
            shutil.copy2(script, payload / 'scripts' / name)
        shutil.copy2(source / 'docs' / 'release-install.md', payload / 'README.md')
        (payload / 'docs').mkdir()
        for name in ('job-lookup.md', 'release-install.md', 'agent/README.md', 'agent/SKILL.md', 'agent/manifest.json'):
            target = payload / 'docs' / name
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(source / 'docs' / name, target)
        if (source / 'docs' / 'executors.md').is_file():
            shutil.copy2(source / 'docs' / 'executors.md', payload / 'docs' / 'executors.md')
        for name in ('capabilities.md', 'costs.md', 'agent/agents.txt'):
            if (source / 'docs' / name).is_file():
                shutil.copy2(source / 'docs' / name, payload / 'docs' / name)
        for name in ('executor-slot.yml', 'executor-demo.yml'):
            template = source / 'scripts' / 'executor-github' / name
            if template.is_file():
                target = payload / 'scripts' / 'executor-github' / name
                target.parent.mkdir(exist_ok=True)
                shutil.copy2(template, target)
        lookup = payload / 'docs' / 'job-lookup.md'
        lookup.write_text(lookup.read_text().replace('Build the local CLI from this checkout.', 'Copy the executable matching your operating system and architecture from the release bin directory to bin/spotci.').replace('go build -o bin/spotci ./cmd/spotci\n', ''))
        (payload / 'bin').mkdir()
        for os_name, architecture in (('linux', 'amd64'), ('linux', 'arm64'), ('darwin', 'arm64'), ('darwin', 'amd64')):
            env = dict(os.environ, CGO_ENABLED='0', GOOS=os_name, GOARCH=architecture)
            run('go', 'build', '-trimpath', '-buildvcs=false', '-o', str(payload / 'bin' / f'spotci-{os_name}-{architecture}'), './cmd/spotci', cwd=source, env=env)
        with tarfile.open(destination / ARCHIVE, 'w:gz') as tar:
            for file in sorted(payload.rglob('*')):
                if file.is_file():
                    tar.add(file, arcname=file.relative_to(payload), recursive=False, filter=neutral_metadata)
    manifest = {'schema': 1, 'version': args.version, 'revision': revision, 'service_image': args.service_image,
                'runner_image': args.runner_image, 'runner_image_id': args.runner_image_id,
                'archive_sha256': digest(destination / ARCHIVE)}
    if getattr(args, 'container_host_image', None) is not None or getattr(args, 'container_host_image_id', None) is not None:
        manifest.update(container_host_image=getattr(args, 'container_host_image', None),
                        container_host_image_id=getattr(args, 'container_host_image_id', None))
    validate(manifest)
    (destination / MANIFEST).write_text(json.dumps(manifest, sort_keys=True, indent=2) + '\n')
    run('openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', args.signing_key, '-in', str(destination / MANIFEST), '-out', str(destination / SIGNATURE))


def verify(bundle, key, expected_fingerprint):
    if not re.fullmatch(r'[a-f0-9]{64}', expected_fingerprint) or fingerprint(key) != expected_fingerprint:
        raise ValueError('Release signing key fingerprint mismatch')
    run('openssl', 'pkeyutl', '-verify', '-pubin', '-rawin', '-inkey', str(key), '-in', str(bundle / MANIFEST), '-sigfile', str(bundle / SIGNATURE), stdout=subprocess.DEVNULL)
    manifest = json.loads((bundle / MANIFEST).read_bytes())
    validate(manifest)
    if digest(bundle / ARCHIVE) != manifest['archive_sha256']:
        raise ValueError('Release archive digest mismatch')
    return manifest


def extract(bundle, destination):
    with tarfile.open(bundle / ARCHIVE) as tar:
        names = set()
        for member in tar.getmembers():
            path = PurePosixPath(member.name)
            if not member.isfile() or path.is_absolute() or '..' in path.parts or member.name in names:
                raise ValueError('Unexpected archive member')
            names.add(member.name)
        tar.extractall(destination, filter='data')


def install(args):
    original_bundle = Path(args.bundle).resolve()
    with tempfile.TemporaryDirectory() as temp:
        bundle = Path(temp)
        for filename in (ARCHIVE, MANIFEST, SIGNATURE):
            shutil.copyfile(original_bundle / filename, bundle / filename)
        apply_release(args, bundle)


def apply_release(args, bundle):
    manifest = verify(bundle, Path(args.public_key), args.fingerprint)
    if args.command == 'verify':
        print(json.dumps(manifest, indent=2))
        return
    if manifest.get('provider') == 'aws':
        if args.command not in ('extract', 'extract-aws'):
            raise ValueError('Use spotci install, upgrade, rollback or uninstall --provider aws')
        destination = Path(args.destination).resolve()
        if destination.exists() and any(destination.iterdir()):
            raise ValueError('Choose a new empty release directory')
        destination.mkdir(parents=True, exist_ok=True)
        extract(bundle, destination)
        return
    if args.command == 'extract-aws':
        raise ValueError('Select an AWS release bundle')
    if not re.fullmatch(r'[a-z][a-z0-9-]{4,28}[a-z0-9]', args.project):
        raise ValueError('Specify the intended Google Cloud project ID')
    destination = Path(args.destination).resolve()
    if destination.exists() and any(destination.iterdir()):
        # Never execute unauthenticated leftovers, even on interrupted installation.
        raise ValueError('Choose a new empty release directory for every application')
    destination.mkdir(parents=True, exist_ok=True)
    extract(bundle, destination)
    shutil.copy2(bundle / MANIFEST, destination / MANIFEST)
    env = dict(os.environ, PROJECT=args.project, REGION=args.region, VERIFIED_RELEASE_MANIFEST=str(destination / MANIFEST))
    env.pop('RELEASE_MANIFEST', None)
    if args.command == 'uninstall':
        run(str(destination / 'scripts' / 'teardown.sh'), args.retention, cwd=destination, env=env)
    elif args.command != 'extract':
        run(str(destination / 'scripts' / 'bootstrap.sh'), cwd=destination, env=env)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    pack = commands.add_parser('pack')
    for argument in ('output', 'version', 'service-image', 'runner-image', 'runner-image-id', 'signing-key'):
        pack.add_argument('--' + argument, required=True)
    pack.add_argument('--revision', default='HEAD')
    pack.add_argument('--container-host-image')
    pack.add_argument('--container-host-image-id')
    aws_pack = commands.add_parser('pack-aws')
    for argument in ('output', 'version', 'signing-key'):
        aws_pack.add_argument('--' + argument, required=True)
    aws_pack.add_argument('--revision', default='HEAD')
    aws_extract = commands.add_parser('extract-aws')
    for argument in ('bundle', 'public-key', 'fingerprint', 'destination'):
        aws_extract.add_argument('--' + argument, required=True)
    for command in ('verify', 'extract', 'install', 'upgrade', 'rollback', 'uninstall'):
        sub = commands.add_parser(command)
        for argument in ('bundle', 'public-key', 'fingerprint'):
            sub.add_argument('--' + argument, required=True)
        if command != 'verify':
            for argument in ('destination', 'project', 'region'):
                sub.add_argument('--' + argument, required=True)
        if command == 'uninstall':
            sub.add_argument('--retention', choices=['foundation', 'archive'], required=True)
    args = parser.parse_args()
    if args.command == 'pack':
        package(args)
    elif args.command == 'pack-aws':
        from aws_release import package_aws
        package_aws(args)
    else:
        install(args)


if __name__ == '__main__':
    main()
