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

Exit status: 0 when every check passes, 1 when one fails, 2 on a usage error
or an unreadable image.
"""

import argparse
import gzip
import io
import json
import os
import posixpath
import re
import stat
import sys
import tarfile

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


def main(argv):
    ap = argparse.ArgumentParser(add_help=True, usage=__doc__.split("\n\n")[1].strip())
    ap.add_argument("--config", help="OCI image config or `docker inspect` JSON")
    ap.add_argument("--license", help="expected VirtRigaud LICENSE (default: the repository LICENSE)")
    ap.add_argument("--platform", default="linux/amd64", help="platform to pick from a multi-platform layout")
    ap.add_argument("component")
    ap.add_argument("image")
    try:
        args = ap.parse_args(argv)
    except SystemExit as e:
        return 2 if e.code else 0
    spec = COMPONENTS.get(args.component)
    if spec is None:
        print(f"inspect-image: unknown component {args.component!r} (want one of {', '.join(COMPONENTS)})", file=sys.stderr)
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
