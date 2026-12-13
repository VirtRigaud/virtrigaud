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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	"github.com/projectbeskar/virtrigaud/internal/scheduler"
	"github.com/projectbeskar/virtrigaud/internal/scheduler/assume"
)

// The host VM limit at placement: a host of a Provider whose type runs a
// per-host agent takes no new VM once its placed VMs reach the limit its
// agent reported in its verified inventory.

// limitEnrolment is the enrolment of the hosts in these tests.
var limitEnrolment = strings.Repeat("a", 32)

// chProviderCR is prov-cluster as a Cloud Hypervisor Provider (its hosts run
// a per-host agent).
func chProviderCR() *infravirtrigaudiov1beta1.Provider {
	p := clusteredProviderCR("prov-cluster", capNS)
	p.Spec.Type = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor
	return p
}

// limitedHost is a capHost of cpu vCPUs whose verified inventory mirror, of
// its current enrolment, reports a VM limit of maxVMs.
func limitedHost(name string, cpu, maxVMs int32) *infravirtrigaudiov1beta1.Host {
	h := capHost(name, cpu)
	h.Status.Agent = &infravirtrigaudiov1beta1.HostAgentStatus{EnrolmentID: limitEnrolment}
	h.Status.AgentInventory = &infravirtrigaudiov1beta1.HostAgentInventoryStatus{State: "Complete",
		EnrolmentID: limitEnrolment, MaxVMs: maxVMs}
	return h
}

// placeWith runs resolveClusterPlacement for the fresh VM vm of providerCR
// with objs (hosts and other VMs) and returns the chosen host ("" when none).
func placeWith(t *testing.T, providerCR *infravirtrigaudiov1beta1.Provider, vm *infravirtrigaudiov1beta1.VirtualMachine,
	objs ...client.Object) (*VirtualMachineReconciler, string, time.Duration) {
	t.Helper()
	all := capBase()
	all[0] = providerCR
	all = append(all, objs...)
	r := newTestReconciler(coverageTestScheme(t), &stubResolver{provider: &concurrentCreateProvider{}}, all...)
	p, res, err := r.resolveClusterPlacement(context.Background(), vm, providerCR, capCreateReq(), nil)
	require.NoError(t, err)
	if p == nil {
		return r, "", res.RequeueAfter
	}
	return r, p.hostID, res.RequeueAfter
}

func TestHostMaxVMs(t *testing.T) {
	ch := chProviderCR()
	assert.EqualValues(t, 2, hostMaxVMs(ch, limitedHost("h", 8, 2)))

	lv := clusteredProviderCR("prov-cluster", capNS)
	assert.Zero(t, hostMaxVMs(lv, limitedHost("h", 8, 2)), "a Provider without a per-host agent has no VM limit")
	assert.Zero(t, hostMaxVMs(nil, limitedHost("h", 8, 2)))
	assert.Zero(t, hostMaxVMs(ch, nil))

	noMirror := limitedHost("h", 8, 2)
	noMirror.Status.AgentInventory = nil
	assert.Zero(t, hostMaxVMs(ch, noMirror))

	reEnrolled := limitedHost("h", 8, 2)
	reEnrolled.Status.Agent.EnrolmentID = strings.Repeat("b", 32)
	assert.Zero(t, hostMaxVMs(ch, reEnrolled), "a mirror of another enrolment is not used")

	notEnrolled := limitedHost("h", 8, 2)
	notEnrolled.Status.Agent = nil
	assert.Zero(t, hostMaxVMs(ch, notEnrolled), "no current enrolment")

	blank := limitedHost("h", 8, 2)
	blank.Status.Agent.EnrolmentID, blank.Status.AgentInventory.EnrolmentID = "", ""
	assert.Zero(t, hostMaxVMs(ch, blank), "an empty enrolment matches nothing")

	assert.Zero(t, hostMaxVMs(ch, limitedHost("h", 8, 0)), "0: none reported")
	assert.Zero(t, hostMaxVMs(ch, limitedHost("h", 8, -1)))
	assert.EqualValues(t, 4096, hostMaxVMs(ch, limitedHost("h", 8, 1<<20)), "bounded like the verifier")

	hosts := []infravirtrigaudiov1beta1.Host{*limitedHost("a", 8, 2), *limitedHost("b", 8, 0), *reEnrolled}
	assert.Equal(t, map[string]int32{"a": 2}, hostMaxVMsOf(ch, hosts))
	assert.Nil(t, hostMaxVMsOf(lv, hosts))
}

