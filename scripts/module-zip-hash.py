#!/usr/bin/env python3
"""Hash a Go module ZIP, rejecting an unexpected module/version prefix."""
import argparse
import base64
import hashlib
import zipfile


def module_zip_hash(path, module, version):
    prefix = module + '@' + version + '/'
    with zipfile.ZipFile(path) as archive:
        names = archive.namelist()
        if not names or len(names) != len(set(names)):
            raise ValueError('Module ZIP must contain unique files')
        if any(not name.startswith(prefix) for name in names):
            raise ValueError('Module ZIP prefix must match ' + prefix)
        digest = hashlib.sha256()
        for name in sorted(names):
            if '\n' in name:
                raise ValueError('Module ZIP filename contains newline')
            value = hashlib.sha256(archive.read(name)).hexdigest()
            digest.update((value + '  ' + name + '\n').encode())
    return 'h1:' + base64.b64encode(digest.digest()).decode()


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('module')
    parser.add_argument('version')
    parser.add_argument('zip')
    args = parser.parse_args()
    print(module_zip_hash(args.zip, args.module, args.version))
