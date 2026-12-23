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

"""inspect-image.py: check the contents of a built VirtRigaud image.

    hack/inspect-image.py [--config FILE] [--license FILE] [--platform OS/ARCH]
                          COMPONENT IMAGE
    hack/inspect-image.py --dev [--license FILE] COMPONENT IMAGE

COMPONENT is one of the release images (manager, provider-libvirt,
provider-vsphere, provider-proxmox, kubectl). IMAGE is one of:

  - a tar file written by `docker save` (manifest.json and layers) or an
    OCI image layout in a tar file (index.json and blobs/);
  - a directory holding an OCI image layout (oci-layout, index.json and
    blobs/), as written by `oras copy --to-oci-layout`;
  - a tar file written by `docker export` (the flat container filesystem);
  - a directory holding the image's root filesystem.

Layers are merged in memory (OCI whiteouts and opaque directories are
honoured); nothing is extracted to disk and no symlink is followed outside
the image. The image configuration (entrypoint, user, platform) comes from
the image itself, or from --config: an OCI image config or the JSON written
by `docker inspect`. One of them is required.

Checks, per component:

  - the entrypoint is the expected one and is an executable file in the
    image, and the user resolves to UID 65532 (not root);
  - attribution: /usr/share/licenses/virtrigaud/ holds non-empty LICENSE,
    THIRD_PARTY_NOTICES and third-party-components.json, the inventory names
    the component and the image platform (hack/third-party-notices); for
    kubectl, /usr/share/licenses/kubernetes/LICENSE and a LICENSES/vendor
    tree of non-empty licence files, plus VirtRigaud's LICENSE; LICENSE
    equals --license (default: the repository LICENSE);
  - packages: on Debian based images every installed package in
    var/lib/dpkg/status or var/lib/dpkg/status.d/ has a non-empty
    /usr/share/doc/<package>/copyright, except the allow-listed ones below;
    on Alpine every package in lib/apk/db/installed records a licence;
  - no development-only program (the static qemu-img and Cloud Hypervisor
    builds, the per-host agent and its helpers) is present anywhere; a file
    of such a name that a Debian package installed (dpkg's file lists) is
    the distribution's program and is only noted.

With --dev, IMAGE is a development image (packaging/dev-images, built by
hack/build-dev-images.sh) and COMPONENT is manager or
provider-cloudhypervisor. IMAGE must be an uncompressed OCI image layout tar
file (buildx --output type=oci) of that one linux/amd64 image. It is
untrusted input: sizes are bounded, every blob must match its digest, and the
archive may hold nothing the manifest does not reference. Every layer is
checked on its own, so a file cannot hide below a later layer:

  - no whiteout, hard link, special file, setuid file, extended attribute,
    duplicate or non-canonical path (.., //, backslash, absolute), path
    through a symlink, symlink that leaves the image, or replaced file;
  - the entrypoint is the one expected program, a regular file owned by root
    that nobody else can write; its Go build information names the expected
    main package, linux/amd64 without cgo and the development build tag, and
    its commit equals the image's revision label;
  - no other program: no other ELF file, Go binary, script, or file named
    like a VirtRigaud program, qemu-img or Cloud Hypervisor (also when a
    Debian package claims it), and no file but the entrypoint, the three
    attribution files and those of the base image;
  - the user is exactly 65532:65532, and the labels say that the image is a
    development build;
  - attribution and packages as for a release image, with the inventory of
    the development component (manager-dev, provider-cloudhypervisor-dev).

A development image never passes the release checks, and a release image never
passes --dev. The checks show what the image holds, not that the program is
free of defects. On success the manifest digest is printed last.

Exit status: 0 when every check passes, 1 when one fails, 2 on a usage error
or an unreadable image.
"""

import argparse
import gzip
import hashlib
import io
import json
import os
import posixpath
import re
import stat
import struct
import sys
import tarfile
import zlib

# UID every VirtRigaud image runs as (Kubernetes "nonroot").
NONROOT_UID = 65532

VIRTRIGAUD_LICENSES = "usr/share/licenses/virtrigaud"
KUBERNETES_LICENSES = "usr/share/licenses/kubernetes"
ATTRIBUTION_FILES = ("LICENSE", "THIRD_PARTY_NOTICES", "third-party-components.json")

# Development-only programs, never in a release (hack/verify-release-artifacts.sh,
# internal/devgate/launcher_release_test.go).
DEV_ONLY_RE = re.compile(
    r"^(qemu-img|cloud-hypervisor|vrtg-agent|vrtg-helper|vrtg-launcher|vrtg-authority-signer)([.-]|$)"
)

# Expected contents per component. "packages" is the package database the
# base image must carry: "dpkg" (Debian, also distroless) or "apk" (Alpine).
COMPONENTS = {
    "manager": {
        "entrypoint": ["/manager"],
        "attribution": "virtrigaud",
        "packages": "dpkg",
    },
    "provider-libvirt": {
        "entrypoint": ["/usr/local/bin/provider-libvirt"],
        "attribution": "virtrigaud",
        "packages": "dpkg",
    },
    "provider-vsphere": {
        "entrypoint": ["/usr/local/bin/provider-vsphere"],
        "attribution": "virtrigaud",
        "packages": "dpkg",
    },
    "provider-proxmox": {
        "entrypoint": ["/usr/local/bin/provider-proxmox"],
        "attribution": "virtrigaud",
        "packages": "dpkg",
    },
    "kubectl": {
        "entrypoint": ["/usr/local/bin/kubectl"],
        "attribution": "kubernetes",
        "packages": "apk",
    },
}

# Debian packages installed without /usr/share/doc/<package>/copyright, with
# the reason the gap is accepted. Keyed by package name; applies to every
# Debian based component.
COPYRIGHT_ALLOWLIST = {}


class UsageError(Exception):
    """An argument or the image cannot be used."""


def norm(name):
    """Normalise a path inside the image: no leading ./ or /, no trailing /."""
    name = posixpath.normpath("/" + name.replace("\\", "/")).lstrip("/")
    return "" if name == "." else name