// A full host is skipped while another has room; the bigger host wins
// otherwise.
func TestPlacement_VMLimitSkipsFullHost(t *testing.T) {
	big := func(maxVMs int32) *infravirtrigaudiov1beta1.Host {
		h := limitedHost("host-big", 64, maxVMs)
		h.Status.AllocatableMemoryMiB = i64p(4 << 20) // the most free memory: Spread prefers it
		return h
	}
	small := func() *infravirtrigaudiov1beta1.Host { return limitedHost("host-small", 8, 0) }
	// Two VMs hold slots on host-big: one bound, one with a create in flight.
	others := func() []client.Object {
		return []client.Object{withPlacement(capVM("bound"), "host-big", ""), withPlacement(capVM("pending"), "", "host-big")}
	}

	_, host, _ := placeWith(t, chProviderCR(), capVM("new"), append(others(), big(3), small())...)
	assert.Equal(t, "host-big", host, "below the limit: the bigger host wins")

	_, host, _ = placeWith(t, chProviderCR(), capVM("new"), append(others(), big(2), small())...)
	assert.Equal(t, "host-small", host, "at the limit: the full host is skipped")

	// A Provider without a per-host agent never applies a limit.
	_, host, _ = placeWith(t, clusteredProviderCR("prov-cluster", capNS), capVM("new"), append(others(), big(2), small())...)
	assert.Equal(t, "host-big", host)

	// A mirror of another enrolment is not used.
	stale := big(2)
	stale.Status.AgentInventory.EnrolmentID = strings.Repeat("c", 32)
	_, host, _ = placeWith(t, chProviderCR(), capVM("new"), append(others(), stale, small())...)
	assert.Equal(t, "host-big", host)

	// A VM of another namespace holds a slot too.
	tenant := withPlacement(capVM("tenant-vm"), "host-big", "")
	tenant.Namespace = "tenant-b"
	tenant.Spec.ProviderRef.Namespace = capNS
	tenant.Spec.ClassRef = infravirtrigaudiov1beta1.ObjectRef{Name: "test-class", Namespace: capNS}
	tenant.Status.CurrentResources = &infravirtrigaudiov1beta1.VirtualMachineResources{CPU: i32p(2), MemoryMiB: i64p(4096)}
	_, host, _ = placeWith(t, chProviderCR(), capVM("new"), withPlacement(capVM("bound"), "host-big", ""), tenant, big(2), small())
	assert.Equal(t, "host-small", host)
}

// With every host at its limit the VM stays pending, Unschedulable with the
// reason, and is re-checked with a backoff.
func TestPlacement_VMLimitKeepsVMPending(t *testing.T) {
	vm := capVM("new")
	_, host, retry := placeWith(t, chProviderCR(), vm, withPlacement(capVM("bound"), "host-big", ""), limitedHost("host-big", 64, 1))
	require.Empty(t, host)
	assert.GreaterOrEqual(t, retry, placementUnschedulableRetryInterval)
	c := placedCondition(vm)
	require.NotNil(t, c)
	assert.Equal(t, "False", string(c.Status))
	assert.Contains(t, c.Message, scheduler.RejectionHostVMLimit)
	assert.NotContains(t, c.Message, "bound", "names no other VM")
}

