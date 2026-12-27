//go:build virtrigaud_dev

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostbundle"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostbundle/hostbundletest"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostinventory"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The tree of a host bundle, read by the development agent's collector and
// judged by the manager with the allow-list the verified bundle gives. The one
// part replaced is the host helper, because the files are not root's in a test:
// treeAnswer checks their mode and digest only.

// Environment of TestHostBundle_Real, which hack/build-host-bundle_test.sh sets.
const (
	envHostBundle          = "VRTG_HOST_BUNDLE"
	envHostBundleAllowList = "VRTG_HOST_BUNDLE_ALLOW_LIST"
)

// The agent's path on a host installed from a bundle.
const bundleAgentPath = "/usr/lib/virtrigaud/vrtg-agent"

// bundleImagePath is where the README installs the system extension image.
const bundleImagePath = devExtensionDir + "/" + hostbundle.ImageName

// bundleHost is a host with the tarball's files, or with those of a merged
// system extension image and the image itself.
type bundleHost struct {
	tgz []byte
	// image is the system extension image, and tree a directory with its
	// files; both empty for a tarball.
	image   []byte
	tree    string
	allow   *hostinventory.AllowList
	catalog []inventory.CatalogEntry
	version string // the agent's
	// missing are the files the operator fetches (a bundle without them).
	missing map[string][]byte
}

// install extracts the tarball, or the tree of the image, into a new host
// tree, without the owners.
func (b bundleHost) install(t *testing.T) *devHost {
	t.Helper()
	h := emptyDevHost(t)
	h.options = func(o *inventory.Options) {
		o.Catalog, o.AgentVersion, o.Layout.AgentExecutable = b.catalog, b.version, bundleAgentPath
	}
	if b.image != nil {
		require.NoError(t, filepath.WalkDir(b.tree, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(b.tree, p)
			require.NoError(t, err)
			data, err := os.ReadFile(p)
			require.NoError(t, err)
			st, err := d.Info()
			require.NoError(t, err)
			h.write(rel, string(data), st.Mode())
			return nil
		}))
		h.write(bundleImagePath, string(b.image), 0o644)
		return h
	}
	zr, err := gzip.NewReader(bytes.NewReader(b.tgz))
	require.NoError(t, err)
	for tr := tar.NewReader(zr); ; {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return h
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			h.write(hdr.Name, string(data), hdr.FileInfo().Mode())
		}
	}
}

// treeAnswer is what the host helper would say of h's files, but for their
// owner.
func treeAnswer(t *testing.T, h *devHost) map[inventory.RuntimeFile]inventory.RuntimeResult {
	t.Helper()
	out := map[inventory.RuntimeFile]inventory.RuntimeResult{}
	for file, f := range map[inventory.RuntimeFile]struct {
		path string
		mode fs.FileMode
	}{
		inventory.RuntimeLauncher:        {inventory.LauncherPath, 0o755},
		inventory.RuntimeCloudHypervisor: {profile.CloudHypervisorPath, artefact.WorkloadMode},
		inventory.RuntimeFirmware:        {profile.CloudHypervisorFirmwarePath, artefact.FirmwareMode},
		inventory.RuntimeQemuImg:         {inventory.QemuImgPath, artefact.WorkloadMode},
	} {
		sum, mode, err := artefact.Hash(filepath.Join(h.root, f.path))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			out[file] = devAbsent
		case err == nil && mode.Perm() == f.mode:
			out[file] = good(sum[:])
		default:
			require.NoError(t, err)
			out[file] = devRefused
		}
	}
	return out
}

// condition is the ComponentsReady condition of the host, whose inventory must
// verify. Only manifests of the read-only directory are accepted.
func (b bundleHost) condition(t *testing.T, h *devHost) metav1.Condition {
	t.Helper()
	h.answer = treeAnswer(t, h)
	c := h.collector()
	require.NoError(t, hostidentity.VerifyInventory(c.Inventory(hostidentity.InventoryVersion), hostidentity.InventoryVersion))
	policy := DefaultHostInventoryPolicy()
	policy.AllowList = b.allow
	policy.AcceptedOrigins = []providerv1.ManifestOrigin{providerv1.ManifestOrigin_MANIFEST_ORIGIN_READ_ONLY}
	f := newInvFixture(t, policy)
	f.signed.inventory = func(q contracts.HostAnswerQuery) *providerv1.HostInventory { return c.Inventory(q.InventoryVersion) }
	got := f.reconcile(t)
	cr := cond(t, got, infravirtrigaudiov1beta1.HostConditionComponentsReady)
	assert.Equal(t, cr.Status, cond(t, got, k8s.ConditionReady).Status)
	return *cr
}

