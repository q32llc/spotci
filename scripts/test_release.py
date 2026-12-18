import argparse
import hashlib
import io
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import release


class ReleaseTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.key = self.root / 'fixture-private.pem'
        self.pub = self.root / 'fixture-public.pem'
        release.run('openssl', 'genpkey', '-algorithm', 'Ed25519', '-out', str(self.key), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        release.run('openssl', 'pkey', '-in', str(self.key), '-pubout', '-out', str(self.pub), stdout=subprocess.DEVNULL)
        self.bundle = self.root / 'bundle'
        self.bundle.mkdir()

    def sign(self, filename='README.md'):
        with tarfile.open(self.bundle / release.ARCHIVE, 'w:gz') as archive:
            content = b'customer-facing documentation'
            member = tarfile.TarInfo(filename)
            member.size = len(content)
            archive.addfile(member, io.BytesIO(content))
        manifest = {'schema': 1, 'version': 'v1.0.0', 'revision': 'a'*40,
                    'service_image': 'us-central1-docker.pkg.dev/release-project/spotci/service@sha256:' + 'b'*64,
                    'runner_image': 'https://www.googleapis.com/compute/v1/projects/release-project/global/images/spotci-v1',
                    'runner_image_id': '42', 'archive_sha256': release.digest(self.bundle / release.ARCHIVE)}
        (self.bundle / release.MANIFEST).write_text(json.dumps(manifest))
        release.run('openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', str(self.key), '-in', str(self.bundle / release.MANIFEST), '-out', str(self.bundle / release.SIGNATURE))
        return manifest

    def test_verified_download(self):
        manifest = self.sign()
        self.assertEqual(release.verify(self.bundle, self.pub, release.fingerprint(self.pub)), manifest)
        output = self.root / 'extracted'
        release.extract(self.bundle, output)
        self.assertTrue((output / 'README.md').exists())
        with self.assertRaises(ValueError):
            release.verify(self.bundle, self.pub, '0'*64)
        (self.bundle / release.ARCHIVE).write_bytes(b'tampered')
        with self.assertRaises(ValueError):
            release.verify(self.bundle, self.pub, release.fingerprint(self.pub))

    def test_optional_container_host_pair_is_distinct_and_immutable(self):
        manifest = self.sign()
        host = 'https://www.googleapis.com/compute/v1/projects/release-project/global/images/spotci-container-host-v1'
        for fields in ({'container_host_image': host},
                       {'container_host_image_id': '55'},
                       {'container_host_image': host, 'container_host_image_id': '42'},
                       {'container_host_image': manifest['runner_image'], 'container_host_image_id': '55'},
                       {'container_host_image': host, 'container_host_image_id': 'not-numeric'}):
            with self.subTest(fields=fields), self.assertRaises(ValueError):
                release.validate(dict(manifest, **fields))
        release.validate(dict(manifest, container_host_image=host, container_host_image_id='55'))

    def test_wrong_manifest_and_unsafe_archive(self):
        manifest = self.sign()
        manifest['runner_image_id'] = '999'
        (self.bundle / release.MANIFEST).write_text(json.dumps(manifest))
        with self.assertRaises(subprocess.CalledProcessError):
            release.verify(self.bundle, self.pub, release.fingerprint(self.pub))
        self.sign('../outside')
        release.verify(self.bundle, self.pub, release.fingerprint(self.pub))
        with self.assertRaises(ValueError):
            release.extract(self.bundle, self.root / 'blocked')
        self.assertFalse((self.root / 'outside').exists())

    def test_pack_excludes_internal_material(self):
        repo = self.root / 'repo'
        repo.mkdir()
        release.run('git', '-C', str(repo), 'init', '-q')
        for name in ('LICENSE', 'spotci.png', 'SPEC.md', 'AGENTS.md', 'README.md', 'docs/job-lookup.md',
                     'docs/release-install.md', 'docs/agent/README.md', 'docs/agent/SKILL.md', 'docs/agent/manifest.json', 'scripts/bootstrap.sh', 'scripts/register-github-app.py',
                     'scripts/setup-recovery.sh', 'scripts/teardown.sh', 'scripts/runtime-settings.sh', 'terraform/foundation/main.tf',
                     'terraform/runtime/main.tf', 'terraform/runtime/.terraform.lock.hcl', 'terraform/recovery/main.tf', 'docs/selfhost-demo.md', 'artifacts/result.json'):
            path = repo / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(name)
        release.run('git', '-C', str(repo), 'add', '.')
        release.run('git', '-C', str(repo), '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'Fixture')
        args = argparse.Namespace(output=str(self.bundle), revision='HEAD', version='v1.0.0',
                                  service_image='us-central1-docker.pkg.dev/release-project/spotci/service@sha256:' + 'b'*64,
                                  runner_image='https://www.googleapis.com/compute/v1/projects/release-project/global/images/spotci-v1',
                                  runner_image_id='42', signing_key=str(self.key))
        real_run = release.run
        def build(*command, **kwargs):
            if command[:2] == ('go', 'build'):
                Path(command[command.index('-o')+1]).write_bytes(b'fixture binary')
                return
            return real_run(*command, **kwargs)
        with patch.object(release, 'ROOT', repo), patch.object(release, 'run', build):
            release.package(args)
        release.verify(self.bundle, self.pub, release.fingerprint(self.pub))
        with tarfile.open(self.bundle / release.ARCHIVE) as archive:
            names = archive.getnames()
            self.assertTrue({'README.md', 'bin/spotci-linux-amd64', 'terraform/runtime/main.tf', 'terraform/runtime/.terraform.lock.hcl', 'docs/agent/manifest.json', 'scripts/runtime-settings.sh'}.issubset(names))
            self.assertTrue({'SPEC.md', 'AGENTS.md', 'docs/selfhost-demo.md', 'artifacts/result.json'}.isdisjoint(names))
            self.assertEqual(archive.extractfile('README.md').read(), b'docs/release-install.md')
            for member in archive.getmembers():
                self.assertEqual((member.uid, member.gid, member.uname, member.gname), (0, 0, '', ''))
        with self.assertRaisesRegex(ValueError, 'empty release staging'):
            release.package(args)

    def test_image_sanitizer_rejects_extra_account_and_scrubs_state(self):
        image = self.root / 'image'
        def write(path, content):
            target = image / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(content)
        sanitizer = release.ROOT / 'image/sanitize.sh'
        passwd = 'root:x:0:0:root:/root:/bin/bash\nubuntu:x:1000:1000::/home/ubuntu:/bin/bash\nspotci-runner:x:1001:1001::/home/spotci-runner:/bin/bash\n'
        write('etc/passwd', passwd + 'unexpected:x:1002:1002::/home/unexpected:/bin/bash\n')
        files = ['root/.ssh/authorized_keys', 'home/ubuntu/.ssh/key', 'home/spotci-runner/.bash_history',
                 'etc/ssh/ssh_host_rsa_key', 'etc/oslogin_passwd.cache.bin', 'var/google-users.d/local',
                 'var/google-sudoers.d/local', 'etc/passwd-', 'etc/shadow-', 'etc/group-', 'etc/gshadow-', 'etc/subuid-', 'etc/subgid-']
        for name in files:
            write(name, 'fixture')
        write('var/google-users.d/README', 'packaged file')
        with self.assertRaises(subprocess.CalledProcessError):
            release.run('bash', str(sanitizer), str(image), stderr=subprocess.DEVNULL)
        self.assertTrue((image / files[0]).is_file())
        write('etc/passwd', passwd)
        release.run('bash', str(sanitizer), str(image))
        self.assertTrue(all(not (image / name).exists() for name in files))
        self.assertTrue((image / 'var/google-users.d/README').is_file())

if __name__ == '__main__':
    unittest.main()