class Entry:
    """One path of the merged image filesystem."""

    __slots__ = ("kind", "mode", "link", "size", "loader")

    def __init__(self, kind, mode, link="", size=0, loader=None):
        self.kind = kind  # "file", "dir", "symlink", "hardlink", "other"
        self.mode = mode
        self.link = link
        self.size = size
        self.loader = loader


class ImageFS:
    """A read-only, merged view of an image filesystem."""

    def __init__(self):
        self.entries = {"": Entry("dir", 0o755)}
        self._children = None

    # --- building -------------------------------------------------------

    def _remove_tree(self, path, keep_self=False):
        prefix = path + "/" if path else ""
        for p in [p for p in self.entries if p.startswith(prefix) and p != path]:
            del self.entries[p]
        if not keep_self and path in self.entries and path != "":
            del self.entries[path]

    def add_layer(self, tf):
        """Apply one layer (an open tarfile) on top of the current state."""
        members = tf.getmembers()
        # Whiteouts apply to the lower layers only, so they go first.
        for m in members:
            name = norm(m.name)
            base = posixpath.basename(name)
            parent = posixpath.dirname(name)
            if base == ".wh..wh..opq":
                self._remove_tree(parent, keep_self=True)
            elif base.startswith(".wh."):
                self._remove_tree(posixpath.join(parent, base[len(".wh."):]))
        for m in members:
            name = norm(m.name)
            base = posixpath.basename(name)
            if base.startswith(".wh.") or name == "":
                continue
            self.add_member(name, m, tf)
        self._children = None

    def add_member(self, name, m, tf):
        if m.isdir():
            e = Entry("dir", m.mode)
        elif m.issym():
            e = Entry("symlink", m.mode, link=m.linkname)
        elif m.islnk():
            e = Entry("hardlink", m.mode, link=norm(m.linkname))
        elif m.isreg():
            e = Entry("file", m.mode, size=m.size, loader=lambda tf=tf, m=m: tf.extractfile(m).read())
        else:
            e = Entry("other", m.mode)
        old = self.entries.get(name)
        if old is not None and old.kind == "dir" and e.kind != "dir":
            self._remove_tree(name)
        # A layer need not list the parent directories of its entries.
        parent = posixpath.dirname(name)
        while parent and parent not in self.entries:
            self.entries[parent] = Entry("dir", 0o755)
            parent = posixpath.dirname(parent)
        self.entries[name] = e

    def add_directory(self, root):
        """Record a root filesystem directory without following symlinks."""
        root = os.path.abspath(root)
        for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
            for n in dirnames + filenames:
                full = os.path.join(dirpath, n)
                name = norm(os.path.relpath(full, root))
                st = os.lstat(full)
                mode = stat.S_IMODE(st.st_mode)
                if stat.S_ISLNK(st.st_mode):
                    e = Entry("symlink", mode, link=os.readlink(full))
                elif stat.S_ISDIR(st.st_mode):
                    e = Entry("dir", mode)
                elif stat.S_ISREG(st.st_mode):
                    e = Entry("file", mode, size=st.st_size, loader=lambda full=full: open(full, "rb").read())
                else:
                    e = Entry("other", mode)
                self.entries[name] = e
        self._children = None

    # --- reading --------------------------------------------------------

    def resolve(self, path, follow_last=True, depth=0):
        """Resolve path inside the image, following symlinks within it.

        Returns the normalised path of the final entry, or None if a
        component does not exist or symlinks loop."""
        if depth > 40:
            return None
        parts = [p for p in norm(path).split("/") if p]
        cur = ""
        for i, part in enumerate(parts):
            nxt = posixpath.join(cur, part) if cur else part
            e = self.entries.get(nxt)
            if e is None:
                return None
            last = i == len(parts) - 1
            if e.kind == "symlink" and (follow_last or not last):
                target = e.link if e.link.startswith("/") else posixpath.join("/" + cur, e.link)
                rest = "/".join(parts[i + 1:])
                return self.resolve(posixpath.join(target, rest) if rest else target, follow_last, depth + 1)
            cur = nxt
        return cur

    def entry(self, path):
        p = self.resolve(path)
        if p is None:
            return None, None
        e = self.entries[p]
        seen = 0
        while e.kind == "hardlink" and seen < 40:
            p = self.resolve(e.link)
            if p is None:
                return None, None
            e = self.entries[p]
            seen += 1
        return p, e

    def is_file(self, path):
        _, e = self.entry(path)
        return e is not None and e.kind == "file"

    def is_dir(self, path):
        _, e = self.entry(path)
        return e is not None and e.kind == "dir"

    def read(self, path):
        _, e = self.entry(path)
        if e is None or e.kind != "file":
            return None
        return e.loader()

    def mode(self, path):
        _, e = self.entry(path)
        return None if e is None else e.mode

    def children(self, path):
        if self._children is None:
            self._children = {}
            for p in self.entries:
                if p:
                    self._children.setdefault(posixpath.dirname(p), []).append(posixpath.basename(p))
        p = self.resolve(path)
        return sorted(self._children.get(p, [])) if p is not None else []

    def walk_files(self, path):
        """Every regular file under path (resolved), as image paths."""
        top = self.resolve(path)
        if top is None:
            return []
        prefix = top + "/" if top else ""
        return sorted(p for p, e in self.entries.items() if p.startswith(prefix) and e.kind in ("file", "hardlink"))


# --- loading images ----------------------------------------------------------


def open_layer(data_or_file):
    """Open a layer blob (tar, possibly gzip-compressed) as a tarfile."""
    return tarfile.open(fileobj=data_or_file, mode="r:*")