// run checks the bundle as it is installed, then one change at a time.
func (b bundleHost) run(t *testing.T) {
	const (
		incompatible = infravirtrigaudiov1beta1.HostReasonComponentsIncompatible
		unhealthy    = infravirtrigaudiov1beta1.HostReasonComponentsUnhealthy
		notListed    = infravirtrigaudiov1beta1.HostReasonComponentsDigestNotAllowListed
		missing      = infravirtrigaudiov1beta1.HostReasonComponentsMissing
		unmanifested = infravirtrigaudiov1beta1.HostReasonComponentsUnmanifested
	)
	type change func(*testing.T, *devHost)
	manifest := func(c string) string { return inventory.ReadOnlyManifestDir + "/" + c + ".json" }
	// rewrite replaces a file's content and keeps its mode.
	rewrite := func(h *devHost, p string, fn func([]byte) []byte) {
		f := filepath.Join(h.root, p)
		st, err := os.Stat(f)
		require.NoError(h.t, err)
		old, err := os.ReadFile(f)
		require.NoError(h.t, err)
		h.write(p, string(fn(old)), st.Mode())
	}
	flip := func(p string) change {
		return func(_ *testing.T, h *devHost) {
			rewrite(h, p, func(b []byte) []byte { b[len(b)-1] ^= 1; return b })
		}
	}
	remove := func(p string) change { return func(_ *testing.T, h *devHost) { h.remove(p) } }
	// redeclare makes the manifest of c declare the files as they are now.
	redeclare := func(c string, files ...string) change {
		return func(t *testing.T, h *devHost) {
			var doc map[string]any
			old, err := os.ReadFile(filepath.Join(h.root, manifest(c)))
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(old, &doc))
			sums := map[string][]byte{}
			for _, p := range files {
				sum, _, err := artefact.Hash(filepath.Join(h.root, p))
				require.NoError(t, err)
				sums[filepath.Base(p)] = sum[:]
			}
			version, ok := doc["version"].(string)
			require.True(t, ok)
			h.manifest(c, version, "", sums)
		}
	}
	chFiles := []string{profile.CloudHypervisorPath, profile.CloudHypervisorFirmwarePath}
	type testCase struct {
		changes []change
		reason  string // empty: the host is Ready
	}
	cases := map[string]testCase{
		"as installed":                               {},
		"the declarations written again":             {[]change{redeclare(compLauncher, inventory.LauncherPath), redeclare(compCH, chFiles...)}, ""},
		"another copy of the hypervisor in /usr/bin": {[]change{func(_ *testing.T, h *devHost) { h.write(devOldHypPath, "x", 0o755) }}, ""},

		"one byte of the agent":      {[]change{flip(bundleAgentPath)}, unhealthy},
		"one byte of the helper":     {[]change{flip(inventory.HelperPath)}, incompatible},
		"one byte of the launcher":   {[]change{flip(inventory.LauncherPath)}, incompatible},
		"one byte of the hypervisor": {[]change{flip(profile.CloudHypervisorPath)}, incompatible},
		"one byte of the firmware":   {[]change{flip(profile.CloudHypervisorFirmwarePath)}, unhealthy},

		// The manifest changed with the file: the allow-list or the pin refuses it.
		"another agent, declared":      {[]change{flip(bundleAgentPath), redeclare("virtrigaud-agent", bundleAgentPath)}, notListed},
		"another helper, declared":     {[]change{flip(inventory.HelperPath), redeclare(compHelper, inventory.HelperPath)}, notListed},
		"another launcher, declared":   {[]change{flip(inventory.LauncherPath), redeclare(compLauncher, inventory.LauncherPath)}, notListed},
		"another hypervisor, declared": {[]change{flip(profile.CloudHypervisorPath), redeclare(compCH, chFiles...)}, incompatible},
		"another firmware, declared":   {[]change{flip(profile.CloudHypervisorFirmwarePath), redeclare(compCH, chFiles...)}, unhealthy},

		"no helper":     {[]change{remove(inventory.HelperPath)}, missing},
		"no launcher":   {[]change{remove(inventory.LauncherPath)}, missing},
		"no hypervisor": {[]change{remove(profile.CloudHypervisorPath)}, missing},
		"no firmware":   {[]change{remove(profile.CloudHypervisorFirmwarePath)}, missing},
		"a mode of 0755 on the hypervisor": {[]change{func(t *testing.T, h *devHost) {
			require.NoError(t, os.Chmod(filepath.Join(h.root, profile.CloudHypervisorPath), 0o755))
		}}, unhealthy},

		"no agent manifest":      {[]change{remove(manifest("virtrigaud-agent"))}, unmanifested},
		"no helper manifest":     {[]change{remove(manifest(compHelper))}, unmanifested},
		"no launcher manifest":   {[]change{remove(manifest(compLauncher))}, unmanifested},
		"no hypervisor manifest": {[]change{remove(manifest(compCH))}, unmanifested},
		"a manifest that is not JSON": {[]change{func(_ *testing.T, h *devHost) {
			rewrite(h, manifest(compCH), func(b []byte) []byte { return b[1:] })
		}}, infravirtrigaudiov1beta1.HostReasonComponentsUnmanifested},
		"a manifest of another version": {[]change{func(_ *testing.T, h *devHost) {
			rewrite(h, manifest(compHelper), func(b []byte) []byte { return bytes.Replace(b, []byte("+dev"), []byte("+dev2"), 1) })
		}}, notListed},
		"a manifest that names an extension": {[]change{func(_ *testing.T, h *devHost) {
			rewrite(h, manifest(compCH), func(b []byte) []byte {
				return bytes.Replace(b, []byte(`"files"`), []byte(`"artifact": {"name": "virtrigaud-host-dev.raw"}, "files"`), 1)
			})
		}}, missing},
		// Both forms on a host, the image not merged.
		"an image beside the tarball's files": {[]change{func(_ *testing.T, h *devHost) { h.write(bundleImagePath, "hsqs", 0o644) }},
			infravirtrigaudiov1beta1.HostReasonComponentsUnexpectedExtension},
	}
	if b.image != nil {
		delete(cases, "a manifest that names an extension")
		delete(cases, "an image beside the tarball's files")
		move := func(to string) change {
			return func(t *testing.T, h *devHost) {
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(h.root, to)), 0o750))
				require.NoError(t, os.Rename(filepath.Join(h.root, bundleImagePath), filepath.Join(h.root, to)))
			}
		}
		maps.Copy(cases, map[string]testCase{
			"the image in another extension directory": {[]change{move("/etc/extensions/" + hostbundle.ImageName)}, ""},
			"one byte of the image":                    {[]change{flip(bundleImagePath)}, infravirtrigaudiov1beta1.HostReasonComponentsDigestNotAllowListed},
			"another image before it": {[]change{func(_ *testing.T, h *devHost) { h.write("/etc/extensions/"+hostbundle.ImageName, "hsqs", 0o644) }},
				infravirtrigaudiov1beta1.HostReasonComponentsDigestNotAllowListed},
			"no image":                     {[]change{remove(bundleImagePath)}, missing},
			"the image under its version":  {[]change{move(devExtensionDir + "/virtrigaud-host-dev-v0.9.0-beta.1-x86-64.raw")}, infravirtrigaudiov1beta1.HostReasonComponentsUnexpectedExtension},
			"the image without its suffix": {[]change{move(devExtensionDir + "/virtrigaud-host-dev")}, missing},
			"a directory for the image":    {[]change{remove(bundleImagePath), func(_ *testing.T, h *devHost) { h.write(bundleImagePath+"/x", "", 0o644) }}, missing},
			"a second extension": {[]change{func(_ *testing.T, h *devHost) { h.write(devExtensionDir+"/other.raw", "hsqs", 0o644) }},
				infravirtrigaudiov1beta1.HostReasonComponentsUnexpectedExtension},
		})
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := b.install(t)
			if b.missing != nil {
				before := b.condition(t, h)
				assert.Equal(t, missing, before.Reason, "%s", before.Message)
				h.write(profile.CloudHypervisorPath, string(b.missing[profile.CloudHypervisorPath]), artefact.WorkloadMode)
				h.write(profile.CloudHypervisorFirmwarePath, string(b.missing[profile.CloudHypervisorFirmwarePath]), artefact.FirmwareMode)
			}
			for _, c := range tc.changes {
				c(t, h)
			}
			got := b.condition(t, h)
			want := metav1.ConditionTrue
			if tc.reason != "" {
				want = metav1.ConditionFalse
				assert.Equal(t, tc.reason, got.Reason, "%s", got.Message)
			}
			assert.Equal(t, want, got.Status, "%s: %s", got.Reason, got.Message)
		})
	}
}

