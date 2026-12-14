# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

import hashlib
import json
import os
import subprocess
from datetime import date, datetime, timezone
from pathlib import Path


def cache_config(go_env: dict, build_inputs: str, image: str, day: date) -> dict:
    """Refresh at most weekly, allowing reuse of older compatible snapshots."""
    path = go_env['GOCACHE']
    if not Path(path).is_absolute() or '\n' in path or '\r' in path:
        raise ValueError('GOCACHE must be an absolute single-line path')
    if not build_inputs:
        raise ValueError('missing build inputs hash')

    inputs = {
        'go': {k: v for k, v in go_env.items() if k != 'GOCACHE'},
        'image': image,
        'build_inputs': build_inputs,
    }
    fingerprint = hashlib.sha256(json.dumps(inputs, sort_keys=True).encode()).hexdigest()
    prefix = f'jaeger-e2e-go-cover-v1-{fingerprint}-'
    year, week, _ = day.isocalendar()
    return {'path': path, 'prefix': prefix, 'key': f'{prefix}{year}-W{week:02d}'}


def main():
    go_env = json.loads(subprocess.check_output([
        'go', 'env', '-json', 'GOCACHE', 'GOVERSION', 'GOOS', 'GOARCH', 'GOAMD64',
        'CGO_ENABLED', 'GOFLAGS', 'CC',
    ], text=True))
    image = f"{os.environ.get('ImageOS', '')}/{os.environ.get('ImageVersion', '')}"
    config = cache_config(go_env, os.environ['BUILD_INPUTS'], image, datetime.now(timezone.utc).date())
    with open(os.environ['GITHUB_OUTPUT'], 'a') as output:
        for key, value in config.items():
            print(f'{key}={value}', file=output)


if __name__ == '__main__':
    main()
