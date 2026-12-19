#!/usr/bin/env python3
"""Splits the tests of one Go package into shards for parallel CI jobs, so that
every test runs in exactly one shard.

  hack/shard-tests.py args  PKG K/N [-tags TAGS]   print the go test arguments of shard K of N
  hack/shard-tests.py check PKG N   [-tags TAGS]   prove the N shards run every test exactly once

Two layers, because the controller package is one Ginkgo suite (a single Go
test, TestControllers, about nine tenths of its time) next to many ordinary Go
tests:

  * The ordinary Go tests belong to the shard a checksum of their name decides
    (adding a test never moves another one). Every shard's -run also names the
    suite test.
  * The Ginkgo specs belong to the shard their source file decides: files are
    dealt out, heaviest first, to the lightest shard, by the seconds recorded in
    hack/test-shard-weights.txt (a file without a weight counts as the mean).
    The shard runs the suite with -ginkgo.focus-file naming its files.

`check` does not trust the arithmetic: it asks `go test -list` and a Ginkgo dry
run (which runs no spec) with each shard's arguments and fails unless the
ordinary tests and the specs the shards select are disjoint and together are
exactly what the package has. Every CI shard job runs it first.

Unlisted weights: refresh the file from a Ginkgo JSON report of a full run:
  hack/shard-tests.py weights REPORT.json > hack/test-shard-weights.txt
"""
import collections
import json
import os
import re
import subprocess
import sys
import tempfile
import zlib

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SUITE = os.environ.get("SHARD_SUITE_TEST", "TestControllers")
WEIGHTS = os.path.join(REPO, "hack", "test-shard-weights.txt")
NAME_RE = re.compile(r"^(Test|Example|Fuzz)[A-Za-z0-9_]*$")


def die(msg):
    print("shard-tests: " + msg, file=sys.stderr)
    sys.exit(2)


def go(tags, *args):
    cmd = ["go", "test"] + (["-tags", tags] if tags else []) + list(args)
    r = subprocess.run(cmd, cwd=REPO, capture_output=True, text=True)
    if r.returncode != 0:
        die("%s failed:\n%s%s" % (" ".join(cmd), r.stdout, r.stderr))
    return r.stdout


def list_tests(tags, pkg, regex=".*"):
    out = go(tags, "-list", regex, pkg)
    return sorted({l for l in out.splitlines() if NAME_RE.match(l)})


def dry_run_specs(tags, pkg, focus_file=None):
    """Returns the specs a dry run of the suite selects: Counter of ids, and
    the file of every spec the suite has."""
    with tempfile.TemporaryDirectory() as d:
        rep = os.path.join(d, "report.json")
        args = ["-run", "^%s$" % SUITE, "-count=1", pkg, "-ginkgo.dry-run", "-ginkgo.json-report=" + rep]
        if focus_file is not None:
            args.append("-ginkgo.focus-file=" + focus_file)
        go(tags, *args)
        with open(rep) as f:
            report = json.load(f)
    selected, files = collections.Counter(), collections.Counter()
    for suite in report:
        for s in suite["SpecReports"]:
            if s["LeafNodeType"] != "It":
                continue
            loc = s["LeafNodeLocation"]
            base = os.path.basename(loc["FileName"])
            files[base] += 1
            if s["State"] != "skipped":
                spec = "%s:%d|%s" % (base, loc["LineNumber"], " ".join(s["ContainerHierarchyTexts"] + [s["LeafNodeText"]]))
                selected[spec] += 1
    return selected, files


def read_weights():
    w = {}
    if os.path.exists(WEIGHTS):
        for line in open(WEIGHTS):
            line = line.split("#", 1)[0].strip()
            if line:
                name, secs = line.split()
                w[name] = float(secs)
    return w


def deal_files(files, n):
    """Deals the spec files to n shards, heaviest first to the lightest."""
    w = read_weights()
    default = (sum(w.values()) / len(w)) if w else 1.0
    load = [0.0] * n
    shards = [[] for _ in range(n)]
    for f in sorted(files, key=lambda f: (-w.get(f, default), f)):
        k = min(range(n), key=lambda i: (load[i], i))
        shards[k].append(f)
        load[k] += w.get(f, default)
    return shards


