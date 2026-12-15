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

"""Check the links between Markdown files of this repository.

Usage: hack/check-doc-links.py FILE_OR_DIR...

For every inline link and reference definition in the given Markdown files
(directories are searched for *.md), checks that a relative target exists in
the repository and, when the link has a #fragment and the target is a
Markdown file, that the file has a heading with that GitHub anchor. External
links (http, https, mailto) are not fetched. Links inside fenced code blocks
and inline code are ignored. Exits 1 when a link is broken.
"""

import os
import re
import sys
import unicodedata

LINK_RE = re.compile(r"!?\[(?:[^\[\]]|\[[^\]]*\])*\]\(\s*<?([^)\s>]+)>?(?:\s+\"[^\"]*\")?\s*\)")
REFDEF_RE = re.compile(r"^\s{0,3}\[[^\]]+\]:\s*<?(\S+?)>?(?:\s+.*)?$")
HEADING_RE = re.compile(r"^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$")
HTML_ANCHOR_RE = re.compile(r"<a\s+(?:name|id)=\"([^\"]+)\"", re.IGNORECASE)
FENCE_RE = re.compile(r"^\s{0,3}(`{3,}|~{3,})")
INLINE_CODE_RE = re.compile(r"(`+)(?:(?!\1).)+\1")


def strip_markup(text):
    """Return heading text without Markdown emphasis, links and code marks."""
    text = re.sub(r"!?\[([^\]]*)\]\([^)]*\)", r"\1", text)
    text = text.replace("`", "")
    text = re.sub(r"<[^>]+>", "", text)
    return text


def slug(text):
    """GitHub's heading anchor: lower case, punctuation dropped, spaces to -."""
    text = strip_markup(text).strip().lower()
    out = []
    for ch in text:
        cat = unicodedata.category(ch)
        if ch in "-_" or ch.isalnum():
            out.append(ch)
        elif ch == " ":
            out.append("-")
        elif cat.startswith("M"):
            out.append(ch)
    return "".join(out)


def lines_outside_code(path):
    """Yield (line number, line) of a file, skipping fenced code blocks."""
    fence = None
    with open(path, encoding="utf-8") as f:
        for number, line in enumerate(f, 1):
            match = FENCE_RE.match(line)
            if match:
                marker = match.group(1)
                if fence is None:
                    fence = marker[0] * len(marker)
                    continue
                if marker.startswith(fence):
                    fence = None
                    continue
            if fence is None:
                yield number, line


_anchor_cache = {}


def anchors(path):
    """The set of anchors a Markdown file defines."""
    if path in _anchor_cache:
        return _anchor_cache[path]
    seen = {}
    result = set()
    for _, line in lines_outside_code(path):
        for name in HTML_ANCHOR_RE.findall(line):
            result.add(name)
        match = HEADING_RE.match(line)
        if not match:
            continue
        base = slug(match.group(2))
        count = seen.get(base, 0)
        seen[base] = count + 1
        result.add(base if count == 0 else f"{base}-{count}")
    _anchor_cache[path] = result
    return result


def targets(path):
    """Yield (line number, link target) for every link in a file."""
    for number, line in lines_outside_code(path):
        text = INLINE_CODE_RE.sub("", line)
        for target in LINK_RE.findall(text):
            yield number, target
        match = REFDEF_RE.match(text)
        if match:
            yield number, match.group(1)


def check(path, root):
    errors = []
    for number, target in targets(path):
        if re.match(r"^[a-z][a-z0-9+.-]*:", target, re.IGNORECASE):
            continue  # external: http, https, mailto
        if target.startswith("{{") or target.startswith("<"):
            continue  # templated
        file_part, _, fragment = target.partition("#")
        if file_part:
            if file_part.startswith("/"):
                resolved = os.path.join(root, file_part.lstrip("/"))
            else:
                resolved = os.path.join(os.path.dirname(path), file_part)
            resolved = os.path.normpath(resolved)
            if not os.path.exists(resolved):
                errors.append(f"{path}:{number}: {target}: no such file")
                continue
        else:
            resolved = path
        if fragment and resolved.endswith(".md") and os.path.isfile(resolved):
            if fragment not in anchors(resolved) and fragment.lower() not in anchors(resolved):
                errors.append(f"{path}:{number}: {target}: no heading with this anchor")
    return errors


def main(argv):
    if len(argv) < 2:
        print(__doc__.strip(), file=sys.stderr)
        return 2
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    files = []
    for arg in argv[1:]:
        if os.path.isdir(arg):
            for dirpath, _, names in os.walk(arg):
                files.extend(os.path.join(dirpath, n) for n in names if n.endswith(".md"))
        else:
            files.append(arg)
    errors = []
    for path in sorted(files):
        errors.extend(check(os.path.relpath(path), root))
    for error in errors:
        print(error)
    if errors:
        print(f"{len(errors)} broken link(s) in {len(files)} file(s)", file=sys.stderr)
        return 1
    print(f"Links OK in {len(files)} file(s)")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
