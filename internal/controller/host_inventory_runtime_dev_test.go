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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostinventory"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The development agent's collector, run on a synthetic host tree and with the
// host helper's answer replaced, against the manager's own verification and
// Ready condition: what the agent reports in each state of the runtime files,
// and that only the files the launcher really runs make a host Ready.

const (
	devAgentExe     = "/opt/agent/vrtg-agent"
	devVersion      = "v0.6.0-beta.1"
	devOldHypPath   = "/usr/bin/cloud-hypervisor"
	devExtensionDir = "/var/lib/extensions"
	compCH          = "cloud-hypervisor"
	compHelper      = "virtrigaud-helper"
	compLauncher    = "virtrigaud-launcher"
	compQemuImg     = "qemu-img"
	fileFirmware    = "CLOUDHV.fd"
)

// devBoot is a constant CLOCK_BOOTTIME.
type devBoot struct{}

func (devBoot) BootTime() (time.Duration, error) { return time.Hour, nil }

// devKernel is a kernel with every feature the default policy requires.
type devKernel struct{}

func (devKernel) NamespaceInode(kind string) (uint64, error) {
	return map[string]uint64{"pid": 0xEFFFFFFC, "cgroup": 0xEFFFFFFB, "time": 0xEFFFFFFA}[kind], nil
}
func (devKernel) Cgroup2Mounted() (bool, error)  { return true, nil }
func (devKernel) KernelRelease() (string, error) { return "6.15.0", nil }
func (devKernel) PidfdOpenSelf() error           { return nil }
func (devKernel) PidfsHandle() (bool, error)     { return true, nil }
func (devKernel) PidfdOnPidfs() (bool, error)    { return true, nil }
func (devKernel) FSMagic(string) (uint64, error) { return 0, nil }

// devHost is a host with a development build's components.
type devHost struct {
	t    *testing.T
	root string
	// answer is the helper's; err, when set, is given instead; noHelper runs
	// the collector without a helper.
	answer   map[inventory.RuntimeFile]inventory.RuntimeResult
	err      error
	noHelper bool
	// options, when set, changes the collector's options.
	options func(*inventory.Options)
}

func (h *devHost) CheckRuntime(context.Context) (map[inventory.RuntimeFile]inventory.RuntimeResult, error) {
	return maps.Clone(h.answer), h.err
}

func (h *devHost) write(p string, content string, mode fs.FileMode) {
	h.t.Helper()
	f := filepath.Join(h.root, p)
	require.NoError(h.t, os.MkdirAll(filepath.Dir(f), 0o755))
	_ = os.Remove(f)
	require.NoError(h.t, os.WriteFile(f, []byte(content), 0o600))
	require.NoError(h.t, os.Chmod(f, mode))
}

func (h *devHost) remove(p string) { require.NoError(h.t, os.Remove(filepath.Join(h.root, p))) }