def shard_of_name(name, n):
    return zlib.crc32(name.encode()) % n


def shard_args(tags, pkg, k, n, tests=None, files=None):
    tests = tests if tests is not None else list_tests(tags, pkg)
    names = [t for t in tests if t != SUITE and shard_of_name(t, n) == k - 1]
    run = names + ([SUITE] if SUITE in tests else [])
    if not run:
        die("shard %d/%d has no test" % (k, n))
    args = ["-run=^(%s)$" % "|".join(run)]
    if SUITE in tests:
        if files is None:
            _, files = dry_run_specs(tags, pkg)
        mine = deal_files(sorted(files), n)[k - 1]
        # A shard without a spec file runs no spec: a focus that matches none.
        alt = "|".join(re.escape(f) for f in mine) if mine else "^$"
        args.append("-ginkgo.focus-file=" + ("/(%s)$" % alt if mine else alt))
    return args, names


def parse_args(argv):
    tags = ""
    rest = argv[:]
    if "-tags" in rest:
        i = rest.index("-tags")
        tags = rest[i + 1]
        del rest[i:i + 2]
    return tags, rest


def main():
    tags, rest = parse_args(sys.argv[1:])
    if len(rest) < 2:
        die(__doc__)
    cmd = rest[0]
    if cmd == "weights":
        rep = json.load(open(rest[1]))
        t = collections.Counter()
        for suite in rep:
            for s in suite["SpecReports"]:
                if s["LeafNodeType"] == "It":
                    t[os.path.basename(s["LeafNodeLocation"]["FileName"])] += s["RunTime"] / 1e9
        print("# seconds of the specs of each Ginkgo file, from a full run (hack/shard-tests.py weights)")
        for f, s in sorted(t.items()):
            print("%s %.1f" % (f, s))
        return
    if len(rest) != 3:
        die(__doc__)
    pkg, spec = rest[1], rest[2]
    if cmd == "args":
        m = re.fullmatch(r"([1-9][0-9]*)/([1-9][0-9]*)", spec)
        if not m or int(m.group(1)) > int(m.group(2)):
            die("shard must be K/N, got " + spec)
        args, _ = shard_args(tags, pkg, int(m.group(1)), int(m.group(2)))
        print("\n".join(args))
    elif cmd == "check":
        n = int(spec)
        tests = list_tests(tags, pkg)
        if not tests:
            die(pkg + " has no test")
        have_suite = SUITE in tests
        all_specs, files = dry_run_specs(tags, pkg) if have_suite else (collections.Counter(), collections.Counter())
        ordinary = [t for t in tests if t != SUITE]
        seen, seen_specs = collections.Counter(), collections.Counter()
        for k in range(1, n + 1):
            args, names = shard_args(tags, pkg, k, n, tests, files if have_suite else None)
            regex = args[0][len("-run="):]
            listed = list_tests(tags, pkg, regex)
            want = sorted(names + ([SUITE] if have_suite else []))
            if listed != want:
                die("shard %d/%d: its -run selects other tests than it owns: %s" % (k, n, sorted(set(listed) ^ set(want))))
            seen.update(names)
            sel = collections.Counter()
            if have_suite:
                sel, _ = dry_run_specs(tags, pkg, args[1][len("-ginkgo.focus-file="):])
                seen_specs.update(sel)
            print("shard %d/%d: %d tests, %d specs" % (k, n, len(names), sum(sel.values())))
        dup = [t for t, c in seen.items() if c != 1]
        miss = [t for t in ordinary if t not in seen]
        if dup or miss:
            die("tests run %s times or never: %s %s" % ("not once", dup, miss))
        if have_suite and seen_specs != all_specs:
            diff = (seen_specs - all_specs) + (all_specs - seen_specs)
            die("specs that no shard or several shards select: %s" % sorted(diff)[:10])
        print("OK: %d tests and %d specs of %s, each in exactly one of %d shards." % (len(ordinary), sum(all_specs.values()), pkg, n))
    else:
        die("unknown command " + cmd)


main()
