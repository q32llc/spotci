"""Package and validate the AWS release's immutable Lambda binaries and installer."""
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tarfile
import tempfile
import zipfile

from release import ROOT, ARCHIVE, MANIFEST, SIGNATURE, digest, neutral_metadata, run


def validate_aws(manifest):
    if manifest['schema'] != 1 or manifest['provider'] != 'aws' or not re.fullmatch(r'[a-f0-9]{40}', manifest['revision']):
        raise ValueError('Unsupported AWS release manifest')
    if not re.fullmatch(r'v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?', manifest['version']):
        raise ValueError('Invalid release version')
    for field in ('archive_sha256', 'controller_zip_sha256', 'gateway_zip_sha256',
                  'worker_bundle_sha256', 'builder_startup_sha256'):
        if not re.fullmatch(r'[a-f0-9]{64}', manifest[field]):
            raise ValueError('Invalid AWS release digest')


def lambda_zip(source, payload, executable, command):
    binary = payload / 'bootstrap'
    env = dict(os.environ, CGO_ENABLED='0', GOOS='linux', GOARCH='amd64')
    run('go', 'build', '-trimpath', '-buildvcs=false', '-o', str(binary), command, cwd=source, env=env)
    with zipfile.ZipFile(payload / executable, 'w', compression=zipfile.ZIP_DEFLATED) as archive:
        archive.write(binary, 'bootstrap')
    binary.unlink()


def package_aws(args):
    destination = Path(args.output).resolve()
    destination.mkdir(parents=True, exist_ok=True)
    if any(destination.iterdir()):
        raise ValueError('Choose a new empty release directory')
    revision = run('git', '-C', str(ROOT), 'rev-parse', '--verify', args.revision + '^{commit}',
                   capture_output=True, text=True).stdout.strip()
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
        shutil.copy2(source / 'LICENSE', payload / 'LICENSE')
        shutil.copytree(source / 'terraform/aws', payload / 'terraform/aws',
                        ignore=shutil.ignore_patterns('.terraform', '*.tfstate*', '*.tfplan'))
        (payload / 'scripts').mkdir()
        for name in ('release.py', 'aws_release.py', 'aws_install.py', 'register-github-app.py',
                     'aws_cost_usage.py', 'aws_cost_metrics.py', 'aws_cost_workers.py', 'aws_cost_manifest.py'):
            shutil.copy2(source / 'scripts' / name, payload / 'scripts' / name)
        # Earlier signed source revisions predate offline cost replay.
        replay = source / 'scripts/aws_cost_replay.py'
        if replay.is_file():
            shutil.copy2(replay, payload / 'scripts/aws_cost_replay.py')
        (payload / 'image/aws').mkdir(parents=True)
        for name in ('build.py', 'verify.py', 'README.md', 'resources.py', 'journal.py', 'status.py', 'builder-startup.sh'):
            shutil.copy2(source / 'image/aws' / name, payload / 'image/aws' / name)
        shutil.copy2(source / 'docs/aws-install.md', payload / 'README.md')
        (payload / 'docs').mkdir()
        shutil.copy2(source / 'docs/aws-install.md', payload / 'docs/aws-install.md')
        shutil.copytree(source / 'docs/agent', payload / 'docs/agent')
        shutil.copy2(source / 'docs/job-lookup.md', payload / 'docs/job-lookup.md')
        shutil.copy2(source / 'docs/costs.md', payload / 'docs/costs.md')
        if (source / 'docs/capabilities.md').is_file():
            shutil.copy2(source / 'docs/capabilities.md', payload / 'docs/capabilities.md')
        (payload / 'bin').mkdir()
        for os_name, architecture in (('linux', 'amd64'), ('linux', 'arm64'), ('darwin', 'amd64'), ('darwin', 'arm64')):
            env = dict(os.environ, CGO_ENABLED='0', GOOS=os_name, GOARCH=architecture)
            run('go', 'build', '-trimpath', '-buildvcs=false', '-o', str(payload / 'bin' / f'spotci-{os_name}-{architecture}'),
                './cmd/spotci', cwd=source, env=env)
        lambda_zip(source, payload, 'controller.zip', './cmd/controller')
        lambda_zip(source, payload, 'gateway.zip', './cmd/gateway')
        sys.path.insert(0, str(source / 'image/aws'))
        from build import build_bundle_from_source
        worker_bundle, startup = build_bundle_from_source(source, workspace)
        shutil.copy2(worker_bundle, payload / 'image/aws/worker-bundle.tar.gz')
        manifest = {'schema': 1, 'provider': 'aws', 'version': args.version, 'revision': revision,
                    'controller_zip_sha256': digest(payload / 'controller.zip'),
                    'gateway_zip_sha256': digest(payload / 'gateway.zip'),
                    'worker_bundle_sha256': digest(worker_bundle),
                    'builder_startup_sha256': digest(startup)}
        with tarfile.open(destination / ARCHIVE, 'w:gz') as tar:
            for path in sorted(payload.rglob('*')):
                if path.is_file():
                    tar.add(path, arcname=path.relative_to(payload), recursive=False, filter=neutral_metadata)
    manifest['archive_sha256'] = digest(destination / ARCHIVE)
    validate_aws(manifest)
    (destination / MANIFEST).write_text(json.dumps(manifest, indent=2, sort_keys=True) + '\n')
    run('openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', args.signing_key,
        '-in', str(destination / MANIFEST), '-out', str(destination / SIGNATURE))