class Source:
    """Reads named blobs from an OCI layout or a docker save archive."""

    def __init__(self, path):
        self.path = path
        self.tar = None
        if os.path.isfile(path):
            try:
                self.tar = tarfile.open(path, mode="r:*")
            except tarfile.TarError as err:
                raise UsageError(f"{path}: not a tar file: {err}")
            self.names = {norm(m.name): m for m in self.tar.getmembers()}

    def has(self, name):
        if self.tar is not None:
            return name in self.names
        return os.path.isfile(os.path.join(self.path, name))

    def open(self, name):
        if self.tar is not None:
            m = self.names.get(name)
            if m is None or not m.isreg():
                raise UsageError(f"{self.path}: no {name}")
            return self.tar.extractfile(m)
        return open(os.path.join(self.path, name), "rb")

    def json(self, name):
        with self.open(name) as f:
            return json.load(f)


def blob(digest):
    algo, _, hexpart = digest.partition(":")
    if not re.fullmatch(r"[a-z0-9]+", algo) or not re.fullmatch(r"[a-f0-9]+", hexpart):
        raise UsageError(f"bad digest {digest!r}")
    return f"blobs/{algo}/{hexpart}"


def pick_manifest(src, index, platform):
    """Follow an OCI index to the image manifest for platform."""
    for _ in range(4):
        manifests = index.get("manifests") or []
        if not manifests:
            raise UsageError("OCI index lists no manifest")
        chosen = None
        for d in manifests:
            p = d.get("platform") or {}
            if platform is None or f"{p.get('os')}/{p.get('architecture')}" == platform:
                chosen = d
                break
        if chosen is None:
            if len(manifests) == 1 and not manifests[0].get("platform"):
                chosen = manifests[0]
            else:
                raise UsageError(f"no manifest for platform {platform}")
        doc = src.json(blob(chosen["digest"]))
        if "layers" in doc:
            return doc
        index = doc
    raise UsageError("OCI index nesting is too deep")


def load_image(path, platform):
    """Return (ImageFS, config dict or None, description)."""
    fs = ImageFS()
    if os.path.isdir(path) and not os.path.isfile(os.path.join(path, "oci-layout")):
        fs.add_directory(path)
        return fs, None, "root filesystem directory"
    src = Source(path)
    if src.has("manifest.json"):
        # docker save: [{"Config": ..., "Layers": [...]}]
        manifest = src.json("manifest.json")
        if not isinstance(manifest, list) or len(manifest) != 1:
            raise UsageError(f"{path}: manifest.json must describe exactly one image")
        config = src.json(norm(manifest[0]["Config"]))
        for layer in manifest[0]["Layers"]:
            with src.open(norm(layer)) as f:
                fs.add_layer(open_layer(io.BytesIO(f.read())))
        return fs, config, "docker save archive"
    if src.has("index.json") and src.has("oci-layout"):
        manifest = pick_manifest(src, src.json("index.json"), platform)
        config = src.json(blob(manifest["config"]["digest"]))
        for layer in manifest["layers"]:
            mt = layer.get("mediaType", "")
            if "tar" not in mt:
                raise UsageError(f"{path}: unsupported layer media type {mt}")
            with src.open(blob(layer["digest"])) as f:
                data = f.read()
            if mt.endswith("+zstd"):
                raise UsageError(f"{path}: zstd layers are not supported")
            fs.add_layer(open_layer(io.BytesIO(data)))
        return fs, config, "OCI image layout"
    if src.tar is not None:
        # docker export: the flat container filesystem in one tar.
        fs.add_layer(src.tar)
        return fs, None, "container filesystem archive"
    raise UsageError(f"{path}: not an image, an image archive or a filesystem")


def normalise_config(doc):
    """Return {entrypoint, user, platform} from an OCI config or docker inspect."""
    if isinstance(doc, list):
        if len(doc) != 1:
            raise UsageError("docker inspect output must describe exactly one image")
        doc = doc[0]
    if not isinstance(doc, dict):
        raise UsageError("image configuration is not a JSON object")
    cfg = doc.get("config") if "config" in doc else doc.get("Config")
    if not isinstance(cfg, dict):
        raise UsageError("image configuration has no config section")
    os_ = doc.get("os") or doc.get("Os")
    arch = doc.get("architecture") or doc.get("Architecture")
    return {
        "entrypoint": cfg.get("Entrypoint"),
        "user": cfg.get("User") or "",
        "platform": f"{os_}/{arch}" if os_ and arch else None,
    }


# --- checks --------------------------------------------------------------------


class Report:
    def __init__(self):
        self.failures = 0

    def ok(self, msg):
        print(f"ok    {msg}")

    def fail(self, msg):
        print(f"FAIL  {msg}")
        self.failures += 1

    def note(self, msg):
        print(f"note  {msg}")

    def check(self, cond, ok_msg, fail_msg):
        if cond:
            self.ok(ok_msg)
        else:
            self.fail(fail_msg)
        return cond


def passwd_uid(fs, name):
    data = fs.read("etc/passwd")
    if data is None:
        return None
    for line in data.decode("utf-8", "replace").splitlines():
        f = line.split(":")
        if len(f) >= 3 and f[0] == name and f[2].isdigit():
            return int(f[2])
    return None


def check_config(fs, cfg, spec, rep):
    ep = cfg["entrypoint"]
    rep.check(ep == spec["entrypoint"], f"entrypoint {json.dumps(ep)}",
              f"entrypoint is {json.dumps(ep)}, want {json.dumps(spec['entrypoint'])}")
    if ep:
        mode = fs.mode(ep[0])
        rep.check(fs.is_file(ep[0]) and mode is not None and mode & 0o111,
                  f"{ep[0]} is an executable file",
                  f"entrypoint {ep[0]} is not an executable file in the image")
    user = cfg["user"]
    name = user.split(":", 1)[0]
    uid = int(name) if name.isdigit() else passwd_uid(fs, name)
    rep.check(uid == NONROOT_UID, f"user {user!r} is UID {uid}",
              f"user {user!r} resolves to UID {uid}, want {NONROOT_UID}")


def nonempty(fs, path):
    data = fs.read(path)
    return data is not None and len(data.strip()) > 0


