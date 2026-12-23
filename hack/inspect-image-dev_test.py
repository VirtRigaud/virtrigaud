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

"""Regression tests of hack/inspect-image.py --dev and of
hack/build-dev-images.sh, with synthetic OCI archives and small fake ELF
programs. No network, no container engine (docker and go are stubs). Run by
hack/inspect-image_test.sh."""

import gzip
import hashlib
import io
import json
import os
import re
import resource
import shutil
import struct
import subprocess
import sys
import tarfile
import tempfile
import unittest
import zlib

HACK = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HACK)
INSPECT = os.path.join(HACK, "inspect-image.py")
DEV_IMAGES = os.path.join(REPO, "packaging", "dev-images")
MODULE = "github.com/projectbeskar/virtrigaud"
DEV_TAG = "virtrigaud_dev"
COMMIT = "0123456789abcdef0123456789abcdef01234567"
LICENSES = "usr/share/licenses/virtrigaud/"
ENTRYPOINTS = {"manager": "manager", "provider-cloudhypervisor": "usr/local/bin/provider-cloudhypervisor"}
DESCRIPTIONS = {"manager": "VirtRigaud manager",
                "provider-cloudhypervisor": "VirtRigaud clustered Cloud Hypervisor Provider"}
OCI = "application/vnd.oci.image."
MANIFEST = OCI + "manifest.v1+json"
LAYER = OCI + "layer.v1.tar+gzip"
ENV = ["PATH=/usr/local/sbin:/usr/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"]
CREATED = "2026-12-23T07:46:58Z"
REWRITTEN = {"buildkit/rewritten-timestamp": "1798012018"}  # CREATED as Unix time

with open(os.path.join(REPO, "LICENSE"), "rb") as _f:
    LICENSE = _f.read()


def uvarint(n):
    out = b""
    while n >= 0x80:
        out += bytes((n & 0x7F | 0x80,))
        n >>= 7
    return out + bytes((n,))


def go_program(main="manager", tags=DEV_TAG, revision=COMMIT, modified="false", goarch="amd64", cgo="0", section=True):
    """A minimal ELF file whose .go.buildinfo section names the build."""
    lines = [f"path\t{MODULE}/cmd/{main}", f"mod\t{MODULE}\t(devel)\t", "build\t-buildmode=exe"]
    if tags is not None:
        lines.append(f"build\t-tags={tags}")
    lines += [f"build\tCGO_ENABLED={cgo}", f"build\tGOARCH={goarch}", "build\tGOOS=linux", "build\tvcs=git",
              f"build\tvcs.revision={revision}", f"build\tvcs.modified={modified}"]
    mod = b"A" * 16 + "\n".join(lines).encode() + b"\n" + b"B" * 16
    version = b"go1.26.12"
    info = (b"\xff Go buildinf:" + bytes((8, 2))).ljust(32, b"\0")
    info += uvarint(len(version)) + version + uvarint(len(mod)) + mod
    names = b"\0.shstrtab\0" + (b".go.buildinfo" if section else b".go.nothing") + b"\0"
    header = 64
    shoff = header + len(info) + len(names)
    ident = b"\x7fELF\x02\x01\x01".ljust(16, b"\0")
    out = ident + struct.pack("<HHIQQQIHHHHHH", 2, 62, 1, 0, 0, shoff, 0, 64, 56, 0, 64, 3, 1)
    out += info + names
    for name, offset, size in ((0, 0, 0), (1, header + len(info), len(names)), (11, header, len(info))):
        out += struct.pack("<IIQQQQIIQQ", name, 1, 0, 0, offset, size, 0, 0, 1, 0)
    return out


def member(name, data=b"", mode=0o644, **attrs):
    m = tarfile.TarInfo(name)
    m.size, m.mode = len(data), mode
    for k, v in attrs.items():
        setattr(m, k, v)
    return m, data


def directory(name, mode=0o755, **attrs):
    return member(name, mode=mode, type=tarfile.DIRTYPE, **attrs)


def symlink(name, target):
    return member(name, mode=0o777, type=tarfile.SYMTYPE, linkname=target)


def layer(members, fmt=tarfile.USTAR_FORMAT, **tar_args):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=fmt, **tar_args) as tf:
        for m, data in members:
            tf.addfile(m, io.BytesIO(data) if m.isreg() else None)
    return buf.getvalue()


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def descriptor(data, media_type, **more):
    return {"mediaType": media_type, "digest": "sha256:" + sha256(data), "size": len(data), **more}


def base():
    """The layers of a small base image."""
    status = "var/lib/dpkg/status.d/"
    return [layer([
        directory("usr"), directory("usr/share"), symlink("bin", "usr/bin"), member("etc/passwd", b"root:x:0:0:::\n"),
        member("etc/ssl/certs/ca-certificates.crt", b"CA\n"),
        member("usr/share/doc/base-files/copyright", b"copyright\n"),
        member(status + "base-files", b"Package: base-files\nVersion: 1\n")]),
        layer([member("./usr/lib/os-release", b"ID=distroless\n")])]


def write_dev_images(path, layers):
    """A copy of packaging/dev-images whose base image has these layers."""
    config = json.dumps({"os": "linux", "architecture": "amd64", "config": {"Env": ENV},
                         "rootfs": {"type": "layers", "diff_ids": ["sha256:" + sha256(t) for t in layers]}}).encode()
    manifest = json.dumps({"schemaVersion": 2, "config": descriptor(config, OCI + "config.v1+json")}).encode()
    index = json.dumps({"schemaVersion": 2, "manifests": [
        descriptor(b"", MANIFEST, platform={"os": "linux", "architecture": "arm64"}),
        descriptor(manifest, MANIFEST, platform={"os": "linux", "architecture": "amd64"})]}).encode()
    os.makedirs(os.path.join(path, "base"))
    for name, data in (("index", index), ("manifest", manifest), ("config", config)):
        with open(os.path.join(path, "base", name + ".json"), "wb") as f:
            f.write(data)
    for c in ENTRYPOINTS:
        with open(os.path.join(path, c + ".Dockerfile"), "w", encoding="utf-8") as f:
            f.write(f"FROM example.com/base@sha256:{sha256(index)}\n")


def attribution(component, inventory=None):
    inv = {"component": inventory or component + "-dev", "platforms": ["linux/amd64"], "modules": [{"path": "example.com/m"}]}
    return {"LICENSE": LICENSE, "THIRD_PARTY_NOTICES": b"notices\n",
            "third-party-components.json": json.dumps(inv).encode()}


