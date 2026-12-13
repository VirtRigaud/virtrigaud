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

package scheduler

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// The host VM limit (Request.HostMaxVMs): a host whose committed VMs reach
// the limit its agent reports takes no new VM.

// vmLimitReq is two roomy hosts, host-a with a VM limit of 2.
func vmLimitReq() Request {
	req := baseReq(newHost("host-a", 64, 1<<20), newHost("host-b", 64, 1<<20))
	req.Pool.Strategy = v1beta1.PoolStrategyBinPack // prefer the fuller host when it is feasible
	req.HostMaxVMs = map[string]int32{"host-a": 2}
	return req
}

func TestVMLimit_BelowLimitFits(t *testing.T) {
	req := vmLimitReq()
	req.Candidates = req.Candidates[:1]
	req.PlacedVMs = []PlacedVM{holding("a", "host-a", 1, 512)}
	res, err := Schedule(req)
	require.NoError(t, err)
	assert.Equal(t, "host-a", res.HostID, "one of two slots taken: still a candidate")
}

func TestVMLimit_AtLimitRejected(t *testing.T) {
	req := vmLimitReq()
	req.PlacedVMs = []PlacedVM{holding("a", "host-a", 1, 512), holding("b", "host-a", 1, 512)}
	res, err := Schedule(req)
	require.NoError(t, err)
	assert.Equal(t, "host-b", res.HostID, "the full host is skipped while another has room")

	// Only the capped host: the VM stays pending with an explanatory no-fit.
	req.Candidates = req.Candidates[:1]
	_, err = Schedule(req)
	nf := requireNoFit(t, err)
	require.Len(t, nf.Rejections, 1)
	assert.Equal(t, RejectionHostVMLimit, nf.Rejections[0].Reason)
	assert.Empty(t, nf.Rejections[0].Detail, "no count derived from other tenants' VMs")
	assert.Contains(t, err.Error(), RejectionHostVMLimit+": 1")
	assert.False(t, InsufficientCapacity(err))
	assert.True(t, errors.Is(err, ErrNoFeasibleHost))
}

func TestVMLimit_AboveLimitRejected(t *testing.T) {
	req := vmLimitReq()
	req.Candidates = req.Candidates[:1]
	req.PlacedVMs = []PlacedVM{holding("a", "host-a", 1, 512), holding("b", "host-a", 1, 512), holding("c", "host-a", 1, 512)}
	nf := requireNoFit(t, func() error { _, err := Schedule(req); return err }())
	assert.Equal(t, RejectionHostVMLimit, nf.Rejections[0].Reason)
}

func TestVMLimit_ZeroOrAbsentIsUnlimited(t *testing.T) {
	for name, limits := range map[string]map[string]int32{
		"nil":          nil,
		"zero":         {"host-a": 0},
		"other host":   {"host-b": 1},
		"negative":     {"host-a": -1},
		"empty bucket": {},
	} {
		t.Run(name, func(t *testing.T) {
			req := vmLimitReq()
			req.Candidates = req.Candidates[:1]
			req.HostMaxVMs = limits
			for _, uid := range []string{"a", "b", "c", "d", "e"} {
				req.PlacedVMs = append(req.PlacedVMs, holding(uid, "host-a", 1, 512))
			}
			res, err := Schedule(req)
			require.NoError(t, err)
			assert.Equal(t, "host-a", res.HostID)
		})
	}
}

// A VM listed from its durable record and from an assumption, or bound and
// pending on the same host, holds one slot.
func TestVMLimit_SameUIDCountedOnce(t *testing.T) {
	req := vmLimitReq()
	req.Candidates = req.Candidates[:1]
	req.PlacedVMs = []PlacedVM{
		holding("a", "host-a", 1, 512), // bound
		holding("a", "host-a", 2, 512), // its pending / assumed entry
	}
	res, err := Schedule(req)
	require.NoError(t, err)
	assert.Equal(t, "host-a", res.HostID, "one VM, one slot")

	// A second VM fills the host.
	req.PlacedVMs = append(req.PlacedVMs, holding("b", "host-a", 1, 512))
	_, err = Schedule(req)
	assert.Equal(t, RejectionHostVMLimit, requireNoFit(t, err).Rejections[0].Reason)

	// The same VM on another host holds a slot there, not here.
	req.PlacedVMs = []PlacedVM{holding("a", "host-a", 1, 512), holding("a", "host-b", 1, 512)}
	_, err = Schedule(req)
	require.NoError(t, err)
}

