"""Verify the bundles linked from the public download guide without credentials."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile


REPO = 'https://github.com/q32llc/spotci'
PROVIDERS = {'Google Cloud': 'gcp', 'AWS': 'aws'}
BUNDLE_FILES = ('manifest.json', 'manifest.sig', 'spotci.tar.gz')


def read_guide(guide):
    fingerprints = re.findall(r'^export SPOTCI_RELEASE_KEY_FINGERPRINT=([a-f0-9]{64})$', guide, re.M)
    if len(fingerprints) != 1:
        raise ValueError('Expected one signing key fingerprint in docs/download.md')

    releases = []
    for label, provider in PROVIDERS.items():
        asset = f'spotci-{provider}-release.tar.gz'
        rows = re.findall(rf'^\| {label} \| (.+) \|$', guide, re.M)
        match = re.fullmatch(
            rf'(?:(\S+) \| )?\[{re.escape(asset)}\]'
            rf'\(({re.escape(REPO)}/releases/download/'
            rf'(v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?)/{re.escape(asset)})\)',
            rows[0] if len(rows) == 1 else '',
        )
        if not match:
            raise ValueError(f'{label}: expected one public release asset link in docs/download.md')
        listed_version, url, version = match.groups()
        if listed_version and listed_version != version:
            raise ValueError(f'{label} {listed_version}: download link points to {version}')
        releases.append((label, provider, version, url))
    return releases, fingerprints[0]


def verify_release(provider, version, url, fingerprint, work):
    home = work / 'home'
    home.mkdir()
    env = {
        'PATH': os.environ.get('PATH', os.defpath),
        'HOME': str(home),
        'GIT_CONFIG_NOSYSTEM': '1',
        'GIT_TERMINAL_PROMPT': '0',
    }
    source = work / 'spotci-source'
    archive = work / 'release.tar.gz'
    bundle = work / 'bundle'
    bundle.mkdir()

    def run(stage, *args, **kwargs):
        # Keep failure messages focused on the public operation that failed.
        try:
            return subprocess.run(args, check=True, cwd=work, env=env, **kwargs)
        except subprocess.CalledProcessError as error:
            raise ValueError(f'{stage} failed (exit {error.returncode})') from error

    run('Initialize source checkout', 'git', 'init', '--quiet', str(source))
    failures = []
    try:
        run('Fetch public source tag', 'git', '-C', str(source), 'fetch', '--quiet', '--depth=1',
            '--no-tags', f'{REPO}.git', f'refs/tags/{version}')
    except ValueError as error:
        failures.append(str(error))
    try:
        run('Download public release archive', 'curl', '-q', '--fail', '--silent', '--show-error',
            '--location', '--proto', '=https', '--proto-redir', '=https', '--connect-timeout', '15',
            '--max-time', '180', '--retry', '2', '--retry-max-time', '180', '--output', str(archive), url)
    except ValueError as error:
        failures.append(str(error))
    if failures:
        raise ValueError('. '.join(failures))
    run('Check out source tag', 'git', '-C', str(source), 'checkout', '--quiet', '--detach', 'FETCH_HEAD')

    with tarfile.open(archive, 'r:gz') as tar:
        members = [member for member in tar if member.name in BUNDLE_FILES]
        if sorted(member.name for member in members) != sorted(BUNDLE_FILES) or any(
            not member.isfile() for member in members
        ):
            raise ValueError('Expected one regular file for each signed bundle component')
        tar.extractall(bundle, members=members, filter='data')

    result = run('Verify signed release bundle', sys.executable, str(source / 'scripts/release.py'),
                 'verify', '--bundle', str(bundle), '--public-key', str(source / 'release-key.pem'),
                 '--fingerprint', fingerprint, stdout=subprocess.PIPE, text=True)
    manifest = json.loads(result.stdout)
    if manifest['version'] != version or manifest.get('provider', 'gcp') != provider:
        raise ValueError('Verified manifest does not match the provider and version in the download guide')


def main():
    guide = Path(__file__).resolve().parents[1] / 'docs/download.md'
    try:
        releases, fingerprint = read_guide(guide.read_text(encoding='utf-8'))
    except (OSError, ValueError) as error:
        print(error, file=sys.stderr)
        return 1

    failed = False
    for label, provider, version, url in releases:
        try:
            with tempfile.TemporaryDirectory(prefix='spotci-release-smoke-') as temp:
                verify_release(provider, version, url, fingerprint, Path(temp))
        except (KeyError, OSError, ValueError, tarfile.TarError) as error:
            print(f'{label} {version}: {error}', file=sys.stderr, flush=True)
            failed = True
        else:
            print(f'{label} {version}: public source tag and signed bundle verified', flush=True)
    return int(failed)


if __name__ == '__main__':
    sys.exit(main())
