"""Durable local image-build intent and cleanup evidence."""
import json
import os
from pathlib import Path
import re
import tempfile
import uuid


class Journal:
    def __init__(self, directory: Path, target, resume):
        self.path = directory / 'build-state.json'
        if self.path.exists():
            if not resume:
                raise ValueError('Existing build; pass --resume to recover it')
            self.data = json.loads(self.path.read_text())
            if self.data['target'] != target or not re.fullmatch(r'[a-f0-9]{32}', self.data['token']):
                raise ValueError('Build journal does not match the selected account, region, revision or resources')
        else:
            if resume:
                raise ValueError('No build journal to resume')
            self.data = {'target': target}
            self.reset()

    def reset(self):
        self.data.update(token=uuid.uuid4().hex, network=False, bucket=False, uploaded=False,
                         launched=False, imaging=False, signed=False, cleaned=False, discarded=False, status=False)
        self.data.pop('version', None)
        self.save()

    @property
    def token(self):
        return self.data['token']

    def mark(self, **updates):
        self.data.update(updates)
        self.save()

    def save(self):
        fd, name = tempfile.mkstemp(prefix='.build-state-', dir=self.path.parent)
        try:
            with os.fdopen(fd, 'w') as stream:
                json.dump(self.data, stream, indent=2, sort_keys=True)
                stream.write('\n')
                stream.flush()
                os.fsync(stream.fileno())
            os.replace(name, self.path)
            directory_fd = os.open(self.path.parent, os.O_RDONLY)
            try:
                os.fsync(directory_fd)
            finally:
                os.close(directory_fd)
        finally:
            if os.path.exists(name):
                os.unlink(name)