// TestHostBundle_Ready packs bundles of synthetic programs. The catalog pins
// the synthetic hypervisor and firmware instead of the real ones, and is the
// development agent's in everything else.
func TestHostBundle_Ready(t *testing.T) {
	if !strings.HasPrefix(runtime.Version(), "go1") {
		t.Skipf("the Go toolchain %s is not a release", runtime.Version())
	}
	p := hostbundletest.New(t, "v0.9.0-beta.1")
	dir := t.TempDir()
	put := func(name string, data []byte) string {
		f := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(f, data, 0o600))
		return f
	}
	sum := func(b []byte) string { return hex.EncodeToString(sha(string(b))) }
	src := hostbundle.Source{Repo: filepath.Join("..", ".."), Commit: p.Commit, Epoch: hostbundletest.Epoch,
		GoVersion: strings.TrimPrefix(runtime.Version(), "go"), Notices: p.Notices, Pins: hostbundle.Pins{
			Hypervisor: hostbundle.Upstream{SHA256: sum(p.Hypervisor)}, Firmware: hostbundle.Upstream{SHA256: sum(p.Firmware)},
		}}
	catalog := inventory.DefaultCatalog()
	for _, c := range catalog {
		for i, f := range c.Files {
			switch f.Runtime {
			case inventory.RuntimeCloudHypervisor:
				c.Files[i].SHA256 = sum(p.Hypervisor)
			case inventory.RuntimeFirmware:
				c.Files[i].SHA256 = sum(p.Firmware)
			}
		}
	}
	for _, form := range []hostbundle.Form{hostbundle.FormWithUpstream, hostbundle.FormWithoutUpstream} {
		t.Run(string(form), func(t *testing.T) {
			progs := hostbundle.Programs{Agent: put("agent", p.Agent), Helper: put("helper", p.Helper), Launcher: put("launcher", p.Launcher)}
			b := bundleHost{catalog: catalog, version: p.Version + "+dev"}
			if form == hostbundle.FormWithUpstream {
				progs.Hypervisor, progs.Firmware = put("hypervisor", p.Hypervisor), put("firmware", p.Firmware)
			} else {
				b.missing = map[string][]byte{profile.CloudHypervisorPath: p.Hypervisor, profile.CloudHypervisorFirmwarePath: p.Firmware}
			}
			var err error
			b.tgz, err = hostbundle.Pack(src, progs, hostbundle.Info{Version: p.Version, Commit: p.Commit, Epoch: src.Epoch, Form: form,
				GoVersion: runtime.Version(), GCC: "gcc (GCC) 13.2.1"})
			require.NoError(t, err)
			verified, err := hostbundle.Verify(b.tgz, src)
			require.NoError(t, err)
			list, err := verified.AllowList()
			require.NoError(t, err)
			b.allow, err = hostinventory.Parse(list)
			require.NoError(t, err)
			b.run(t)

			t.Run("image", func(t *testing.T) {
				img := bundleHost{catalog: b.catalog, version: b.version, missing: b.missing, tree: filepath.Join(t.TempDir(), "tree")}
				require.NoError(t, verified.Stage(img.tree, src.Pins))
				img.image = hostbundletest.SquashTree(t, img.tree, hostbundletest.Epoch)
				fromImage, err := hostbundle.Verify(img.image, src)
				require.NoError(t, err)
				list, err := fromImage.AllowList()
				require.NoError(t, err)
				img.allow, err = hostinventory.Parse(list)
				require.NoError(t, err)
				img.run(t)

				// The tarball's allow-list does not accept the image; the
				// image's accepts the tarball.
				img.allow, b.allow = b.allow, img.allow
				if b.missing == nil {
					got := img.condition(t, img.install(t))
					assert.Equal(t, infravirtrigaudiov1beta1.HostReasonComponentsDigestNotAllowListed, got.Reason, "%s", got.Message)
					assert.Equal(t, metav1.ConditionTrue, b.condition(t, b.install(t)).Status)
				}
			})
		})
	}
}

