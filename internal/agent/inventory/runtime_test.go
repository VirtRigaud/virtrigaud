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

package inventory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

const (
	rtName = "hypervisor-x"
	rtBin  = "/opt/x/hv"
	rtFW   = "/opt/x/fw"
	rtTool = "/opt/x/tool"
)

var (
	hvBytes, fwBytes, toolBytes = []byte("hv"), []byte("fw"), []byte("tool")
	errHelper                   = errors.New("no answer")
)

// runtimeCatalog is a pinned component of two runtime files and an attested
// one of one runtime file.
func runtimeCatalog() []CatalogEntry {
	hexOf := func(b []byte) string { return digestOf(b)[len(digestPrefix):] }
	return []CatalogEntry{
		{Name: rtName, Required: true, Range: "=55.0", PinnedVersion: "55.0", PinnedVersionFile: "hv", Files: []CatalogFile{
			{Name: "hv", Path: rtBin, Runtime: RuntimeCloudHypervisor, SHA256: hexOf(hvBytes)},
			{Name: "fw", Path: rtFW, Runtime: RuntimeFirmware, SHA256: hexOf(fwBytes)}}},
		{Name: "tool", Range: ">=1.0", AttestedVersion: true, Files: []CatalogFile{{Name: "tool", Path: rtTool, Runtime: RuntimeQemuImg}}},
	}
}

func okResult(b []byte) RuntimeResult { return RuntimeResult{State: RuntimeOK, SHA256: rawDigest(b)} }

func goodAnswer() map[RuntimeFile]RuntimeResult {
	return map[RuntimeFile]RuntimeResult{
		RuntimeCloudHypervisor: okResult(hvBytes), RuntimeFirmware: okResult(fwBytes), RuntimeQemuImg: okResult(toolBytes)}
}

// step is one answer of a scripted source.
type step struct {
	res map[RuntimeFile]RuntimeResult
	err error
}

// scriptedSource answers its steps in order, then the last one again.
type scriptedSource struct {
	steps []step
	calls int
	// deadline is the longest time a call was given.
	deadline time.Duration
}

func (s *scriptedSource) CheckRuntime(ctx context.Context) (map[RuntimeFile]RuntimeResult, error) {
	if d, ok := ctx.Deadline(); ok {
		s.deadline = max(s.deadline, time.Until(d))
	}
	st := s.steps[min(s.calls, len(s.steps)-1)]
	s.calls++
	return st.res, st.err
}

// runtimeTree is a host whose manifests declare both components. The files
// themselves are mode 0: an agent that opened one would fail the collection.
func runtimeTree(t *testing.T) *tree {
	t.Helper()
	tr := newTree(t)
	for p, b := range map[string][]byte{rtBin: hvBytes, rtFW: fwBytes, rtTool: toolBytes} {
		tr.write(p, b)
		require.NoError(t, os.Chmod(tr.path(p), 0))
	}
	tr.manifest(ReadOnlyManifestDir, "x.json", manifestJSON(rtName, "55.0", ""))
	tr.manifest(ReadOnlyManifestDir, "tool.json", manifestJSON("tool", "1.2", fmt.Sprintf(`"files":{"tool":%q}`, digestOf(toolBytes))))
	return tr
}

func withRuntime(src RuntimeSource) func(*Options) {
	return func(o *Options) {
		o.Catalog, o.Runtime, o.RuntimeWindow, o.runtimePause = runtimeCatalog(), src, 200*time.Millisecond, time.Millisecond
	}
}

func requireState(t *testing.T, c *providerv1.HostComponent, st providerv1.ComponentState, reason string) {
	t.Helper()
	require.Equal(t, st, c.GetState(), c)
	require.Equal(t, reason, c.GetStateReason(), c)
}

