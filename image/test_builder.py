"""Offline exercise of the GCE image publisher's success and failure paths."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parent.parent


class BuilderTest(unittest.TestCase):
    def run_builder(self, failed):
        with tempfile.TemporaryDirectory() as tmp:
            temp = Path(tmp)
            go = temp / 'go'
            go.write_text("""#!/usr/bin/env bash
while (( $# )); do
    if [[ $1 == -o ]]; then
        printf 'test binary' > "$2"
        exit
    fi
    shift
done
exit 1
""")
            go.chmod(0o755)
            gcloud = temp / 'gcloud'
            gcloud.write_text("""#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys
root=pathlib.Path(os.environ['MOCK_ROOT'])
args=sys.argv[1:]
with (root/'calls').open('a') as log:
    log.write(json.dumps(args)+'\\n')
prefix=args[:3]
if prefix==['compute','images','describe']:
    if not (root/'image').exists(): sys.exit(1)
    print('https://example.invalid/images/test')
elif prefix==['compute','images','describe-from-family']:
    print('https://example.invalid/images/base')
elif prefix==['compute','images','create']:
    (root/'image').touch()
elif prefix==['compute','instances','create']:
    metadata=dict(pair.split('=',1) for pair in args[args.index('--metadata')+1].split(','))
    (root/'sha').write_text(metadata['spotci-build-sha'])
    assert 'spotci-build-failure-url' in metadata
    startup=pathlib.Path(args[args.index('--metadata-from-file')+1].split('=',1)[1])
    subprocess.run(['bash','-n',str(startup)],check=True)
    assert 'systemd-run --unit=spotci-image-builder' in startup.read_text()
elif prefix==['compute','instances','describe']:
    print('TERMINATED' if (root/'stopped').exists() or os.environ['MOCK_FAIL']=='1' else 'RUNNING')
elif prefix==['compute','instances','stop']:
    (root/'stopped').touch()
elif args[:2]==['storage','cat']:
    if args[2].endswith('/failure') and os.environ['MOCK_FAIL']=='1':
        print((root/'sha').read_text())
        print('SPOTCI_IMAGE_BUILD_FAILED step=provision status=1')
        print('registry authorization failed https://example.invalid/?token=private')
    elif args[2].endswith('/success') and os.environ['MOCK_FAIL']=='0':
        print((root/'sha').read_text())
    else: sys.exit(1)
""")
            gcloud.chmod(0o755)
            env = dict(os.environ, PATH=f"{temp}:{os.environ['PATH']}", GCLOUD=str(gcloud),
                       IMAGE_BUCKET='private-build', IMAGE_BUILDER_SERVICE_ACCOUNT='builder@example.invalid',
                       IMAGE_BASE_IMAGE='test-base-image', IMAGE_EXECUTOR='container',
                       CONTAINER_RUNNER_IMAGES='registry.example/runner@sha256:' + 'a'*64,
                       MOCK_ROOT=str(temp), MOCK_FAIL=str(int(failed)))
            result = subprocess.run(['bash', 'image/build.sh', 'test-project', 'test-zone', 'test-123'],
                                    cwd=ROOT, env=env, text=True, capture_output=True)
            calls = [json.loads(line) for line in (temp/'calls').read_text().splitlines()]
            return result, calls

    def test_success_marker_and_cleanup(self):
        result, calls = self.run_builder(False)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('https://example.invalid/images/test', result.stdout)
        self.assertTrue(any(call[:3] == ['compute', 'images', 'create'] for call in calls))
        for suffix in ('/success', '/failure', '/bundle.tar.gz'):
            self.assertTrue(any(call[:2] == ['storage', 'rm'] and call[2].endswith(suffix) for call in calls))

    def test_failure_marker_does_not_capture_image(self):
        result, calls = self.run_builder(True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('step=provision status=1', result.stderr)
        self.assertNotIn('token=private', result.stderr)
        self.assertFalse(any(call[:3] == ['compute', 'images', 'create'] for call in calls))
        self.assertTrue(any(call[:3] == ['compute', 'instances', 'delete'] for call in calls))


if __name__ == '__main__':
    unittest.main()