class Image:
    """A synthetic development image; tests change it before write()."""

    def __init__(self, component="manager", **program):
        self.component = component
        self.program = program.pop("program", None) or go_program(main=component, **program)
        self.files = attribution(component)
        self.base = base()
        self.extra = []  # further members of the last layer
        self.program_mode = 0o755
        self.more_layers = []  # tars
        self.labels = {"org.opencontainers.image." + k: v for k, v in {
            "title": "virtrigaud-dev/" + component,
            "description": DESCRIPTIONS[component] + ", development build. NOT FOR PRODUCTION USE. Not a release artefact.",
            "source": "https://github.com/VirtRigaud/virtrigaud", "licenses": "Apache-2.0",
            "version": "v0.5.0-beta.1+dev", "revision": COMMIT}.items()}
        self.config = {"User": "65532:65532", "Env": list(ENV), "Entrypoint": ["/" + ENTRYPOINTS[component]],
                       "WorkingDir": "/", "Labels": self.labels}
        # Each changes a document before it is written; bytes are kept.
        self.edit = {}
        self.outer = []  # further members of the archive
        self.layer_type = LAYER
        self.rewritten = True  # BuildKit's annotation on the added layers

    def layers(self):
        program = [] if self.program is None else [member(ENTRYPOINTS[self.component], self.program, self.program_mode)]
        app = [directory("usr"), directory("usr/share/"), directory("usr/share/licenses/")]
        app += [member(LICENSES + n, d) for n, d in self.files.items()]
        return self.base + [layer(program), layer(app + self.extra)] + self.more_layers

    def write(self, path):
        blobs = {}

        def document(name, doc):
            doc = self.edit.get(name, lambda d: d)(doc)
            return doc if isinstance(doc, bytes) else json.dumps(doc).encode()

        def put(data, media_type):
            blobs[sha256(data)] = data
            return descriptor(data, media_type)

        tars = self.layers()
        packed = [gzip.compress(t, mtime=0) if self.layer_type == LAYER else t for t in tars]
        descs = [put(t, self.layer_type) for t in packed]
        if self.rewritten:
            descs[len(self.base):] = [dict(d, annotations=REWRITTEN) for d in descs[len(self.base):]]
        config = put(document("config", {
            "created": CREATED, "os": "linux", "architecture": "amd64", "config": self.config,
            "history": [{"created_by": "x"} for _ in tars] + [{"created_by": "LABEL", "empty_layer": True}],
            "rootfs": {"type": "layers", "diff_ids": ["sha256:" + sha256(t) for t in tars]}}), OCI + "config.v1+json")
        manifest = put(document("manifest", {"schemaVersion": 2, "mediaType": MANIFEST, "config": config, "layers": descs}),
                       MANIFEST)
        index = document("index", {"schemaVersion": 2, "mediaType": OCI + "index.v1+json", "manifests": [dict(
            manifest, annotations={"org.opencontainers.image.created": CREATED},
            platform={"os": "linux", "architecture": "amd64"})]})
        members = [member("oci-layout", document("layout", {"imageLayoutVersion": "1.0.0"})), member("index.json", index)]
        members += [member("blobs/sha256/" + d, data, 0o444) for d, data in blobs.items()]
        with open(path, "wb") as f:
            f.write(layer(members + self.outer))
        return manifest["digest"]


def with_keys(**keys):
    return lambda doc: {**doc, **keys}


def first_manifest(**keys):
    """Change the manifest descriptor of index.json."""
    return lambda doc: {**doc, "manifests": [{**doc["manifests"][0], **keys}]}


class DevImageTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir)
        self.archive = os.path.join(self.dir, "image.tar")
        self.dev_images = os.path.join(self.dir, "dev-images")
        write_dev_images(self.dev_images, base())
        self.script = INSPECT

    def run_inspect(self, *args):
        # An address space limit: an archive of a few KB must not make the
        # check use much memory.
        r = subprocess.run([sys.executable, "-I", self.script, *args], capture_output=True, text=True, check=False, timeout=60,
                           preexec_fn=lambda: resource.setrlimit(resource.RLIMIT_AS, (1 << 30, 1 << 30)))
        self.assertNotIn("Traceback", r.stderr)
        return r.returncode, r.stdout + r.stderr

    def inspect_dev(self, component, *args):
        return self.run_inspect("--dev", "--license", os.path.join(REPO, "LICENSE"), "--dev-images", self.dev_images,
                                *args, component, self.archive)

    def expect(self, image, status, pattern, component=None):
        digest = image.write(self.archive)
        got, out = self.inspect_dev(component or image.component)
        self.assertEqual(got, status, out)
        self.assertRegex(out, pattern)
        self.assertEqual(f"digest {digest}" in out, status == 0, out)

    def expect_cases(self, status, cases):
        for name, (change, pattern) in cases.items():
            with self.subTest(name):
                img = Image()
                change(img)
                self.expect(img, status, pattern)

    def limit(self, **bounds):
        """Use a copy of the script with smaller bounds."""
        with open(INSPECT, encoding="utf-8") as f:
            text = f.read()
        for name, value in bounds.items():
            text, n = re.subn(rf"(?m)^{name} = .*$", f"{name} = {value}", text)
            self.assertEqual(n, 1, name)
        self.script = os.path.join(self.dir, "inspect-image.py")
        with open(self.script, "w", encoding="utf-8") as f:
            f.write(text)

    def test_valid_images(self):
        for component in ENTRYPOINTS:
            with self.subTest(component):
                self.expect(Image(component), 0, "all checks passed")
        self.expect(Image(tags="netgo," + DEV_TAG), 0, "development build")
        # BuildKit may leave these out.
        img = Image()
        img.edit["index"] = lambda d: {**d, "manifests": [{k: d["manifests"][0][k] for k in ("mediaType", "digest", "size")}]}
        img.layer_type = LAYER[:-len("+gzip")]
        img.rewritten = False
        self.expect(img, 0, "all checks passed")

    # The added layers hold the program, the attribution and their parent
    # directories. What the file is, and what else the image says about it,
    # does not matter: a path that is not on the list is refused.
    def test_refused_contents(self):
        def extra(*members):
            return lambda i: i.extra.extend(members)

        def drop(name):
            return lambda i: i.files.pop(name)
        status = "var/lib/dpkg/status.d/"
        agent = go_program("vrtg-agent")

        def forged(path, data):
            return extra(member(path, data, 0o755), member(status + "evil", b"Package: evil\n"),
                         member("usr/share/doc/evil/copyright", b"c"),
                         member(status + "evil.md5sums", b"0  " + path.encode() + b"\n0  usr/share/doc/evil/copyright\n"))
        may_not = "is not a file the image may add to its base"
        self.expect_cases(1, {
            "a second dev program": (extra(member("usr/bin/vrtg-agent", agent, 0o755)), "vrtg-agent' " + may_not),
            "a second dev program under another name": (extra(member("etc/x.dat", agent)), "x.dat' " + may_not),
            "a planted qemu-img": (extra(member("usr/local/bin/qemu-img", b"\x7fELFx", 0o755)), "qemu-img' " + may_not),
            "a script": (extra(member("etc/run", b"#!/bin/sh\n", 0o755)), may_not),
            "a file beside the attribution": (extra(member(LICENSES + "notes", b"x")), may_not),
            "a compressed program a forged package claims": (forged("opt/blob.gz", gzip.compress(agent)), "blob.gz' " + may_not),
            "a secret a forged package claims": (forged("opt/token", b"secret"), "token' " + may_not),
            "a bare package file list": (extra(member("etc/token", b"x"), member(status + "z.md5sums", b"0  etc/token\n")), may_not),
            "a payload in the package database": (extra(member(status + "payload", b"\n" + b"x" * 5000, 0o755)), may_not),
            "a substituted CA bundle": (extra(member("etc/ssl/certs/ca-certificates.crt", b"ATTACKER\n")), may_not),
            "another directory": (extra(directory("opt")), "'opt' is not a dir the image may add"),
            "a whiteout": (extra(member("etc/.wh.passwd")), may_not),
            "an opaque directory": (extra(member("usr/share/.wh..wh..opq")), may_not),
            "a traversal name": (extra(member("usr/../manager", b"x", 0o755)), may_not),
            "an absolute name": (extra(member("/manager", b"x", 0o755)), may_not),
            "an empty component": (extra(member("usr//share/x", b"x")), may_not),
            "a backslash": (extra(member("etc\\issue", b"x")), may_not),
            "a control character": (extra(member("etc/a\n::error::b", b"x")), r"a\\n::error::b' " + may_not),
            "a path through a base link": (extra(member("bin/x", b"x")), may_not),
            "no LICENSE": (drop("LICENSE"), "virtrigaud/LICENSE is missing"),
            "no THIRD_PARTY_NOTICES": (drop("THIRD_PARTY_NOTICES"), "THIRD_PARTY_NOTICES is missing"),
            "no inventory": (drop("third-party-components.json"), "third-party-components.json is missing"),
            "empty notices": (lambda i: i.files.update(THIRD_PARTY_NOTICES=b"\n"), "THIRD_PARTY_NOTICES missing or empty"),
            "another LICENSE": (lambda i: i.files.update(LICENSE=b"x"), "differs from the repository LICENSE"),
            "the release component's inventory": (lambda i: i.files.update(attribution("manager", "manager")),
                                                  "names component 'manager', want manager-dev"),
            "a program that is a directory": (lambda i: setattr(i, "program", None) or i.extra.append(directory("manager")),
                                              "(?s)'manager' is not a dir.*/manager is missing"),
            "no program": (lambda i: setattr(i, "program", None), "/manager is missing"),
        })
        self.expect(Image("provider-cloudhypervisor"), 1, "/manager is missing", component="manager")

    # What may be replaced: nothing. Directories may be listed again.
    def test_refused_replacements(self):
        self.expect_cases(1, {
            "the program in both layers": (lambda i: i.extra.append(member("manager", go_program("vrtg-agent"), 0o755)),
                                           "'manager' replaces an earlier entry"),
            "a duplicate": (lambda i: i.extra.append(member(LICENSES + "LICENSE", LICENSE)), "(?s)is a duplicate.*replaces"),
            "a duplicate by another spelling": (lambda i: i.extra.append(member("./" + LICENSES + "LICENSE", LICENSE)),
                                                "is a duplicate"),
            "a duplicate directory": (lambda i: i.extra.append(directory("usr")), "'usr' is a duplicate"),
        })
        # The rule holds for the base image's entries too, whatever they are.
        for name, entry in (("manager", member("manager", b"x", 0o755)), ("usr/share", symlink("usr/share", "../etc"))):
            with self.subTest(name):
                img = Image()
                img.base = [layer([entry])] + base()[1:]
                shutil.rmtree(self.dev_images)
                write_dev_images(self.dev_images, img.base)
                self.expect(img, 1, f"'{name}' replaces an earlier entry")

    def test_refused_owners_and_modes(self):
        for name, m in {
            "writable by all": member(LICENSES + "x", b"x", 0o666),
            "setuid": member(LICENSES + "x", b"x", 0o4644),
            "executable notices": member(LICENSES + "x", b"x", 0o755),
            "another user": member(LICENSES + "x", b"x", uid=65532),
            "another group": member(LICENSES + "x", b"x", gid=65532),
        }.items():
            with self.subTest(name):
                img = Image()
                del img.files["LICENSE"]
                m[0].name = LICENSES + "LICENSE"
                img.extra = [m]
                self.expect(img, 1, "LICENSE' has the owner .* want 0:0 and 0644")
        self.expect_cases(1, {
            "a setuid program": (lambda i: setattr(i, "program_mode", 0o4755), "want 0:0 and 0755"),
            "a program that is not executable": (lambda i: setattr(i, "program_mode", 0o644), "want 0:0 and 0755"),
            # What COPY --chmod=0644 does to the directories it creates.
            "a directory only root can enter": (lambda i: i.extra.append(directory(LICENSES[:-1], 0o644)), "want 0:0 and 0755"),
            "a directory writable by all": (lambda i: i.extra.append(directory(LICENSES[:-1], 0o777)), "want 0:0 and 0755"),
            "another user's directory": (lambda i: i.extra.append(directory(LICENSES[:-1], uid=65532)), "owner 65532:0"),
        })

    # Only the pinned base image, by the diff IDs of its layers.
    def test_refused_base(self):
        def add_layer(i):
            i.base.insert(1, layer([member("etc/x", b"x")]))
        self.expect_cases(2, {
            "another base": (lambda i: setattr(i, "base", [layer([member("etc/passwd", b"x")]), base()[1]]), "not the layers of the pinned"),
            "a layer within the base": (add_layer, "not the layers of the pinned"),
            "a missing base layer": (lambda i: i.base.pop(), "not the layers of the pinned"),
            "swapped base layers": (lambda i: i.base.reverse(), "not the layers of the pinned"),
            "no base": (lambda i: i.base.clear(), "not the layers of the pinned"),
            "a third added layer": (lambda i: i.more_layers.append(layer([])), "adds 3 layers"),
            "twenty added layers": (lambda i: i.more_layers.extend([layer([directory("usr")])] * 20), "adds 22 layers"),
        })
        img = Image()
        img.layers = base
        self.expect(img, 2, "adds 0 layers")

    # The repository's record of the base image is one digest chain that starts
    # at the FROM line of every Dockerfile, so the digest and the diff IDs can
    # only be updated together (hack/update-dev-images-base.sh).
    def test_repository_base_record(self):
        Image().write(self.archive)
        for component in ENTRYPOINTS:
            got, out = self.run_inspect("--dev", component, self.archive)
            self.assertEqual(got, 2, out)
            self.assertRegex(out, "the first 13 layers are not the layers of the pinned base image")
        for text in ("FROM a\n", 2 * ("FROM a@sha256:" + "0" * 64 + "\n")):
            with open(os.path.join(self.dev_images, "manager.Dockerfile"), "w", encoding="utf-8") as f:
                f.write(text)
            got, out = self.inspect_dev("manager")
            self.assertEqual(got, 2, out)
            self.assertIn("does not pin one base image by digest", out)
        with open(os.path.join(DEV_IMAGES, "base", "index.json"), "rb") as f:
            digest = sha256(f.read())
        other = "0" * 64
        for name, old in (("manager.Dockerfile", digest), ("base/index.json", None), ("base/manifest.json", None),
                          ("base/config.json", None)):
            with self.subTest(name):
                copy = os.path.join(self.dir, "copy-" + os.path.basename(name))
                shutil.copytree(DEV_IMAGES, copy)
                path = os.path.join(copy, name)
                with open(path, encoding="utf-8") as f:
                    text = f.read()
                old = old or re.findall("sha256:([0-9a-f]{64})", text)[-1]
                self.assertIn(old, text)
                with open(path, "w", encoding="utf-8") as f:
                    f.write(text.replace(old, other))
                got, out = self.run_inspect("--dev", "--dev-images", copy, "manager", self.archive)
                self.assertEqual(got, 2, out)
                self.assertRegex(out, "has the digest sha256:.*, want sha256:")

    def test_refused_program(self):
        for name, (kwargs, pattern) in {
            "a release binary": ({"tags": None}, "not a development build"),
            "another tag": ({"tags": DEV_TAG + "2"}, "not a development build"),
            "another program": ({"program": go_program("provider-cloudhypervisor")}, "want .*cmd/manager"),
            "no build information": ({"section": False}, "readable build information"),
            "not a program": ({"program": b"#!/bin/sh\n"}, "readable build information"),
            "a truncated program": ({"program": go_program()[:200]}, "readable build information"),
            "a second program appended": ({"program": go_program() + b"\n" + go_program("vrtg-agent")}, "readable build information"),
            "cgo": ({"cgo": "1"}, "without cgo"),
            "arm64": ({"goarch": "arm64"}, "linux/amd64 without cgo"),
            "another commit": ({"revision": COMMIT[::-1]}, "the revision label is"),
            "a dirty tree": ({"modified": "true"}, "modified: 'true'"),
        }.items():
            with self.subTest(name):
                self.expect(Image(**kwargs), 1, pattern)

    def test_program_sha256(self):
        Image().write(self.archive)
        got, out = self.inspect_dev("manager", "--program-sha256", sha256(go_program()))
        self.assertEqual(got, 0, out)
        self.assertIn("/manager has the expected SHA-256", out)
        got, out = self.inspect_dev("manager", "--program-sha256", sha256(b"x"))
        self.assertEqual(got, 1, out)
        self.assertIn("want " + sha256(b"x"), out)
        self.assertEqual(self.inspect_dev("manager", "--program-sha256", "x")[0], 2)

    def test_refused_configuration(self):
        def cfg(**kw):
            return lambda i: i.config.update(kw)

        def label(name, value):
            return lambda i: i.labels.update({"org.opencontainers.image." + name: value})
        cases = {f"user {u!r}": (cfg(User=u), "User is ") for u in ("", "0", "root", "0:0", "65532", "65532:0", "nonroot")}
        cases.update({
            "entrypoint": (cfg(Entrypoint=["/bin/sh", "/manager"]), "Entrypoint is"),
            "working directory": (cfg(WorkingDir="/etc"), "WorkingDir is"),
            "another variable": (cfg(Env=ENV + ["GODEBUG=x"]), "Env is"),
            "another value": (cfg(Env=["PATH=/tmp", ENV[1]]), "Env is"),
            "a repeated variable": (cfg(Env=ENV + ["PATH=/x"]), "Env is"),
            "no labels": (cfg(Labels=None), "unexpected or missing labels"),
            "a missing label": (lambda i: i.labels.pop("org.opencontainers.image.source"), "image.source"),
            "another label": (lambda i: i.labels.update(maintainer="x"), "'maintainer'"),
            "a label in another case": (lambda i: i.labels.update({"org.opencontainers.image.Title": "x"}), "image.Title"),
            "title": (label("title", "virtrigaud/manager"), "image.title"),
            "description": (label("description", "VirtRigaud manager"), "image.description"),
            "a release version": (label("version", "v0.5.0"), "not a [+]dev version"),
            "platform": (lambda i: i.edit.update(config=with_keys(architecture="arm64")), "platform is"),
        })
        self.expect_cases(1, cases)

    # Go's JSON decoder, which container runtimes use, matches keys without
    # regard to case and lets the last one win: a key that this check did not
    # know must be refused, not ignored.
    def test_refused_documents(self):
        def config(**kw):
            return lambda i: i.config.update(kw)

        def doc(name, change):
            return lambda i: i.edit.update({name: change})

        def raw(name, text):
            return doc(name, lambda d: json.dumps(d).encode()[:-1] + b"," + text + b"}")
        keys = r"has unexpected keys \['%s'\]"
        ref = {"digest": "sha256:" + "0" * 64}
        cases = {k: (config(**{k: v}), keys % k) for k, v in {
            "user": "0:0", "entrypoint": ["/evil"], "cmd": ["--insecure"], "Cmd": ["--insecure"], "OnBuild": ["RUN x"],
            "Volumes": {"/manager": {}}, "Healthcheck": {"Test": ["CMD", "/manager"]}, "Shell": ["/x"], "StopSignal": "SIGKILL",
            "ExposedPorts": {"22/tcp": {}}, "ArgsEscaped": True, "StopTimeout": 1, "workingdir": "/etc", "env": []}.items()}
        cases.update({
            "the configuration's Config": (doc("config", with_keys(Config={"User": "0"})), keys % "Config"),
            "the configuration's RootFS": (doc("config", with_keys(RootFS={})), keys % "RootFS"),
            "the configuration's variant": (doc("config", with_keys(variant="v3")), keys % "variant"),
            "the configuration without a history": (doc("config", lambda d: {k: v for k, v in d.items() if k != "history"}),
                                                    r"lacks \['history'\]"),
            "a history key": (doc("config", with_keys(history=[{"x": 1}] * 4)), keys % "x"),
            "a history of 40000 entries": (doc("config", lambda d: with_keys(
                history=[{"empty_layer": True}] * 40000 + d["history"])(d)), "history is larger than"),
            "a history with a long text": (doc("config", lambda d: with_keys(
                history=d["history"] + [{"empty_layer": True, "comment": "x" * 20000}])(d)), "history is larger than"),
            "a short history": (doc("config", with_keys(history=[])), "history do not match"),
            "a rootfs key": (doc("config", lambda d: with_keys(rootfs=dict(d["rootfs"], DIFF_IDS=[]))(d)), keys % "DIFF_IDS"),
            "a creation time": (doc("config", with_keys(created="now")), "bad creation time"),
            "the manifest's Layers": (doc("manifest", with_keys(Layers=[])), keys % "Layers"),
            "a subject": (doc("manifest", with_keys(subject=ref)), keys % "subject"),
            "an artifact type": (doc("manifest", with_keys(artifactType="x/y")), keys % "artifactType"),
            "manifest annotations": (doc("manifest", with_keys(annotations={"x": "y"})), keys % "annotations"),
            "a layer annotation": (doc("manifest", lambda d: with_keys(layers=[
                dict(d["layers"][0], annotations={"x": "y"})] + d["layers"][1:])(d)), "layer 0 has the annotations"),
            "a second layer annotation": (doc("manifest", lambda d: with_keys(layers=d["layers"][:-1] + [
                dict(d["layers"][-1], annotations=dict(REWRITTEN, x="y"))])(d)), "layer 3 has the annotations"),
            "another rewrite time": (doc("manifest", lambda d: with_keys(layers=d["layers"][:-1] + [
                dict(d["layers"][-1], annotations={"buildkit/rewritten-timestamp": "1"})])(d)), "layer 3 has the annotations"),
            "a rewritten base layer": (doc("manifest", lambda d: with_keys(layers=[
                dict(d["layers"][0], annotations=REWRITTEN)] + d["layers"][1:])(d)), "a layer of the base image has annotations"),
            "a layer with urls": (doc("manifest", lambda d: with_keys(layers=[
                dict(d["layers"][0], urls=["https://example.com"])] + d["layers"][1:])(d)), keys % "urls"),
            "a configuration with data": (doc("manifest", lambda d: with_keys(config=dict(d["config"], data="e30="))(d)), keys % "data"),
            "the index's Manifests": (doc("index", with_keys(Manifests=[])), keys % "Manifests"),
            "index annotations": (doc("index", with_keys(annotations={"x": "y"})), keys % "annotations"),
            "an image name": (doc("index", first_manifest(annotations={"io.containerd.image.name": "ghcr.io/x/manager:v1"})),
                              keys % "io.containerd.image.name"),
            "a descriptor's artifact type": (doc("index", first_manifest(artifactType="x")), keys % "artifactType"),
            "a descriptor's platform": (doc("index", first_manifest(platform={"os": "linux", "architecture": "arm64"})),
                                        "names the platform"),
            "a platform key": (doc("index", first_manifest(platform={"os": "linux", "architecture": "amd64", "OS": "x"})),
                               "names the platform"),
            "an index of another type": (doc("index", with_keys(mediaType=MANIFEST)), "is not an OCI image index"),
            "an index of another version": (doc("index", with_keys(schemaVersion=1)), "is not an OCI image index"),
            "a manifest of another type": (doc("manifest", with_keys(mediaType=OCI + "index.v1+json")), "is not an OCI image manifest"),
            "a manifest of another version": (doc("manifest", with_keys(schemaVersion=1)), "is not an OCI image manifest"),
            "layers that are not a list": (doc("manifest", with_keys(layers={})), "are not a list"),
            "a size that is not an integer": (doc("manifest", lambda d: with_keys(config=dict(
                d["config"], size=float(d["config"]["size"])))(d)), "bad size"),
            "a layout key": (doc("layout", with_keys(x=1)), keys % "x"),
            "a layout version": (doc("layout", with_keys(imageLayoutVersion="2")), "layout version"),
            "a duplicate key in the index": (raw("index", b'"manifests":[]'), "index.json has an object with a duplicate key"),
            "a duplicate key in the manifest": (raw("manifest", b'"layers":[]'), "the manifest has an object with a duplicate"),
            "a duplicate key in the configuration": (raw("config", b'"os":"linux"'), "the configuration has an object with a dup"),
            "a document that is not an object": (doc("config", lambda d: b"[]"), "is not a JSON object"),
            "deep nesting": (doc("config", lambda d: b"[" * 100000), "RecursionError|not a JSON object|JSONDecodeError"),
        })
        self.expect_cases(2, cases)

    # What tar readers disagree on is refused before anything interprets it.
    def test_refused_tar_features(self):
        issue = member("etc/issue", b"x")
        plain = layer([issue])
        damaged = bytearray(plain + plain)
        damaged[0] ^= 1

        def header(m, **fields):
            """The header of m with raw bytes at some offsets and a valid checksum."""
            b = bytearray(m.tobuf(tarfile.USTAR_FORMAT))
            for offset, data in fields.items():
                at = int(offset[1:])
                b[at:at + len(data)] = data
            b[148:156] = b"        "
            b[148:156] = b"%06o\0 " % sum(b)
            return bytes(b)
        end = b"\0" * 1024
        negative = (-512 + (1 << 96)).to_bytes(12, "big")
        number = "another form than BuildKit's at offset %d "
        respaced = bytearray(header(issue[0]))
        respaced[148:156] = b"0" + respaced[148:154] + b"\0"
        # A second tar in the padded data of the attribution: GNU tar takes the
        # first header for a directory with a size and goes on in the middle.
        inner = layer([member("manager", b"#!evil\n", 0o6777, uid=65532), symlink("etc/passwd", "/host")])
        notices = b"notices\n".ljust(512, b"\n") + inner
        hidden = header(member("usr/")[0], _156=b"\0", _124=b"\x000000002000\0"[:12]) + layer(
            [member(LICENSES + "THIRD_PARTY_NOTICES", notices)])
        cases = {
            "data after the end": (plain + plain, "data after its end marker"),
            "a damaged header": (bytes(damaged), "Header|not plain ustar"),
            "a global pax header": (layer([issue], tarfile.PAX_FORMAT, pax_headers={"comment": "x"}), "type b'g'"),
            "a pax header": (layer([member("etc/issue", b"x", pax_headers={"SCHILY.xattr.security.capability": "x"})],
                                   tarfile.PAX_FORMAT), "type b'x'"),
            "a 30 KB path": (layer([member("a/" * 15000 + "x")], tarfile.PAX_FORMAT), "type b'x'"),
            "a 120 KB path": (layer([member("a/" * 60000 + "x")], tarfile.PAX_FORMAT), "type b'x'"),
            "a 120 KB GNU path": (layer([member("a/" * 60000 + "x")], tarfile.GNU_FORMAT), "not plain ustar"),
            "a 120 KB component": (layer([member("a" * 120000)], tarfile.PAX_FORMAT), "type b'x'"),
            "a 120 KB link target": (layer([symlink("x", "a/" * 60000)], tarfile.PAX_FORMAT), "type b'x'"),
            "a symlink": (layer([symlink("manager", "etc/passwd")]), "type b'2'"),
            "an absolute symlink": (layer([symlink("etc/x", "/etc/passwd")]), "type b'2'"),
            "a hard link": (layer([member("manager", type=tarfile.LNKTYPE, linkname="etc/passwd")]), "type b'1'"),
            "a device": (layer([member("manager", type=tarfile.CHRTYPE)]), "type b'3'"),
            "a fifo": (layer([member("manager", type=tarfile.FIFOTYPE)]), "type b'6'"),
            "a contiguous file": (layer([member("manager", b"x", 0o755, type=tarfile.CONTTYPE)]), "type b'7'"),
            "a GNU header": (layer([issue], tarfile.GNU_FORMAT), "not plain ustar"),
            "a header without a magic": (header(issue[0], _257=b"\0" * 8) + end, "not plain ustar"),
            "a star header": (header(issue[0], _508=b"tar\0") + end, "not plain ustar"),
            "a file with a link target": (header(issue[0], _157=b"x") + end, "link target"),
            "a negative base-256 size": (header(issue[0], _124=negative) + end, number % 124),
            "a base-256 size": (header(issue[0], _124=b"\x80" + b"\0" * 11) + end, number % 124),
            "a base-256 uid": (header(issue[0], _108=b"\x80" + b"\0" * 7) + end, number % 108),
            # Python reads these as 0; Go and GNU tar read the digits.
            "a uid behind a NUL": (header(issue[0], _108=b"\x00177774\0") + end, number % 108),
            "a gid behind a NUL": (header(issue[0], _116=b"\x00177774\0") + end, number % 116),
            "a mode behind a NUL": (header(issue[0], _100=b"\x00006777\0"[:8]) + end, number % 100),
            "a size behind a NUL": (header(issue[0], _124=b"\x000000001000\0"[:12]) + end, number % 124),
            "a modification time behind a NUL": (header(issue[0], _136=b"\x000000001000\0"[:12]) + end, number % 136),
            "a device number behind a NUL": (header(issue[0], _329=b"\x00000001\0"[:8]) + end, number % 329),
            "a device minor behind a NUL": (header(issue[0], _337=b"\x00000001\0"[:8]) + end, number % 337),
            "a size with spaces": (header(issue[0], _124=b"          1\0") + end, number % 124),
            "a size without a NUL": (header(issue[0], _124=b"000000000001") + end, number % 124),
            "a short number": (header(issue[0], _108=b"0\0\0\0\0\0\0\0") + end, number % 108),
            "a checksum in another form": (bytes(respaced) + end, number % 148),
            "a NUL type": (header(issue[0], _156=b"\0") + end, "type b'.*x00'"),
            "an old-style directory that hides members": (hidden, number % 124),
            "an old-style directory": (header(member("usr/")[0], _156=b"\0") + end, "type b'.*x00'"),
            "a file named as a directory": (header(member("usr/")[0]) + end, "malformed name"),
            "a directory with two slashes": (header(directory("usr")[0], _0=b"usr//") + end, "malformed name"),
            "a name that goes on after a NUL": (header(issue[0], _0=b"manager\0x") + end, "malformed name"),
            "no name": (header(issue[0], _0=b"\0" * 9) + end, "malformed name"),
            "a size beyond the end": (header(issue[0], _124=b"77777777777\0") + end, "invalid size"),
            "a directory with a size": (header(directory("usr")[0], _124=b"00000001000\0") + end, "invalid size"),
            "no end marker": (plain[:1024], "without an end marker"),
            "a truncated header": (plain[:1100], "without an end marker"),
        }
        for name, (tar, pattern) in cases.items():
            with self.subTest(name + " in a layer"):
                img = Image()
                img.layers = lambda tar=tar: base() + [tar]
                self.expect(img, 2, pattern)
            with self.subTest(name + " in the archive"):
                img = Image()
                img.write(self.archive)
                with open(self.archive, "rb") as f:
                    data = f.read().rstrip(b"\0")
                data = data + b"\0" * (-len(data) % 512)
                with open(self.archive, "wb") as f:
                    f.write(data + tar)
                got, out = self.inspect_dev("manager")
                self.assertEqual(got, 2, out)
                self.assertRegex(out, pattern + "|unexpected archive member")

    # Data the archive's readers may or may not see.
    def test_refused_archive_tails(self):
        Image().write(self.archive)
        with open(self.archive, "rb") as f:
            good = f.read()
        glob = layer([member("x")], tarfile.PAX_FORMAT, pax_headers={"comment": "x"})[:1024]
        for name, (data, pattern) in {
            "a second archive after the first": (good + layer([member("index.json", b"{}")]), "data after its end marker"),
            "one byte after the end": (good + b"x", "data after its end marker"),
            "a global pax header first": (glob + good, "type b'g'"),
            "a compressed archive": (gzip.compress(good), "not plain ustar"),
            "half an archive": (good[:len(good) // 2], "invalid size|without an end marker"),
            "an empty file": (b"", "without an end marker"),
            "garbage": (b"garbage", "without an end marker"),
        }.items():
            with self.subTest(name):
                with open(self.archive, "wb") as f:
                    f.write(data)
                got, out = self.inspect_dev("manager")
                self.assertEqual(got, 2, out)
                self.assertRegex(out, pattern)

    # A malformed layout is refused as unusable (exit 2).
    def test_refused_archives(self):
        def outer(m):
            return lambda i: i.outer.append(m)

        def layers(change):
            return lambda i: i.edit.update(manifest=lambda m: dict(m, layers=change(m["layers"])))
        zeros = "0" * 64
        self.expect_cases(2, {
            "a duplicate archive member": (outer(member("index.json", b"{}")), "duplicate archive member"),
            "a docker manifest beside the layout": (outer(member("manifest.json", b"[]")), "unexpected archive"),
            "a traversal name in the archive": (outer(member("../index.json", b"{}")), "unexpected archive"),
            "a link in the archive": (outer(symlink("blobs/sha256/" + zeros, "/etc/passwd")), "type b'2'"),
            "an unreferenced blob": (outer(member("blobs/sha256/" + zeros, b"x")), "does not reference"),
            "two images": (lambda i: i.edit.update(index=lambda d: dict(d, manifests=d["manifests"] * 2)), "exactly one manifest"),
            "no image": (lambda i: i.edit.update(index=lambda d: dict(d, manifests=[])), "exactly one manifest"),
            "a nested index": (lambda i: i.edit.update(index=first_manifest(mediaType=OCI + "index.v1+json")), "media type"),
            "a wrong size": (layers(lambda ls: [dict(ls[0], size=1)] + ls[1:]), "does not match its descriptor"),
            "a missing blob": (layers(lambda ls: [dict(ls[0], digest="sha256:" + zeros)] + ls[1:]), "has no blobs"),
            "a traversal digest": (layers(lambda ls: [dict(ls[0], digest="sha256:../../etc/passwd")] + ls[1:]), "bad digest"),
            "swapped layers": (layers(lambda ls: [ls[1], ls[0]] + ls[2:]), "diff ID"),
            "a dropped layer": (layers(lambda ls: ls[:-1]), "do not match"),
            "a zstd layer": (layers(lambda ls: [dict(ls[0], mediaType=OCI + "layer.v1.tar+zstd")] + ls[1:]), "media type"),
        })
        Image().write(self.archive)
        for args in ((self.dir,), (os.path.join(self.dir, "none"),), ("--config", self.archive, self.archive),
                     ("--platform", "linux/arm64", self.archive)):
            got, out = self.run_inspect("--dev", *args[:-1], "manager", args[-1])
            self.assertEqual(got, 2, out)
        self.assertEqual(self.inspect_dev("provider-libvirt")[0], 2)
        with open(self.archive, "rb") as f:
            data = f.read()
        with open(self.archive, "wb") as f:
            f.write(data.replace(b"65532:65532", b"65532:65533"))
        got, out = self.inspect_dev("manager")
        self.assertEqual(got, 2, out)
        self.assertIn("does not match its descriptor", out)

    def test_bounds(self):
        big = member(LICENSES + "x", b"\0" * (3 << 20))

        def case(bounds, change, pattern):
            with self.subTest(pattern):
                self.limit(**bounds)
                self.expect(Image(), 0, "all checks passed")
                img = Image()
                change(img)
                self.expect(img, 2, pattern)
        case({"DEV_MAX_LAYER": 1 << 20}, lambda i: i.extra.append(big), "a layer is larger than 1048576 bytes")
        case({"DEV_MAX_TOTAL": 1 << 20}, lambda i: i.extra.append(big), "the layers are larger than 1048576 bytes")
        case({"DEV_MAX_ARCHIVE": 1 << 20}, lambda i: i.outer.append(big), "the archive is larger than 1048576 bytes")
        case({"DEV_MAX_DOCUMENT": 1 << 14}, lambda i: i.edit.update(config=lambda d: json.dumps(d).encode() + b" " * (1 << 14)),
             "is larger than 16384 bytes")
        # With the script's own bounds. The members of the added layers count together.
        self.script = INSPECT
        self.expect_cases(2, {
            "members of a layer": (lambda i: i.extra.extend([directory("usr")] * 32), "layer 3 has more than"),
            "members of the archive": (lambda i: i.outer.extend([directory("blobs")] * 256), "the archive has more than 256 members"),
        })
        img = Image()
        img.layers = lambda: base() + [layer([directory("usr")] * 20)] * 2
        self.expect(img, 2, "layer 3 has more than 12 members")

    # The release checks refuse a development image, and know no Cloud
    # Hypervisor Provider and no option of --dev.
    def test_release_profile(self):
        Image().write(self.archive)
        got, out = self.run_inspect("manager", self.archive)
        self.assertEqual(got, 1, out)
        self.assertIn("names component 'manager-dev', want manager", out)
        self.assertEqual(self.run_inspect("provider-cloudhypervisor", self.archive)[0], 2)
        self.assertEqual(self.run_inspect("--dev-images", self.dir, "manager", self.archive)[0], 2)


# The stubs record what the script gives docker and go.
DOCKER_STUB = r"""#!/usr/bin/env bash
printf '%s\n' "$*" >> "${STUB}/docker.log"
[[ "$1 $2" == "buildx build" ]] || exit 0
printf '%s\n' "${SOURCE_DATE_EPOCH}" > "${STUB}/epoch"
for a in "$@"; do
    case "${a}" in
    type=oci,*) dest="${a#*dest=}"; dest="${dest%%,*}" ;;
    *.Dockerfile) c="${a##*/}"; c="${c%.Dockerfile}"; cp "${a}" "${STUB}/dockerfile-${c}" ;;
    esac
    ctx="${a}"
done
ls "${ctx}" > "${STUB}/context-${c}"
stat -c '%a %n' "${ctx}"/{LICENSE,THIRD_PARTY_NOTICES,third-party-components.json} | cut -d' ' -f1 | sort -u > "${STUB}/modes-${c}"
cp "${STUB}/${c}.tar" "${dest}"
"""
GO_STUB = r"""#!/usr/bin/env bash
{ find . -path ./.git -prune -o -type f -print | LC_ALL=C sort | xargs sha256sum; } > "${STUB}/tree"
while [[ $# -gt 0 ]]; do
    [[ "$1" == -component ]] && c="$2"
    [[ "$1" == -o ]] && o="$2"
    shift
done
mkdir -p "${o}/${c}"
for f in LICENSE THIRD_PARTY_NOTICES third-party-components.json; do echo x > "${o}/${c}/${f}"; done
"""


class BuildScriptTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir)
        # A repository of its own, with the files the script uses: the script
        # needs a clean tree.
        self.repo = os.path.join(self.dir, "repo")
        os.makedirs(os.path.join(self.repo, "hack"))
        for f in ("build-dev-images.sh", "commit-checkout.sh", "inspect-image.py", "retry.sh"):
            shutil.copy(os.path.join(HACK, f), os.path.join(self.repo, "hack", f))
        shutil.copy(os.path.join(REPO, "LICENSE"), self.repo)
        write_dev_images(os.path.join(self.repo, "packaging", "dev-images"), base())
        self.git("init", "-q")
        self.commit = self.commit_all()
        self.stub = os.path.join(self.dir, "stub")
        os.mkdir(self.stub)
        for name, text in (("docker", DOCKER_STUB), ("go", GO_STUB)):
            path = os.path.join(self.stub, name)
            with open(path, "w", encoding="utf-8") as f:
                f.write(text)
            os.chmod(path, 0o755)
        for c in ENTRYPOINTS:
            self.write_image(self.stub, c, c + ".tar")
        self.preview = os.path.join(self.dir, "preview")
        self.out = os.path.join(self.dir, "out")
        self.write_preview()

    def git(self, *args):
        env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
        return subprocess.run(["git", "-C", self.repo, "-c", "user.name=t", "-c", "user.email=t@example.com", *args],
                              capture_output=True, text=True, check=True, env=env).stdout.strip()

    def commit_all(self):
        self.git("add", "-A")
        self.git("commit", "-q", "--allow-empty", "-m", "x")
        return self.git("rev-parse", "HEAD")

    def program(self, component):
        return go_program(component, revision=self.commit)

    def write_image(self, directory_, component, name, **files):
        img = Image(component, program=self.program(component))
        img.labels["org.opencontainers.image.revision"] = self.commit
        img.files.update(files)
        return img.write(os.path.join(directory_, name))

    def write_preview(self, dirty="false", version="v0.5.0-beta.1+dev", commit=None):
        shutil.rmtree(self.preview, ignore_errors=True)
        os.mkdir(self.preview)
        files = {c + "-dev-linux-amd64": self.program(c) for c in ENTRYPOINTS}
        files["BUILD-INFO-dev.txt"] = f"version: {version}\ncommit: {commit or self.commit}\ndirty: {dirty}\n".encode()
        with open(os.path.join(self.preview, "checksums-dev.txt"), "w", encoding="utf-8") as sums:
            for name, data in files.items():
                with open(os.path.join(self.preview, name), "wb") as f:
                    f.write(data)
                sums.write(f"{sha256(data)}  {name}\n")

    def expect(self, status, pattern, *args, **extra):
        env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        env.update(**extra, PATH=self.stub + os.pathsep + os.environ["PATH"], STUB=self.stub, RETRY_ATTEMPTS="1")
        r = subprocess.run(["bash", os.path.join(self.repo, "hack", "build-dev-images.sh"), *args], capture_output=True,
                           text=True, check=False, env=env)
        self.assertEqual(r.returncode, status, r.stdout + r.stderr)
        self.assertRegex(r.stdout + r.stderr, pattern)

    def log(self):
        path = os.path.join(self.stub, "docker.log")
        if not os.path.exists(path):
            return ""
        with open(path, encoding="utf-8") as f:
            return f.read()

    def test_build(self):
        self.expect(0, "nothing was pushed", self.preview, self.out)
        self.assertEqual(sorted(os.listdir(self.out)), [c + "-dev-image.oci.tar" for c in sorted(ENTRYPOINTS)])
        log = self.log()
        builds = [line for line in log.splitlines() if line.startswith("buildx build ")]
        self.assertEqual(len(builds), 2)
        for b in builds:
            for want in ("--no-cache", "--provenance=false", "--sbom=false", "rewrite-timestamp=true", "REVISION=" + self.commit,
                         "--platform linux/amd64"):
                self.assertIn(want, b)
        self.assertRegex(log, r"moby/buildkit:v[0-9.]+@sha256:[0-9a-f]{64}")
        self.assertRegex(log.splitlines()[-1], "^buildx rm ")
        with open(os.path.join(self.stub, "epoch"), encoding="utf-8") as f:
            self.assertEqual(f.read().strip(), self.git("show", "-s", "--format=%ct", "HEAD"))
        for c in ENTRYPOINTS:
            with open(os.path.join(self.stub, "context-" + c), encoding="utf-8") as f:
                self.assertEqual(set(f.read().split()), {"LICENSE", "THIRD_PARTY_NOTICES", "third-party-components.json",
                                                         c + "-dev-linux-amd64"})
            with open(os.path.join(self.stub, "modes-" + c), encoding="utf-8") as f:
                self.assertEqual(f.read().strip(), "644")
        self.expect(1, "is not empty", self.preview, self.out)

    # The build itself must have put the preview's program into the image: one
    # that only says the same about itself is refused.
    def test_wrong_program_fails_the_build(self):
        img = Image("manager", program=go_program(revision=self.commit, tags=DEV_TAG + ",other"))
        img.labels["org.opencontainers.image.revision"] = self.commit
        img.write(os.path.join(self.stub, "manager.tar"))
        self.expect(1, "(?s)/manager has the SHA-256 .*, want .*not a valid development image", self.preview, self.out)

    def tree(self, commit):
        """The files of commit, as the go stub records the tree it runs in."""
        out = []
        for name in sorted("./" + n for n in self.git("ls-tree", "-r", "--name-only", commit).splitlines()):
            data = subprocess.run(["git", "-C", self.repo, "cat-file", "blob", f"{commit}:{name[2:]}"],
                                  capture_output=True, check=True).stdout
            out.append(f"{sha256(data)}  {name}")
        return out

    # The inputs are those of the commit, whatever the working tree holds and
    # however git status is made to hide it.
    def test_inputs_come_from_the_commit(self):
        dockerfile = "packaging/dev-images/manager.Dockerfile"

        def edit(name="packaging/dev-images/manager.Dockerfile", text="# edited\n", mode="a"):
            with open(os.path.join(self.repo, name), mode, encoding="utf-8") as f:
                f.write(text)

        def untracked():
            edit("hack/x.go", "package x\n", "w")

        def replaced():
            blob = self.git("rev-parse", "HEAD:" + dockerfile)
            edit()
            self.git("replace", blob, self.git("hash-object", "-w", dockerfile))
        cases = {
            "an edited file": edit,
            "an untracked file": untracked,
            "a staged file": lambda: (edit(), self.git("add", "-A")),
            "status.showUntrackedFiles=no": lambda: (self.git("config", "status.showUntrackedFiles", "no"), untracked()),
            "info/exclude": lambda: (edit(".git/info/exclude", "*.go\n"), untracked()),
            "assume-unchanged": lambda: (self.git("update-index", "--assume-unchanged", dockerfile), edit()),
            "skip-worktree": lambda: (self.git("update-index", "--skip-worktree", "LICENSE"), edit("LICENSE")),
            "a corrupt index": lambda: (edit(), untracked(), edit(".git/index", "garbage", "w")),
            "a replacement object": replaced,
            "attributes and line endings": lambda: (self.git("config", "core.autocrlf", "true"),
                                                    edit(".git/info/attributes", "* text eol=crlf\n*.Dockerfile export-ignore\n")),
            "a post-checkout hook": lambda: (edit(".git/hooks/post-checkout", "#!/bin/sh\necho x > hack/y.go\n", "w"),
                                             os.chmod(os.path.join(self.repo, ".git/hooks/post-checkout"), 0o755)),
        }
        want = self.tree(self.commit)
        pristine = os.path.join(self.dir, "pristine")
        shutil.copytree(self.repo, pristine, symlinks=True)
        for name, change in cases.items():
            with self.subTest(name):
                shutil.rmtree(self.repo)
                shutil.copytree(pristine, self.repo, symlinks=True)
                shutil.rmtree(self.out, ignore_errors=True)
                change()
                self.expect(0, "nothing was pushed", self.preview, self.out)
                with open(os.path.join(self.stub, "tree"), encoding="utf-8") as f:
                    self.assertEqual(f.read().splitlines(), want)
                with open(os.path.join(self.stub, "dockerfile-manager"), "rb") as f:
                    self.assertIn(f"{sha256(f.read())}  ./{dockerfile}", want)

    # The attributes files of the user and the system are not configuration, so
    # turning the configuration files off leaves them on.
    def test_user_attributes_do_not_change_the_inputs(self):
        home = os.path.join(self.dir, "home")
        for d in (os.path.join(home, ".config", "git"), os.path.join(home, "xdg", "git")):
            os.makedirs(d)
            with open(os.path.join(d, "attributes"), "w", encoding="utf-8") as f:
                f.write("*.Dockerfile text eol=crlf\n")
        # GO_STUB needs no home. Both places git looks in are covered.
        for extra in ({"HOME": home, "XDG_CONFIG_HOME": ""}, {"HOME": home, "XDG_CONFIG_HOME": os.path.join(home, "xdg")}):
            with self.subTest(extra["XDG_CONFIG_HOME"]):
                shutil.rmtree(self.out, ignore_errors=True)
                self.expect(0, "nothing was pushed", self.preview, self.out, **extra)
                with open(os.path.join(self.stub, "tree"), encoding="utf-8") as f:
                    self.assertEqual(f.read().splitlines(), self.tree(self.commit))

    # The revision label is only right when everything comes from the commit.
    def test_refused_repositories(self):
        script = os.path.join(self.repo, "hack", "build-dev-images.sh")
        with open(script, encoding="utf-8") as f:
            text = f.read()
        with open(script, "a", encoding="utf-8") as f:
            f.write("# changed\n")
        self.expect(1, "this script is not the one of commit", self.preview, self.out)
        with open(script, "w", encoding="utf-8") as f:
            f.write(text)
        library = os.path.join(self.repo, "hack", "commit-checkout.sh")
        with open(library, "a", encoding="utf-8") as f:
            f.write("# changed\n")
        self.expect(1, "this script is not the one of commit .*commit-checkout", self.preview, self.out)
        self.git("checkout", "-q", "--", "hack/commit-checkout.sh")
        tree = os.path.join(self.repo, ".git", "objects")
        blob = self.git("rev-parse", "HEAD:LICENSE")
        os.rename(os.path.join(tree, blob[:2], blob[2:]), os.path.join(self.dir, "blob"))
        self.expect(1, "cannot read commit", self.preview, self.out)
        os.rename(os.path.join(self.dir, "blob"), os.path.join(tree, blob[:2], blob[2:]))
        # An object whose content does not have its name.
        path = os.path.join(tree, blob[:2], blob[2:])
        with open(path, "rb") as f:
            good = f.read()
        os.chmod(path, 0o644)
        with open(path, "wb") as f:
            f.write(zlib.compress(zlib.decompress(good).replace(b"Apache", b"apache")))
        self.expect(1, "cannot read commit|cannot check out|not those of", self.preview, self.out)
        with open(path, "wb") as f:
            f.write(good)
        self.commit_all()
        self.expect(1, "not checked out here", self.preview, self.out)
        with open(os.path.join(self.repo, ".git", "HEAD"), "w", encoding="utf-8") as f:
            f.write("garbage\n")
        self.expect(1, "cannot read the commit", self.preview, self.out)
        self.assertNotIn("buildx build", self.log())

    def test_refusals(self):
        for args in ((), ("a",), ("--push", self.preview, self.out), ("--compare", "a"), (self.preview, self.out, "x")):
            self.expect(2, "Usage", *args)
        self.expect(1, "is not an output directory", self.dir, self.out)
        for kw, pattern in (({"dirty": "true"}, "uncommitted"), ({"version": "v1.0.0"}, "no valid version"),
                            ({"commit": "0" * 39 + "g"}, "no valid commit"), ({"commit": "0" * 39 + "1"}, "not checked out")):
            self.write_preview(**kw)
            self.expect(1, pattern, self.preview, self.out)
        self.write_preview()
        with open(os.path.join(self.preview, "manager-dev-linux-amd64"), "ab") as f:
            f.write(b"x")
        self.expect(1, "do not match checksums-dev.txt", self.preview, self.out)
        self.assertEqual(self.log(), "")

    def test_compare(self):
        names = [c + "-dev-image.oci.tar" for c in ENTRYPOINTS]
        dirs = {d: os.path.join(self.dir, d) for d in ("a", "b", "other", "links", "hardlinks", "empty")}
        for d, path in dirs.items():
            os.mkdir(path)
            for c, n in zip(ENTRYPOINTS, names):
                file = os.path.join(path, n)
                if d == "links":
                    os.symlink(os.path.join(dirs["a"], n), file)
                elif d == "hardlinks":
                    os.link(os.path.join(dirs["a"], n), file)
                elif d == "empty":
                    open(file, "w", encoding="utf-8").close()
                else:
                    last = {"THIRD_PARTY_NOTICES": b"other\n"} if d == "other" and c != "manager" else {}
                    self.write_image(path, c, n, **last)
        dirs["dirlink"] = os.path.join(self.dir, "dirlink")
        os.symlink(dirs["a"], dirs["dirlink"])
        for d, status, pattern in (
                ("b", 0, "provider-cloudhypervisor: identical manifest digest sha256:"),
                ("other", 1, "provider-cloudhypervisor: the manifest digests differ"),
                ("a", 1, "same directory"), ("a/.", 1, "same directory"), ("dirlink", 1, "same directory"),
                ("links", 1, "are the same file"), ("hardlinks", 1, "are the same file"),
                ("empty", 1, "not a valid development image"), ("none", 1, "is not a directory")):
            with self.subTest(d):
                self.expect(status, pattern, "--compare", dirs["a"], dirs.get(d, os.path.join(self.dir, d)))
        # A link to an image that is not the other one's.
        os.remove(os.path.join(dirs["b"], names[0]))
        os.symlink(os.path.join(dirs["other"], names[0]), os.path.join(dirs["b"], names[0]))
        self.expect(1, "not a regular file", "--compare", dirs["a"], dirs["b"])


if __name__ == "__main__":
    unittest.main()
