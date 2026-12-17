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
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	"github.com/projectbeskar/virtrigaud/internal/netmac"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Network address claims of the VMs of a cloudhypervisor Provider
// (development builds started with the network claims flag).
//
// Before a request that authorises a VM's NICs is sent (a Create, power-on
// or reboot), the VM holds a NetworkAddressClaim for each NIC's MAC on its
// physical network and for each configured address on its segment, bound
// to the VM's uid, its host binding (the host and the binding id, drawn in
// the same checked write as the pending host) and the NIC. The order is:
// the claims admission policy is verified, the claims are acquired (create
// wins; uncached reads), marked InUse, then the attempt is recorded, then
// sent. The authorisation's MAC and addresses come from the held claims
// only. A redelivery or adoption of a stored request goes ahead only while
// its claims are still held InUse by the VM for the attempt's binding.
//
// A claim is released only with proof: the host signs that the VM's
// placement of the claim's binding is DELETED, or the VM's Create was never
// performed (a definite, signed answer). Any other end of a VM (force-delete,
// orphan-on-delete, a release without proof) leaves its sent claims
// Orphaned: the address stays taken until an approved recovery request
// releases it, so it is never reused while the old VM may still run on an
// unreachable host. Without the claim store, a VM that needs a claim (a
// tenant MAC or a configured address) is refused ClaimStoreUnavailable;
// one whose NICs use only the MAC its host derives keeps working unclaimed.

// msgClaimStoreUnavailable is the NetworkAuthorized message of a VM whose
// claims could not be made or checked.
const msgClaimStoreUnavailable = "the VM's network address claims could not be made or checked (the claim store or its " +
	"admission policy is unavailable; the manager log has the cause); nothing is sent"

// msgClaimCollision is the NetworkAuthorized message of a claim whose
// object does not match its key.
const msgClaimCollision = "an object under the name of one of the VM's address claims does not match its address; the " +
	"manager does not use it and nothing is sent (an administrator must investigate)"

// claimHolder is the claim holder of vm on host (its claim binding).
func claimHolder(vm *infravirtrigaudiov1beta1.VirtualMachine, host string) netclaim.Holder {
	return netclaim.Holder{UID: vm.UID, Namespace: vm.Namespace, Name: vm.Name,
		Binding: infravirtrigaudiov1beta1.NetworkClaimBinding{Host: host, ID: claimBindingID(vm)}}
}

// claimBindingID is the binding id vm's claims are bound to: its placement
// binding id, or, before its first Create attempt, the pending one.
func claimBindingID(vm *infravirtrigaudiov1beta1.VirtualMachine) string {
	if vm.Status.Placement == nil {
		return ""
	}
	if vm.Status.Placement.BindingID != "" {
		return vm.Status.Placement.BindingID
	}
	return vm.Status.Placement.PendingBindingID
}

