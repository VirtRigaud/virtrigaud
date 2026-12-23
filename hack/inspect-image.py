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
    hack/inspect-image.py --dev [--license FILE] [--program-sha256 HEX]
                          [--dev-images DIR] COMPONENT IMAGE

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
untrusted input, and only the exact shape BuildKit writes for these images is
accepted:

  - tar files (the archive and the added layers) hold only plain ustar
    headers of files and directories, with every number in the one form
    BuildKit writes: no links, special files, pax or GNU extension headers,
    old-style types, and nothing after the end marker. Sizes, member and
    layer counts are bounded, every blob must match its digest, and the
    archive holds nothing the manifest does not reference;
  - every JSON object (index, descriptors, manifest, configuration) has only
    the expected keys, spelled exactly, without duplicates;
  - the first layers are the layers of the pinned base image, by diff ID. The
    pin is the FROM digest of the component's Dockerfile, followed through
    the base image's documents in packaging/dev-images/base (another
    directory with --dev-images; the tests use that);
  - the added layers hold only the entrypoint, the three attribution files
    and their parent directories: each file once, new, owned by root, with
    mode 0755 (entrypoint, directories) or 0644 (attribution);
  - the entrypoint's Go build information names the expected main package,
    linux/amd64 without cgo and the development build tag, and its commit
    equals the image's revision label. Build information is what the file
    says about itself: only --program-sha256, the SHA-256 of the program the
    image must hold, shows that it is a particular build;
  - User, WorkingDir, Env and Entrypoint have exactly the expected values,
    nothing else is configured, and the labels are exactly those of a
    development build;
  - attribution and packages as for a release image, with the inventory of
    the development component (manager-dev, provider-cloudhypervisor-dev).

The release checks refuse a development image of the manager by its inventory
and do not know the Cloud Hypervisor Provider. The checks show what the image
holds, not that the program is free of defects. On success the manifest
digest is printed last.

