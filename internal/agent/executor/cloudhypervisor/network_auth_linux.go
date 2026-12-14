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

// checkPowerAuthorization checks the authorisation a power-on or reboot
// carries (none: nothing to check) against the NICs the VM was created
// with and this host. A step run without its request (resumed after a
// restart) was checked when its operation was admitted.
func (e *Executor) checkPowerAuthorization(op executor.Operation) error {
	if len(op.Payload) == 0 || (op.Kind != providerv1.OperationKind_OPERATION_KIND_POWER_ON &&
		op.Kind != providerv1.OperationKind_OPERATION_KIND_REBOOT) {
		return nil
	}
	var req providerv1.PowerRequest
	if err := proto.Unmarshal(op.Payload, &req); err != nil {
		return fmt.Errorf("%w: %w: does not decode", executor.ErrNotPerformed, errRequest)
	}
	auth := req.GetNetworkAuthorization()
	if auth == nil {
		return nil
	}
	rec, err := e.record(op)
	if err != nil {
		return err
	}
	_, physnet := e.network()
	if len(rec.NICs) != len(auth.GetNics()) {
		return fmt.Errorf("%w: %w: the network authorisation names %d NICs, the VM has %d", executor.ErrNotPerformed, errRequest,
			len(auth.GetNics()), len(rec.NICs))
	}
	for i, n := range rec.NICs {
		if n.Physnet != auth.GetNics()[i].GetPhysicalNetwork() {
			return fmt.Errorf("%w: %w: NIC %d is on another physical network than authorised", executor.ErrNotPerformed, errRequest, i)
		}
	}
	if err := e.checkSegment(auth, physnet); err != nil {
		return fmt.Errorf("%w: %w", executor.ErrNotPerformed, err)
	}
	return nil
}