func sha(content string) []byte {
	d := sha256.Sum256([]byte(content))
	return d[:]
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// manifest declares component in the read-only directory.
func (h *devHost) manifest(component, version, artifact string, files map[string][]byte) {
	h.t.Helper()
	doc := map[string]any{"schemaVersion": 1, "component": component, "version": version, "source": "package"}
	if artifact != "" {
		doc["artifact"] = map[string]string{"name": artifact}
	}
	if files != nil {
		m := map[string]string{}
		for n, d := range files {
			m[n] = "sha256:" + hex.EncodeToString(d)
		}
		doc["files"] = m
	}
	b, err := json.Marshal(doc)
	require.NoError(h.t, err)
	h.write(h.manifestPath(component), string(b), 0o644)
}

// versionedExtension adds a directory extension "ext" of version.
func (h *devHost) versionedExtension(version string) {
	h.write(devExtensionDir+"/ext/usr/share/ext", "", 0o644)
	h.write(inventory.ExtensionReleaseDir+"/extension-release.ext", "SYSEXT_VERSION_ID="+version+"\n", 0o644)
}

func (h *devHost) manifestPath(component string) string {
	return inventory.ReadOnlyManifestDir + "/" + component + ".json"
}

func (h *devHost) chFiles() map[string][]byte {
	return map[string][]byte{compCH: unhex(h.t, profile.CloudHypervisorReleaseSHA256), fileFirmware: unhex(h.t, profile.CloudHypervisorFirmwareSHA256)}
}

func good(digest []byte) inventory.RuntimeResult {
	return inventory.RuntimeResult{State: inventory.RuntimeOK, SHA256: digest}
}

var (
	devAbsent  = inventory.RuntimeResult{State: inventory.RuntimeAbsent}
	devRefused = inventory.RuntimeResult{State: inventory.RuntimeRefused}
)

// emptyDevHost is a host with the kernel's devices and no component.
func emptyDevHost(t *testing.T) *devHost {
	h := &devHost{t: t, root: t.TempDir()}
	h.write("/sys/class/misc/kvm/dev", "10:232\n", 0o444)
	h.write("/sys/class/misc/tun/dev", "10:200\n", 0o444)
	return h
}

// newDevHost is a host with every required component installed and declared.
// The programs only root can read are unreadable for the test too.
func newDevHost(t *testing.T) *devHost {
	h := emptyDevHost(t)
	h.write(devAgentExe, "agent", 0o755)
	h.write(inventory.HelperPath, "helper", 0o755)
	h.write(inventory.LauncherPath, "launcher", 0o755)
	h.write(profile.CloudHypervisorPath, "not what the source says", 0)
	h.write(profile.CloudHypervisorFirmwarePath, "not what the source says", 0)
	h.manifest("virtrigaud-agent", devVersion, "", map[string][]byte{"vrtg-agent": sha("agent")})
	h.manifest(compHelper, devVersion, "", map[string][]byte{"vrtg-helper": sha("helper")})
	h.manifest(compLauncher, devVersion, "", map[string][]byte{"vrtg-launcher": sha("launcher")})
	h.manifest(compCH, profile.CloudHypervisorVersion, "", h.chFiles())
	h.answer = map[inventory.RuntimeFile]inventory.RuntimeResult{
		inventory.RuntimeLauncher:        good(sha("launcher")),
		inventory.RuntimeCloudHypervisor: good(unhex(t, profile.CloudHypervisorReleaseSHA256)),
		inventory.RuntimeFirmware:        good(unhex(t, profile.CloudHypervisorFirmwareSHA256)),
		inventory.RuntimeQemuImg:         devAbsent,
	}
	return h
}

// addQemuImg installs an unreadable qemu-img, as root's 0711 is to the agent.
func (h *devHost) addQemuImg() {
	h.write(inventory.QemuImgPath, "qemu-img", 0)
	h.answer[inventory.RuntimeQemuImg] = good(sha("qemu-img"))
}

// collector returns the agent's collector over the host.
func (h *devHost) collector() *inventory.Collector {
	h.t.Helper()
	l := inventory.DefaultLayout()
	l.AgentExecutable = devAgentExe
	o := inventory.Options{FS: inventory.OSFS{Root: h.root}, Host: devKernel{}, Boot: devBoot{}, Layout: l,
		AgentVersion: devVersion, Log: logr.Discard(), RuntimeWindow: time.Nanosecond}
	if !h.noHelper {
		o.Runtime = h
	}
	if h.options != nil {
		h.options(&o)
	}
	c, err := inventory.New(o)
	require.NoError(h.t, err)
	c.CollectNow(context.Background())
	return c
}

// devAllowList requires the four components and lists them, and qemu-img, as
// newDevHost has them; image, when set, adds the alternative of components
// delivered in that extension image.
func devAllowList(t *testing.T, image []byte) *hostinventory.AllowList {
	t.Helper()
	type file struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	}
	entry := func(name, version string, files ...file) map[string]any {
		alts := []map[string]any{{"artifactDigest": "none", "files": files}}
		if image != nil {
			alts = append(alts, map[string]any{"artifactDigest": "sha256:" + hex.EncodeToString(image), "files": files})
		}
		return map[string]any{"name": name, "version": version, "alternatives": alts}
	}
	d := func(name string, sum []byte) file { return file{name, "sha256:" + hex.EncodeToString(sum)} }
	b, err := json.Marshal(map[string]any{"version": 1, "required": []string{compCH, "virtrigaud-agent", compHelper, compLauncher},
		"components": []any{
			entry(compCH, profile.CloudHypervisorVersion, file{fileFirmware, "sha256:" + profile.CloudHypervisorFirmwareSHA256},
				file{compCH, "sha256:" + profile.CloudHypervisorReleaseSHA256}),
			entry("virtrigaud-agent", devVersion, d("vrtg-agent", sha("agent"))),
			entry(compHelper, devVersion, d("vrtg-helper", sha("helper"))),
			entry(compLauncher, devVersion, d("vrtg-launcher", sha("launcher"))),
			entry(compQemuImg, profile.QemuImgVersion, d("qemu-img", sha("qemu-img"))),
		}})
	require.NoError(t, err)
	a, err := hostinventory.Parse(b)
	require.NoError(t, err)
	return a
}

