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
import shutil
import struct
import subprocess
import sys
import tarfile
import tempfile
import unittest

HACK = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HACK)
INSPECT = os.path.join(HACK, "inspect-image.py")
BUILD = os.path.join(HACK, "build-dev-images.sh")
MODULE = "github.com/projectbeskar/virtrigaud"
DEV_TAG = "virtrigaud_dev"
COMMIT = "0123456789abcdef0123456789abcdef01234567"
LICENSES = "usr/share/licenses/virtrigaud/"
ENTRYPOINTS = {"manager": "manager", "provider-cloudhypervisor": "usr/local/bin/provider-cloudhypervisor"}
MANIFEST = "application/vnd.oci.image.manifest.v1+json"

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


def directory(name, mode=0o755):
    return member(name, mode=mode, type=tarfile.DIRTYPE)


def symlink(name, target):
    return member(name, mode=0o777, type=tarfile.SYMTYPE, linkname=target)


def layer(members, **tar_args):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.PAX_FORMAT, **tar_args) as tf:
        for m, data in members:
            tf.addfile(m, io.BytesIO(data) if m.isreg() else None)
    return buf.getvalue()


def base():
    """The layers of a small distroless base image."""
    status = "var/lib/dpkg/status.d/"
    return [
        [directory("etc"), directory("usr"), directory("usr/bin"), directory("usr/lib"), symlink("bin", "usr/bin"),
         symlink("etc/os-release", "../usr/lib/os-release"), member("usr/lib/os-release", b"ID=debian\n"),
         symlink("usr/share/zoneinfo/localtime", "/etc/localtime"),
         member("etc/update-motd.d/10-uname", b"#!/bin/sh\nuname\n", 0o755),
         member("usr/share/doc/base-files/copyright", b"copyright\n"),
         member(status + "base-files", b"Package: base-files\nVersion: 1\n"),
         member(status + "base-files.md5sums", b"0  usr/lib/os-release\n0  usr/share/doc/base-files/copyright\n")],
        [member("./etc/passwd", b"root:x:0:0:root:/root:/sbin/nologin\n"), member("./usr/lib/os-release", b"ID=distroless\n")],
    ]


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
        self.more_layers = []  # lists of members, or the bytes of a tar
        self.user = "65532:65532"
        self.config = {
            "Env": ["PATH=/usr/bin", "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt"],
            "Entrypoint": ["/" + ENTRYPOINTS[component]], "WorkingDir": "/",
            "Labels": {"org.opencontainers.image.title": "virtrigaud-dev/" + component,
                       "org.opencontainers.image.description":
                           "VirtRigaud, development build. NOT FOR PRODUCTION USE. Not a release artefact.",
                       "org.opencontainers.image.version": "v0.5.0-beta.1+dev",
                       "org.opencontainers.image.revision": COMMIT},
        }
        self.arch = "amd64"
        self.outer = []  # further members of the archive
        self.index = {}  # further keys of index.json
        self.descriptors = lambda ds: ds
        self.manifest = lambda m: m

    def layers(self):
        program = [] if self.program is None else [member(ENTRYPOINTS[self.component], self.program, 0o755)]
        app = [directory("usr/share/licenses")] + [member(LICENSES + n, d) for n, d in self.files.items()]
        return self.base + [program, app + self.extra] + self.more_layers

    def write(self, path):
        blobs = {}

        def put(data, media_type):
            digest = hashlib.sha256(data).hexdigest()
            blobs[digest] = data
            return {"mediaType": media_type, "digest": "sha256:" + digest, "size": len(data)}

        tars = [t if isinstance(t, bytes) else layer(t) for t in self.layers()]
        descs = [put(gzip.compress(t, mtime=0), "application/vnd.oci.image.layer.v1.tar+gzip") for t in tars]
        config = put(json.dumps({
            "os": "linux", "architecture": self.arch, "config": dict(self.config, User=self.user),
            "rootfs": {"type": "layers", "diff_ids": ["sha256:" + hashlib.sha256(t).hexdigest() for t in tars]},
        }).encode(), "application/vnd.oci.image.config.v1+json")
        manifest = put(json.dumps(self.manifest(
            {"schemaVersion": 2, "mediaType": MANIFEST, "config": config, "layers": descs})).encode(), MANIFEST)
        index = {"schemaVersion": 2, "manifests": self.descriptors([manifest]), **self.index}
        members = [member("oci-layout", b'{"imageLayoutVersion":"1.0.0"}'), member("index.json", json.dumps(index).encode())]
        members += [member("blobs/sha256/" + d, data) for d, data in blobs.items()]
        with open(path, "wb") as f:
            f.write(layer(members + self.outer))
        return manifest["digest"]


class DevImageTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir)
        self.archive = os.path.join(self.dir, "image.tar")

    def run_inspect(self, *args):
        r = subprocess.run([sys.executable, "-I", INSPECT, *args], capture_output=True, text=True, check=False)
        self.assertNotIn("Traceback", r.stderr)
        return r.returncode, r.stdout + r.stderr

    def expect(self, image, status, pattern, component=None):
        digest = image.write(self.archive)
        got, out = self.run_inspect("--dev", component or image.component, self.archive)
        self.assertEqual(got, status, out)
        self.assertRegex(out, pattern)
        self.assertEqual(f"digest {digest}" in out, status == 0, out)
        return out

    def expect_cases(self, status, cases):
        for name, (change, pattern) in cases.items():
            with self.subTest(name):
                img = Image()
                change(img)
                self.expect(img, status, pattern)

    def test_valid_images(self):
        for component in ENTRYPOINTS:
            with self.subTest(component):
                self.expect(Image(component), 0, "all checks passed")
        self.expect(Image(tags="netgo," + DEV_TAG), 0, "development build")

    # The required negative cases: each is one change to a valid image.
    def test_refused_contents(self):
        def extra(*members):
            return lambda i: i.extra.extend(members)

        def drop(name):
            return lambda i: i.files.pop(name)
        self.expect_cases(1, {
            "a second dev program": (extra(member("usr/bin/vrtg-agent", go_program("vrtg-agent"), 0o755)),
                                     "vrtg-agent' is an ELF program"),
            "a second dev program under another name": (extra(member("usr/bin/tool", go_program("vrtg-agent"), 0o755)),
                                                        "tool' holds Go build information"),
            "a second dev program that is not executable": (extra(member("etc/x.dat", go_program("vrtg"))), "ELF program"),
            "the other image's program": (extra(member("usr/local/bin/provider-cloudhypervisor", b"x", 0o755)),
                                          "named like a program"),
            "a planted qemu-img": (extra(member("usr/local/bin/qemu-img", b"\x7fELFx", 0o755)), "qemu-img' is named like"),
            "a qemu-img a package claims": (extra(
                member("usr/bin/qemu-img", b"x", 0o755), member("usr/share/doc/qemu-utils/copyright", b"c"),
                member("var/lib/dpkg/status.d/qemu-utils", b"Package: qemu-utils\n"),
                member("var/lib/dpkg/status.d/qemu-utils.md5sums", b"0  usr/bin/qemu-img\n")), "qemu-img' is named like"),
            "a link named qemu-img": (extra(symlink("usr/bin/qemu-img", "../../etc/passwd")), "qemu-img' is named like"),
            "a script": (extra(member("etc/run", b"#!/bin/sh\n", 0o755)), "is a script"),
            "an unexpected file": (extra(member("etc/token", b"x")), "unexpected files: .'etc/token'"),
            "a file beside the attribution": (extra(member(LICENSES + "notes", b"x")), "unexpected files"),
            "no LICENSE": (drop("LICENSE"), "LICENSE missing"),
            "no THIRD_PARTY_NOTICES": (drop("THIRD_PARTY_NOTICES"), "THIRD_PARTY_NOTICES missing"),
            "no inventory": (drop("third-party-components.json"), "third-party-components.json missing"),
            "the release component's inventory": (lambda i: i.files.update(attribution("manager", "manager")),
                                                  "names component 'manager', want manager-dev"),
            "a package without copyright": (extra(member("var/lib/dpkg/status.d/x", b"Package: x\n")), "copyright: x"),
        })

    def test_refused_program(self):
        for name, (kwargs, pattern) in {
            "a release binary": ({"tags": None}, "not a development build"),
            "another tag": ({"tags": DEV_TAG + "2"}, "not a development build"),
            "another program": ({"program": go_program("provider-cloudhypervisor")}, "want .*cmd/manager"),
            "no build information": ({"section": False}, "readable build information"),
            "not a program": ({"program": b"#!/bin/sh\n"}, "readable build information"),
            "a truncated program": ({"program": go_program()[:200]}, "readable build information"),
            "cgo": ({"cgo": "1"}, "without cgo"),
            "arm64": ({"goarch": "arm64"}, "linux/amd64 without cgo"),
            "another commit": ({"revision": COMMIT[::-1]}, "the revision label is"),
            "a dirty tree": ({"modified": "true"}, "modified: 'true'"),
        }.items():
            with self.subTest(name):
                self.expect(Image(**kwargs), 1, pattern)
        img = Image()
        img.program = None
        self.expect(img, 1, "/manager is missing")
        self.expect(Image("provider-cloudhypervisor"), 1, "/manager is missing", component="manager")

    def test_refused_configuration(self):
        def cfg(**kw):
            return lambda i: i.config.update(kw)

        def label(name, value):
            return lambda i: i.config["Labels"].update({"org.opencontainers.image." + name: value})
        cases = {f"user {u!r}": (lambda i, u=u: setattr(i, "user", u), "user is ")
                 for u in ("", "0", "root", "0:0", "65532", "65532:0", "nonroot")}
        cases.update({
            "entrypoint": (cfg(Entrypoint=["/bin/sh", "/manager"]), "entrypoint is"),
            "default arguments": (cfg(Cmd=["--insecure"]), "default arguments"),
            "environment": (cfg(Env=["PATH=/usr/bin", "GODEBUG=x"]), "GODEBUG"),
            "no labels": (cfg(Labels=None), "title label is None"),
            "title": (label("title", "virtrigaud/manager"), "title label"),
            "description": (label("description", "VirtRigaud manager"), "does not say"),
            "a release version": (label("version", "v0.5.0"), "not a [+]dev version"),
            "platform": (lambda i: setattr(i, "arch", "arm64"), "platform is"),
        })
        self.expect_cases(1, cases)

    # Tricks with the layers: a file that a later layer hides is still
    # distributed, and other readers may see other files than this one.
    def test_refused_layers(self):
        prog = go_program("vrtg-agent")

        def more(*layers):
            return lambda i: i.more_layers.extend(layers)

        def extra(*members):
            return lambda i: i.extra.extend(members)
        self.expect_cases(1, {
            "a program hidden by a whiteout": (more([member("opt/tool", prog, 0o755)], [member("opt/.wh.tool")]),
                                               "(?s)tool' is an ELF.*is a whiteout"),
            "an opaque directory": (more([member("etc/.wh..wh..opq")]), "is a whiteout"),
            "a replaced program": (more([member("manager", prog, 0o755)]), "'manager' replaces"),
            "a program replaced by the valid one": (lambda i: i.base.append([member("manager", prog, 0o755)]),
                                                    "'manager' replaces"),
            "replaced notices": (more([member(LICENSES + "LICENSE", LICENSE)]), "replaces"),
            "a directory replaced by a link": (more([symlink("usr/lib", "../etc")]), "'usr/lib' replaces"),
            "a duplicate": (extra(member("manager", b"x"), member("manager", b"x")), "is a duplicate"),
            "a duplicate by another spelling": (extra(member("etc/issue", b"x"), member("./etc/issue", b"x")), "is a duplicate"),
            "a traversal name": (extra(member("etc/../../x", b"x")), "not a canonical path"),
            "an absolute name": (extra(member("/etc/issue", b"x")), "not a canonical path"),
            "an empty component": (extra(member("etc//issue", b"x")), "not a canonical path"),
            "a backslash": (extra(member("etc\\issue", b"x")), "not a canonical path"),
            "a control character": (extra(member("etc/a\n::error::b", b"x")), "not a canonical path"),
            "a path through a link": (extra(member("bin/issue", b"x")), "is below 'bin', which is a symlink"),
            "an absolute link": (extra(symlink("etc/x", "/etc/passwd")), "outside the image"),
            "the base's absolute link with another target": (lambda i: i.base.append([
                symlink("usr/share/zoneinfo/localtime", "/etc/passwd")]), "localtime' links to '/etc/passwd', outside the image"),
            "a link out of the image": (extra(symlink("etc/x", "../../host")), "outside the image"),
            "a hard link": (extra(member("etc/x", type=tarfile.LNKTYPE, linkname="manager")), "is a hard link"),
            "a device": (extra(member("etc/x", type=tarfile.CHRTYPE)), "special file"),
            "a fifo": (extra(member("etc/x", type=tarfile.FIFOTYPE)), "special file"),
            "setuid": (extra(member("etc/issue", b"x", 0o4755)), "setuid"),
            "writable by all": (extra(member("etc/issue", b"x", 0o666)), "writable by others"),
            "not owned by root": (extra(member("etc/issue", b"x", uid=65532)), "not owned by root"),
            "file capabilities": (extra(member("etc/issue", b"x", pax_headers={"SCHILY.xattr.security.capability": "x"})),
                                  "extended attributes"),
        })
        img = Image()
        img.program = None
        img.extra = [member("usr/lib/real", go_program(), 0o755), symlink("manager", "usr/lib/real")]
        self.expect(img, 1, "/manager is missing or not a regular file")

    # A malformed archive is refused as unusable (exit 2).
    def test_refused_archives(self):
        good = layer([member("etc/issue", b"x")])
        damaged = bytearray(good + good)
        damaged[len(good)] ^= 1

        def swap(old, new):
            return lambda m: json.loads(json.dumps(m).replace(old, new))

        def flip(manifest):
            manifest["layers"][0]["size"] += 1
            return manifest
        self.expect_cases(2, {
            "data after the last member": (lambda i: i.more_layers.append(bytes(damaged)), "data after its last member"),
            "a global pax header": (lambda i: i.more_layers.append(layer([member("etc/issue", b"x")], pax_headers={"comment": "x"})), "global pax header"),
            "a duplicate archive member": (lambda i: i.outer.append(member("index.json", b"{}")), "duplicate archive member"),
            "a docker manifest beside the layout": (lambda i: i.outer.append(member("manifest.json", b"[]")), "unexpected archive"),
            "a traversal name in the archive": (lambda i: i.outer.append(member("../index.json", b"{}")), "unexpected archive"),
            "a link in the archive": (lambda i: i.outer.append(symlink("blobs/sha256/" + "0" * 64, "/etc/passwd")),
                                      "unexpected archive"),
            "an unreferenced blob": (lambda i: i.outer.append(member("blobs/sha256/" + "0" * 64, b"x")), "does not reference"),
            "two images": (lambda i: setattr(i, "descriptors", lambda d: d * 2), "exactly one manifest"),
            "no image": (lambda i: setattr(i, "descriptors", lambda d: []), "exactly one manifest"),
            "a nested index": (lambda i: setattr(i, "descriptors", lambda d: [
                dict(d[0], mediaType="application/vnd.oci.image.index.v1+json")]), "want one image manifest"),
            "a wrong size": (lambda i: setattr(i, "manifest", flip), "does not match its descriptor"),
            "a missing blob": (lambda i: setattr(i, "manifest", lambda m: dict(m, layers=[
                dict(m["layers"][0], digest="sha256:" + "0" * 64)] + m["layers"][1:])), "has no blobs"),
            "a traversal digest": (lambda i: setattr(i, "manifest", lambda m: dict(m, layers=[
                dict(m["layers"][0], digest="sha256:../../etc/passwd")] + m["layers"][1:])), "bad digest"),
            "swapped layers": (lambda i: setattr(i, "manifest", lambda m: dict(m, layers=m["layers"][::-1])), "diff ID"),
            "a dropped layer": (lambda i: setattr(i, "manifest", lambda m: dict(m, layers=m["layers"][:-1])), "do not match"),
            "a zstd layer": (lambda i: setattr(i, "manifest", swap("tar+gzip", "tar+zstd")), "unsupported layer"),
        })
        blob = os.path.join(self.dir, "garbage.tar")
        with open(blob, "wb") as f:
            f.write(b"garbage")
        for args in ((blob,), (self.dir,), (os.path.join(self.dir, "none"),), ("--config", blob, blob),
                     ("--platform", "linux/arm64", self.archive)):
            got, out = self.run_inspect("--dev", *args[:-1], "manager", args[-1])
            self.assertEqual(got, 2, out)
        self.assertEqual(self.run_inspect("--dev", "provider-libvirt", self.archive)[0], 2)

    def test_modified_blob(self):
        Image().write(self.archive)
        with open(self.archive, "rb") as f:
            data = f.read()
        with open(self.archive, "wb") as f:
            f.write(data.replace(b"65532:65532", b"65532:65533"))
        got, out = self.run_inspect("--dev", "manager", self.archive)
        self.assertEqual(got, 2, out)
        self.assertIn("does not match its descriptor", out)

    # The release checks refuse a development image, and know no Cloud
    # Hypervisor Provider.
    def test_release_profile(self):
        Image().write(self.archive)
        got, out = self.run_inspect("manager", self.archive)
        self.assertEqual(got, 1, out)
        self.assertIn("names component 'manager-dev', want manager", out)
        self.assertEqual(self.run_inspect("provider-cloudhypervisor", self.archive)[0], 2)

    # A new program of cmd/ must be a name the check refuses.
    def test_every_program_name_is_refused(self):
        with open(INSPECT, encoding="utf-8") as f:
            pattern = re.search(r'DEV_PROGRAM_RE = re.compile\(\s*r"([^"]+)"', f.read()).group(1)
        for name in os.listdir(os.path.join(REPO, "cmd")):
            if name != "internal":
                self.assertRegex(name, pattern)


