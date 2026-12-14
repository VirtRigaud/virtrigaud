//go:build virtrigaud_dev && linux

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

package cloudhypervisor

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
)

// ErrShutdownOnly is returned by every VMM verb the host-shutdown stop does
// not use: a VMM attached with AttachShutdownVMM starts, sizes and removes
// nothing.
var ErrShutdownOnly = errors.New("cloudhypervisor: the host-shutdown VMM only stops VMs")

// LeafReader reports, from the agent user's own read of the VM scope (no
// host helper asked), whether a VM's leaf is empty or absent. Any error is
// unknown, never empty. *vmmfence.Scope satisfies it.
type LeafReader interface {
	Absent(ctx context.Context, vmUID string) (bool, error)
}

// AttachShutdownVMM gives the executor the VMM of the host-shutdown stop
// (vrtg-agent shutdown-vms), which runs outside the agent's unit: the host
// helpers serve the agent's unit only, so it neither scans nor kills through
// them. StopAll then works from the agent's own records and API sockets:
//
//   - Find: a populated leaf (leaves' read) is found; an empty or absent
//     one is not. Whether its process is the VM's VMM is not checked (that
//     needs the vmm helper's scan); every call made to it goes through the
//     API socket the agent created, whose peer the client checks.
//   - Kill: vmm.shutdown on the VM's API socket (the VMM stops its VM and
//     exits), then the leaf is read until it is empty, within ctx. A VMM
//     that does not exit in time is left to the VM scope's stop, which
//     systemd runs after the shutdown unit's.
//   - EnsureLeaf, Spawn, Remove and Probe refuse (ErrShutdownOnly).
//
// The stop has no network backend: a VM it stopped is not failed for its
// NICs' forwarding (the host's shutdown takes the TAPs). log receives the
// executor's records. It must never be attached in the agent itself.
func (e *Executor) AttachShutdownVMM(leaves LeafReader, log logr.Logger) error {
	if leaves == nil {
		return fmt.Errorf("%w: the host-shutdown VMM needs a leaf reader", ErrNoVMM)
	}
	if err := e.AttachVMM(&shutdownVMM{e: e, leaves: leaves}); err != nil {
		return err
	}
	e.mu.Lock()
	e.log = log
	e.mu.Unlock()
	return nil
}

// shutdownOnly reports whether the executor's VMM is the host-shutdown one.
func (e *Executor) shutdownOnly() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.vmm.(*shutdownVMM)
	return ok
}

// shutdownVMM is the VMM of AttachShutdownVMM.
type shutdownVMM struct {
	e      *Executor
	leaves LeafReader
}

var _ VMM = (*shutdownVMM)(nil)

// EnsureLeaf implements VMM: refused.
func (*shutdownVMM) EnsureLeaf(context.Context, string, uint32, uint64) error {
	return ErrShutdownOnly
}

// Spawn implements VMM: refused.
func (*shutdownVMM) Spawn(context.Context, VMSpawn) (Process, error) {
	return Process{}, ErrShutdownOnly
}

// Probe implements VMM: refused (the shutdown stop never spawns).
func (*shutdownVMM) Probe(context.Context) error { return ErrShutdownOnly }

// Remove implements VMM: refused.
func (*shutdownVMM) Remove(context.Context, string) error { return ErrShutdownOnly }

// Find implements VMM from the leaf's emptiness alone.
func (v *shutdownVMM) Find(ctx context.Context, vmUID string, _ uint32) (Process, bool, error) {
	absent, err := v.leaves.Absent(ctx, vmUID)
	if err != nil {
		return Process{}, false, err
	}
	return Process{}, !absent, nil
}

// Kill implements VMM: vmm.shutdown on the VM's API socket, then the leaf
// read until it is empty, within ctx and the executor's PowerOffWait.
func (v *shutdownVMM) Kill(ctx context.Context, vmUID string) error {
	if absent, err := v.leaves.Absent(ctx, vmUID); err == nil && absent {
		return nil
	}
	if c, err := v.e.client(vmUID); err == nil {
		// The VMM may exit before it answers: only the leaf decides.
		_ = c.ShutdownVMM(ctx)
		c.Close()
	}
	return v.e.poll(ctx, v.e.o.PowerOffWait, errShutdownKillTimeout, func(ctx context.Context) (bool, error) {
		absent, err := v.leaves.Absent(ctx, vmUID)
		return err == nil && absent, nil
	})
}

// errShutdownKillTimeout is a VMM that did not exit after vmm.shutdown in
// time: the VM scope's stop ends it.
var errShutdownKillTimeout = errors.New("cloudhypervisor: the VMM did not exit after vmm.shutdown; the VM scope's stop ends it")