// TestRuntimeSourceRetries: while the helper gives no answer, or a refusal
// that its restart lifts, it is asked again, and a good answer within the
// window makes the component ready. After the window the last outcome counts:
// a transient refusal as a refusal, no answer as unknown, whatever an earlier
// answer said.
func TestRuntimeSourceRetries(t *testing.T) {
	draining := goodAnswer()
	draining[RuntimeCloudHypervisor] = RuntimeResult{State: RuntimeRefused, Transient: true}
	unknown := goodAnswer()
	unknown[RuntimeCloudHypervisor] = RuntimeResult{Transient: true}
	refused := goodAnswer()
	refused[RuntimeCloudHypervisor] = RuntimeResult{State: RuntimeRefused}
	for name, tc := range map[string]struct {
		steps  []step
		calls  int // 0: more than one
		state  providerv1.ComponentState
		reason string
	}{
		"answered at once":               {steps: []step{{res: goodAnswer()}}, calls: 1, state: stReady},
		"a restart is ridden":            {steps: []step{{err: errHelper}, {err: errHelper}, {res: draining}, {res: goodAnswer()}}, calls: 4, state: stReady},
		"an unknown file is asked again": {steps: []step{{res: unknown}, {res: goodAnswer()}}, calls: 2, state: stReady},
		"a file that stays unknown":      {steps: []step{{res: unknown}}, state: stUnhealthy, reason: ReasonSocketUnanswered},
		"a refusal is not asked":         {steps: []step{{res: refused}}, calls: 1, state: stUnhealthy, reason: ReasonSelfTestFailed},
		"silent":                         {steps: []step{{err: errHelper}}, state: stUnhealthy, reason: ReasonSocketUnanswered},
		"an error with an answer is no answer": {steps: []step{{res: goodAnswer(), err: errHelper}},
			state: stUnhealthy, reason: ReasonSocketUnanswered},
		"an old answer does not count":  {steps: []step{{res: draining}, {err: errHelper}}, state: stUnhealthy, reason: ReasonSocketUnanswered},
		"a refusal that does not lift":  {steps: []step{{res: draining}}, state: stUnhealthy, reason: ReasonSelfTestFailed},
		"an answer that names nothing":  {steps: []step{{}}, calls: 1, state: stUnhealthy, reason: ReasonSocketUnanswered},
		"a digest of the wrong length":  {steps: []step{{res: map[RuntimeFile]RuntimeResult{RuntimeCloudHypervisor: {State: RuntimeOK, SHA256: []byte("x")}}}}, calls: 1, state: stUnhealthy, reason: ReasonSocketUnanswered},
		"a digest without the OK state": {steps: []step{{res: map[RuntimeFile]RuntimeResult{RuntimeCloudHypervisor: {SHA256: rawDigest(hvBytes)}}}}, calls: 1, state: stUnhealthy, reason: ReasonSocketUnanswered},
	} {
		t.Run(name, func(t *testing.T) {
			src := &scriptedSource{steps: tc.steps}
			inv := collectInventory(t, runtimeTree(t), withRuntime(src))
			requireState(t, component(t, inv, rtName), tc.state, tc.reason)
			if tc.calls > 0 {
				assert.Equal(t, tc.calls, src.calls)
			} else {
				assert.Greater(t, src.calls, 1)
			}
			assert.LessOrEqual(t, src.deadline, 200*time.Millisecond+runtimeCallMax, "each request is bounded")
		})
	}
}

// TestUnknownRuntimeFileThatCannotBeRuledOut: without the helper's answer, an
// undeclared file the agent cannot even look for counts as present, so it is
// reported; one that is not there is not.
func TestUnknownRuntimeFileThatCannotBeRuledOut(t *testing.T) {
	collect := func(err error) *providerv1.HostInventory {
		tr := runtimeTree(t)
		require.NoError(t, os.Remove(tr.path(ReadOnlyManifestDir+"/tool.json")))
		return collectInventory(t, tr, func(o *Options) {
			withRuntime(&scriptedSource{steps: []step{{err: errHelper}}})(o)
			o.FS = lstatFailFS{FS: o.FS, prefix: "/opt/x", err: err}
		})
	}
	requireState(t, component(t, collect(fs.ErrPermission), "tool"), stUnmanifested, ReasonPresentUndeclared)
	for _, c := range collect(fs.ErrNotExist).GetComponents() {
		assert.NotEqual(t, "tool", c.GetName())
	}
}

// TestRuntimeAskingIsBounded: by default the helper is asked for less time
// than the shortest interval between two collections and than their budget.
func TestRuntimeAskingIsBounded(t *testing.T) {
	c, _ := newCollector(t, newTree(t), nil)
	assert.Equal(t, 10*time.Second, c.env.runtimeWindow)
	assert.Less(t, c.env.runtimeWindow+runtimeCallMax, MinInterval)
	assert.Less(t, c.env.runtimeWindow+runtimeCallMax, DefaultBudget)
	assert.GreaterOrEqual(t, c.env.runtimePause, time.Second, "the helper's rate limit is 1/s")
}

// blockedSource answers only when its context ends.
type blockedSource struct{ asked chan struct{} }

func (b *blockedSource) CheckRuntime(ctx context.Context) (map[RuntimeFile]RuntimeResult, error) {
	select {
	case b.asked <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestRuntimeAskingDelaysNothing: while the helper hangs, or is being asked
// again, the inventory is answered from the last snapshot and the collector
// stops at once.
func TestRuntimeAskingDelaysNothing(t *testing.T) {
	asked := make(chan struct{}, 1)
	for name, src := range map[string]RuntimeSource{
		"in a request": &blockedSource{asked: asked},
		"in the pause": &notifyingSource{asked: asked},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newCollector(t, runtimeTree(t), func(o *Options) {
				o.Catalog, o.Runtime, o.RuntimeWindow, o.runtimePause = runtimeCatalog(), src, time.Hour, 30*time.Minute
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); c.Run(ctx) }()
			<-asked
			assert.Equal(t, providerv1.InventoryState_INVENTORY_STATE_PENDING, c.Inventory(1).GetState())
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the collector did not stop while it asked the helper")
			}
		})
	}
}

// notifyingSource never answers, and says when it was asked.
type notifyingSource struct{ asked chan struct{} }

