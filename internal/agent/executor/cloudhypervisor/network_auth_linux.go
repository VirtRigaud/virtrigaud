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
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The network authorisation of a Create, power-on or reboot
// (NetworkAuthorization, in the signed request) is realised exactly or not
// at all. The agent's admission already refused one it cannot realise in
// kind (a VLAN, an anti-spoofing mode, a MAC, addresses); the executor
// checks it against this host: every NIC is on the host's physical network,
// which must be ready, not filtering VLANs, and at exactly the authorised
// MTU, and a power-on's or reboot's NICs are the ones the VM was created
// with. A mismatch is a definite refusal, before anything is made or
// started.

// SetPhysnetState gives the executor the physical network's current state
// (the agent's network report). Without it no network authorisation is
// realised.
func (e *Executor) SetPhysnetState(f func() *providerv1.PhysnetState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.physnetState = f
}

// currentPhysnet is the physical network's current state, or nil.
func (e *Executor) currentPhysnet() *providerv1.PhysnetState {
	e.mu.Lock()
	f := e.physnetState
	e.mu.Unlock()
	if f == nil {
		return nil
	}
	return f()
}

// checkNoAuthorizedNICs refuses an authorisation of NICs for a Create that
// asks for none.
func checkNoAuthorizedNICs(auth *providerv1.NetworkAuthorization) error {
	if auth != nil {
		return fmt.Errorf("%w: a network authorisation names NICs the request does not ask for", errRequest)
	}
	return nil
}

// checkSegment checks that every NIC of auth can be realised exactly on
// this host's physical network physnet.
func (e *Executor) checkSegment(auth *providerv1.NetworkAuthorization, physnet string) error {
	st := e.currentPhysnet()
	for i, n := range auth.GetNics() {
		switch {
		case n.GetPhysicalNetwork() != physnet:
			return fmt.Errorf("%w: authorised NIC %d is on another physical network than the host's", errRequest, i)
		case n.GetAccessVlan() != 0 || n.GetAntiSpoof() != providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE ||
			len(n.GetMac()) != 0 || len(n.GetAddresses()) != 0:
			return fmt.Errorf("%w: authorised NIC %d asks for what this host does not realise", errRequest, i)
		case st == nil || !st.GetReady() || st.GetName() != physnet:
			return fmt.Errorf("%w: the physical network is not ready", errRequest)
		case !st.GetUntagged():
			return fmt.Errorf("%w: the physical network's bridge filters VLANs; the untagged segment is not realised", errRequest)
		case st.GetMtu() != n.GetMtu():
			return fmt.Errorf("%w: authorised NIC %d's MTU is not the physical network's", errRequest, i)
		}
	}
	return nil
}

// checkAuthorizedNICs checks a Create's networks against its authorisation:
// one authorised NIC per network, in order and by name, each realisable
// here.
func (e *Executor) checkAuthorizedNICs(auth *providerv1.NetworkAuthorization, nets []networkJSON, physnet string) error {
	if len(auth.GetNics()) != len(nets) {
		return fmt.Errorf("%w: the network authorisation names %d NICs, the request %d", errRequest, len(auth.GetNics()), len(nets))
	}
	for i, n := range auth.GetNics() {
		if n.GetName() != nets[i].Name {
			return fmt.Errorf("%w: network %d is not the authorised NIC %d", errRequest, i, i)
		}
	}
	return e.checkSegment(auth, physnet)
}

// nicAuthorization is the part of a NIC's network authorisation the VM
// record keeps: what a power-on or reboot resumed without its request is
// checked against.
type nicAuthorization struct {
	// PhysicalNetwork is the authorised physical network.
	PhysicalNetwork string `json:"physicalNetwork"`
	// AccessVLAN is the authorised access VLAN (0: untagged).
	AccessVLAN uint32 `json:"accessVLAN,omitempty"`
	// MTU and GuestMTU are the authorised MTUs.
	MTU      uint32 `json:"mtu"`
	GuestMTU uint32 `json:"guestMTU"`
	// AntiSpoof is the authorised anti-spoofing mode (wire enum number).
	AntiSpoof int32 `json:"antiSpoof"`
}

// recordedAuthorization is the record of the authorisation of one NIC.
func recordedAuthorization(n *providerv1.NICAuthorization) *nicAuthorization {
	return &nicAuthorization{PhysicalNetwork: n.GetPhysicalNetwork(), AccessVLAN: n.GetAccessVlan(), MTU: n.GetMtu(),
		GuestMTU: n.GetGuestMtu(), AntiSpoof: int32(n.GetAntiSpoof())}
}

// wire is the recorded authorisation as the wire NIC authorisation of NIC
// name.
func (a *nicAuthorization) wire(name string) *providerv1.NICAuthorization {
	return &providerv1.NICAuthorization{Name: name, PhysicalNetwork: a.PhysicalNetwork, AccessVlan: a.AccessVLAN, Mtu: a.MTU,
		GuestMtu: a.GuestMTU, AntiSpoof: providerv1.AntiSpoofMode(a.AntiSpoof)}
}