DOCKER_STUB = r"""#!/usr/bin/env bash
printf '%s\n' "$*" >> "${STUB}/docker.log"
[[ "$1 $2" == "buildx build" ]] || exit 0
printf '%s\n' "${SOURCE_DATE_EPOCH}" > "${STUB}/epoch"
for a in "$@"; do
    case "${a}" in
    type=oci,*) dest="${a#*dest=}"; dest="${dest%%,*}" ;;
    *.Dockerfile) c="${a##*/}"; c="${c%.Dockerfile}" ;;
    esac
    ctx="${a}"
done
ls "${ctx}" > "${STUB}/context-${c}"
cp "${STUB}/${c}.tar" "${dest}"
"""
GO_STUB = r"""#!/usr/bin/env bash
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
        self.commit = subprocess.run(["git", "-C", REPO, "rev-parse", "HEAD"], capture_output=True, text=True,
                                     check=True).stdout.strip()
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
        self.write_preview()

    def write_image(self, directory_, component, name, **notices):
        img = Image(component, revision=self.commit)
        img.config["Labels"]["org.opencontainers.image.revision"] = self.commit
        img.files.update(notices)
        return img.write(os.path.join(directory_, name))

    def write_preview(self, dirty="false", version="v0.5.0-beta.1+dev", commit=None):
        shutil.rmtree(self.preview, ignore_errors=True)
        os.mkdir(self.preview)
        files = {c + "-dev-linux-amd64": go_program(c) for c in ENTRYPOINTS}
        files["BUILD-INFO-dev.txt"] = f"version: {version}\ncommit: {commit or self.commit}\ndirty: {dirty}\n".encode()
        with open(os.path.join(self.preview, "checksums-dev.txt"), "w", encoding="utf-8") as sums:
            for name, data in files.items():
                with open(os.path.join(self.preview, name), "wb") as f:
                    f.write(data)
                sums.write(f"{hashlib.sha256(data).hexdigest()}  {name}\n")

    def run_script(self, *args):
        env = dict(os.environ, PATH=self.stub + os.pathsep + os.environ["PATH"], STUB=self.stub, RETRY_ATTEMPTS="1")
        r = subprocess.run(["bash", BUILD, *args], capture_output=True, text=True, check=False, env=env)
        return r.returncode, r.stdout + r.stderr

    def expect(self, status, pattern, *args):
        got, out = self.run_script(*args)
        self.assertEqual(got, status, out)
        self.assertRegex(out, pattern)

    def log(self):
        path = os.path.join(self.stub, "docker.log")
        if not os.path.exists(path):
            return ""
        with open(path, encoding="utf-8") as f:
            return f.read()

    def test_build(self):
        out = os.path.join(self.dir, "out")
        self.expect(0, "nothing was pushed", self.preview, out)
        self.assertEqual(sorted(os.listdir(out)), [c + "-dev-image.oci.tar" for c in sorted(ENTRYPOINTS)])
        log = self.log()
        self.assertNotRegex(log, r"push|login|type=(registry|image|docker)")
        builds = [line for line in log.splitlines() if line.startswith("buildx build ")]
        self.assertEqual(len(builds), 2)
        for b in builds:
            for want in ("--no-cache", "--provenance=false", "--sbom=false", "rewrite-timestamp=true", "REVISION=" + self.commit,
                         "--platform linux/amd64"):
                self.assertIn(want, b)
        self.assertRegex(log, r"moby/buildkit:v[0-9.]+@sha256:[0-9a-f]{64}")
        self.assertRegex(log.splitlines()[-1], "^buildx rm ")
        epoch = subprocess.run(["git", "-C", REPO, "show", "-s", "--format=%ct", "HEAD"], capture_output=True, text=True,
                               check=True).stdout
        with open(os.path.join(self.stub, "epoch"), encoding="utf-8") as f:
            self.assertEqual(f.read(), epoch)
        for c in ENTRYPOINTS:
            with open(os.path.join(self.stub, "context-" + c), encoding="utf-8") as f:
                self.assertEqual(set(f.read().split()), {"LICENSE", "THIRD_PARTY_NOTICES", "third-party-components.json",
                                                         c + "-dev-linux-amd64"})
        self.expect(1, "is not empty", self.preview, out)

    def test_invalid_image_fails_the_build(self):
        img = Image("manager", tags=None)
        img.write(os.path.join(self.stub, "manager.tar"))
        self.expect(1, "not a valid development image", self.preview, os.path.join(self.dir, "out"))

    def test_refusals(self):
        out = os.path.join(self.dir, "out")
        for args in ((), ("a",), ("--push", self.preview, out), ("--compare", "a"), (self.preview, out, "x")):
            self.expect(2, "Usage", *args)
        self.expect(1, "is not an output directory", self.dir, out)
        for kw, pattern in (({"dirty": "true"}, "uncommitted"), ({"version": "v1.0.0"}, "no valid version"),
                            ({"commit": "0" * 39 + "g"}, "no valid commit"), ({"commit": "0" * 39 + "1"}, "not in this repo")):
            self.write_preview(**kw)
            self.expect(1, pattern, self.preview, out)
        self.write_preview()
        with open(os.path.join(self.preview, "manager-dev-linux-amd64"), "ab") as f:
            f.write(b"x")
        self.expect(1, "do not match checksums-dev.txt", self.preview, out)
        self.assertEqual(self.log(), "")

    def test_compare(self):
        dirs = [os.path.join(self.dir, d) for d in "abc"]
        for d in dirs:
            os.mkdir(d)
            for c in ENTRYPOINTS:
                last = {"THIRD_PARTY_NOTICES": b"other\n"} if d == dirs[2] and c != "manager" else {}
                self.write_image(d, c, c + "-dev-image.oci.tar", **last)
        self.expect(0, "provider-cloudhypervisor: identical manifest digest sha256:", "--compare", *dirs[:2])
        self.expect(1, "provider-cloudhypervisor: the manifest digests differ", "--compare", dirs[0], dirs[2])
        self.expect(1, "same directory", "--compare", dirs[0], dirs[0])
        os.remove(os.path.join(dirs[1], "manager-dev-image.oci.tar"))
        self.expect(1, "does not exist", "--compare", *dirs[:2])


if __name__ == "__main__":
    unittest.main()