Exit status: 0 when every check passes, 1 when one fails, 2 on a usage error
or an unreadable image.
"""

import argparse
import datetime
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
        "description": "VirtRigaud manager",
    },
    "provider-cloudhypervisor": {
        "entrypoint": ["/usr/local/bin/provider-cloudhypervisor"],
        "attribution": "virtrigaud",
        "packages": "dpkg",
        "inventory": "provider-cloudhypervisor-dev",
        "main": "github.com/projectbeskar/virtrigaud/cmd/provider-cloudhypervisor",
        "description": "VirtRigaud clustered Cloud Hypervisor Provider",
    },
}
DEV_PLATFORM = "linux/amd64"
DEV_USER = "65532:65532"
DEV_WORKDIR = "/"

# Bounds on an untrusted archive: several times the size of the images, and
# small enough that a hostile archive cannot make the check use much memory.
DEV_MAX_ARCHIVE = 384 << 20
DEV_MAX_ARCHIVE_MEMBERS = 256
DEV_MAX_DOCUMENT = 1 << 20
# The history is free text that nothing else checks.
DEV_MAX_HISTORY = 16 << 10
DEV_MAX_LAYER = 256 << 20
DEV_MAX_TOTAL = 384 << 20
# The layers the image adds to its base (one COPY of the program, one of the
# attribution) and their members (four files and their parent directories).
DEV_MAX_ADDED_LAYERS = 2
DEV_MAX_ADDED_MEMBERS = 32

GO_BUILDINFO_MAGIC = b"\xff Go buildinf:"
OCI_INDEX = "application/vnd.oci.image.index.v1+json"
OCI_MANIFEST = "application/vnd.oci.image.manifest.v1+json"
OCI_CONFIG = "application/vnd.oci.image.config.v1+json"
OCI_LAYER = "application/vnd.oci.image.layer.v1.tar"
CREATED_ANNOTATION = "org.opencontainers.image.created"
# BuildKit's record, on a layer it rewrote, of the time it rewrote it to.
REWRITTEN_ANNOTATION = "buildkit/rewritten-timestamp"


# The numeric fields of a ustar header as Go's archive/tar, and so BuildKit,
# writes them: octal digits over the whole field and one NUL (the checksum: six
# digits, NUL, space). Readers disagree on every other form: Python reads a
# field that starts with a NUL as 0, Go and GNU tar skip the NUL and read the
# digits behind it.
USTAR_NUMBERS = tuple((offset, re.compile(pattern)) for offset, pattern in (
    (100, rb"[0-7]{7}\0"),  # mode
    (108, rb"[0-7]{7}\0"),  # uid
    (116, rb"[0-7]{7}\0"),  # gid
    (124, rb"[0-7]{11}\0"),  # size
    (136, rb"[0-7]{11}\0"),  # mtime
    (148, rb"[0-7]{6}\0 "),  # checksum
    (329, rb"[0-7]{7}\0|\0{8}"),  # device major
    (337, rb"[0-7]{7}\0|\0{8}"),  # device minor
))


def check_ustar_header(head, what):
    """Refuse a header that is not in the one form USTAR_NUMBERS describes,
    with a type of '0' (file) or '5' (directory), no link name, and names that
    are padded with NULs only and end with at most one slash, and with none
    for a file (some readers take a file named x/ for a directory)."""
    if head[257:265] != b"ustar\x0000" or head[500:].strip(b"\0"):
        raise UsageError(f"{what} has a header that is not plain ustar")
    for offset, pattern in USTAR_NUMBERS:
        if not pattern.match(head, offset):
            raise UsageError(f"{what} has a number in another form than BuildKit's at offset {offset} of a header: "
                             f"{head[offset:offset + 12]!a}")
    kind = head[156:157]
    if kind not in (tarfile.REGTYPE, tarfile.DIRTYPE):
        raise UsageError(f"{what} has a member of the type {kind!a}; only files ('0') and directories ('5') are allowed")
    name, prefix = head[:100].rstrip(b"\0"), head[345:500].rstrip(b"\0")
    if not name or b"\0" in name + prefix or name.endswith(b"//") or (kind == tarfile.REGTYPE and name.endswith(b"/")):
        raise UsageError(f"{what} has a member with a malformed name")
    if head[157:257].strip(b"\0"):
        raise UsageError(f"{what} has a file or directory with a link target")


def strict_tar(f, size, what, max_members):
    """Yield (name, TarInfo, data offset) for every member of the tar in f.

    Tar readers disagree on extension headers (GNU long names, pax records
    and global pax headers, sparse maps), on what follows the end marker and
    on damaged headers. So this reads only what BuildKit writes for these
    images: plain ustar headers of regular files and directories in one fixed
    form (check_ustar_header). Everything else raises UsageError, before any
    field is interpreted. A ustar name is at most 256 bytes long."""
    pos = count = 0
    while True:
        f.seek(pos)
        head = f.read(tarfile.BLOCKSIZE)
        if len(head) != tarfile.BLOCKSIZE:
            raise UsageError(f"{what} ends without an end marker")
        if not head.strip(b"\0"):
            break
        count += 1
        if count > max_members:
            raise UsageError(f"{what} has more than {max_members} members")
        check_ustar_header(head, what)
        m = tarfile.TarInfo.frombuf(head, "utf-8", "strict")
        pos += tarfile.BLOCKSIZE
        if m.size > size - pos or (m.isdir() and m.size):
            raise UsageError(f"{what}: {m.name!a} has an invalid size")
        yield m.name[2:] if m.name.startswith("./") else m.name, m, pos
        pos += -(-m.size // tarfile.BLOCKSIZE) * tarfile.BLOCKSIZE
    while True:
        rest = f.read(1 << 20)
        if not rest:
            return
        if rest.strip(b"\0"):
            raise UsageError(f"{what} has data after its end marker")


def closed(doc, what, required, optional=()):
    """Refuse a JSON object that has other keys than the listed ones, or
    lacks a required one. Keys are compared exactly, while container runtimes
    match them without regard to case, with the last one winning, so a key
    that differs only in case must be refused, not ignored."""
    if not isinstance(doc, dict):
        raise UsageError(f"{what} is not a JSON object")
    unknown = sorted(set(doc) - set(required) - set(optional))
    missing = sorted(set(required) - set(doc))
    if unknown or missing:
        raise UsageError(f"{what} has unexpected keys {unknown!a} or lacks {missing!a}")
    return doc


def strict_json(data, what):
    """Parse a JSON object, refusing duplicate keys (parsers disagree on them)."""
    def pairs(items):
        out = dict(items)
        if len(out) != len(items):
            raise UsageError(f"{what} has an object with a duplicate key")
        return out
    doc = json.loads(data.decode("utf-8"), object_pairs_hook=pairs)
    if not isinstance(doc, dict):
        raise UsageError(f"{what} is not a JSON object")
    return doc


def check_descriptor(d, what, media_types, optional=()):
    closed(d, what, ("mediaType", "digest", "size"), optional)
    if d["mediaType"] not in media_types:
        raise UsageError(f"{what} has the media type {d['mediaType']!a}")
    if not isinstance(d["digest"], str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", d["digest"]):
        raise UsageError(f"{what} has a bad digest {d['digest']!a}")
    if type(d["size"]) is not int:
        raise UsageError(f"{what} has a bad size")
    return d


class DevBase:
    """The pinned base image: the index, manifest and configuration recorded
    in DIR/base, checked as one digest chain from the FROM line of the
    component's Dockerfile to the diff IDs of the layers."""

    def __init__(self, directory, component):
        def record(name, digest):
            path = os.path.join(directory, "base", name)
            with open(path, "rb") as f:
                data = f.read()
            got = "sha256:" + hashlib.sha256(data).hexdigest()
            if got != digest:
                raise UsageError(f"base image record {path} has the digest {got}, want {digest}; "
                                 "run hack/update-dev-images-base.sh")
            return strict_json(data, path)

        dockerfile = os.path.join(directory, component + ".Dockerfile")
        with open(dockerfile, encoding="utf-8") as f:
            froms = re.findall(r"(?m)^FROM \S+@(sha256:[0-9a-f]{64})$", f.read())
        if len(froms) != 1:
            raise UsageError(f"{dockerfile} does not pin one base image by digest")
        self.index = froms[0]
        index = record("index.json", self.index)
        chosen = [d["digest"] for d in index["manifests"]
                  if f"{d['platform']['os']}/{d['platform']['architecture']}" == DEV_PLATFORM]
        if len(chosen) != 1:
            raise UsageError(f"the base image has {len(chosen)} manifests for {DEV_PLATFORM}")
        config = record("config.json", record("manifest.json", chosen[0])["config"]["digest"])
        self.diff_ids = config["rootfs"]["diff_ids"]
        self.env = config["config"]["Env"]


