import argparse
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from aws_install import bind_installation, load_config, put_secret, Terraform, verify_controller_adoption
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
