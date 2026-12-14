# Copyright (c) 2026 The Jaeger Authors.
# SPDX-License-Identifier: Apache-2.0

import json
import os
import tempfile
import unittest
from datetime import date
from pathlib import Path
from unittest.mock import patch

from go_coverage_cache import cache_config, main


GO_ENV = {
    'GOCACHE': '/home/runner/.cache/go-build',
    'GOVERSION': 'go1.27.4',
    'GOOS': 'linux',
    'GOARCH': 'amd64',
    'GOAMD64': 'v1',
    'CGO_ENABLED': '1',
    'GOFLAGS': '',
    'CC': 'gcc',
}
DAY = date(2026, 12, 14)
IMAGE = 'ubuntu26/20261129.15'


class TestCoverageCacheConfig(unittest.TestCase):
    def test_weekly_keys_keep_the_compatible_prefix(self):
        monday = cache_config(GO_ENV, 'build-inputs', IMAGE, DAY)
        sunday = cache_config(GO_ENV, 'build-inputs', IMAGE, date(2026, 12, 20))
        next_week = cache_config(GO_ENV, 'build-inputs', IMAGE, date(2026, 12, 21))
        self.assertEqual(monday, sunday)
        self.assertEqual(monday['key'], monday['prefix'] + '2026-W51')
        self.assertEqual(next_week['key'], monday['prefix'] + '2026-W52')

    def test_week_year_rollover_uses_iso_year(self):
        config = cache_config(GO_ENV, 'build-inputs', IMAGE, date(2027, 1, 1))
        self.assertTrue(config['key'].endswith('2026-W53'))

    def test_incompatible_builds_cannot_prefix_match(self):
        base = cache_config(GO_ENV, 'build-inputs', IMAGE, DAY)
        for name, value in (
            ('GOVERSION', 'go1.27.5'), ('GOARCH', 'arm64'), ('GOAMD64', 'v3'),
            ('GOOS', 'darwin'), ('CGO_ENABLED', '0'), ('CC', 'clang'),
            ('GOFLAGS', '-race'),
        ):
            with self.subTest(name=name):
                other = cache_config({**GO_ENV, name: value}, 'build-inputs', IMAGE, DAY)
                self.assertNotEqual(base['prefix'], other['prefix'])
        for build_inputs, image in [('updated-inputs', IMAGE), ('build-inputs', 'ubuntu26/new')]:
            with self.subTest(build_inputs=build_inputs, image=image):
                self.assertNotEqual(base['prefix'], cache_config(GO_ENV, build_inputs, image, DAY)['prefix'])

    def test_invalid_path_or_missing_inputs_cannot_configure_a_cache(self):
        for path in ('off', '', '/cache\ninjected=value', '/cache\rinjected=value'):
            with self.subTest(path=path), self.assertRaisesRegex(ValueError, 'GOCACHE'):
                cache_config({**GO_ENV, 'GOCACHE': path}, 'build-inputs', IMAGE, DAY)
        with self.assertRaisesRegex(ValueError, 'missing build inputs'):
            cache_config(GO_ENV, '', IMAGE, DAY)

    def test_emits_github_outputs_to_the_step_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'outputs'
            path.write_text('other=value\n')
            env = {
                'GITHUB_OUTPUT': str(path), 'BUILD_INPUTS': 'build-inputs',
                'ImageOS': 'ubuntu26', 'ImageVersion': '20261129.15',
            }
            with patch.dict(os.environ, env), patch(
                'go_coverage_cache.subprocess.check_output', return_value=json.dumps(GO_ENV)
            ) as go:
                main()
            self.assertIn('GOCACHE', go.call_args.args[0])
            outputs = dict(line.split('=', 1) for line in path.read_text().splitlines())
            self.assertEqual(outputs['other'], 'value')
            self.assertEqual(outputs['path'], GO_ENV['GOCACHE'])
            self.assertEqual(outputs['prefix'], cache_config(GO_ENV, 'build-inputs', IMAGE, DAY)['prefix'])
            self.assertTrue(outputs['key'].startswith(outputs['prefix']))


if __name__ == '__main__':
    unittest.main()