// newBindingID draws a binding id (32 lowercase hexadecimal characters).
func newBindingID() (string, error) {
	b, err := operation.NewRandomID()
	if err != nil {
		return "", fmt.Errorf("draw a binding id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// claimsAvailable reports whether the reconciler makes address claims.
func (r *VirtualMachineReconciler) claimsAvailable() bool {
	return r.NetworkClaims != nil && r.NetworkClaimPolicy != nil
}

// needsClaims reports whether g authorises catalogue NICs whose MACs and
// addresses are claimed before anything is sent.
func (r *VirtualMachineReconciler) needsClaims(g networkGate) bool {
	return r.claimsAvailable() && g.applies && g.decision.Catalogue && g.decision.Authorized() && len(g.decision.NICs) > 0
}

// ensureClaimBinding gives a placed VM that has neither a binding id nor a
// pending one (placed before claims were made) a pending binding id, in a
// status write checked by resourceVersion: its claims are bound to it. An
// error means nothing may be claimed or sent.
func (r *VirtualMachineReconciler) ensureClaimBinding(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	if claimBindingID(vm) != "" {
		return nil
	}
	if vm.Status.Placement == nil {
		return errors.New("the VM has no placement to bind its address claims to")
	}
	id, err := newBindingID()
	if err != nil {
		return err
	}
	vm.Status.Placement.PendingBindingID = id
	if err := r.Status().Update(ctx, vm); err != nil {
		vm.Status.Placement.PendingBindingID = ""
		return fmt.Errorf("record the VM's pending binding id: %w", err)
	}
	return nil
}

// claimRefusal is the gate of a VM held for its claims (reason, message).
func claimRefusal(reason, msg string) networkGate {
	return networkGate{applies: true, decision: netcatalog.Decision{Catalogue: true, Reason: reason, Message: msg}}
}

// claimStoreUnavailable is the gate of a VM whose claims could not be made
// or checked, logging the cause (the condition carries no API error).
func claimStoreUnavailable(ctx context.Context, err error) networkGate {
	log.FromContext(ctx).Info("Network address claims could not be made or checked; nothing is sent", "error", err.Error())
	return claimRefusal(k8s.ReasonNetworkClaimStoreUnavailable, msgClaimStoreUnavailable)
}

// heldClaims are the claims a VM holds for one realisation, and the
// authorisation built from them.
type heldClaims struct {
	// auth is the network authorisation to send, its MACs and addresses
	// from the held claims.
	auth *providerv1.NetworkAuthorization
	// names are the claims' names.
	names []string
}

// nicIndex is the index of the NIC named name in d, or -1.
func nicIndex(d netcatalog.Decision, name string) int {
	for i := range d.NICs {
		if d.NICs[i].Name == name {
			return i
		}
	}
	return -1
}

// acquireNetworkClaims acquires the claims g's authorised NICs need for vm
// on host (claimHolder) and returns the authorisation to send, built from
// them. Without claims (legacy mode, or no claim store) it is g's
// authorisation as resolved. refusal is set when the VM must be held,
// nothing sent: ClaimStoreUnavailable (the policy is not verified, the
// binding is missing, or the store failed), MACInUse, AddressInUse,
// ClaimHeldByPreviousBinding or ClaimCollision. With alternates, a derived
// MAC that another VM holds is retried with the next alternate derivation
// (up to netmac.MaxAlternate); without (a power-on or reboot: the NIC keeps
// the MAC it was created with), the derivation the VM already holds is
// used, or the original one.
func (r *VirtualMachineReconciler) acquireNetworkClaims(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, g networkGate, host string, alternates bool) (heldClaims, *networkGate) {
	if !r.needsClaims(g) {
		return heldClaims{auth: networkAuthorizationFor(g)}, nil
	}
	if err := r.NetworkClaimPolicy.Verify(ctx); err != nil {
		ref := claimStoreUnavailable(ctx, fmt.Errorf("the claims admission policy: %w", err))
		return heldClaims{}, &ref
	}
	h := claimHolder(vm, host)
	if providerCR == nil || providerCR.UID == "" || providerCR.Namespace == "" {
		ref := claimStoreUnavailable(ctx, errors.New("the VM's Provider is not known, so its claims cannot name their Host"))
		return heldClaims{}, &ref
	}
	// The binding's Host is a Host of the VM's Provider, in its namespace:
	// the claims record both, so that a same-named Host elsewhere can never
	// speak for them.
	h.HostRef = &infravirtrigaudiov1beta1.NetworkClaimHostRef{Namespace: providerCR.Namespace, ProviderUID: string(providerCR.UID)}
	if host == "" || h.Binding.ID == "" {
		ref := claimStoreUnavailable(ctx, errors.New("the VM has no host binding to claim its addresses for"))
		return heldClaims{}, &ref
	}
	if err := r.releaseLeftPendingClaims(ctx, vm, h); err != nil {
		ref := claimStoreUnavailable(ctx, err)
		return heldClaims{}, &ref
	}
	alts, err := r.heldAlternates(ctx, vm, g.decision, h, false)
	if err != nil {
		ref := claimStoreUnavailable(ctx, err)
		return heldClaims{}, &ref
	}
	for {
		wants, err := g.decision.ClaimWants(string(vm.UID), alts)
		if err != nil {
			ref := claimStoreUnavailable(ctx, err)
			return heldClaims{}, &ref
		}
		res, err := r.NetworkClaims.Acquire(ctx, h, wants)
		if err != nil {
			ref := claimStoreUnavailable(ctx, err)
			return heldClaims{}, &ref
		}
		if res.Outcome == netclaim.Held {
			return r.claimedAuthorization(ctx, g, res.Claims)
		}
		i := nicIndex(g.decision, res.Blocked.Interface)
		var ref networkGate
		switch res.Outcome {
		case netclaim.Conflict:
			if res.Blocked.Key.Type == infravirtrigaudiov1beta1.NetworkClaimTypeMAC {
				if alternates && i >= 0 && g.decision.NICs[i].MAC == "" && alts[i] < netmac.MaxAlternate {
					alts[i]++
					continue
				}
				ref = claimRefusal(k8s.ReasonNetworkMACInUse, fmt.Sprintf("the MAC of NIC %s is already claimed on its "+
					"physical network by another VM; the first claim wins and is never pre-empted: set another "+
					"macAddress, or recreate the VM", res.Blocked.Interface))
			} else {
				ref = claimRefusal(k8s.ReasonNetworkAddressInUse, fmt.Sprintf("address %s of NIC %s is already claimed "+
					"on its network segment by another VM; the first claim wins and is never pre-empted: configure "+
					"another address", res.Blocked.Key.Address, res.Blocked.Interface))
			}
		case netclaim.PreviousBinding:
			ref = claimRefusal(k8s.ReasonNetworkClaimPreviousBinding, fmt.Sprintf("an address of NIC %s is still "+
				"claimed by this VM for an earlier host binding, which is not proven gone; nothing is sent until it is "+
				"released", res.Blocked.Interface))
		default:
			ref = claimRefusal(k8s.ReasonNetworkClaimCollision, msgClaimCollision)
		}
		return heldClaims{}, &ref
	}
}

// heldAlternates returns, per NIC of d (index-aligned), the alternate
// derivation of its derived MAC that h holds (0 when it holds none, or the
// NIC has a tenant MAC). With inUse, only an InUse claim counts.
func (r *VirtualMachineReconciler) heldAlternates(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	d netcatalog.Decision, h netclaim.Holder, inUse bool) ([]int, error) {
	alts := make([]int, len(d.NICs))
	for i, n := range d.NICs {
		if n.MAC != "" {
			continue
		}
		for alt := 0; alt <= netmac.MaxAlternate; alt++ {
			mac := netmac.Derive(string(vm.UID), netcatalog.DerivedNICName(i), alt).String()
			k, err := netclaim.MACKey(n.Identity.PhysicalNetwork, mac)
			if err != nil {
				return nil, fmt.Errorf("NIC %s: %w", n.Name, err)
			}
			held, err := r.holdsClaim(ctx, h, k, n.Name, inUse)
			if err != nil {
				return nil, err
			}
			if held {
				alts[i] = alt
				break
			}
		}
	}
	return alts, nil
}

// holdsClaim reports whether h holds the claim of k for NIC nic, read from
// the API server: the object matches its key, is not being deleted, and is
// h's (uid, namespace, name, binding and NIC), Reserved or InUse (InUse
// only, with inUse).
func (r *VirtualMachineReconciler) holdsClaim(ctx context.Context, h netclaim.Holder, k netclaim.Key, nic string,
	inUse bool) (bool, error) {
	c, err := r.NetworkClaims.Get(ctx, netclaim.Name(k))
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read claim %s: %w", netclaim.Name(k), err)
	}
	if got, err := netclaim.Check(c); err != nil || got != k {
		return false, nil
	}
	o := c.Spec.Owner
	if !c.DeletionTimestamp.IsZero() || o.UID != string(h.UID) || o.Namespace != h.Namespace || o.Name != h.Name ||
		o.Binding != h.Binding || o.Interface != nic {
		return false, nil
	}
	switch c.Status.Phase {
	case infravirtrigaudiov1beta1.NetworkClaimPhaseInUse:
		return true, nil
	case "", infravirtrigaudiov1beta1.NetworkClaimPhaseReserved:
		return !inUse, nil
	}
	return false, nil
}

// claimedAuthorization is g's authorisation with each NIC's MAC and
// addresses taken from claims (as acquired): a NIC's MAC is its MAC claim's
// address, and each configured address is authorised only when its claim
// is among them. Anything missing is ClaimStoreUnavailable (fail closed).
func (r *VirtualMachineReconciler) claimedAuthorization(ctx context.Context, g networkGate,
	claims []*infravirtrigaudiov1beta1.NetworkAddressClaim) (heldClaims, *networkGate) {
	macs := map[string]string{}
	ips := map[string]bool{}
	out := heldClaims{auth: networkAuthorizationFor(g)}
	for _, c := range claims {
		out.names = append(out.names, c.Name)
		nic := c.Spec.Owner.Interface
		if c.Spec.Type == infravirtrigaudiov1beta1.NetworkClaimTypeMAC {
			macs[nic] = c.Spec.Address
			continue
		}
		ips[nic+"/"+c.Spec.Address] = true
	}
	if err := fillClaimed(out.auth, g.decision, func(i int, n netcatalog.ResolvedNIC) (string, error) {
		mac, ok := macs[n.Name]
		if !ok {
			return "", fmt.Errorf("NIC %s holds no MAC claim", n.Name)
		}
		return mac, nil
	}, func(n netcatalog.ResolvedNIC, a netcatalog.Address) bool {
		return ips[n.Name+"/"+a.Addr.String()]
	}); err != nil {
		ref := claimStoreUnavailable(ctx, err)
		return heldClaims{}, &ref
	}
	return out, nil
}

// fillClaimed sets, on auth (g's authorisation, NICs in decision order),
// each NIC's MAC (macOf) and its configured addresses, each of which must
// be claimed (claimed).
func fillClaimed(auth *providerv1.NetworkAuthorization, d netcatalog.Decision,
	macOf func(int, netcatalog.ResolvedNIC) (string, error), claimed func(netcatalog.ResolvedNIC, netcatalog.Address) bool) error {
	if auth == nil || len(auth.GetNics()) != len(d.NICs) {
		return errors.New("the authorisation does not match the VM's NICs")
	}
	for i, n := range d.NICs {
		mac, err := macOf(i, n)
		if err != nil {
			return err
		}
		hw, err := net.ParseMAC(mac)
		if err != nil || len(hw) != 6 {
			return fmt.Errorf("NIC %s: the claimed MAC does not parse", n.Name)
		}
		an := auth.Nics[i]
		an.Mac = hw
		for _, a := range n.Addresses {
			if !claimed(n, a) {
				return fmt.Errorf("NIC %s: address %s is not claimed", n.Name, a.Addr)
			}
			an.Addresses = append(an.Addresses, &providerv1.AuthorizedAddress{Ip: a.Addr.AsSlice(),
				PrefixLen: uint32(a.Prefix)}) // #nosec G115 -- validated 1..128
		}
	}
	return nil
}

// heldNetworkAuthorization is the authorisation g gives vm with the claims
// it holds InUse for the binding of an attempt (host, bindingID): what a
// stored request of that attempt must carry to be delivered again or
// adopted. why is set (and auth nil) when a claim it needs is not so held,
// or the claims cannot be checked: nothing is then delivered. Without
// claims, it is g's authorisation as resolved.
func (r *VirtualMachineReconciler) heldNetworkAuthorization(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	g networkGate, host, bindingID string) (auth *providerv1.NetworkAuthorization, refusal *networkGate) {
	if !r.needsClaims(g) {
		return networkAuthorizationFor(g), nil
	}
	if err := r.NetworkClaimPolicy.Verify(ctx); err != nil {
		ref := claimStoreUnavailable(ctx, fmt.Errorf("the claims admission policy: %w", err))
		return nil, &ref
	}
	h := netclaim.Holder{UID: vm.UID, Namespace: vm.Namespace, Name: vm.Name,
		Binding: infravirtrigaudiov1beta1.NetworkClaimBinding{Host: host, ID: bindingID}}
	alts, err := r.heldAlternates(ctx, vm, g.decision, h, true)
	if err != nil {
		ref := claimStoreUnavailable(ctx, err)
		return nil, &ref
	}
	auth = networkAuthorizationFor(g)
	var missing, unread error
	ferr := fillClaimed(auth, g.decision, func(i int, n netcatalog.ResolvedNIC) (string, error) {
		mac := n.MAC
		if mac == "" {
			mac = netmac.Derive(string(vm.UID), netcatalog.DerivedNICName(i), alts[i]).String()
		}
		k, err := netclaim.MACKey(n.Identity.PhysicalNetwork, mac)
		if err != nil {
			return "", err
		}
		held, err := r.holdsClaim(ctx, h, k, n.Name, true)
		switch {
		case err != nil:
			return "", err
		case !held:
			missing = fmt.Errorf("NIC %s: its MAC claim is not held InUse for the attempt's binding", n.Name)
			return "", missing
		}
		return mac, nil
	}, func(n netcatalog.ResolvedNIC, a netcatalog.Address) bool {
		vlan := int32(0)
		if n.Identity.Mode == infravirtrigaudiov1beta1.NetworkSegmentationAccess {
			vlan = n.Identity.VLANID
		}
		k, err := netclaim.IPKey(n.Identity.PhysicalNetwork, vlan, a.Addr.String())
		if err != nil {
			return false
		}
		held, err := r.holdsClaim(ctx, h, k, n.Name, true)
		switch {
		case err != nil:
			// A claim that cannot be read is the store unavailable, not
			// a claim the VM does not hold.
			unread = err
			return false
		case !held:
			missing = fmt.Errorf("NIC %s: an address claim is not held InUse for the attempt's binding", n.Name)
			return false
		}
		return true
	})
	if ferr != nil {
		if unread != nil {
			ref := claimStoreUnavailable(ctx, unread)
			return nil, &ref
		}
		if missing != nil {
			ref := claimRefusal(k8s.ReasonNetworkClaimStoreUnavailable, msgClaimsNotHeld)
			log.FromContext(ctx).Info("A stored request is not delivered: its claims are not held", "error", missing.Error())
			return nil, &ref
		}
		ref := claimStoreUnavailable(ctx, ferr)
		return nil, &ref
	}
	return auth, nil
}

// msgClaimsNotHeld is the message of a stored request whose address claims
// the VM no longer holds for its binding.
const msgClaimsNotHeld = "the VM no longer holds the network address claims the stored request was authorised with; " +
	"it is not delivered again"

// ownedClaims lists, from the API server, the claims whose owner is vm
// (the owner-uid label and spec.owner.uid).
func (r *VirtualMachineReconciler) ownedClaims(ctx context.Context,
	vm *infravirtrigaudiov1beta1.VirtualMachine) ([]infravirtrigaudiov1beta1.NetworkAddressClaim, error) {
	l, err := r.NetworkClaims.ListOwned(ctx, vm.UID)
	if err != nil {
		return nil, err
	}
	out := l[:0]
	for i := range l {
		if l[i].Spec.Owner.UID == string(vm.UID) {
			out = append(out, l[i])
		}
	}
	return out, nil
}

// claimSettled reports whether c needs nothing more before its owner's
// finalizer is removed: Orphaned (held for a recovery request).
func claimSettled(c *infravirtrigaudiov1beta1.NetworkAddressClaim) bool {
	return c.Status.Phase == infravirtrigaudiov1beta1.NetworkClaimPhaseOrphaned
}

// settleNetworkClaims ends vm's claims before its finalizer is removed.
// With proof about binding b (ProofVMDeleted: its host signed the VM's
// placement of b DELETED; ProofNeverPlaced: no Create of the VM was
// performed under b, nor sent), the claims of b are released (Releasing,
// then released with the proof). Every other claim that may have reached a
// host (InUse or Releasing) is Orphaned, never released: the old VM may
// still run on an unreachable host, and only an approved recovery request
// releases it. A Reserved claim (never sent) is released. done is false when
// a claim could not be settled (the policy is not verified, or a write
// failed): the finalizer stays and the caller retries. Without the claim
// store it is done (nothing can be read or changed; the claim controller
// orphans the claims of a gone owner when it runs).
func (r *VirtualMachineReconciler) settleNetworkClaims(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	proof netclaim.Proof, b *infravirtrigaudiov1beta1.NetworkClaimBinding) (bool, error) {
	if r.NetworkClaims == nil {
		return true, nil
	}
	claims, err := r.ownedClaims(ctx, vm)
	if err != nil {
		return false, err
	}
	pending := false
	for i := range claims {
		if !claimSettled(&claims[i]) {
			pending = true
		}
	}
	if !pending {
		return true, nil
	}
	if r.NetworkClaimPolicy == nil {
		return false, errors.New("the claims admission policy cannot be verified (no policy gate)")
	}
	if err := r.NetworkClaimPolicy.Verify(ctx); err != nil {
		return false, fmt.Errorf("the claims admission policy: %w", err)
	}
	for i := range claims {
		c := &claims[i]
		if _, err := netclaim.Check(c); err != nil {
			// Never acted on (the claim controller reports it).
			continue
		}
		covered := proof != netclaim.ProofNone && b != nil && c.Spec.Owner.Binding == *b
		if err := r.settleClaim(ctx, c, covered, proof); err != nil {
			return false, err
		}
	}
	return true, nil
}

// settleClaim ends one claim c of a VM that is going away, or of a binding
// the VM left: covered by proof, it is released (InUse goes Releasing,
// then is released with the proof); not covered, an InUse or Releasing
// claim is Orphaned (never released: it may have reached a host). A
// Reserved claim (never sent) is released either way.
func (r *VirtualMachineReconciler) settleClaim(ctx context.Context, c *infravirtrigaudiov1beta1.NetworkAddressClaim,
	covered bool, proof netclaim.Proof) error {
	for step := 0; step < 3; step++ {
		facts := netclaim.Facts{Phase: c.Status.Phase, Deleting: !c.DeletionTimestamp.IsZero(), OwnerPresent: true}
		if covered {
			facts.Proof = proof
		}
		d := netclaim.Decide(facts)
		if !covered && !facts.Deleting && (c.Status.Phase == infravirtrigaudiov1beta1.NetworkClaimPhaseInUse ||
			c.Status.Phase == infravirtrigaudiov1beta1.NetworkClaimPhaseReleasing) {
			d = netclaim.Decision{Action: netclaim.ActionOrphan, HoldReason: infravirtrigaudiov1beta1.NetworkClaimHoldOwnerGone}
		}
		if d.Action == netclaim.ActionKeep || d.Action == netclaim.ActionUnreleasedDelete {
			return nil
		}
		before := c.Status.Phase
		if err := r.NetworkClaims.Apply(ctx, c, d); err != nil {
			return err
		}
		log.FromContext(ctx).Info("Network address claim settled", "claim", c.Name, "action", d.Action.String())
		noteNetworkClaimOrphaned(ctx, r.Recorder, c, before, d)
		if d.Action != netclaim.ActionReleasing && d.Action != netclaim.ActionHold {
			return nil
		}
		got, err := r.NetworkClaims.Get(ctx, c.Name)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read claim %s: %w", c.Name, err)
		}
		c = got
	}
	return nil
}

// releaseLeftPendingClaims releases the claims vm holds for a pending
// binding it left before any Create attempt was recorded (its pending host
// moved: same binding id, another host, h being the current one). Nothing
// was sent under them (an attempt is recorded before it is sent), so they
// are released with the never-placed proof. A placement found by the
// own-domain lookup (placementDiscovered) never is: a domain may run with
// them. An error means nothing may be acquired.
func (r *VirtualMachineReconciler) releaseLeftPendingClaims(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	h netclaim.Holder) error {
	if findAttempt(vm, contracts.OperationKindCreate) != nil || placementDiscovered(vm) {
		return nil
	}
	claims, err := r.ownedClaims(ctx, vm)
	if err != nil {
		return err
	}
	for i := range claims {
		c := &claims[i]
		b := c.Spec.Owner.Binding
		if b.ID != h.Binding.ID || b.Host == h.Binding.Host || claimSettled(c) {
			continue
		}
		if _, err := netclaim.Check(c); err != nil {
			continue
		}
		if err := r.settleClaim(ctx, c, true, netclaim.ProofNeverPlaced); err != nil {
			return err
		}
	}
	return nil
}

// placementDiscovered reports whether vm's pending (or bound) host was
// recorded from the own-domain lookup (a re-attach to a domain already
// found on that host), not chosen by the scheduler: a domain of the VM may
// run there whatever its attempts say, so its claims are never released by
// the never-placed proof. A status edited or rolled back can hide this, as
// it can hide a Create marker (the state-lost class of risks).
func placementDiscovered(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	return vm.Status.Placement != nil && strings.HasPrefix(vm.Status.Placement.Reason, reattachReasonPrefix)
}

// claimBindingOfCreate is the binding the latest Create attempt of vm was
// made for (or, with none, the binding its claims were made for before any
// attempt): what proof that no Create was performed covers.
func claimBindingOfCreate(vm *infravirtrigaudiov1beta1.VirtualMachine,
	c *infravirtrigaudiov1beta1.OperationAttempt) *infravirtrigaudiov1beta1.NetworkClaimBinding {
	if placementDiscovered(vm) {
		// A domain of the VM was found on its host: no proof that nothing
		// runs with its claims.
		return nil
	}
	if c != nil {
		if c.HostID == "" || c.BindingID == "" {
			return nil
		}
		return &infravirtrigaudiov1beta1.NetworkClaimBinding{Host: c.HostID, ID: c.BindingID}
	}
	host := pendingHost(vm)
	if host == "" {
		host = boundHost(vm)
	}
	if id := claimBindingID(vm); host != "" && id != "" {
		return &infravirtrigaudiov1beta1.NetworkClaimBinding{Host: host, ID: id}
	}
	return nil
}

// releaseClaimsAfterDelete releases, before the finalizer of vm (whose
// Delete attempt opID Succeeded) is removed, the claims of the Delete's
// binding with a fresh signed answer of its host that the VM's placement of
// that binding is DELETED (ProofVMDeleted). Without that answer the VM is
// held (done false) and asked again; force-delete then leaves the claims
// Orphaned.
func (r *VirtualMachineReconciler) releaseClaimsAfterDelete(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	ia identityAttempt, opID string) (bool, error) {
	if r.NetworkClaims == nil {
		return true, nil
	}
	claims, err := r.ownedClaims(ctx, vm)
	if err != nil {
		return false, err
	}
	pending := false
	for i := range claims {
		if !claimSettled(&claims[i]) {
			pending = true
		}
	}
	if !pending {
		return true, nil
	}
	prepared, found, err := r.loadIntent(ctx, vm, opID, ia.providerCR.Namespace)
	if err != nil || !found {
		return false, fmt.Errorf("the Delete's intent is not available to ask its host about the VM's placement (found %t): %w",
			found, errors.Join(err, errDeleteIntentMissing))
	}
	deleted, _, _, _ := r.authenticatedHostDeleted(ctx, vm, ia, refOf(prepared))
	if !deleted {
		return false, nil
	}
	id := prepared.Identity
	return r.settleNetworkClaims(ctx, vm, netclaim.ProofVMDeleted,
		&infravirtrigaudiov1beta1.NetworkClaimBinding{Host: id.HostID, ID: hex.EncodeToString(id.BindingID)})
}

// errDeleteIntentMissing: the Delete's intent Secret is gone.
var errDeleteIntentMissing = errors.New("no Delete intent")

// claimHoldReason reports whether reason is a NetworkAuthorized hold for
// the VM's address claims, decided where they are acquired.
func claimHoldReason(reason string) bool {
	switch reason {
	case k8s.ReasonNetworkAddressInUse, k8s.ReasonNetworkMACInUse, k8s.ReasonNetworkClaimPreviousBinding,
		k8s.ReasonNetworkClaimCollision, k8s.ReasonNetworkClaimStoreUnavailable:
		return true
	}
	return false
}

// claimForSend makes sure vm holds, InUse, the claims the authorised gate g
// needs on host, before a Create (alternates: a derived MAC another VM
// holds is replaced by the next derivation) or a power-on or reboot
// (powerOn) carrying them is recorded and sent: the binding is ensured, the
// claims acquired, then marked InUse. auth is the authorisation to send. held
// is true (with the result) when the VM is held, nothing sent; the
// NetworkAuthorized condition says why. Authorized is noted once the claims
// are held.
func (r *VirtualMachineReconciler) claimForSend(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	providerCR *infravirtrigaudiov1beta1.Provider, g networkGate, host string, alternates, powerOn bool) (
	auth *providerv1.NetworkAuthorization, res ctrl.Result, held bool, err error) {
	if !r.needsClaims(g) {
		return networkAuthorizationFor(g), ctrl.Result{}, false, nil
	}
	if !identityRequired(providerCR) {
		// Claims are bound to a host binding, which only operation identity
		// records.
		ref := claimStoreUnavailable(ctx, errors.New("the Provider does not require operation identity"))
		return nil, r.holdNetworkUnauthorized(ctx, vm, ref, powerOn), true, nil
	}
	if err := r.ensureClaimBinding(ctx, vm); err != nil {
		ref := claimStoreUnavailable(ctx, err)
		return nil, r.holdNetworkUnauthorized(ctx, vm, ref, powerOn), true, nil
	}
	hc, refusal := r.acquireNetworkClaims(ctx, vm, providerCR, g, host, alternates)
	if refusal != nil {
		return nil, r.holdNetworkUnauthorized(ctx, vm, *refusal, powerOn), true, nil
	}
	if r.operationCrashed(ctx, crashAfterClaimsAcquired) {
		return nil, ctrl.Result{}, true, errOperationCrashed
	}
	if err := r.NetworkClaims.MarkInUse(ctx, claimHolder(vm, host), hc.names); err != nil {
		ref := claimStoreUnavailable(ctx, err)
		return nil, r.holdNetworkUnauthorized(ctx, vm, ref, powerOn), true, nil
	}
	if r.operationCrashed(ctx, crashAfterClaimsInUse) {
		return nil, ctrl.Result{}, true, errOperationCrashed
	}
	r.noteNetworkCondition(vm, g)
	return hc.auth, ctrl.Result{}, false, nil
}
