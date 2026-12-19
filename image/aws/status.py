"""Scoped, short-lived S3 PUT URLs and bounded build-status observations."""
from datetime import datetime, timezone
import hashlib
import hmac
import json
from pathlib import Path
import re
import subprocess
from urllib.parse import quote, urlencode

from resources import absent


def _hmac(key, value):
    return hmac.digest(key, value.encode(), 'sha256')


def presign_put(credentials, region, bucket, key, now=None, expires=3600):
    """Sign a single S3 PutObject request using the publisher's AWS session."""
    now = now or datetime.now(timezone.utc)
    date = now.strftime('%Y%m%d')
    timestamp = now.strftime('%Y%m%dT%H%M%SZ')
    scope = f'{date}/{region}/s3/aws4_request'
    dns_suffix = 'amazonaws.com.cn' if region.startswith('cn-') else 'amazonaws.com'
    host = f's3.{region}.{dns_suffix}'
    path = quote(f'/{bucket}/{key}', safe='/~')
    query = {
        'X-Amz-Algorithm': 'AWS4-HMAC-SHA256',
        'X-Amz-Credential': f"{credentials['AccessKeyId']}/{scope}",
        'X-Amz-Date': timestamp,
        'X-Amz-Expires': str(expires),
        'X-Amz-SignedHeaders': 'host',
    }
    if credentials.get('SessionToken'):
        query['X-Amz-Security-Token'] = credentials['SessionToken']
    encoded = urlencode(sorted(query.items()), quote_via=quote, safe='~')
    canonical = '\n'.join(('PUT', path, encoded, f'host:{host}\n', 'host', 'UNSIGNED-PAYLOAD'))
    to_sign = '\n'.join(('AWS4-HMAC-SHA256', timestamp, scope, hashlib.sha256(canonical.encode()).hexdigest()))
    signing_key = _hmac(('AWS4' + credentials['SecretAccessKey']).encode(), date)
    for component in (region, 's3', 'aws4_request'):
        signing_key = _hmac(signing_key, component)
    signature = hmac.new(signing_key, to_sign.encode(), 'sha256').hexdigest()
    return f'https://{host}{path}?{encoded}&X-Amz-Signature={signature}'


def status_url(aws, bucket, key):
    # AWS CLI resolves environment, role, SSO, and credential_process profiles.
    # Keep the returned temporary credentials in memory only.
    credentials = aws.call('configure', 'export-credentials', '--format', 'process')
    return presign_put(credentials, aws.region, bucket, key)


def read_status(aws, account, bucket, key, path: Path, sha):
    try:
        aws.call('s3api', 'get-object', '--bucket', bucket, '--key', key,
                 '--expected-bucket-owner', account, str(path))
    except subprocess.CalledProcessError as exc:
        if any(absent(exc, code) for code in ('NoSuchKey', '404', 'SlowDown', 'ServiceUnavailable', 'InternalError')):
            return None
        raise
    if path.stat().st_size > 16384:
        raise RuntimeError('Image build status exceeds its allowed size')
    data = json.loads(path.read_bytes())
    if data.get('sha') != sha or data.get('state') not in ('progress', 'retrying', 'failed', 'success'):
        raise RuntimeError('Image build status does not match the current bundle')
    if not re.fullmatch(r'[a-z_]+', data.get('step', '')):
        raise RuntimeError('Image build status has an invalid step')
    if type(data.get('exit_code')) is not int or not 0 <= data['exit_code'] <= 255:
        raise RuntimeError('Image build status has an invalid exit code')
    diagnostics = data.get('diagnostics', [])
    if not isinstance(diagnostics, list) or any(not isinstance(line, str) for line in diagnostics):
        raise RuntimeError('Image build status diagnostics are invalid')
    data['diagnostics'] = [''.join(c for c in re.sub(r'https?://\S+', '<url>', line) if c.isprintable())[:200]
                           for line in diagnostics[-12:]]
    data = {key: data[key] for key in ('sha', 'step', 'state', 'exit_code', 'diagnostics') if key in data}
    return data
