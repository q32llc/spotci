"""Temporary AWS image-builder networking and storage."""
from dataclasses import dataclass
import subprocess
import time


def ownership_filter(token):
    return 'Name=tag:spotci-build,Values=' + token


def tags(resource, token):
    return f'ResourceType={resource},Tags=[{{Key=spotci-build,Value={token}}}]'


def absent(exc, code):
    return isinstance(exc, subprocess.CalledProcessError) and code in (exc.stderr or '')


@dataclass
class BuilderResources:
    aws: object
    account: str
    token: str

    @property
    def bucket_name(self):
        return f'spotci-build-{self.account}-{self.token}'

    def validate_network(self, subnet_id, group_id):
        subnet = self.aws.call('ec2', 'describe-subnets', '--subnet-ids', subnet_id)['Subnets'][0]
        group = self.aws.call('ec2', 'describe-security-groups', '--group-ids', group_id)['SecurityGroups'][0]
        if (subnet['OwnerId'] != self.account or group['OwnerId'] != self.account or
                subnet['VpcId'] != group['VpcId'] or group['IpPermissions']):
            raise ValueError('Builder requires a customer-owned subnet and an ingress-free security group in its VPC')

    def create_network(self):
        aws, token = self.aws, self.token
        vpc = aws.call('ec2', 'create-vpc', '--cidr-block', '10.249.0.0/24',
                       '--tag-specifications', tags('vpc', token))['Vpc']['VpcId']
        aws.call('ec2', 'wait', 'vpc-available', '--vpc-ids', vpc)
        aws.call('ec2', 'modify-vpc-attribute', '--vpc-id', vpc, '--enable-dns-support', 'Value=true')
        zones = aws.call('ec2', 'describe-availability-zones',
                         '--filters', 'Name=state,Values=available', 'Name=zone-type,Values=availability-zone')['AvailabilityZones']
        offerings = aws.call('ec2', 'describe-instance-type-offerings', '--location-type', 'availability-zone',
                             '--filters', 'Name=instance-type,Values=m6i.large')['InstanceTypeOfferings']
        eligible = {o['Location'] for o in offerings}.intersection(z['ZoneName'] for z in zones)
        if not eligible:
            raise ValueError('No eligible availability zone for the image builder')
        gateway = aws.call('ec2', 'create-internet-gateway',
                           '--tag-specifications', tags('internet-gateway', token))['InternetGateway']['InternetGatewayId']
        aws.call('ec2', 'attach-internet-gateway', '--internet-gateway-id', gateway, '--vpc-id', vpc)
        subnet = aws.call('ec2', 'create-subnet', '--vpc-id', vpc, '--cidr-block', '10.249.0.0/24',
                          '--availability-zone', sorted(eligible)[0],
                          '--tag-specifications', tags('subnet', token))['Subnet']['SubnetId']
        aws.call('ec2', 'wait', 'subnet-available', '--subnet-ids', subnet)
        table = aws.call('ec2', 'create-route-table', '--vpc-id', vpc,
                         '--tag-specifications', tags('route-table', token))['RouteTable']['RouteTableId']
        aws.call('ec2', 'create-route', '--route-table-id', table, '--destination-cidr-block', '0.0.0.0/0',
                 '--gateway-id', gateway)
        aws.call('ec2', 'associate-route-table', '--route-table-id', table, '--subnet-id', subnet)
        group = aws.call('ec2', 'create-security-group', '--vpc-id', vpc, '--group-name', 'spotci-builder-'+token,
                         '--description', 'SpotCI temporary outbound-only image builder',
                         '--tag-specifications', tags('security-group', token))['GroupId']
        return subnet, group

    def check_bucket_absent(self):
        try:
            self.aws.call('s3api', 'head-bucket', '--bucket', self.bucket_name,
                          '--expected-bucket-owner', self.account)
        except subprocess.CalledProcessError as exc:
            if absent(exc, '404') or absent(exc, 'NoSuchBucket'):
                return
            raise
        raise ValueError('Temporary builder bucket unexpectedly exists')

    def create_bucket(self):
        aws, bucket = self.aws, self.bucket_name
        options = ['s3api', 'create-bucket', '--bucket', bucket]
        if aws.region != 'us-east-1':
            options += ['--create-bucket-configuration', 'LocationConstraint=' + aws.region]
        aws.call(*options)
        common = ['--bucket', bucket, '--expected-bucket-owner', self.account]
        aws.call('s3api', 'put-bucket-tagging', *common,
                 '--tagging', f'TagSet=[{{Key=spotci-build,Value={self.token}}}]')
        aws.call('s3api', 'put-public-access-block', *common,
                 '--public-access-block-configuration',
                 'BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true')
        aws.call('s3api', 'put-bucket-encryption', *common,
                 '--server-side-encryption-configuration',
                 '{"Rules":[{"ApplyServerSideEncryptionByDefault":{"SSEAlgorithm":"AES256"}}]}')
        return bucket

    def cleanup_bucket(self):
        # Creation uses an availability-checked, random name. Account ownership
        # is checked again for every operation, including ambiguous create responses.
        aws, bucket = self.aws, self.bucket_name
        common = ['--bucket', bucket, '--expected-bucket-owner', self.account]
        try:
            aws.call('s3api', 'head-bucket', *common)
        except subprocess.CalledProcessError as exc:
            if absent(exc, '404') or absent(exc, 'NoSuchBucket'):
                return
            raise
        try:
            tagset = aws.call('s3api', 'get-bucket-tagging', *common)['TagSet']
        except subprocess.CalledProcessError as exc:
            if not absent(exc, 'NoSuchTagSet'):
                raise
        else:
            owner = {tag['Key']: tag['Value'] for tag in tagset}
            if owner.get('spotci-build') != self.token:
                raise ValueError('Temporary builder bucket ownership tag does not match')
        # Only the unique bundle is written. Never empty an unexpectedly used bucket.
        aws.call('s3api', 'delete-bucket', *common)

    def cleanup_network(self):
        aws, token = self.aws, self.token
        marker = ownership_filter(token)
        vpcs = aws.call('ec2', 'describe-vpcs', '--filters', marker)['Vpcs']
        vpc_ids = {v['VpcId'] for v in vpcs if v.get('OwnerId') == self.account}
        if len(vpc_ids) != len(vpcs):
            raise ValueError('Temporary builder VPC ownership does not match')
        for vpc in vpc_ids:
            filters = ['--filters', marker, 'Name=vpc-id,Values=' + vpc]
            tables = aws.call('ec2', 'describe-route-tables', *filters)['RouteTables']
            for table in tables:
                for association in table['Associations']:
                    if not association['Main']:
                        self.delete_dependency('disassociate-route-table', '--association-id', association['RouteTableAssociationId'])
                self.delete_dependency('delete-route-table', '--route-table-id', table['RouteTableId'])
            for subnet in aws.call('ec2', 'describe-subnets', *filters)['Subnets']:
                self.delete_dependency('delete-subnet', '--subnet-id', subnet['SubnetId'])
            for group in aws.call('ec2', 'describe-security-groups', *filters)['SecurityGroups']:
                self.delete_dependency('delete-security-group', '--group-id', group['GroupId'])
        # Gateways might have been created without an attachment when a call failed.
        gateways = aws.call('ec2', 'describe-internet-gateways', '--filters', marker)['InternetGateways']
        for gateway in gateways:
            if gateway.get('OwnerId') != self.account:
                raise ValueError('Temporary builder gateway ownership does not match')
            for attachment in gateway['Attachments']:
                if attachment['VpcId'] not in vpc_ids:
                    raise ValueError('Temporary gateway is attached to an unrelated VPC')
                self.delete_dependency('detach-internet-gateway', '--internet-gateway-id',
                                       gateway['InternetGatewayId'], '--vpc-id', attachment['VpcId'])
            self.delete_dependency('delete-internet-gateway', '--internet-gateway-id', gateway['InternetGatewayId'])
        for vpc in vpc_ids:
            self.delete_dependency('delete-vpc', '--vpc-id', vpc)

    def delete_dependency(self, operation, *args):
        deadline = time.monotonic() + 90
        while True:
            try:
                return self.aws.call('ec2', operation, *args)
            except subprocess.CalledProcessError as exc:
                if any(absent(exc, code) for code in ('InvalidSubnetID.NotFound', 'InvalidGroup.NotFound',
                        'InvalidVpcID.NotFound', 'InvalidRouteTableID.NotFound', 'InvalidAssociationID.NotFound',
                        'InvalidInternetGatewayID.NotFound', 'Gateway.NotAttached', 'InvalidSnapshot.NotFound')):
                    return
                if not any(absent(exc, code) for code in ('DependencyViolation', 'InvalidSnapshot.InUse')) or time.monotonic() >= deadline:
                    raise
                time.sleep(3)
