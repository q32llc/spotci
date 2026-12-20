import argparse
import json
import os
import signal
import sys
import threading
import time
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from aws_install import (bind_installation, load_config, put_secret, Terraform, verify_controller_adoption,
                         ChildCommands, InstallerInterrupted, validate_existing_state, install)
from aws_release import validate_aws


class AWSInstallTest(unittest.TestCase):
    def config(self):
        return {'account_id': '123456789012', 'region': 'us-east-1', 'pool': 'spotci',
                'github_org': 'acme', 'github_repository': 'acme/private',
                'github_app_id': '1234', 'github_installation_id': 100,
                'github_runner_group_id': 1,
                'operator_trusted_principal_arn': 'arn:aws:iam::123456789012:role/operator',
                'operator_email': 'developer@example.com'}

    def test_configuration_and_resume_binding(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            path = directory / 'config.json'
            path.write_text(json.dumps(self.config()))
            args = argparse.Namespace(config=str(path), region='us-east-1', github_org=None)
            cfg = load_config(args)
            self.assertEqual(cfg['max_capacity'], 2)
            bind_installation(cfg, directory, True)
            bind_installation(cfg, directory, True)
            cfg['region'] = 'us-west-2'
            with self.assertRaises(ValueError):
                bind_installation(cfg, directory, True)

    @patch('aws_install.aws')
    def test_reserved_api_adoption(self, aws):
        config = dict(self.config(), existing_controller_api_id='apiid123')
        api = {'ApiId': 'apiid123', 'ProtocolType': 'HTTP', 'Name': 'spotci-controller',
               'Tags': {'spotci:managed': 'true', 'spotci:pool': 'spotci'}}
        aws.side_effect = [api, {'Items': []}, {'Items': []}]
        verify_controller_adoption(config, False)
        self.assertEqual(aws.call_count, 3)
        aws.reset_mock()
        aws.side_effect = [api, {'Items': [{'RouteKey': 'GET /other'}]}, {'Items': []}]
        with self.assertRaises(ValueError):
            verify_controller_adoption(config, False)
        aws.reset_mock()
        aws.side_effect = [api]
        verify_controller_adoption(config, True)
        self.assertEqual(aws.call_count, 1)
        api['Tags']['spotci:pool'] = 'unrelated'
        aws.side_effect = [api]
        with self.assertRaises(ValueError):
            verify_controller_adoption(config, True)

    @patch('aws_install.aws')
    def test_secret_resume_never_fetches_or_rewrites_value(self, aws):
        aws.return_value = {'Versions': [{'VersionStages': ['AWSCURRENT']}]}
        put_secret(self.config(), 'arn:test-secret', None)
        self.assertEqual(aws.call_count, 1)
        self.assertEqual(aws.call_args.args[1:3], ('secretsmanager', 'list-secret-version-ids'))

    @patch('aws_install.aws')
    def test_new_secret_is_passed_by_file(self, aws):
        with tempfile.TemporaryDirectory() as tmp:
            file = Path(tmp) / 'private-key'
            file.write_text('sensitive test fixture')
            aws.side_effect = [{'Versions': []}, {}]
            put_secret(self.config(), 'arn:test-secret', str(file))
            self.assertEqual(aws.call_args.args[-2:], ('--secret-string', 'file://' + str(file)))
            self.assertNotIn('sensitive test fixture', aws.call_args.args)

    @patch('aws_install.call')
    def test_saved_plan_previews_without_applying(self, call):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            root = directory / 'tf'
            root.mkdir()
            tf = Terraform(root, directory / 'state', {'region': 'us-east-1'}, directory)
            tf.plan(False)
            self.assertIn('plan', call.call_args.args)
            self.assertNotIn('apply', call.call_args.args)
            tf.plan(True)
            self.assertIn('apply', call.call_args.args)
            self.assertEqual(call.call_args.args[-1], str(tf.plan_file))
            self.assertEqual(json.loads(tf.values.read_text()), {'region': 'us-east-1'})

    @patch('aws_install.call')
    def test_purge_preparation_rejects_resource_creation(self, call):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            root = directory / 'tf'
            root.mkdir()
            tf = Terraform(root, directory / 'state', {}, directory)
            call.return_value = json.dumps({'resource_changes': [
                {'mode': 'managed', 'change': {'actions': ['create']}}
            ]})
            with self.assertRaisesRegex(ValueError, 'cannot create'):
                tf.plan(True, '-target=module.foundation.aws_s3_bucket.artifacts', update_only=True)
            self.assertFalse(any('apply' in action.args for action in call.call_args_list))

    @patch('aws_install.verify_ami', return_value='ami-example')
    @patch('aws_install.Terraform')
    def test_purge_resume_prepares_only_remaining_resources(self, terraform, verify_ami):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            (directory / 'terraform.tfstate').write_text(json.dumps({'resources': [
                {'module': 'module.foundation', 'mode': 'managed', 'type': 'aws_dynamodb_table',
                 'name': 'pool', 'instances': [{}]},
                {'module': 'module.foundation', 'mode': 'managed', 'type': 'aws_s3_bucket',
                 'name': 'artifacts', 'instances': []},
                {'module': 'module.foundation', 'mode': 'managed', 'type': 'aws_vpc',
                 'name': 'workers', 'instances': [{}]},
            ]}))
            args = argparse.Namespace(command='uninstall', retention='purge', apply=True)
            install(args, self.config(), directory, {'revision': 'a'*40}, directory, directory)
            plans = terraform.return_value.plan.call_args_list
            self.assertEqual([action.args for action in plans], [
                (True, '-refresh-only', '-target=module.foundation.aws_dynamodb_table.pool'),
                (True, '-target=module.foundation.aws_dynamodb_table.pool'),
                (True, '-destroy'),
            ])
            self.assertEqual(plans[1].kwargs, {'update_only': True})

    @patch('aws_install.verify_ami', return_value='ami-example')
    @patch('aws_install.Terraform')
    def test_purge_resume_skips_preparation_when_only_runtime_remains(self, terraform, verify_ami):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            (directory / 'terraform.tfstate').write_text(json.dumps({'resources': [
                {'module': 'module.runtime', 'mode': 'managed', 'type': 'aws_cognito_user_pool',
                 'name': 'operator', 'instances': [{}]},
            ]}))
            args = argparse.Namespace(command='uninstall', retention='purge', apply=True)
            install(args, self.config(), directory, {'revision': 'a'*40}, directory, directory)
            terraform.return_value.plan.assert_called_once_with(True, '-destroy')

    def test_interrupt_waits_for_child_state_save_and_never_runs_next_command(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            ready, saved = directory / "ready", directory / "saved"
            child = """
import pathlib, signal, sys, time
ready, saved = map(pathlib.Path, sys.argv[1:])
def stop(signum, frame):
    # A second SIGINT during the state save would abandon the child.
    signal.signal(signal.SIGINT, signal.SIG_DFL)
    time.sleep(0.15)
    saved.write_text("partial state")
    sys.exit(1)
signal.signal(signal.SIGINT, stop)
ready.touch()
deadline = time.monotonic() + 5
while time.monotonic() < deadline:
    time.sleep(0.02)
sys.exit(2)
"""
            commands = ChildCommands()
            previous = signal.signal(signal.SIGINT, commands.interrupt)
            def interrupt_when_ready():
                deadline = time.monotonic() + 5
                while time.monotonic() < deadline:
                    if ready.exists():
                        os.kill(os.getpid(), signal.SIGINT)
                        time.sleep(0.02)
                        os.kill(os.getpid(), signal.SIGINT)
                        return
                    time.sleep(0.01)
            thread = threading.Thread(target=interrupt_when_ready)
            thread.start()
            try:
                with self.assertRaises(InstallerInterrupted):
                    commands.run(sys.executable, "-c", child, str(ready), str(saved))
                self.assertEqual(saved.read_text(), "partial state")
                with self.assertRaises(InstallerInterrupted):
                    commands.run(sys.executable, "-c", "raise RuntimeError('must not start')")
            finally:
                thread.join()
                signal.signal(signal.SIGINT, previous)


    def test_resume_rejects_truncated_state(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            validate_existing_state(directory)
            state = directory / "terraform.tfstate"
            state.write_text("")
            with self.assertRaisesRegex(ValueError, "Recover"):
                validate_existing_state(directory)
            state.write_text('{"version": 4, "resources": []}')
            validate_existing_state(directory)


    def test_AWS_manifest_validation(self):
        manifest = {'schema': 1, 'provider': 'aws', 'revision': 'a'*40, 'version': 'v1.0.0',
                    'archive_sha256': 'b'*64, 'controller_zip_sha256': 'c'*64, 'gateway_zip_sha256': 'd'*64,
                    'worker_bundle_sha256': 'e'*64, 'builder_startup_sha256': 'f'*64}
        validate_aws(manifest)
        manifest['gateway_zip_sha256'] = 'latest'
        with self.assertRaises(ValueError):
            validate_aws(manifest)


if __name__ == '__main__':
    unittest.main()