// TestDevInventory_RuntimeFiles: every state of the runtime files, from the
// collector's report through the manager's verification of the signed answer
// to the Host's Ready condition. No state but the good ones is Ready, whether
// the manager compares an allow-list or skips it.
func TestDevInventory_RuntimeFiles(t *testing.T) {
	const (
		ready        = providerv1.ComponentState_COMPONENT_STATE_READY
		missing      = providerv1.ComponentState_COMPONENT_STATE_MISSING
		incompatible = providerv1.ComponentState_COMPONENT_STATE_INCOMPATIBLE
		unhealthy    = providerv1.ComponentState_COMPONENT_STATE_UNHEALTHY
		unmanifested = providerv1.ComponentState_COMPONENT_STATE_UNMANIFESTED
	)
	const omitted = "omitted" // in reason: the component is not reported
	errSilent := errors.New("no answer")
	image := "extension image"
	for name, tc := range map[string]struct {
		edit      func(*devHost)
		component string // default Cloud Hypervisor
		state     providerv1.ComponentState
		reason    string
		version   string
		ready     bool
		// readyUnlisted is ready without the allow-list comparison (default
		// ready).
		readyUnlisted bool
		allowImage    bool
		// condition, when set, is the ComponentsReady reason.
		condition string
	}{
		"installed and declared":         {state: ready, version: "55.0", ready: true},
		"helper version is attested":     {component: compHelper, state: ready, version: devVersion, ready: true},
		"launcher version is attested":   {component: compLauncher, state: ready, version: devVersion, ready: true},
		"no qemu-img is not a component": {component: compQemuImg, reason: omitted, ready: true},
		"an unreadable qemu-img does not fail the inventory": {edit: func(h *devHost) {
			h.addQemuImg()
			h.manifest(compQemuImg, profile.QemuImgVersion, "", map[string][]byte{"qemu-img": sha("qemu-img")})
		}, component: compQemuImg, state: ready, version: profile.QemuImgVersion, ready: true},
		"an undeclared qemu-img": {edit: (*devHost).addQemuImg, component: compQemuImg, state: unmanifested, reason: inventory.ReasonPresentUndeclared},
		"a qemu-img manifest that names an extension": {edit: func(h *devHost) {
			h.addQemuImg()
			h.manifest(compQemuImg, profile.QemuImgVersion, "qemu-img-static", map[string][]byte{"qemu-img": sha("qemu-img")})
		}, component: compQemuImg, state: missing, reason: inventory.ReasonNotInstalled},
		"another copy in /usr/bin is ignored": {edit: func(h *devHost) { h.write(devOldHypPath, "any file", 0o755) },
			state: ready, version: "55.0", ready: true},

		// Any file in /usr/bin and an extension with a version used to make a
		// host without a runtime, a launcher or a helper Ready.
		"a file in /usr/bin with a directory extension, nothing else": {edit: func(h *devHost) {
			for _, p := range []string{profile.CloudHypervisorPath, profile.CloudHypervisorFirmwarePath, inventory.LauncherPath, inventory.HelperPath,
				h.manifestPath(compHelper), h.manifestPath(compLauncher)} {
				h.remove(p)
			}
			h.write(devOldHypPath, "any file", 0o755)
			h.write(devExtensionDir+"/ch"+devOldHypPath, "any file", 0o755)
			h.write(inventory.ExtensionReleaseDir+"/extension-release.ch", "SYSEXT_VERSION_ID=55.0\n", 0o644)
			h.manifest(compCH, "55.0", "ch", map[string][]byte{compCH: sha("any file")})
			h.answer = map[inventory.RuntimeFile]inventory.RuntimeResult{inventory.RuntimeLauncher: devAbsent,
				inventory.RuntimeCloudHypervisor: devAbsent, inventory.RuntimeFirmware: devAbsent, inventory.RuntimeQemuImg: devAbsent}
		}, state: missing, reason: inventory.ReasonNotInstalled},

		"no manifest": {edit: func(h *devHost) { h.remove(h.manifestPath(compCH)) }, state: unmanifested,
			reason: inventory.ReasonPresentUndeclared, version: "55.0"},
		"the hypervisor is absent": {edit: func(h *devHost) { h.answer[inventory.RuntimeCloudHypervisor] = devAbsent },
			state: missing, reason: inventory.ReasonNotInstalled},
		"the firmware is absent": {edit: func(h *devHost) { h.answer[inventory.RuntimeFirmware] = devAbsent },
			state: missing, reason: inventory.ReasonNotInstalled},
		"both are absent and undeclared": {edit: func(h *devHost) {
			h.remove(h.manifestPath(compCH))
			h.answer[inventory.RuntimeCloudHypervisor], h.answer[inventory.RuntimeFirmware] = devAbsent, devAbsent
		}, state: missing, reason: inventory.ReasonNotDeclared},
		"the launcher is absent": {edit: func(h *devHost) { h.answer[inventory.RuntimeLauncher] = devAbsent },
			component: compLauncher, state: missing, reason: inventory.ReasonNotInstalled},
		"the launcher is absent and undeclared": {edit: func(h *devHost) {
			h.remove(h.manifestPath(compLauncher))
			h.answer[inventory.RuntimeLauncher] = devAbsent
		}, component: compLauncher, state: missing, reason: inventory.ReasonNotDeclared},
		"the helper is absent": {edit: func(h *devHost) { h.remove(inventory.HelperPath) },
			component: compHelper, state: missing, reason: inventory.ReasonNotInstalled},
		"the helper is absent and undeclared": {edit: func(h *devHost) {
			h.remove(inventory.HelperPath)
			h.remove(h.manifestPath(compHelper))
		}, component: compHelper, state: missing, reason: inventory.ReasonNotDeclared},

		// Another build, declared truthfully or not.
		"another hypervisor": {edit: func(h *devHost) {
			h.answer[inventory.RuntimeCloudHypervisor] = good(sha("another"))
			f := h.chFiles()
			f[compCH] = sha("another")
			h.manifest(compCH, "55.0", "", f)
		}, state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"a modified hypervisor": {edit: func(h *devHost) { h.answer[inventory.RuntimeCloudHypervisor] = good(sha("modified")) },
			state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"a swapped firmware": {edit: func(h *devHost) { h.answer[inventory.RuntimeFirmware] = good(sha("other firmware")) },
			state: unhealthy, reason: inventory.ReasonFileDigestMismatch, version: "55.0"},
		"a swapped firmware the manifest declares": {edit: func(h *devHost) {
			h.answer[inventory.RuntimeFirmware] = good(sha("other firmware"))
			f := h.chFiles()
			f[fileFirmware] = sha("other firmware")
			h.manifest(compCH, "55.0", "", f)
		}, state: unhealthy, reason: inventory.ReasonFileDigestMismatch, version: "55.0"},
		"the two files swapped": {edit: func(h *devHost) {
			a := h.answer
			a[inventory.RuntimeCloudHypervisor], a[inventory.RuntimeFirmware] = a[inventory.RuntimeFirmware], a[inventory.RuntimeCloudHypervisor]
		}, state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"a modified helper": {edit: func(h *devHost) { h.write(inventory.HelperPath, "modified", 0o755) },
			component: compHelper, state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"a launcher other than the manifest's": {edit: func(h *devHost) { h.answer[inventory.RuntimeLauncher] = good(sha("other")) },
			component: compLauncher, state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"a launcher manifest without digests": {edit: func(h *devHost) { h.manifest(compLauncher, devVersion, "", nil) },
			component: compLauncher, state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"another launcher, no digest, a versioned extension": {edit: func(h *devHost) {
			h.answer[inventory.RuntimeLauncher] = good(sha("other"))
			h.versionedExtension(devVersion)
			h.manifest(compLauncher, devVersion, "ext", nil)
		}, component: compLauncher, state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"another hypervisor, a versioned extension": {edit: func(h *devHost) {
			h.answer[inventory.RuntimeCloudHypervisor] = good(sha("another"))
			h.versionedExtension("55.0")
			h.manifest(compCH, "55.0", "ext", nil)
		}, state: incompatible, reason: inventory.ReasonVersionUnreadable},
		"a false version of the right file": {edit: func(h *devHost) {
			h.manifest(compHelper, "v9.9.9", "", map[string][]byte{"vrtg-helper": sha("helper")})
		}, component: compHelper, state: ready, version: "v9.9.9", readyUnlisted: true,
			condition: infravirtrigaudiov1beta1.HostReasonComponentsDigestNotAllowListed},

		// The launcher would refuse the file: a wrong mode, owner or directory.
		"a refused hypervisor": {edit: func(h *devHost) { h.answer[inventory.RuntimeCloudHypervisor] = devRefused },
			state: unhealthy, reason: inventory.ReasonSelfTestFailed},
		"a refused firmware": {edit: func(h *devHost) { h.answer[inventory.RuntimeFirmware] = devRefused },
			state: unhealthy, reason: inventory.ReasonSelfTestFailed},
		"a refused hypervisor, undeclared": {edit: func(h *devHost) {
			h.remove(h.manifestPath(compCH))
			h.answer[inventory.RuntimeCloudHypervisor] = devRefused
		}, state: unmanifested, reason: inventory.ReasonPresentUndeclared},
		"a refused launcher": {edit: func(h *devHost) { h.answer[inventory.RuntimeLauncher] = devRefused },
			component: compLauncher, state: unhealthy, reason: inventory.ReasonSelfTestFailed},
		"a refused qemu-img": {edit: func(h *devHost) {
			h.addQemuImg()
			h.answer[inventory.RuntimeQemuImg] = devRefused
			h.manifest(compQemuImg, profile.QemuImgVersion, "", map[string][]byte{"qemu-img": sha("qemu-img")})
		}, component: compQemuImg, state: unhealthy, reason: inventory.ReasonSelfTestFailed},

		// A shutdown of the host would not stop its VMs: only the agent
		// component says so, and one that is not ready keeps its reason.
		"no clean stop of the VMs": {edit: func(h *devHost) {
			h.options = func(o *inventory.Options) { o.VMStop = func(context.Context) bool { return false } }
		}, component: "virtrigaud-agent", state: unhealthy, version: devVersion, reason: inventory.ReasonSelfTestFailed},
		"a clean stop of the VMs": {edit: func(h *devHost) {
			h.options = func(o *inventory.Options) { o.VMStop = func(context.Context) bool { return true } }
		}, component: "virtrigaud-agent", state: ready, version: devVersion, ready: true},
		"no clean stop, an undeclared agent": {edit: func(h *devHost) {
			h.options = func(o *inventory.Options) { o.VMStop = func(context.Context) bool { return false } }
			h.remove(h.manifestPath("virtrigaud-agent"))
		}, component: "virtrigaud-agent", state: unmanifested, version: devVersion, reason: inventory.ReasonPresentUndeclared},

		// Nothing is known: a silent, busy or old helper, or none.
		"a silent helper": {edit: func(h *devHost) { h.err = errSilent }, state: unhealthy, reason: inventory.ReasonSocketUnanswered},
		"a silent helper, the launcher": {edit: func(h *devHost) { h.err = errSilent },
			component: compLauncher, state: unhealthy, reason: inventory.ReasonSocketUnanswered},
		"a silent helper, declared files gone": {edit: func(h *devHost) {
			h.err = errSilent
			h.remove(profile.CloudHypervisorPath)
			h.remove(profile.CloudHypervisorFirmwarePath)
		}, state: unhealthy, reason: inventory.ReasonSocketUnanswered},
		"a silent helper, undeclared": {edit: func(h *devHost) {
			h.err = errSilent
			h.remove(h.manifestPath(compCH))
		}, state: unmanifested, reason: inventory.ReasonPresentUndeclared},
		"a silent helper, undeclared and no file": {edit: func(h *devHost) {
			h.err = errSilent
			h.remove(h.manifestPath(compCH))
			h.remove(profile.CloudHypervisorPath)
			h.remove(profile.CloudHypervisorFirmwarePath)
		}, state: missing, reason: inventory.ReasonNotDeclared},
		"no helper configured": {edit: func(h *devHost) { h.noHelper = true }, state: unhealthy, reason: inventory.ReasonSocketUnanswered},

		// One extension image that holds every component.
		"one image, not named by the manifests": {edit: func(h *devHost) { h.write(devExtensionDir+"/host.raw", image, 0o644) },
			state: ready, version: "55.0", condition: infravirtrigaudiov1beta1.HostReasonComponentsUnexpectedExtension},
		"one image, named by the manifests": {edit: func(h *devHost) {
			h.write(devExtensionDir+"/host.raw", image, 0o644)
			h.write(inventory.ExtensionReleaseDir+"/extension-release.host", "SYSEXT_VERSION_ID="+devVersion+"\n", 0o644)
			h.manifest("virtrigaud-agent", devVersion, "host.raw", map[string][]byte{"vrtg-agent": sha("agent")})
			h.manifest(compHelper, devVersion, "host.raw", map[string][]byte{"vrtg-helper": sha("helper")})
			h.manifest(compLauncher, devVersion, "host.raw", map[string][]byte{"vrtg-launcher": sha("launcher")})
			h.manifest(compCH, "55.0", "host.raw", h.chFiles())
		}, state: ready, version: "55.0", ready: true, allowImage: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newDevHost(t)
			if tc.edit != nil {
				tc.edit(h)
			}
			c := h.collector()
			// An old manager asks for an older version: the same report.
			for v := uint32(1); v <= hostidentity.InventoryVersion; v++ {
				require.NoError(t, hostidentity.VerifyInventory(c.Inventory(v), v), "version %d", v)
			}
			inv := c.Inventory(hostidentity.InventoryVersion)
			require.Equal(t, providerv1.InventoryState_INVENTORY_STATE_COMPLETE, inv.GetState(), inv.GetStateReason())
			want := tc.component
			if want == "" {
				want = compCH
			}
			var got *providerv1.HostComponent
			for _, comp := range inv.GetComponents() {
				if comp.GetName() == want {
					got = comp
				}
			}
			if tc.reason == omitted {
				require.Nil(t, got)
			} else {
				require.NotNil(t, got)
				assert.Equal(t, tc.state, got.GetState())
				assert.Equal(t, tc.reason, got.GetStateReason())
				assert.Equal(t, tc.version, got.GetObservedVersion())
			}

			var img []byte
			if tc.allowImage {
				img = sha(image)
			}
			listed, skipped := DefaultHostInventoryPolicy(), DefaultHostInventoryPolicy()
			listed.AllowList = devAllowList(t, img)
			skipped.SkipAllowList = true
			for _, p := range []struct {
				policy *HostInventoryPolicy
				ready  bool
			}{{listed, tc.ready}, {skipped, tc.ready || tc.readyUnlisted}} {
				f := newInvFixture(t, p.policy)
				f.signed.inventory = func(q contracts.HostAnswerQuery) *providerv1.HostInventory { return c.Inventory(q.InventoryVersion) }
				got := f.reconcile(t)
				requireCond(t, got, infravirtrigaudiov1beta1.HostConditionAgentInventoryVerified, metav1.ConditionTrue,
					infravirtrigaudiov1beta1.HostReasonInventoryVerified)
				cr := cond(t, got, infravirtrigaudiov1beta1.HostConditionComponentsReady)
				status := metav1.ConditionFalse
				if p.ready {
					status = metav1.ConditionTrue
				}
				assert.Equal(t, status, cr.Status, "%s: %s", cr.Reason, cr.Message)
				assert.Equal(t, status, cond(t, got, k8s.ConditionReady).Status)
				if tc.condition != "" && p.policy == listed {
					assert.Equal(t, tc.condition, cr.Reason)
				}
			}
		})
	}
}

// TestDevInventory_OtherUnreadableFile: a file the agent must read itself, and
// cannot, still makes the whole inventory unreadable.
func TestDevInventory_OtherUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	h := newDevHost(t)
	h.write(inventory.HelperPath, "helper", 0)
	inv := h.collector().Inventory(hostidentity.InventoryVersion)
	assert.Equal(t, providerv1.InventoryState_INVENTORY_STATE_UNREADABLE, inv.GetState())
	assert.Equal(t, inventory.ReasonIOError, inv.GetStateReason())
	require.NoError(t, hostidentity.VerifyInventory(inv, hostidentity.InventoryVersion))
}