class DevArchive:
    """An OCI image layout tar file, read as untrusted input. Any deviation
    from a plain layout of one image raises UsageError."""

    def __init__(self, path):
        if not os.path.isfile(path):
            raise UsageError("--dev needs an OCI image layout tar file")
        size = os.path.getsize(path)
        if size > DEV_MAX_ARCHIVE:
            raise UsageError(f"the archive is larger than {DEV_MAX_ARCHIVE} bytes")
        self.file = open(path, "rb")
        self.members = {}
        self.used = set()
        for name, m, offset in strict_tar(self.file, size, "the archive", DEV_MAX_ARCHIVE_MEMBERS):
            if m.isdir() and name in (".", "blobs", "blobs/sha256"):
                continue
            if not m.isreg() or not re.fullmatch(r"oci-layout|index\.json|blobs/sha256/[0-9a-f]{64}", name):
                raise UsageError(f"unexpected archive member {name!a}")
            if name in self.members:
                raise UsageError(f"duplicate archive member {name}")
            self.members[name] = (offset, m.size)

    def read(self, name, limit):
        if name not in self.members:
            raise UsageError(f"the archive has no {name}")
        offset, size = self.members[name]
        if size > limit:
            raise UsageError(f"{name} is larger than {limit} bytes")
        self.file.seek(offset)
        data = self.file.read(size)
        self.used.add(name)
        return data

    def blob(self, desc, limit):
        """The blob a checked descriptor names, checked against its digest and size."""
        digest = desc["digest"]
        data = self.read(f"blobs/sha256/{digest[7:]}", limit)
        if len(data) != desc["size"] or hashlib.sha256(data).hexdigest() != digest[7:]:
            raise UsageError(f"blob {digest} does not match its descriptor")
        return data


