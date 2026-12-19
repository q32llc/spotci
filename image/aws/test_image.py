import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch
from contextlib import redirect_stderr
import io
import tarfile
from argparse import Namespace
from datetime import datetime, timezone

from build import validate_base, cleanup_instance, cleanup_bundle, cleanup_build, released_bundle, wait_for_builder, make_userdata, create_image, wait_for_image
from journal import Journal
from resources import BuilderResources
from status import presign_put
from verify import verify, validate_image


class ImageTests(unittest.TestCase):
    def test_image_wait_survives_default_cli_timeout_and_transient_reads(self):
        aws = Mock()
        image = {'ImageId': 'ami-abc', 'State': 'pending',
                 'Tags': [{'Key': 'spotci-build', 'Value': 'token'}, {'Key': 'spotci-revision', 'Value': 'revision'}]}
        aws.call.side_effect = [{'ImageId': 'ami-abc'},
                                subprocess.CalledProcessError(1, 'aws', stderr='InvalidAMIID.NotFound'),
                                {'Images': []},
                                subprocess.CalledProcessError(1, 'aws', stderr='RequestLimitExceeded'),
                                *[{'Images': [image]} for _ in range(45)],
                                {'Images': [dict(image, State='available')]}]
        clock = [0]
        with patch('build.time.monotonic', side_effect=lambda: clock[0]), patch('build.time.sleep', side_effect=lambda n: clock.__setitem__(0, clock[0]+n)):
            self.assertEqual(create_image(aws, 'i-abc', 'token', 'revision'), 'ami-abc')
        self.assertGreater(clock[0], 600)
        self.assertEqual(sum(c.args[1] == 'create-image' for c in aws.call.call_args_list), 1)
        self.assertTrue(all(c.args[1] == 'describe-images' for c in aws.call.call_args_list[1:]))

    def test_image_wait_rejects_terminal_state_and_wrong_ownership(self):
        aws = Mock()
        image = {'ImageId': 'ami-abc', 'State': 'failed', 'StateReason': {'Code': 'SnapshotFailed'}}
        aws.call.return_value = {'Images': [image]}
        with self.assertRaisesRegex(RuntimeError, r'terminal state failed \(SnapshotFailed\)'):
            wait_for_image(aws, 'ami-abc', 'token', 'revision')
        image.update(State='available', Tags=[{'Key': 'spotci-build', 'Value': 'another-token'}])
        with self.assertRaisesRegex(RuntimeError, 'ownership tags'):
            wait_for_image(aws, 'ami-abc', 'token', 'revision')
        aws.call.side_effect = subprocess.CalledProcessError(1, 'aws', stderr='UnauthorizedOperation')
        with self.assertRaises(subprocess.CalledProcessError):
            wait_for_image(aws, 'ami-abc', 'token', 'revision')

    def test_durable_progress_wins_over_stale_console(self):
        aws = Mock()
        aws.call.side_effect = ['running', 'SPOTCI_IMAGE_BUILD_STEP apt_update', 'stopped']
        observe = Mock(side_effect=[{'step': 'provision_runner', 'state': 'progress'},
                                    {'step': 'synchronize', 'state': 'success'}])
        output = io.StringIO()
        with patch('build.time.sleep'), redirect_stderr(output):
            wait_for_builder(aws, 'i-abc', 'sha', observe)
        self.assertIn('provision_runner', output.getvalue())
        self.assertNotIn('apt_update', output.getvalue())

    def test_put_presign_matches_aws_sdk(self):
        # Fixed fixture cross-checked with the AWS SDK v2 PresignHTTP signer.
        url = presign_put({'AccessKeyId': 'EXAMPLE', 'SecretAccessKey': 'fake-secret',
                           'SessionToken': 'fake/session+token'},
                          'us-east-1', 'example', 'status.json',
                          datetime(2026, 12, 19, tzinfo=timezone.utc))
        self.assertIn('X-Amz-Security-Token=fake%2Fsession%2Btoken', url)
        self.assertTrue(url.endswith('X-Amz-Signature=84ca1f0d5cda31403df00d141546d6ffbb1026385b3f2b0eacfa82458fd04f31'))
        self.assertNotIn('fake-secret', url)

    def test_detached_userdata_and_durable_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            startup = Path(__file__).with_name('builder-startup.sh')
            userdata = path / 'userdata.sh'
            userdata.write_text(make_userdata(startup, 'https://example.com/bundle', 'sha',
                                               'https://example.com/status?token=fixture'))
            subprocess.run(['bash', '-n', str(userdata)], check=True)
            self.assertIn('systemd-run --unit=spotci-image-builder', userdata.read_text())
            self.assertNotIn('exec 3>/dev/ttyS0', userdata.read_text())
        aws = Mock()
        aws.call.side_effect = ['running']
        status = {'step': 'apt_update', 'state': 'failed', 'exit_code': 100,
                  'diagnostics': ['apt failed https://example.com/?signature=fixture']}
        with self.assertRaises(RuntimeError) as failure:
            wait_for_builder(aws, 'i-abc', 'sha', lambda: status)
        self.assertIn('apt_update (exit 100)', str(failure.exception))
        self.assertNotIn('signature=fixture', str(failure.exception))

    def test_terminal_builder_failure_and_redacted_step(self):
        aws = Mock()
        aws.call.side_effect = ['running', 'SPOTCI_IMAGE_BUILD_STEP apt_update\n'
                                'SPOTCI_IMAGE_BUILD_FAILED step=apt_update status=100\n'
                                'SPOTCI_IMAGE_BUILD_ERROR E: failed https://example.com/?signature=secret']
        with self.assertRaises(RuntimeError) as caught:
            wait_for_builder(aws, 'i-abc', 'abc')
        self.assertIn('apt_update (exit 100)', str(caught.exception))
        self.assertIn('<url>', str(caught.exception))
        self.assertNotIn('signature=secret', str(caught.exception))
        aws.call.side_effect = ['running', 'cloud-init: Failed to run module scripts_user']
        with self.assertRaisesRegex(RuntimeError, 'cloud-init user script failed'):
            wait_for_builder(aws, 'i-abc', 'abc')
        aws.call.side_effect = ['stopped', 'SPOTCI_IMAGE_BUILD_SUCCESS abc']
        wait_for_builder(aws, 'i-abc', 'abc')

    def test_resume_target_and_owned_cleanup(self):
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            target = {'account': '123456789012', 'region': 'us-east-1'}
            journal = Journal(directory, target, False)
            token = journal.token
            journal.mark(network=True, bucket=True)
            reopened = Journal(directory, target, True)
            self.assertEqual(reopened.token, token)
            with self.assertRaises(ValueError):
                Journal(directory, dict(target, region='us-west-2'), True)
            aws = Mock()
            aws.call.side_effect = [
                '', {'TagSet': [{'Key': 'spotci-build', 'Value': token}]}, '',
                {'Vpcs': []}, {'InternetGateways': []},
            ]
            cleanup_build(aws, Namespace(account=target['account'], bucket=None), reopened)
            self.assertTrue(reopened.data['cleaned'])
            self.assertFalse(reopened.data['network'])
            self.assertFalse(reopened.data['bucket'])
            self.assertIn('--expected-bucket-owner', aws.call.call_args_list[2].args)
            reopened.reset()
            self.assertNotEqual(reopened.token, token)

    def test_builder_network_lifecycle(self):
        aws = Mock()
        network = BuilderResources(aws, '123456789012', 'test-token')
        aws.call.side_effect = [
            {'Vpc': {'VpcId': 'vpc-id'}}, {}, {},
            {'AvailabilityZones': [{'ZoneName': 'us-east-1a'}]},
            {'InstanceTypeOfferings': [{'Location': 'us-east-1a'}]},
            {'InternetGateway': {'InternetGatewayId': 'igw-id'}}, {},
            {'Subnet': {'SubnetId': 'subnet-id'}}, {},
            {'RouteTable': {'RouteTableId': 'rtb-id'}}, {}, {},
            {'GroupId': 'sg-id'},
        ]
        self.assertEqual(network.create_network(), ('subnet-id', 'sg-id'))
        create_calls = [c.args for c in aws.call.call_args_list if c.args[1].startswith('create-') and c.args[1] != 'create-route']
        self.assertTrue(all('--tag-specifications' in c for c in create_calls))
        aws.reset_mock()
        aws.call.side_effect = [
            {'Vpcs': [{'VpcId': 'vpc-id', 'OwnerId': network.account}]},
            {'RouteTables': [{'RouteTableId': 'rtb-id', 'Associations': [{'Main': False, 'RouteTableAssociationId': 'assoc-id'}]}]},
            {}, {}, {'Subnets': [{'SubnetId': 'subnet-id'}]}, {},
            {'SecurityGroups': [{'GroupId': 'sg-id'}]}, {},
            {'InternetGateways': [{'InternetGatewayId': 'igw-id', 'OwnerId': network.account, 'Attachments': [{'VpcId': 'vpc-id'}]}]},
            {}, {}, {},
        ]
        network.cleanup_network()
        operations = [call.args[1] for call in aws.call.call_args_list]
        self.assertLess(operations.index('delete-subnet'), operations.index('delete-vpc'))
        self.assertLess(operations.index('detach-internet-gateway'), operations.index('delete-internet-gateway'))
        self.assertEqual(operations[-1], 'delete-vpc')
        aws.call.side_effect = [
            {'Vpcs': [{'VpcId': 'unrelated', 'OwnerId': '999999999999'}]},
        ]
        with self.assertRaises(ValueError):
            network.cleanup_network()

    def test_released_worker_payload_signature_and_digest(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            private, public = path / 'private.pem', path / 'public.pem'
            subprocess.run(['openssl', 'genpkey', '-algorithm', 'ED25519', '-out', str(private)], check=True)
            subprocess.run(['openssl', 'pkey', '-in', str(private), '-pubout', '-out', str(public)], check=True)
            fingerprint = hashlib.sha256(subprocess.check_output(
                ['openssl', 'pkey', '-pubin', '-in', str(public), '-outform', 'DER'])).hexdigest()
            source = path / 'payload/image/aws'
            source.mkdir(parents=True)
            worker_bundle, startup = source / 'worker-bundle.tar.gz', source / 'builder-startup.sh'
            worker_bundle.write_bytes(b'worker')
            startup.write_bytes(b'#!/bin/bash\n')
            bundle = path / 'release'
            bundle.mkdir()
            archive = bundle / 'spotci.tar.gz'
            with tarfile.open(archive, 'w:gz') as tar:
                for file in (worker_bundle, startup):
                    tar.add(file, arcname=file.relative_to(path / 'payload'))
            manifest = {'schema': 1, 'provider': 'aws', 'revision': 'a'*40, 'version': 'v1.0.0',
                        'controller_zip_sha256': 'b'*64, 'gateway_zip_sha256': 'c'*64,
                        'archive_sha256': hashlib.sha256(archive.read_bytes()).hexdigest(),
                        'worker_bundle_sha256': hashlib.sha256(worker_bundle.read_bytes()).hexdigest(),
                        'builder_startup_sha256': hashlib.sha256(startup.read_bytes()).hexdigest()}
            ref = bundle / 'manifest.json'
            ref.write_text(json.dumps(manifest))
            subprocess.run(['openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', str(private),
                            '-in', str(ref), '-out', str(bundle / 'manifest.sig')], check=True)
            args = Namespace(release_bundle=str(bundle), release_public_key=str(public), release_fingerprint=fingerprint)
            extract = path / 'verified'
            extract.mkdir()
            revision, worker, script = released_bundle(args, extract)
            self.assertEqual(revision, manifest['revision'])
            self.assertEqual(worker.read_bytes(), b'worker')
            self.assertEqual(script.read_bytes(), b'#!/bin/bash\n')
            manifest['worker_bundle_sha256'] = 'd'*64
            ref.write_text(json.dumps(manifest))
            subprocess.run(['openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', str(private),
                            '-in', str(ref), '-out', str(bundle / 'manifest.sig')], check=True)
            invalid = path / 'invalid'
            invalid.mkdir()
            with self.assertRaises(ValueError):
                released_bundle(args, invalid)
    def test_base_owner_and_architecture(self):
        aws = Mock()
        image = {'Architecture': 'x86_64', 'RootDeviceType': 'ebs',
                 'State': 'available', 'Name': 'ubuntu-noble-24.04-amd64-server-test',
                 'RootDeviceName': '/dev/sda1'}
        aws.call.return_value = {'Images': [image]}
        self.assertEqual(validate_base(aws, 'ami-abc'), '/dev/sda1')
        image['Architecture'] = 'arm64'
        with self.assertRaises(ValueError):
            validate_base(aws, 'ami-abc')

    def test_cleanup_reconciles_builder_and_exact_bundle(self):
        aws = Mock()
        aws.call.side_effect = [
            {'Reservations': [{'Instances': [{'InstanceId': 'i-abc'}]}]}, {}, {},
            {'Versions': [{'Key': 'unique', 'VersionId': 'v1'}, {'Key': 'unique-other', 'VersionId': 'v2'}]}, {},
        ]
        cleanup_instance(aws, 'token')
        cleanup_bundle(aws, '123456789012', 'bucket', 'unique', None)
        calls = aws.call.call_args_list
        self.assertIn('Name=client-token,Values=token', calls[0].args)
        self.assertIn('Name=tag:spotci-build,Values=token', calls[0].args)
        self.assertEqual(calls[1].args, ('ec2', 'terminate-instances', '--instance-ids', 'i-abc'))
        self.assertEqual(calls[-1].args[-2:], ('--version-id', 'v1'))

    def test_signed_reference_and_image_properties(self):
        manifest = {'schema': 1, 'provider': 'aws', 'account_id': '123456789012',
                    'region': 'us-east-1', 'image_id': 'ami-abc', 'base_image_id': 'ami-def',
                    'revision': 'a' * 40, 'bundle_sha256': 'b' * 64}
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp)
            private = path / 'private.pem'
            public = path / 'public.pem'
            ref = path / 'ami-reference.json'
            signature = path / 'ami-reference.sig'
            subprocess.run(['openssl', 'genpkey', '-algorithm', 'ED25519', '-out', str(private)], check=True)
            subprocess.run(['openssl', 'pkey', '-in', str(private), '-pubout', '-out', str(public)], check=True)
            key_hash = hashlib.sha256(subprocess.check_output(
                ['openssl', 'pkey', '-pubin', '-in', str(public), '-outform', 'DER'])).hexdigest()
            ref.write_text(json.dumps(manifest))
            subprocess.run(['openssl', 'pkeyutl', '-sign', '-rawin', '-inkey', str(private),
                            '-in', str(ref), '-out', str(signature)], check=True)
            result = verify(path, public, key_hash, manifest['account_id'], manifest['region'], manifest['revision'])
            self.assertEqual(result, manifest)
            with self.assertRaises(ValueError):
                verify(path, public, key_hash, manifest['account_id'], 'us-west-2', manifest['revision'])
            aws = Mock()
            ami = {'State': 'available', 'Architecture': 'x86_64', 'Public': False,
                   'Tags': [{'Key': 'spotci-revision', 'Value': manifest['revision']}]}
            aws.call.return_value = {'Images': [ami]}
            validate_image(aws, manifest)
            ami['Public'] = True
            with self.assertRaises(ValueError):
                validate_image(aws, manifest)
            manifest['image_id'] = 'ami-deadbeef'
            ref.write_text(json.dumps(manifest))
            with self.assertRaises(subprocess.CalledProcessError):
                verify(path, public, key_hash, manifest['account_id'], manifest['region'], manifest['revision'])


if __name__ == '__main__':
    unittest.main()