def check_attribution(fs, component, spec, platform, license_text, rep):
    base = VIRTRIGAUD_LICENSES
    if spec["attribution"] == "virtrigaud":
        for f in ATTRIBUTION_FILES:
            p = f"{base}/{f}"
            rep.check(nonempty(fs, p), f"/{p} present", f"/{p} missing or empty")
        raw = fs.read(f"{base}/third-party-components.json")
        if raw:
            try:
                inv = json.loads(raw)
            except ValueError as err:
                rep.fail(f"/{base}/third-party-components.json is not JSON: {err}")
                inv = None
            if isinstance(inv, dict):
                rep.check(inv.get("component") == component,
                          f"inventory names component {component}",
                          f"inventory names component {inv.get('component')!r}, want {component}")
                plats = inv.get("platforms") or []
                if platform:
                    rep.check(platform in plats, f"inventory covers {platform}",
                              f"inventory covers {plats}, not the image platform {platform}")
                mods = inv.get("modules")
                rep.check(isinstance(mods, list) and len(mods) > 0,
                          f"inventory attributes {len(mods) if isinstance(mods, list) else 0} modules",
                          "inventory attributes no module")
    else:
        kbase = KUBERNETES_LICENSES
        rep.check(nonempty(fs, f"{kbase}/LICENSE"), f"/{kbase}/LICENSE present",
                  f"/{kbase}/LICENSE missing or empty")
        vendor = [p for p in fs.walk_files(f"{kbase}/LICENSES/vendor") if posixpath.basename(p) == "LICENSE"]
        empty = [p for p in fs.walk_files(f"{kbase}/LICENSES") if posixpath.basename(p) == "LICENSE" and not nonempty(fs, p)]
        rep.check(len(vendor) > 0, f"/{kbase}/LICENSES/vendor holds {len(vendor)} licence files",
                  f"/{kbase}/LICENSES/vendor holds no licence file")
        rep.check(not empty, "no empty licence file under LICENSES/",
                  f"empty licence files: {', '.join('/' + p for p in empty)}")
        rep.check(nonempty(fs, f"{base}/LICENSE"), f"/{base}/LICENSE present",
                  f"/{base}/LICENSE missing or empty")
    if license_text is not None and nonempty(fs, f"{base}/LICENSE"):
        rep.check(fs.read(f"{base}/LICENSE") == license_text, f"/{base}/LICENSE is the repository LICENSE",
                  f"/{base}/LICENSE differs from the repository LICENSE")


def parse_stanzas(text):
    """Parse Debian control style stanzas (also Alpine's installed db)."""
    out = []
    cur = {}
    key = None
    for line in text.splitlines():
        if not line.strip():
            if cur:
                out.append(cur)
            cur, key = {}, None
            continue
        if line[0] in " \t" and key:
            cur[key] += "\n" + line.strip()
            continue
        k, sep, v = line.partition(":")
        if sep:
            key = k.strip()
            cur[key] = v.strip()
    if cur:
        out.append(cur)
    return out


def dpkg_packages(fs):
    """Installed packages from var/lib/dpkg/status or status.d/ (distroless)."""
    pkgs = []
    found = False
    data = fs.read("var/lib/dpkg/status")
    if data is not None:
        found = True
        for s in parse_stanzas(data.decode("utf-8", "replace")):
            if s.get("Package") and s.get("Status", "").endswith(" installed"):
                pkgs.append(s["Package"])
    if fs.is_dir("var/lib/dpkg/status.d"):
        found = True
        for n in fs.children("var/lib/dpkg/status.d"):
            if n.endswith(".md5sums"):
                continue
            raw = fs.read(f"var/lib/dpkg/status.d/{n}")
            if raw is None:
                continue
            for s in parse_stanzas(raw.decode("utf-8", "replace")):
                if s.get("Package"):
                    pkgs.append(s["Package"])
    return (sorted(set(pkgs)) if found else None)


def check_packages(fs, spec, rep):
    if spec["packages"] == "dpkg":
        pkgs = dpkg_packages(fs)
        if pkgs is None:
            rep.fail("no dpkg database (var/lib/dpkg/status or var/lib/dpkg/status.d/)")
            return
        if not pkgs:
            rep.fail("the dpkg database lists no installed package")
            return
        missing, allowed = [], []
        for p in pkgs:
            if nonempty(fs, f"usr/share/doc/{p}/copyright"):
                continue
            (allowed if p in COPYRIGHT_ALLOWLIST else missing).append(p)
        for p in allowed:
            rep.note(f"{p} has no /usr/share/doc/{p}/copyright (allowed: {COPYRIGHT_ALLOWLIST[p]})")
        rep.check(not missing, f"{len(pkgs)} Debian packages carry /usr/share/doc/<package>/copyright",
                  f"Debian packages without /usr/share/doc/<package>/copyright: {', '.join(missing)}")
    else:
        data = fs.read("lib/apk/db/installed")
        if data is None:
            rep.fail("no Alpine package database (lib/apk/db/installed)")
            return
        stanzas = [s for s in parse_stanzas(data.decode("utf-8", "replace")) if s.get("P")]
        if not stanzas:
            rep.fail("the Alpine package database lists no package")
            return
        nolic = [s["P"] for s in stanzas if not s.get("L")]
        rep.check(not nolic, f"{len(stanzas)} Alpine packages record a licence",
                  f"Alpine packages without a recorded licence: {', '.join(nolic)}")


def dpkg_owned(fs):
    """Paths installed by Debian packages (dpkg info lists, distroless md5sums)."""
    owned = set()
    for d, suffix in (("var/lib/dpkg/info", ".list"), ("var/lib/dpkg/status.d", ".md5sums"),
                      ("var/lib/dpkg/info", ".md5sums")):
        for n in fs.children(d):
            if not n.endswith(suffix):
                continue
            raw = fs.read(f"{d}/{n}")
            if raw is None:
                continue
            for line in raw.decode("utf-8", "replace").splitlines():
                path = line.split("  ", 1)[1] if suffix == ".md5sums" and "  " in line else line
                if path.strip():
                    owned.add(norm(path.strip()))
    return owned


