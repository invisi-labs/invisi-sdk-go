#!/usr/bin/env python3
"""Ensure release checksum hashing rejects ZIPs from another release."""
import importlib.util
from pathlib import Path
import tempfile
import unittest
import zipfile

spec = importlib.util.spec_from_file_location('module_zip_hash', Path(__file__).with_name('module-zip-hash.py'))
helper = importlib.util.module_from_spec(spec)
spec.loader.exec_module(helper)


class ZipVersionTests(unittest.TestCase):
    def test_wrong_release_prefix_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'module.zip'
            with zipfile.ZipFile(path, 'w') as archive:
                archive.writestr('example.com/module@v1.3.10/go.mod', 'module example.com/module\n')
            with self.assertRaisesRegex(ValueError, 'prefix'):
                helper.module_zip_hash(path, 'example.com/module', 'v1.3.11')
            self.assertTrue(helper.module_zip_hash(path, 'example.com/module', 'v1.3.10').startswith('h1:'))


if __name__ == '__main__':
    unittest.main()