func (n *notifyingSource) CheckRuntime(context.Context) (map[RuntimeFile]RuntimeResult, error) {
	select {
	case n.asked <- struct{}{}:
	default:
	}
	return nil, errHelper
}

// TestAttestedVersion: a manifest's version is the observed one only when the
// manifest declares the digest of the file and it matches; the extension's
// release file never gives an attested component a version, so another file
// than the declared one, or one without a declared digest, is never ready.
func TestAttestedVersion(t *testing.T) {
	const release = ExtensionReleaseDir + "/extension-release.img"
	withArtifact := func(tr *tree, files string) {
		tr.mkdir("/var/lib/extensions/img")
		tr.write(release, []byte("SYSEXT_VERSION_ID=9.9\n"))
		tr.manifest(ReadOnlyManifestDir, "tool.json", manifestJSON("tool", "1.2", `"artifact":{"name":"img"}`+files))
	}
	for name, tc := range map[string]struct {
		mutate  func(*tree)
		version string
		state   providerv1.ComponentState
		reason  string
	}{
		"digest declared and equal": {version: "1.2", state: stReady},
		"no digest declared": {mutate: func(tr *tree) {
			tr.manifest(ReadOnlyManifestDir, "tool.json", manifestJSON("tool", "1.2", ""))
		}, state: stIncompatible, reason: ReasonVersionUnreadable},
		"digest differs": {mutate: func(tr *tree) {
			tr.manifest(ReadOnlyManifestDir, "tool.json", manifestJSON("tool", "1.2", fmt.Sprintf(`"files":{"tool":%q}`, digestOf(nil))))
		}, state: stIncompatible, reason: ReasonVersionUnreadable},
		"attested whatever the release file says": {mutate: func(tr *tree) {
			withArtifact(tr, fmt.Sprintf(`,"files":{"tool":%q}`, digestOf(toolBytes)))
		}, version: "1.2", state: stReady},
		"a release file without a digest": {mutate: func(tr *tree) { withArtifact(tr, "") },
			state: stIncompatible, reason: ReasonVersionUnreadable},
		"a release file with a wrong digest": {mutate: func(tr *tree) {
			withArtifact(tr, fmt.Sprintf(`,"files":{"tool":%q}`, digestOf(nil)))
		}, state: stIncompatible, reason: ReasonVersionUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			tr := runtimeTree(t)
			if tc.mutate != nil {
				tc.mutate(tr)
			}
			c := component(t, collectInventory(t, tr, withRuntime(&scriptedSource{steps: []step{{res: goodAnswer()}}})), "tool")
			requireState(t, c, tc.state, tc.reason)
			assert.Equal(t, tc.version, c.GetObservedVersion())
		})
	}
	// Two files: one declared digest does not attest the other.
	s := fileSums{digests: map[string][]byte{"a": rawDigest(hvBytes), "b": rawDigest(fwBytes)}}
	d := declaration{fileDigests: map[string][]byte{"a": rawDigest(hvBytes)}}
	assert.False(t, s.attest(d))
	d.fileDigests["b"] = rawDigest(fwBytes)
	assert.True(t, s.attest(d))
	assert.False(t, fileSums{}.attest(d), "nothing found attests nothing")
	s.limit = true
	assert.False(t, s.attest(d), "a file that was not hashed is not attested")
}

// TestAttestationIsForDevelopmentEntries: the version of a manifest never
// counts for an entry of the release catalog, whatever digests it declares.
func TestAttestationIsForDevelopmentEntries(t *testing.T) {
	tr := healthyTree(t)
	require.NoError(t, os.Remove(tr.path("/var/lib/dpkg/status")))
	tr.manifest(ReadOnlyManifestDir, "cloud-hypervisor.json", manifestJSON("cloud-hypervisor", "1.2.3",
		fmt.Sprintf(`"files":{"cloud-hypervisor":%q}`, digestOf(chBinary))))
	src := &scriptedSource{steps: []step{{res: goodAnswer()}}}
	c := component(t, collectInventory(t, tr, func(o *Options) { o.Runtime = src }), "cloud-hypervisor")
	requireState(t, c, stIncompatible, ReasonVersionUnreadable)
	assert.Zero(t, src.calls, "a catalog without runtime files never asks the helper")
}

// TestValidateCatalogPins: a version pinned to a file without a digest, or a
// malformed digest, is refused.
func TestValidateCatalogPins(t *testing.T) {
	require.NoError(t, validateCatalog(runtimeCatalog()))
	for name, edit := range map[string]func(*CatalogEntry){
		"no digest":       func(e *CatalogEntry) { e.Files[0].SHA256 = "" },
		"no such file":    func(e *CatalogEntry) { e.PinnedVersionFile = "other" },
		"upper-case":      func(e *CatalogEntry) { e.Files[1].SHA256 = "F" + e.Files[1].SHA256[1:] },
		"invalid version": func(e *CatalogEntry) { e.PinnedVersion = "5 5" },
	} {
		cat := runtimeCatalog()
		edit(&cat[0])
		assert.Error(t, validateCatalog(cat), name)
	}
}