def gunzip(data, limit):
    with gzip.GzipFile(fileobj=io.BytesIO(data)) as f:
        out = f.read(limit + 1)
    if len(out) > limit:
        raise UsageError(f"a layer is larger than {limit} bytes uncompressed")
    return out


def load_dev_manifest(src):
    """Follow the layout to its one image. Returns the manifest digest, the
    layer descriptors and the configuration document, every object of which
    has only the keys BuildKit writes for these images."""
    layout = closed(strict_json(src.read("oci-layout", DEV_MAX_DOCUMENT), "oci-layout"), "oci-layout", ("imageLayoutVersion",))
    if layout["imageLayoutVersion"] != "1.0.0":
        raise UsageError("unsupported OCI image layout version")
    index = closed(strict_json(src.read("index.json", DEV_MAX_DOCUMENT), "index.json"), "index.json",
                   ("schemaVersion", "mediaType", "manifests"))
    if index["schemaVersion"] != 2 or index["mediaType"] != OCI_INDEX:
        raise UsageError("index.json is not an OCI image index")
    if not isinstance(index["manifests"], list) or len(index["manifests"]) != 1:
        raise UsageError("index.json must list exactly one manifest")
    desc = check_descriptor(index["manifests"][0], "the manifest descriptor", (OCI_MANIFEST,), ("platform", "annotations"))
    want = dict(zip(("os", "architecture"), DEV_PLATFORM.split("/")))
    if desc.get("platform", want) != want:
        raise UsageError(f"the manifest descriptor names the platform {desc['platform']!a}, want {want!a}")
    created = closed(desc.get("annotations", {}), "the manifest descriptor's annotations", (), (CREATED_ANNOTATION,))
    manifest = closed(strict_json(src.blob(desc, DEV_MAX_DOCUMENT), "the manifest"), "the manifest",
                      ("schemaVersion", "mediaType", "config", "layers"))
    if manifest["schemaVersion"] != 2 or manifest["mediaType"] != OCI_MANIFEST:
        raise UsageError("the manifest is not an OCI image manifest")
    config = strict_json(src.blob(check_descriptor(manifest["config"], "the configuration descriptor", (OCI_CONFIG,)),
                                  DEV_MAX_DOCUMENT), "the configuration")
    closed(config, "the configuration", ("architecture", "config", "created", "history", "os", "rootfs"))
    closed(config["config"], "the configuration's config", ("Entrypoint", "Env", "Labels", "User", "WorkingDir"))
    closed(config["rootfs"], "the configuration's rootfs", ("type", "diff_ids"))
    for when in (config["created"], created.get(CREATED_ANNOTATION, config["created"])):
        if not isinstance(when, str) or not re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", when):
            raise UsageError(f"bad creation time {when!a}")
    layers = manifest["layers"]
    if not isinstance(layers, list) or not isinstance(config["history"], list):
        raise UsageError("the layers or the history are not a list")
    when = datetime.datetime.fromisoformat(created.get(CREATED_ANNOTATION, config["created"])[:-1] + "+00:00")
    epoch = str(int(when.timestamp()))
    for i, d in enumerate(layers):
        check_descriptor(d, f"the descriptor of layer {i}", (OCI_LAYER, OCI_LAYER + "+gzip"), ("annotations",))
        # rewrite-timestamp leaves this one annotation on the layers it
        # changes, never on those of the base image (load_dev_layers).
        if d.get("annotations", {REWRITTEN_ANNOTATION: epoch}) != {REWRITTEN_ANNOTATION: epoch}:
            raise UsageError(f"layer {i} has the annotations {d['annotations']!a}, want only {REWRITTEN_ANNOTATION}={epoch}")
    for h in config["history"]:
        closed(h, "a history entry", (), ("created", "created_by", "comment", "empty_layer"))
    if len(json.dumps(config["history"])) > DEV_MAX_HISTORY:
        raise UsageError(f"the history is larger than {DEV_MAX_HISTORY} bytes")
    filled = sum(1 for h in config["history"] if h.get("empty_layer") is not True)
    if config["rootfs"]["type"] != "layers" or len(config["rootfs"]["diff_ids"]) != len(layers) or filled != len(layers):
        raise UsageError("the layers of the manifest, the configuration and the history do not match")
    return desc["digest"], layers, config