def check_dev_only(fs, rep):
    """No development-only program. A file of the same name that a Debian
    package installed (provider-vsphere's qemu-img from qemu-utils) is the
    distribution's program, attributed by its copyright file, and is noted."""
    hits = sorted(p for p, e in fs.entries.items()
                  if p and e.kind in ("file", "hardlink", "symlink") and DEV_ONLY_RE.match(posixpath.basename(p)))
    owned = dpkg_owned(fs) if hits else set()
    packaged = [p for p in hits if p in owned]
    hits = [p for p in hits if p not in owned]
    for p in packaged:
        rep.note(f"/{p} is installed by a Debian package, not a VirtRigaud development build")
    rep.check(not hits, "no development-only program",
              f"development-only programs present: {', '.join('/' + p for p in hits)}")


# --- development images (--dev) ------------------------------------------------

# The Go build tag of the development builds (internal/devgate.BuildTag).
DEV_BUILD_TAG = "virtrigaud_dev"

# The development images (packaging/dev-images). "attribution" and "packages"
# are as in COMPONENTS; "inventory" is the component name in the attribution
# (hack/third-party-notices), "main" the package the program is built from.
DEV_COMPONENTS = {
    "manager": {
        "entrypoint": ["/manager"],
        "attribution": "virtrigaud",
        "packages": "dpkg",
        "inventory": "manager-dev",
        "main": "github.com/projectbeskar/virtrigaud/cmd/manager",
        "title": "virtrigaud-dev/manager",
    },
    "provider-cloudhypervisor": {
        "entrypoint": ["/usr/local/bin/provider-cloudhypervisor"],
        "attribution": "virtrigaud",
        "packages": "dpkg",
        "inventory": "provider-cloudhypervisor-dev",
        "main": "github.com/projectbeskar/virtrigaud/cmd/provider-cloudhypervisor",
        "title": "virtrigaud-dev/provider-cloudhypervisor",
    },
}
DEV_PLATFORM = "linux/amd64"
DEV_USER = "65532:65532"
DEV_DESCRIPTION = "development build. NOT FOR PRODUCTION USE."

# Names no file of a development image but its entrypoint may have: every
# program of cmd/, qemu, and Cloud Hypervisor with its firmware.
DEV_PROGRAM_RE = re.compile(
    r"^(manager|provider-[a-z0-9]+|vrtg|vcts|virtrigaud|alpha-to-beta-dryrun|qemu|cloud-hypervisor|cloudhv|ch-remote)([.-]|$)",
    re.IGNORECASE)

# Files of the base image that no package's file list names (Debian
# configuration files, and files the distroless build writes). Every other
# regular file must be in a package's list, or be the entrypoint or one of
# the attribution files. A base update that adds a file fails here and gets
# reviewed.
DEV_BASE_FILES = frozenset((
    "etc/debian_version", "etc/dpkg/origins/debian", "etc/ethertypes", "etc/group", "etc/host.conf", "etc/issue",
    "etc/issue.net", "etc/mime.types", "etc/nsswitch.conf", "etc/passwd", "etc/protocols", "etc/rpc", "etc/services",
    "etc/ssl/certs/ca-certificates.crt", "etc/update-motd.d/10-uname",
))
DEV_BASE_PACKAGE_DB_RE = re.compile(r"^var/lib/dpkg/status\.d/[a-z0-9][a-z0-9.+-]*$")
# The one script of the base image (Debian's base-files; there is no shell).
DEV_BASE_SCRIPTS = frozenset(("etc/update-motd.d/10-uname",))
# The one file of the base image that a later base layer replaces.
DEV_BASE_REPLACED = frozenset(("usr/lib/os-release",))
# The one absolute symlink of the base image (Debian's tzdata).
DEV_BASE_ABSOLUTE_LINKS = {"usr/share/zoneinfo/localtime": "/etc/localtime"}
DEV_ENV = frozenset(("PATH", "SSL_CERT_FILE"))

# Bounds on an untrusted archive.
DEV_MAX_ARCHIVE = 1 << 30
DEV_MAX_DOCUMENT = 1 << 20
DEV_MAX_LAYER = 512 << 20
DEV_MAX_TOTAL = 1 << 30
DEV_MAX_LAYERS = 64
DEV_MAX_MEMBERS = 50000

GO_BUILDINFO_MAGIC = b"\xff Go buildinf:"
OCI_MANIFEST = "application/vnd.oci.image.manifest.v1+json"
OCI_CONFIG = "application/vnd.oci.image.config.v1+json"
OCI_LAYER = "application/vnd.oci.image.layer.v1.tar"