// VMs outside the scheduled VM's affinity scope, and VMs the caller summed,
// hold slots too.
func TestVMLimit_CapacityOnlyAndSummedCount(t *testing.T) {
	req := vmLimitReq()
	req.Candidates = req.Candidates[:1]
	other := holding("x", "host-a", 1, 512)
	other.CapacityOnly = true
	req.PlacedVMs = []PlacedVM{other}
	req.Committed = map[string]HostCommitted{"host-a": HostCommitted{}.Add(ResourceRequest{CPU: 1, MemoryMiB: 512}, false)}
	_, err := Schedule(req)
	assert.Equal(t, RejectionHostVMLimit, requireNoFit(t, err).Rejections[0].Reason)

	req.PlacedVMs = nil
	_, err = Schedule(req)
	require.NoError(t, err, "one summed VM: one slot left")
}

// The scheduled VM's own entries never count, and its current binding is
// exempt: it already holds its slot there.
func TestVMLimit_SelfAndCurrentBinding(t *testing.T) {
	req := vmLimitReq()
	req.Candidates = req.Candidates[:1]
	req.VMUID = "self"
	req.PlacedVMs = []PlacedVM{holding("self", "host-a", 1, 512), holding("a", "host-a", 1, 512)}
	res, err := Schedule(req)
	require.NoError(t, err)
	assert.Equal(t, "host-a", res.HostID)

	// The limit was lowered under a bound VM: it is not moved.
	req.HostMaxVMs["host-a"] = 1
	req.CurrentBinding = "host-a"
	res, err = Schedule(req)
	require.NoError(t, err)
	assert.Equal(t, "host-a", res.HostID)
	assert.Contains(t, res.Reason, "re-selected current binding")
}

// CheckResize applies the VM limit only to a request that adds a VM (Current
// zero: a create or a clone); a resize of a VM already there never is.
func TestVMLimit_CheckResize(t *testing.T) {
	host := newHost("host-a", 64, 1<<20)
	placed := []PlacedVM{holding("a", "host-a", 1, 512), holding("b", "host-a", 1, 512)}
	add := ResizeRequest{Host: host, VMUID: "new", Desired: ResourceRequest{CPU: 1, MemoryMiB: 512}, PlacedVMs: placed, MaxVMs: 2}
	err := CheckResize(add)
	var tooBig *ResizeDoesNotFitError
	require.ErrorAs(t, err, &tooBig)
	assert.True(t, tooBig.AtVMLimit)
	assert.Empty(t, tooBig.Shortfalls)
	assert.ErrorIs(t, err, ErrResizeDoesNotFit)
	assert.Contains(t, err.Error(), "as many VMs as its agent allows")

	add.MaxVMs = 3
	require.NoError(t, CheckResize(add), "below the limit")
	add.MaxVMs = 0
	require.NoError(t, CheckResize(add), "no limit")

	// A resize of VM "a" on the full host: its own entry is excluded and it
	// adds no VM, so the limit is never checked.
	grow := ResizeRequest{Host: host, VMUID: "a", Current: ResourceRequest{CPU: 1, MemoryMiB: 512},
		Desired: ResourceRequest{CPU: 4, MemoryMiB: 4096}, PlacedVMs: placed, MaxVMs: 1}
	require.NoError(t, CheckResize(grow))
}

// TestCapacityRejectedHosts: only the hosts that lacked room (CPU, memory or
// a VM slot) are listed; a host rejected for anything else is not.
func TestCapacityRejectedHosts(t *testing.T) {
	req := baseReq(
		newHost("host-cpu", 2, 1<<20),
		newHost("host-mem", 64, 1024),
		newHost("host-limit", 64, 1<<20),
		newHost("host-cordoned", 64, 1<<20),
	)
	req.Resources = ResourceRequest{CPU: 4, MemoryMiB: 2048}
	req.Candidates[3].Spec.Schedulable = false
	req.HostMaxVMs = map[string]int32{"host-limit": 1}
	req.PlacedVMs = []PlacedVM{holding("a", "host-limit", 1, 512)}
	nf := requireNoFit(t, func() error { _, err := Schedule(req); return err }())
	assert.Equal(t, []string{"host-cpu", "host-limit", "host-mem"}, nf.CapacityRejectedHosts())
}