// TestHostBundle_Real does the same with a real bundle that holds the upstream
// files, the catalog as it is, and the allow-list that
// hack/verify-host-bundle.sh --allow-list printed for that bundle.
func TestHostBundle_Real(t *testing.T) {
	name, allow := os.Getenv(envHostBundle), os.Getenv(envHostBundleAllowList)
	if name == "" || allow == "" {
		t.Skipf("%s and %s name no bundle", envHostBundle, envHostBundleAllowList)
	}
	tgz, err := os.ReadFile(name)
	require.NoError(t, err)
	list, err := os.ReadFile(allow)
	require.NoError(t, err)
	b := bundleHost{tgz: tgz, catalog: inventory.DefaultCatalog()}
	if strings.HasSuffix(name, ".raw") {
		// unsquashfs is another implementation than the verifier's reader.
		b.image, b.tree = tgz, filepath.Join(t.TempDir(), "tree")
		out, err := exec.Command("unsquashfs", "-no-xattrs", "-no-progress", "-quiet", "-d", b.tree, name).CombinedOutput() // #nosec G204 -- the bundle the caller names
		require.NoError(t, err, "%s", out)
	}
	b.allow, err = hostinventory.Parse(list)
	require.NoError(t, err)
	// The agent's own version is the one its manifest declares.
	raw, err := os.ReadFile(filepath.Join(b.install(t).root, inventory.ReadOnlyManifestDir, "virtrigaud-agent.json"))
	require.NoError(t, err)
	m, err := artefact.ParseManifest(raw)
	require.NoError(t, err)
	b.version = m.Version
	b.run(t)
}