def load_dev_layers(src, descs, diff_ids, base):
    """Read the layers. The first ones must be exactly the layers of the
    pinned base image, by diff ID. Returns the uncompressed tar of each base
    layer and of each layer the image adds."""
    n = len(base.diff_ids)
    if diff_ids[:n] != base.diff_ids:
        raise UsageError(f"the first {n} layers are not the layers of the pinned base image {base.index}")
    if any("annotations" in d for d in descs[:n]):
        raise UsageError("a layer of the base image has annotations")
    if not n < len(diff_ids) <= n + DEV_MAX_ADDED_LAYERS:
        raise UsageError(f"the image adds {len(diff_ids) - n} layers to its base, want 1 to {DEV_MAX_ADDED_LAYERS}")
    layers, total = [], 0
    for d, diff_id in zip(descs, diff_ids):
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
    return layers[:n], layers[n:]


def merge_dev_layers(base_layers, added, entrypoint, rep):
    """Merge the base layers, whose content is known by digest, and the added
    layers, which may hold only the entrypoint, the attribution files and
    their parent directories, each once and new, owned by root with the exact
    mode. Returns the merged ImageFS."""
    fs = ImageFS()
    for data in base_layers:
        fs.add_layer(tarfile.open(fileobj=io.BytesIO(data), mode="r:"))
    files = {entrypoint: 0o755}
    files.update({f"{VIRTRIGAUD_LICENSES}/{f}": 0o644 for f in ATTRIBUTION_FILES})
    dirs = set()
    for p in files:
        while posixpath.dirname(p):
            p = posixpath.dirname(p)
            dirs.add(p)
    bad, seen, budget = [], set(), DEV_MAX_ADDED_MEMBERS
    for i, data in enumerate(added, len(base_layers)):
        in_layer = set()
        f = io.BytesIO(data)
        for name, m, offset in strict_tar(f, len(data), f"layer {i}", budget):
            budget -= 1
            where = f"layer {i}: {name!a}"
            if name in in_layer:
                bad.append(f"{where} is a duplicate")
            in_layer.add(name)
            kind, mode = ("dir", 0o755) if m.isdir() else ("file", files.get(name))
            if name not in (dirs if kind == "dir" else files):
                bad.append(f"{where} is not a {kind} the image may add to its base")
                continue
            if m.uid != 0 or m.gid != 0 or m.mode != mode:
                bad.append(f"{where} has the owner {m.uid}:{m.gid} and mode {m.mode:04o}, want 0:0 and {mode:04o}")
            old = fs.entries.get(name)
            if old is not None and not old.kind == kind == "dir":
                bad.append(f"{where} replaces an earlier entry")
            if kind == "file":
                seen.add(name)
                f.seek(offset)
                content = f.read(m.size)
                fs.entries[name] = Entry("file", m.mode, size=m.size, loader=lambda content=content: content)
                # A layer need not list the parent directories of its files.
                parent = posixpath.dirname(name)
                while parent:
                    fs.entries.setdefault(parent, Entry("dir", 0o755))
                    parent = posixpath.dirname(parent)
            else:
                fs.entries[name] = Entry("dir", m.mode)
    fs._children = None
    bad += [f"/{p} is missing" for p in sorted(set(files) - seen)]
    for b in bad:
        rep.fail(b)
    if not bad:
        rep.ok(f"{len(base_layers)} layers are the pinned base image's; "
               f"{len(added)} layers add only the program and its attribution")
    return fs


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
    None when there is no such section, it is malformed, or the file goes on
    after its last section."""
    try:
        if data[:6] != b"\x7fELF\x02\x01":
            return None
        shoff = struct.unpack_from("<Q", data, 0x28)[0]
        shentsize, shnum, shstrndx = struct.unpack_from("<HHH", data, 0x3A)
        # Each header: name, type, flags, address, offset, size.
        sections = [struct.unpack_from("<IIQQQQ", data, shoff + i * shentsize) for i in range(shnum)]
        # Type 8 (NOBITS) occupies no bytes of the file.
        if max([shoff + shnum * shentsize] + [s[4] + s[5] for s in sections if s[1] != 8]) != len(data):
            return None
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


def check_dev_program(fs, spec, revision, want_sha256, rep):
    path = spec["entrypoint"][0]
    data = fs.read(path)
    if data is None:
        return  # reported by merge_dev_layers
    sha256 = hashlib.sha256(data).hexdigest()
    if want_sha256 is None:
        rep.note(f"{path} has the SHA-256 {sha256} (not compared: no --program-sha256)")
    else:
        rep.check(sha256 == want_sha256, f"{path} has the expected SHA-256 {sha256}",
                  f"{path} has the SHA-256 {sha256}, want {want_sha256}")
    info = go_buildinfo(data)
    if not rep.check(info is not None, f"{path} carries Go build information",
                     f"{path} is not a plain Go program with readable build information"):
        return
    version, settings, main = info
    rep.check(main == spec["main"], f"{path} says it is built from {main} with {version!a}",
              f"{path} says it is built from {main!a}, want {spec['main']}")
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


def check_dev_config(config, component, spec, base, rep):
    """Check every value of the image configuration; return the revision label."""
    cfg = config["config"]
    platform = f"{config['os']}/{config['architecture']}"
    rep.check(platform == DEV_PLATFORM, f"platform {platform}", f"platform is {platform!a}, want {DEV_PLATFORM}")
    for key, want in (("User", DEV_USER), ("WorkingDir", DEV_WORKDIR), ("Env", base.env), ("Entrypoint", spec["entrypoint"])):
        rep.check(cfg[key] == want, f"{key} is exactly {json.dumps(want)}", f"{key} is {cfg[key]!a}, want {want!a}")
    labels = cfg["Labels"] if isinstance(cfg["Labels"], dict) else {}
    prefix = "org.opencontainers.image."
    version, revision = labels.get(prefix + "version"), labels.get(prefix + "revision")
    want = {
        prefix + "title": "virtrigaud-dev/" + component,
        prefix + "description": spec["description"] + ", development build. NOT FOR PRODUCTION USE. Not a release artefact.",
        prefix + "source": "https://github.com/VirtRigaud/virtrigaud",
        prefix + "licenses": "Apache-2.0",
        prefix + "version": version,
        prefix + "revision": revision,
    }
    diff = sorted(k for k in set(labels) | set(want) if k not in labels or labels[k] != want.get(k))
    rep.check(not diff, "the labels are exactly those of a development build", f"unexpected or missing labels {diff!a}")
    rep.check(isinstance(version, str) and re.fullmatch(r"v[0-9A-Za-z.-]+\+dev", version), f"version label {version}",
              f"version label {version!a} is not a +dev version")
    return revision


def inspect_dev(component, image, license_text, dev_images, want_sha256):
    """Check a development image; return the exit status."""
    spec = DEV_COMPONENTS[component]
    rep = Report()
    try:
        base = DevBase(dev_images, component)
        src = DevArchive(image)
        digest, descs, config = load_dev_manifest(src)
        base_layers, added = load_dev_layers(src, descs, config["rootfs"]["diff_ids"], base)
        print(f"inspect development image {component} from {image} (OCI image layout, {len(descs)} layers)")
        fs = merge_dev_layers(base_layers, added, norm(spec["entrypoint"][0]), rep)
        revision = check_dev_config(config, component, spec, base, rep)
        check_dev_program(fs, spec, revision, want_sha256, rep)
        check_attribution(fs, spec["inventory"], spec, DEV_PLATFORM, license_text, rep)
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
    ap.add_argument("--program-sha256", help="with --dev: the SHA-256 the image's program must have")
    ap.add_argument("--dev-images", help="with --dev: directory of the Dockerfiles and the base image record "
                                         "(default: packaging/dev-images)")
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
    if not args.dev and (args.dev_images or args.program_sha256):
        print("inspect-image: --dev-images and --program-sha256 need --dev", file=sys.stderr)
        return 2
    if args.program_sha256 is not None and not re.fullmatch(r"[0-9a-f]{64}", args.program_sha256):
        print("inspect-image: --program-sha256 is not a SHA-256", file=sys.stderr)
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
        dev_images = args.dev_images or os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "packaging", "dev-images")
        return inspect_dev(args.component, args.image, license_text, dev_images, args.program_sha256)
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
