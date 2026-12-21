#!/usr/bin/env python3
# Copyright 2026.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Check that a new Helm repository index only adds one chart version.

Usage: check-helm-index.py OLD NEW CHART VERSION

OLD is the index.yaml the repository serves now (an empty or missing file
for a new repository), NEW the index.yaml about to be published. The check
passes when NEW holds every entry of OLD unchanged (same fields and values,
including its digest, urls and created time), plus exactly one new entry,
CHART at VERSION, and nothing else. It fails when VERSION is already in OLD:
a published chart version is never replaced.

The release workflow runs it before it pushes the gh-pages branch, so that
publishing a chart (a prerelease in particular) cannot change or drop a
stable entry. Exit status 0 when the check passes, 1 when it fails, 2 on a
usage error. Needs PyYAML, or the yq command (mikefarah yq v4) on PATH.
"""

import json
import os
import shutil
import subprocess
import sys


def load(path):
    """Return the parsed index at path ({} for a missing or empty file)."""
    if not os.path.exists(path) or os.path.getsize(path) == 0:
        return {}
    try:
        import yaml  # noqa: PLC0415 (optional dependency)
    except ImportError:
        yaml = None
    if yaml is not None:
        with open(path, encoding="utf-8") as f:
            data = yaml.safe_load(f)
    else:
        yq = shutil.which("yq")
        if yq is None:
            sys.exit("check-helm-index: needs PyYAML or yq to read " + path)
        out = subprocess.run([yq, "-o=json", ".", path], check=True, capture_output=True, text=True)
        data = json.loads(out.stdout)
    if data is None:
        return {}
    if not isinstance(data, dict):
        sys.exit(f"check-helm-index: {path}: not a Helm repository index")
    return data


def versions(index, path):
    """Map (chart, version) to its entry, refusing duplicates."""
    entries = index.get("entries") or {}
    if not isinstance(entries, dict):
        sys.exit(f"check-helm-index: {path}: entries is not a map")
    result = {}
    for chart, items in entries.items():
        for item in items or []:
            key = (chart, str(item.get("version")))
            if key in result:
                sys.exit(f"check-helm-index: {path}: {chart} {key[1]} is listed twice")
            result[key] = item
    return result


def main(argv):
    if len(argv) != 5:
        print(__doc__.split("\n\n")[1], file=sys.stderr)
        return 2
    old_path, new_path, chart, version = argv[1:]
    old = versions(load(old_path), old_path)
    new = versions(load(new_path), new_path)
    errors = []
    added = (chart, version)
    if added in old:
        errors.append(f"{chart} {version} is already published; a chart version is never replaced")
    for key, entry in old.items():
        if key not in new:
            errors.append(f"{key[0]} {key[1]} was dropped from the index")
        elif new[key] != entry:
            changed = sorted(k for k in set(entry) | set(new[key]) if entry.get(k) != new[key].get(k))
            errors.append(f"{key[0]} {key[1]} changed: {', '.join(changed)}")
    extra = sorted(set(new) - set(old) - {added})
    for key in extra:
        errors.append(f"{key[0]} {key[1]} is new but is not the chart being published")
    if added not in new:
        errors.append(f"{chart} {version} is not in the new index")
    for e in errors:
        print("check-helm-index: " + e, file=sys.stderr)
    if errors:
        return 1
    print(f"check-helm-index: ok, {len(old)} entries unchanged, {chart} {version} added")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