// An inherited create or clone admission is checked against the host's VM
// limit; an inherited resize never is: it adds no VM.
func TestInheritedAdmission_VMLimitOnlyForNewVMs(t *testing.T) {
	ch := chProviderCR()
	host := limitedHost("host-big", 64, 1)
	vm := withPlacement(capVM("resized"), "host-big", "")
	other := withPlacement(capVM("other"), "host-big", "")
	objs := append(capBase(), host, vm, other)
	objs[0] = ch
	r := newTestReconciler(coverageTestScheme(t), &stubResolver{provider: &concurrentCreateProvider{}}, objs...)
	key := providerKeyOf(ch)
	size := scheduler.ResourceRequest{CPU: 2, MemoryMiB: 4096}

	resize := assume.Admission{Kind: assume.AdmissionResize, Provider: key, Host: "host-big", Resources: size, MemoryCeilingMiB: -1}
	verdict, checkErr, err := checkInheritedAdmission(context.Background(), r.placementReader(), assume.New(time.Minute, time.Now),
		ch, vm, resize, scheduler.ResourceRequest{CPU: 1, MemoryMiB: 2048}, size)
	require.NoError(t, err)
	require.NoError(t, checkErr)
	assert.Equal(t, inheritedProceed, verdict, "a resize on a host at its VM limit is not refused by it")

	pendingVM := withPlacement(capVM("pending"), "", "host-big")
	create := assume.Admission{Kind: assume.AdmissionCreate, Provider: key, Host: "host-big", Resources: size, MemoryCeilingMiB: -1}
	verdict, checkErr, err = checkInheritedAdmission(context.Background(), r.placementReader(), assume.New(time.Minute, time.Now),
		ch, pendingVM, create, scheduler.ResourceRequest{}, size)
	require.NoError(t, err)
	assert.Equal(t, inheritedHeld, verdict)
	var tooBig *scheduler.ResizeDoesNotFitError
	require.ErrorAs(t, checkErr, &tooBig)
	assert.True(t, tooBig.AtVMLimit)
	msg := inheritedHoldMessage("the create", size, checkErr)
	assert.Contains(t, msg, "as many VMs as its agent allows", "the hold names the VM limit, not missing CPU or memory")
	assert.NotContains(t, msg, "host-big", "the hold names no host")
	assert.NotContains(t, msg, "no longer has room")
}

// A clone adds a VM to its source's host: it is checked against the host's
// VM limit (the source holds one slot there).
func TestVMClone_Clustered_CloneAtHostVMLimitIsRefused(t *testing.T) {
	cp := &clonerProvider{cloneResp: contracts.CloneResponse{TargetVmID: "x"}}
	src := sizedSource()
	r, _ := clusteredCloneFixture(t, src, cp, smallCloneHost(64))
	h := &infravirtrigaudiov1beta1.Host{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "host-alpha"}, h))
	target := capVM("clone-target")
	target.Namespace = "default"
	provider := types.NamespacedName{Namespace: "default", Name: "prov-c"}
	want := scheduler.ResourceRequest{CPU: 1, MemoryMiB: 1024}

	checkErr, locked, err := r.checkCloneFitUnderLock(context.Background(), r.placementAssumptions(), provider.String(), provider,
		target, h, infravirtrigaudiov1beta1.HostPoolSpec{}, want, "host-alpha", 1)
	require.True(t, locked)
	require.NoError(t, err)
	var tooBig *scheduler.ResizeDoesNotFitError
	require.ErrorAs(t, checkErr, &tooBig)
	assert.True(t, tooBig.AtVMLimit)

	checkErr, locked, err = r.checkCloneFitUnderLock(context.Background(), r.placementAssumptions(), provider.String(), provider,
		target, h, infravirtrigaudiov1beta1.HostPoolSpec{}, want, "host-alpha", 2)
	require.True(t, locked)
	require.NoError(t, err)
	assert.NoError(t, checkErr, "below the limit")
}
