#!/usr/bin/env python3
"""Rewrites a raw disk image's GPT so that its root partition ends where its
shrunk filesystem ends (lab-image.sh, test fixture only).

    lab-image-table.py IMAGE PARTN FS_SECTORS TABLE_OUT

IMAGE is a regular file holding a GPT disk with 512-byte sectors, PARTN the
root partition's number, FS_SECTORS the shrunk filesystem's size in 512-byte
sectors. The root partition must be the last on the disk (the highest start
sector), as in the Ubuntu cloud images. TABLE_OUT receives the table in
sfdisk's dump format with only the root partition's size changed (the disk
and partition GUIDs, types, names and attributes are kept) and without
first-lba and last-lba, which sfdisk recomputes for the new size. The new
size of the file in sectors is printed: the root partition's end plus 1 MiB
(room for the backup GPT, aligned).

It changes nothing itself; lab-image.sh truncates the file and applies the
table with sfdisk.
"""

import json
import re
import subprocess
import sys

TAIL_SECTORS = 2048  # 1 MiB: the backup GPT (33 sectors) and alignment


def fail(msg):
    sys.exit("lab-image-table: " + msg)


def main(argv):
    if len(argv) != 5:
        fail("usage: IMAGE PARTN FS_SECTORS TABLE_OUT")
    img, partn, fs_sectors, out = argv[1], int(argv[2]), int(argv[3]), argv[4]
    if fs_sectors <= 0 or fs_sectors % 2048:
        fail("the filesystem size must be a positive whole number of MiB")
    table = json.loads(
        subprocess.run(["sfdisk", "-J", img], check=True, capture_output=True, text=True).stdout
    )["partitiontable"]
    if table.get("label") != "gpt":
        fail("a GPT disk is required")
    if table.get("sectorsize", 512) != 512:
        fail("512-byte sectors are required")
    parts = table["partitions"]
    by_num = {}
    for p in parts:
        m = re.search(r"(\d+)$", p["node"][len(img):])
        if not p["node"].startswith(img) or not m:
            fail("unexpected partition node " + p["node"])
        by_num[int(m.group(1))] = p
    root = by_num.get(partn)
    if root is None:
        fail("no partition %d" % partn)
    if any(p["start"] >= root["start"] for p in parts if p is not root):
        fail("the root partition is not the last on the disk; not shrinking it")
    if fs_sectors > root["size"]:
        fail("the filesystem is larger than its partition")

    dump = subprocess.run(["sfdisk", "-d", img], check=True, capture_output=True, text=True).stdout
    lines, done = [], False
    for line in dump.splitlines():
        if line.startswith(("first-lba:", "last-lba:")):
            continue
        if line.startswith(root["node"] + " ") or line.startswith(root["node"] + ":"):
            line, n = re.subn(r"size=\s*\d+", "size=%d" % fs_sectors, line, count=1)
            if n != 1:
                fail("could not rewrite the root partition's size")
            done = True
        lines.append(line)
    if not done:
        fail("the root partition is missing from the dump")
    with open(out, "w", encoding="ascii") as f:
        f.write("\n".join(lines) + "\n")
    print(root["start"] + fs_sectors + TAIL_SECTORS)


if __name__ == "__main__":
    main(sys.argv)