// checkPowerAuthorization checks the authorisation a power-on or reboot
// carries (none: nothing to check) against the NICs the VM was created
// with and this host, and records it on a NIC that has none yet. A step run
// without its request (resumed after an agent restart, the request being
// held in memory only) is checked against the authorisation recorded on the
// VM's NICs (checkRecordedAuthorization): it never skips the check.
func (e *Executor) checkPowerAuthorization(op executor.Operation) error {
	if op.Kind != providerv1.OperationKind_OPERATION_KIND_POWER_ON && op.Kind != providerv1.OperationKind_OPERATION_KIND_REBOOT {
		return nil
	}
	if len(op.Payload) == 0 {
		return e.checkRecordedAuthorization(op)
	}
	var req providerv1.PowerRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return fmt.Errorf("%w: %w: does not decode", executor.ErrNotPerformed, errRequest)
	}
	auth := req.GetNetworkAuthorization()
	rec, err := e.record(op)
	if err != nil {
		return err
	}
	if auth == nil {
		// A VM whose NICs were realised under an authorisation is never
		// started without one.
		for i, n := range rec.NICs {
			if n.Authorized != nil {
				return fmt.Errorf("%w: %w: NIC %d was realised under a network authorisation and the request carries none",
					executor.ErrNotPerformed, errRequest, i)
			}
		}
		return nil
	}
	_, physnet := e.network()
	if len(rec.NICs) != len(auth.GetNics()) {
		return fmt.Errorf("%w: %w: the network authorisation names %d NICs, the VM has %d", executor.ErrNotPerformed, errRequest,
			len(auth.GetNics()), len(rec.NICs))
	}
	recordNew := false
	for i, n := range rec.NICs {
		if n.Physnet != auth.GetNics()[i].GetPhysicalNetwork() {
			return fmt.Errorf("%w: %w: NIC %d is on another physical network than authorised", executor.ErrNotPerformed, errRequest, i)
		}
		if n.Authorized == nil {
			recordNew = true
		}
	}
	if err := e.checkSegment(auth, physnet); err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	if !recordNew {
		return nil
	}
	// A VM created without an authorisation (before its catalogue) keeps
	// the first one it is started under, so a later resumed start is
	// checked too.
	for i := range rec.NICs {
		if rec.NICs[i].Authorized == nil {
			rec.NICs[i].Authorized = recordedAuthorization(auth.GetNics()[i])
		}
	}
	if err := e.rec.write(op.VMUID, rec); err != nil {
		return fmt.Errorf("%w: record the NICs' network authorisation: %w", executor.ErrNotPerformed, err)
	}
	return nil
}

// checkRecordedAuthorization checks a power-on or reboot step run without
// its request against the VM's NICs: a NIC with a recorded authorisation
// must still be realisable exactly on this host (its physical network ready,
// untagged and at the recorded MTU); a NIC realised without one (a VM
// created before authorisations, whose first authorised start was not
// recorded before the agent restarted) is checked against the host's
// current physical network: it must be the NIC's, reported ready, and
// untagged (VLAN-filtering for a NIC recorded on an access VLAN of the
// host's configuration). Anything else is not performed.
func (e *Executor) checkRecordedAuthorization(op executor.Operation) error {
	rec, err := e.record(op)
	if err != nil {
		return err
	}
	_, physnet := e.network()
	auth := &providerv1.NetworkAuthorization{Version: 1}
	for i, n := range rec.NICs {
		if n.Authorized == nil {
			st := e.currentPhysnet()
			switch {
			case n.Physnet != physnet || st == nil || st.GetName() != n.Physnet || !st.GetReady():
				return fmt.Errorf("%w: %w: NIC %d's physical network is not this host's, or not reported ready (checked without "+
					"the request: it was not kept)", executor.ErrNotPerformed, errRequest, i)
			case n.Segment.AccessVLAN == 0 && !st.GetUntagged():
				// A NIC on an access VLAN (realised without an
				// authorisation, from the host's own configuration) is on
				// a bridge that filters VLANs; every other is untagged.
				return fmt.Errorf("%w: %w: NIC %d's physical network filters VLANs (checked without the request: it was not kept)",
					executor.ErrNotPerformed, errRequest, i)
			case n.Segment.AccessVLAN != 0 && st.GetUntagged():
				return fmt.Errorf("%w: %w: NIC %d's access VLAN is not on a bridge that filters VLANs (checked without the request: "+
					"it was not kept)", executor.ErrNotPerformed, errRequest, i)
			}
			continue
		}
		if n.Physnet != n.Authorized.PhysicalNetwork {
			return fmt.Errorf("%w: %w: NIC %d is on another physical network than authorised", executor.ErrNotPerformed, errRequest, i)
		}
		auth.Nics = append(auth.Nics, n.Authorized.wire(n.Name))
	}
	if len(auth.GetNics()) == 0 {
		return nil
	}
	if err := e.checkSegment(auth, physnet); err != nil {
		return fmt.Errorf("%w: %w (checked against the NICs' recorded authorisation: the request was not kept)", executor.ErrNotPerformed, err)
	}
	return nil
}
