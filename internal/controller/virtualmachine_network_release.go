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
	"bytes"
	"context"
	"encoding/hex"

	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Claims a living VM no longer wants (an address removed from its spec, a
// NIC whose MAC claim is no longer needed) are released with proof P2: the
// VM's host signs, in a fresh VM answer for the claim's binding, the state
// of the placement's NICs as it enforces them now (VMAnswer.network), and
// no active NIC carries the address (netclaim.NotAuthorised). Until then the
// claim is Releasing and held: StillAuthorised while the host shows it
// active, OperationInDoubt while an operation of the VM is in flight or a
// create is pending, HostUnreachable while no such answer is had. A running
// NIC's allow-set is never narrowed in place (the agent refuses a reboot
// with other addresses), so an address removed from a running VM is
// released once the VM stops (its NICs are then not active) or is
// recreated; a power-on of the stopped VM carries the new set only.

// vmNetworkVersionAsk returns the VM network version to ask host hostID of
// provider for: VMNetworkVersion once a verified host answer showed an agent
// that knows it, 0 before.
func (h *HostAnswers) vmNetworkVersionAsk(provider *infravirtrigaudiov1beta1.Provider, hostID string) uint32 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.hosts[hostAnswerKey(provider, hostID)]; s != nil && s.hostAPIVersion >= hostidentity.VMNetworkAgentAPIVersion {
		return hostidentity.VMNetworkVersion
	}
	return 0
}

// placementNetworkState asks vm's host for a fresh signed answer about the
// placement binding (hex) with the state of its NICs. It returns that state
// only from a verified, READY answer bound to the VM UID and binding, whose
// placement is PRESENT, that carries it (and, for a host the ledger
// drives, only from its adopted session); nil otherwise (no proof). act says
// the caller acts on the answer (a release): the host's store position is
// then persisted before it is returned; a display-only read (act false) is
// verified the same way but persists nothing for itself.
func (r *VirtualMachineReconciler) placementNetworkState(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, host, binding string, act bool) *providerv1.VMNetworkState {
	bid, err := hex.DecodeString(binding)
	if err != nil || len(bid) != hostidentity.IDLen || host == "" {
		return nil
	}
	nv := r.HostAnswers.vmNetworkVersionAsk(ia.providerCR, host)
	if nv == 0 {
		return nil
	}
	hr, err := r.HostAnswers.begin(ctx, ia.providerCR, host)
	if err != nil {
		return nil
	}
	hr.ledgerVersion = r.HostAnswers.ledgerAsk(ia.providerCR, host)
	hr.networkVersion = nv
	ref := contracts.VMRef{ID: vm.Status.ID, HostID: host, Owner: vmOwnerIdentity(vm)}
	_, read, rerr := ia.reader.VMAnswer(ctx, contracts.VMAnswerQuery{VM: ref, BindingID: bid, ContinuitySeq: hr.snapshot.ContinuitySeq(),
		LedgerVersion: hr.ledgerVersion, NetworkVersion: nv})
	if rerr != nil && read.Answer == nil {
		return nil
	}
	bound := func(v hostidentity.VerifiedAnswer) bool {
		return v.Ready() && v.VM.GetPresence() == providerv1.VMPresence_VM_PRESENCE_PRESENT && v.VM.GetVmUid() == string(vm.UID) &&
			bytes.Equal(v.VM.GetBindingId(), bid) && v.VM.GetNetwork() != nil
	}
	definite := bound
	if !act {
		definite = nil
	}
	v, verdict := r.HostAnswers.finish(ctx, ia.providerCR, host, hr, hostidentity.BodyTypeVMAnswer, read, definite)
	if verdict != answerVerified || !bound(v) || !r.ledgerVMAnswer(ia, host, hr, v) {
		return nil
	}
	return v.VM.GetNetwork()
}

// releaseUnwantedNetworkClaims releases, with proof P2, the claims of vm's
// current binding that its spec no longer wants; the others it marks
// Releasing and holds (the hold reason says why). It runs for a created CH
// VM that is not being deleted and has no attempt in flight; failures are
// logged and retried at the next reconcile.
func (r *VirtualMachineReconciler) releaseUnwantedNetworkClaims(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, networks []*infravirtrigaudiov1beta1.VMNetworkAttachment) {
	if r.NetworkClaims == nil || r.NetworkClaimPolicy == nil || !vm.DeletionTimestamp.IsZero() || vm.Status.ID == "" ||
		vm.Status.Placement == nil || vm.Status.Placement.Host == "" ||
		providerType(ia.providerCR) != infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor {
		return
	}
	logger := log.FromContext(ctx)
	claims, err := r.ownedClaims(ctx, vm)
	if err != nil || len(claims) == 0 {
		return
	}
	h := claimHolder(vm, vm.Status.Placement.Host)
	g, err := r.resolveNetworkGate(ctx, vm, ia.providerCR, networks)
	if err != nil || !g.authorized() || !r.needsClaims(g) {
		// What the VM wants cannot be told now: nothing is released.
		return
	}
	alts, err := r.heldAlternates(ctx, vm, g.decision, h, false)
	if err != nil {
		return
	}
	wants, err := g.decision.ClaimWants(string(vm.UID), alts)
	if err != nil {
		return
	}
	wanted := map[string]bool{}
	for _, w := range wants {
		wanted[netclaim.Name(w.Key)] = true
	}
	var unwanted []*infravirtrigaudiov1beta1.NetworkAddressClaim
	for i := range claims {
		c := &claims[i]
		if c.Spec.Owner.Binding != h.Binding || wanted[c.Name] || !c.DeletionTimestamp.IsZero() {
			continue
		}
		switch c.Status.Phase {
		case infravirtrigaudiov1beta1.NetworkClaimPhaseInUse, infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing:
			unwanted = append(unwanted, c)
		}
	}
	if len(unwanted) == 0 {
		return
	}
	if err := r.NetworkClaimPolicy.Verify(ctx); err != nil {
		logger.Info("Unwanted network address claims are not released: the claims admission policy is not verified", "error", err.Error())
		return
	}
	hold := ""
	var st *providerv1.VMNetworkState
	switch {
	case inFlightAttempt(vm) != nil || vm.Status.Placement.PendingHost != "":
		hold = infravirtrigaudiov1beta1.NetworkClaimHoldOperationInDoubt
	default:
		st = r.placementNetworkState(ctx, vm, ia, h.Binding.Host, h.Binding.ID, true)
		if st == nil {
			hold = infravirtrigaudiov1beta1.NetworkClaimHoldHostUnreachable
		}
	}
	for _, c := range unwanted {
		k, err := netclaim.Check(c)
		if err != nil {
			continue
		}
		if hold == "" && netclaim.NotAuthorised(st, k) {
			if err := r.settleClaim(ctx, c, true, netclaim.ProofNotAuthorised); err != nil {
				logger.Info("An unwanted network address claim was not released", "claim", c.Name, "error", err.Error())
			}
			continue
		}
		why := hold
		if why == "" {
			why = infravirtrigaudiov1beta1.NetworkClaimHoldStillAuthorised
		}
		d := netclaim.Decide(netclaim.Facts{Phase: c.Status.Phase, OwnerPresent: true, HoldReason: why})
		if d.Action == netclaim.ActionKeep || (d.Action == netclaim.ActionHold && c.Status.HoldReason == d.HoldReason) {
			continue
		}
		if err := r.NetworkClaims.Apply(ctx, c, d); err != nil {
			logger.Info("An unwanted network address claim was not marked Releasing", "claim", c.Name, "error", err.Error())
		}
	}
}
