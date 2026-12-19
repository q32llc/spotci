#!/usr/bin/env python3
"""Verify the signed immutable AWS worker image reference before deployment."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess

from build import AWS


def verify(path, key, fingerprint, account, region, revision):
    expected = Path(path) / 'ami-reference.json'
    signature = Path(path) / 'ami-reference.sig'
    public = subprocess.run(['openssl', 'pkey', '-pubin', '-in', str(key), '-outform', 'DER'],
                            check=True, capture_output=True).stdout
    if not re.fullmatch(r'[a-f0-9]{64}', fingerprint) or hashlib.sha256(public).hexdigest() != fingerprint:
        raise ValueError('Signing key fingerprint does not match')
    subprocess.run(['openssl', 'pkeyutl', '-verify', '-pubin', '-rawin', '-inkey', str(key),
                    '-in', str(expected), '-sigfile', str(signature)],
                   check=True, stdout=subprocess.DEVNULL)
    manifest = json.loads(expected.read_bytes())
    if (manifest['schema'] != 1 or manifest['provider'] != 'aws' or
            manifest['account_id'] != account or manifest['region'] != region or manifest['revision'] != revision):
        raise ValueError('AMI reference does not match the selected account, region and source revision')
    for field in ('image_id', 'base_image_id'):
        if not re.fullmatch(r'ami-[0-9a-f]+', manifest[field]):
            raise ValueError('Invalid immutable AMI reference')
    if not re.fullmatch(r'[a-f0-9]{64}', manifest['bundle_sha256']):
        raise ValueError('Invalid build bundle digest')
    if not re.fullmatch(r'[a-f0-9]{40}', revision) or not re.fullmatch(r'\d{12}', account):
        raise ValueError('Invalid revision or account ID')
    return manifest


def validate_image(aws, manifest):
    images = aws.call('ec2', 'describe-images', '--owners', manifest['account_id'],
                      '--image-ids', manifest['image_id'])['Images']
    if len(images) != 1:
        raise ValueError('Signed AMI is unavailable in the selected account and region')
    image = images[0]
    tags = {item['Key']: item['Value'] for item in image.get('Tags', [])}
    if (image['State'] != 'available' or image['Architecture'] != 'x86_64' or
            image['Public'] or tags.get('spotci-revision') != manifest['revision']):
        raise ValueError('Signed AMI does not match its published revision and private image properties')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('bundle', 'public-key', 'fingerprint', 'account', 'region', 'revision'):
        parser.add_argument('--' + name, required=True)
    parser.add_argument('--offline', action='store_true', help='Verify the signed reference only')
    args = parser.parse_args()
    manifest = verify(args.bundle, args.public_key, args.fingerprint, args.account, args.region, args.revision)
    if not args.offline:
        aws = AWS(args.region)
        if aws.call('sts', 'get-caller-identity')['Account'] != args.account:
            raise ValueError('AWS credentials do not match the selected account')
        validate_image(aws, manifest)
    print(manifest['image_id'])


if __name__ == '__main__':
    main()