class DevArchive:
    """An OCI image layout tar file, read as untrusted input. Any deviation
    from a plain layout of one image raises UsageError."""

    def __init__(self, path):
        if not os.path.isfile(path):
            raise UsageError("--dev needs an OCI image layout tar file")
        if os.path.getsize(path) > DEV_MAX_ARCHIVE:
            raise UsageError(f"the archive is larger than {DEV_MAX_ARCHIVE} bytes")
        self.tar = tarfile.open(path, mode="r:")
        self.members = {}
        self.used = set()
        for m in self.tar:
            name = m.name[2:] if m.name.startswith("./") else m.name
            if len(self.members) > 4 * DEV_MAX_LAYERS:
                raise UsageError("the archive has too many members")
            if m.isdir() and name in (".", "blobs", "blobs/sha256"):
                continue
            if not m.isreg() or m.issparse() or not re.fullmatch(r"oci-layout|index\.json|blobs/sha256/[0-9a-f]{64}", name):
                raise UsageError(f"unexpected archive member {m.name!a}")
            if name in self.members:
                raise UsageError(f"duplicate archive member {name}")
            self.members[name] = m

    def read(self, name, limit):
        m = self.members.get(name)
        if m is None:
            raise UsageError(f"the archive has no {name}")
        if m.size > limit:
            raise UsageError(f"{name} is larger than {limit} bytes")
        data = self.tar.extractfile(m).read()
        if len(data) != m.size:
            raise UsageError(f"{name} is truncated")
        self.used.add(name)
        return data

    def blob(self, desc, limit):
        """The blob a descriptor names, checked against its digest and size."""
        digest = desc["digest"]
        if not isinstance(digest, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
            raise UsageError(f"bad digest {digest!a}")
        data = self.read(f"blobs/sha256/{digest[7:]}", limit)
        if len(data) != desc["size"] or hashlib.sha256(data).hexdigest() != digest[7:]:
            raise UsageError(f"blob {digest} does not match its descriptor")
        return data


def strict_json(data):
    """Parse a JSON object, refusing duplicate keys (parsers disagree on them)."""
    def pairs(items):
        out = dict(items)
        if len(out) != len(items):
            raise UsageError("a JSON object has a duplicate key")
        return out
    doc = json.loads(data, object_pairs_hook=pairs)
    if not isinstance(doc, dict):
        raise UsageError("a JSON document of the image is not an object")
    return doc


def gunzip(data, limit):
    with gzip.GzipFile(fileobj=io.BytesIO(data)) as f:
        out = f.read(limit + 1)
    if len(out) > limit:
        raise UsageError(f"a layer is larger than {limit} bytes uncompressed")
    return out


def load_dev_image(path):
    """Return (manifest digest, config document, list of layers), each layer
    the bytes of its uncompressed tar."""
    src = DevArchive(path)
    if strict_json(src.read("oci-layout", DEV_MAX_DOCUMENT)).get("imageLayoutVersion") != "1.0.0":
        raise UsageError("unsupported OCI image layout version")
    manifests = strict_json(src.read("index.json", DEV_MAX_DOCUMENT)).get("manifests")
    if not isinstance(manifests, list) or len(manifests) != 1:
        raise UsageError("index.json must list exactly one manifest")
    desc = manifests[0]
    if desc.get("mediaType") != OCI_MANIFEST:
        raise UsageError(f"index.json names a {desc.get('mediaType')!a}, want one image manifest")
    manifest = strict_json(src.blob(desc, DEV_MAX_DOCUMENT))
    if manifest.get("mediaType", OCI_MANIFEST) != OCI_MANIFEST or "manifests" in manifest:
        raise UsageError("the image manifest is not an OCI image manifest")
    if manifest["config"].get("mediaType") != OCI_CONFIG:
        raise UsageError("the image configuration is not an OCI image configuration")
    config = strict_json(src.blob(manifest["config"], DEV_MAX_DOCUMENT))
    descs, diff_ids = manifest["layers"], config["rootfs"]["diff_ids"]
    if not 0 < len(descs) <= DEV_MAX_LAYERS or len(descs) != len(diff_ids):
        raise UsageError("the layers of the manifest and the configuration do not match")
    layers, total = [], 0
    for d, diff_id in zip(descs, diff_ids):
        if d.get("mediaType") not in (OCI_LAYER, OCI_LAYER + "+gzip") or d.get("urls"):
            raise UsageError(f"unsupported layer {d.get('mediaType')!a}")
        data = src.blob(d, DEV_MAX_LAYER)
        if d["mediaType"].endswith("+gzip"):
            data = gunzip(data, DEV_MAX_LAYER)
        if "sha256:" + hashlib.sha256(data).hexdigest() != diff_id:
            raise UsageError(f"layer {d['digest']} does not match its diff ID")
        total += len(data)
        if total > DEV_MAX_TOTAL:
            raise UsageError(f"the layers are larger than {DEV_MAX_TOTAL} bytes")
        layers.append(data)
    extra = sorted(set(src.members) - src.used)
    if extra:
        raise UsageError(f"the archive holds files the manifest does not reference: {', '.join(extra)}")
    return desc["digest"], config, layers


def symlink_escapes(name, target):
    """Whether a symlink is absolute or leaves the image root."""
    if not target or target.startswith("/") or "\\" in target:
        return True
    depth = name.count("/")
    for part in target.split("/"):
        if part == "..":
            depth -= 1
            if depth < 0:
                return True
        elif part not in ("", "."):
            depth += 1
    return False


def dev_member_problems(name, m, kind, content, is_entry):
    """What is wrong with one member of a layer on its own: its attributes,
    and whether it is a program that is not the entrypoint."""
    out = []
    if any(k.startswith(("SCHILY.xattr.", "LIBARCHIVE.xattr.")) for k in m.pax_headers):
        out.append("has extended attributes")
    if kind == "symlink" and symlink_escapes(name, m.linkname) and DEV_BASE_ABSOLUTE_LINKS.get(name) != m.linkname:
        out.append(f"links to {m.linkname!a}, outside the image")
    if kind != "dir" and not is_entry and DEV_PROGRAM_RE.match(posixpath.basename(name)):
        out.append("is named like a program the image must not hold")
    if kind != "file":
        return out
    if m.mode & 0o6000:
        out.append("is setuid or setgid")
    if m.mode & 0o022 or m.uid != 0 or m.gid != 0:
        out.append("is not owned by root or is writable by others")
    if not is_entry:
        if content.startswith(b"\x7fELF"):
            out.append("is an ELF program")
        if GO_BUILDINFO_MAGIC in content:
            out.append("holds Go build information")
        if content.startswith(b"#!") and name not in DEV_BASE_SCRIPTS:
            out.append("is a script")
    return out


def check_dev_layers(layers, entrypoint, rep):
    """Merge the layers, checking every member of every layer. Returns the
    merged ImageFS and whether the entrypoint is a regular file."""
    fs = ImageFS()
    bad = []
    seen = {}  # path -> kind, over all layers
    for i, data in enumerate(layers):
        tf = tarfile.open(fileobj=io.BytesIO(data), mode="r:")
        in_layer = set()
        for n, m in enumerate(tf):
            if n >= DEV_MAX_MEMBERS:
                raise UsageError(f"layer {i} has more than {DEV_MAX_MEMBERS} members")
            where = f"layer {i}: {m.name!a}"
            name = m.name[2:] if m.name.startswith("./") else m.name
            if name in (".", "") and m.isdir():
                continue
            if name != norm(name) or not name.isprintable():
                bad.append(f"{where} is not a canonical path inside the image")
                continue
            if name in in_layer:
                bad.append(f"{where} is a duplicate")
            in_layer.add(name)
            if posixpath.basename(name).startswith(".wh."):
                bad.append(f"{where} is a whiteout")
                continue
            if m.issparse() or not (m.isreg() or m.isdir() or m.issym()):
                bad.append(f"{where} is a hard link, a sparse file or a special file")
                continue
            kind = "dir" if m.isdir() else "symlink" if m.issym() else "file"
            old = seen.get(name)
            if old is not None and not (old == kind == "dir") and not (old == kind == "file" and name in DEV_BASE_REPLACED):
                bad.append(f"{where} replaces an earlier entry")
            seen[name] = kind
            content = tf.extractfile(m).read() if kind == "file" else b""
            if kind == "file" and len(content) != m.size:
                raise UsageError(f"{where} is truncated")
            is_entry = kind == "file" and name == entrypoint
            bad += [f"{where} {p}" for p in dev_member_problems(name, m, kind, content, is_entry)]
            fs.add_member(name, m, tf)
        # tarfile stops without an error at a damaged header; other readers
        # may not. Only zero padding may follow the last member.
        if data[tf.offset:].strip(b"\0"):
            raise UsageError(f"layer {i} has data after its last member")
        # Python applies global pax headers to members, container runtimes do not.
        if tf.pax_headers:
            raise UsageError(f"layer {i} has a global pax header")
    for name in sorted(seen):
        parent = posixpath.dirname(name)
        while parent:
            if seen.get(parent, "dir") != "dir":
                bad.append(f"{name!a} is below {parent!a}, which is a {seen[parent]}")
                break
            parent = posixpath.dirname(parent)
    for b in bad:
        rep.fail(b)
    if not bad:
        rep.ok(f"{len(layers)} layers: no whiteout, link or replacement, and no other program in any layer")
    return fs, seen.get(entrypoint) == "file"


def go_uvarint(data, pos):
    """Decode the unsigned varint at pos; return it and the next position."""
    val = shift = 0
    while shift <= 63:
        b = data[pos]
        pos += 1
        val |= (b & 0x7F) << shift
        if b < 0x80:
            return val, pos
        shift += 7
    raise ValueError("bad varint")


def go_buildinfo(data):
    """What `go version -m` reads, from the .go.buildinfo section of a 64-bit
    little-endian ELF file: (Go version, build settings, main package path).
    None when there is no such section or it is malformed."""
    try:
        if data[:6] != b"\x7fELF\x02\x01":
            return None
        shoff = struct.unpack_from("<Q", data, 0x28)[0]
        shentsize, shnum, shstrndx = struct.unpack_from("<HHH", data, 0x3A)
        # Each header: name, type, flags, address, offset, size.
        sections = [struct.unpack_from("<IIQQQQ", data, shoff + i * shentsize) for i in range(shnum)]
        names = data[sections[shstrndx][4]:sections[shstrndx][4] + sections[shstrndx][5]]
        infos = [s for s in sections if names[s[0]:].split(b"\0", 1)[0] == b".go.buildinfo"]
        if len(infos) != 1:
            return None
        info = data[infos[0][4]:infos[0][4] + infos[0][5]]
        # Flag 2: the strings follow inline (every Go since 1.18).
        if not info.startswith(GO_BUILDINFO_MAGIC) or not info[15] & 2:
            return None
        n, pos = go_uvarint(info, 32)
        version = info[pos:pos + n].decode("ascii")
        n, pos = go_uvarint(info, pos + n)
        mod = info[pos:pos + n]
        if len(mod) != n or n < 33 or mod[-17:-16] != b"\n":
            return None
        settings, main = {}, None
        for line in mod[16:-16].decode("utf-8").split("\n"):
            f = line.split("\t")
            if f[0] == "path" and len(f) == 2 and main is None:
                main = f[1]
            elif f[0] == "build" and len(f) == 2:
                key, _, value = f[1].partition("=")
                if key in settings:
                    return None
                settings[key] = value
        return version, settings, main
    except (struct.error, IndexError, ValueError):
        return None


def check_dev_program(fs, spec, present, revision, rep):
    path = spec["entrypoint"][0]
    if not rep.check(present, f"{path} is a regular file of the image", f"{path} is missing or not a regular file"):
        return
    info = go_buildinfo(fs.read(path))
    if not rep.check(info is not None, f"{path} carries Go build information",
                     f"{path} is not a Go program with readable build information"):
        return
    version, settings, main = info
    rep.check(main == spec["main"], f"{path} is built from {main} with {version!a}",
              f"{path} is built from {main!a}, want {spec['main']}")
    tags = settings.get("-tags", "")
    rep.check(DEV_BUILD_TAG in tags.split(","), f"{path} is a development build ({DEV_BUILD_TAG} build tag)",
              f"{path} is not a development build: its build tags are {tags!a}")
    target = f"{settings.get('GOOS')}/{settings.get('GOARCH')}"
    cgo = settings.get("CGO_ENABLED")
    rep.check(target == DEV_PLATFORM and cgo == "0", f"{path} is built for {target} without cgo",
              f"{path} is built for {target!a} with CGO_ENABLED={cgo!a}, want {DEV_PLATFORM} without cgo")
    rev, modified = settings.get("vcs.revision") or "", settings.get("vcs.modified")
    rep.check(re.fullmatch(r"[0-9a-f]{40}", rev) and rev == revision and modified == "false",
              f"{path} is stamped with commit {rev}, the image's revision label",
              f"{path} is stamped with commit {rev!a} (modified: {modified!a}), the revision label is {revision!a}")


def check_dev_config(config, spec, rep):
    """Check the image configuration; return the revision label."""
    cfg = config["config"]
    labels = cfg.get("Labels") or {}
    platform = f"{config.get('os')}/{config.get('architecture')}"
    rep.check(platform == DEV_PLATFORM, f"platform {platform}", f"platform is {platform!a}, want {DEV_PLATFORM}")
    user, cmd = cfg.get("User"), cfg.get("Cmd")
    rep.check(user == DEV_USER, f"user is exactly {DEV_USER}", f"user is {user!a}, want {DEV_USER}")
    rep.check(not cmd, "no default arguments", f"the image sets default arguments {cmd!a}")
    env = sorted({e.partition("=")[0] for e in cfg.get("Env") or []} - DEV_ENV)
    rep.check(not env, "no environment but the base image's", f"the image sets the environment variables {env!a}")
    title = labels.get("org.opencontainers.image.title")
    rep.check(title == spec["title"], f"title label {title}", f"title label is {title!a}, want {spec['title']}")
    desc = labels.get("org.opencontainers.image.description") or ""
    rep.check(DEV_DESCRIPTION in desc, "the description label says it is a development build",
              f"the description label {desc!a} does not say {DEV_DESCRIPTION!r}")
    version = labels.get("org.opencontainers.image.version") or ""
    rep.check(re.fullmatch(r"v[0-9A-Za-z.-]+\+dev", version), f"version label {version}",
              f"version label {version!a} is not a +dev version")
    return labels.get("org.opencontainers.image.revision")


def check_dev_files(fs, entrypoint, rep):
    """Every regular file is the entrypoint, attribution, or the base image's."""
    ours = {entrypoint} | {f"{VIRTRIGAUD_LICENSES}/{f}" for f in ATTRIBUTION_FILES}
    owned = dpkg_owned(fs)
    extra = [p for p, e in sorted(fs.entries.items())
             if e.kind == "file" and p not in ours and not DEV_BASE_PACKAGE_DB_RE.match(p)
             and (p.startswith(VIRTRIGAUD_LICENSES + "/") or p not in owned and p not in DEV_BASE_FILES)]
    rep.check(not extra, "no file but the program, its attribution and the base image's",
              f"unexpected files: {extra[:20]!a}")


def inspect_dev(component, image, license_text):
    """Check a development image; return the exit status."""
    spec = DEV_COMPONENTS[component]
    entrypoint = norm(spec["entrypoint"][0])
    rep = Report()
    try:
        digest, config, layers = load_dev_image(image)
        print(f"inspect development image {component} from {image} (OCI image layout, {len(layers)} layers)")
        fs, present = check_dev_layers(layers, entrypoint, rep)
        cfg = normalise_config(config)
        revision = check_dev_config(config, spec, rep)
        check_config(fs, cfg, spec, rep)
        check_dev_program(fs, spec, present, revision, rep)
        check_dev_files(fs, entrypoint, rep)
        check_attribution(fs, spec["inventory"], spec, cfg["platform"], license_text, rep)
        check_packages(fs, spec, rep)
    except (UsageError, OSError, ValueError, LookupError, TypeError, AttributeError, tarfile.TarError, EOFError,
            zlib.error, RecursionError) as err:
        print(f"inspect-image: {image}: {type(err).__name__}: {str(err)!a}", file=sys.stderr)
        return 2
    if rep.failures:
        print(f"{component} (development): {rep.failures} check(s) failed")
        return 1
    print(f"{component} (development): all checks passed")
    print(f"digest {digest}")
    return 0


def main(argv):
    ap = argparse.ArgumentParser(add_help=True, usage=__doc__.split("\n\n")[1].strip())
    ap.add_argument("--config", help="OCI image config or `docker inspect` JSON")
    ap.add_argument("--license", help="expected VirtRigaud LICENSE (default: the repository LICENSE)")
    ap.add_argument("--platform", default="linux/amd64", help="platform to pick from a multi-platform layout")
    ap.add_argument("--dev", action="store_true", help="IMAGE is a development image (packaging/dev-images)")
    ap.add_argument("component")
    ap.add_argument("image")
    try:
        args = ap.parse_args(argv)
    except SystemExit as e:
        return 2 if e.code else 0
    components = DEV_COMPONENTS if args.dev else COMPONENTS
    spec = components.get(args.component)
    if spec is None:
        print(f"inspect-image: unknown component {args.component!r} (want one of {', '.join(components)})", file=sys.stderr)
        return 2
    if args.dev and (args.config or args.platform != DEV_PLATFORM):
        print("inspect-image: --dev reads the configuration and the platform from the image only", file=sys.stderr)
        return 2
    if not os.path.exists(args.image):
        print(f"inspect-image: {args.image}: no such file or directory", file=sys.stderr)
        return 2
    lic_path = args.license or os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "LICENSE")
    license_text = None
    if os.path.isfile(lic_path):
        with open(lic_path, "rb") as f:
            license_text = f.read()
    elif args.license:
        print(f"inspect-image: {args.license}: no such file", file=sys.stderr)
        return 2
    if args.dev:
        return inspect_dev(args.component, args.image, license_text)
    try:
        fs, image_cfg, kind = load_image(args.image, args.platform)
        cfg_doc = image_cfg
        if args.config:
            with open(args.config, "rb") as f:
                cfg_doc = json.load(f)
        if cfg_doc is None:
            raise UsageError("no image configuration: pass --config (docker inspect output) with a filesystem")
        cfg = normalise_config(cfg_doc)
    except (UsageError, OSError, ValueError, KeyError, tarfile.TarError, EOFError, gzip.BadGzipFile) as err:
        print(f"inspect-image: {err}", file=sys.stderr)
        return 2

    platform = cfg["platform"]
    print(f"inspect {args.component} from {args.image} ({kind}, {platform or 'platform unknown'})")
    rep = Report()
    check_config(fs, cfg, spec, rep)
    check_attribution(fs, args.component, spec, platform, license_text, rep)
    check_packages(fs, spec, rep)
    check_dev_only(fs, rep)
    if rep.failures:
        print(f"{args.component}: {rep.failures} check(s) failed")
        return 1
    print(f"{args.component}: all checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
