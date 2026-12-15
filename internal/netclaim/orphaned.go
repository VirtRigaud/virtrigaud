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

package netclaim

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// An Orphaned claim is released only by an approved claim_release recovery
// request (internal/fencing), with a host-signed proof that the placement
// the claim was made for is deleted. The request names each claim by name
// and uid and the owner uid and binding every claim must name; the release
// itself is the claim lifecycle's (Decide with ProofRecoveryApproved, then
// Apply: Released with the read's resourceVersion, delete with uid and
// resourceVersion preconditions, finalize), so a claim that changed since it
// was read is never released, and a claim created again under the name (a
// new owner of the address) is never touched.

// OrphanedRef names one claim a recovery request releases.
type OrphanedRef struct {
	// Name and UID of the claim.
	Name string
	UID  string
	// OwnerUID and Binding are what the claim's spec.owner must name.
	OwnerUID string
	Binding  infrav1beta1.NetworkClaimBinding
	// HostRef, when set, is what the claim's spec.owner.hostRef must equal:
	// the binding Host's namespace and Provider uid. A claim without one
	// (made by an earlier manager) does not match it. A recovery request
	// always sets it: a Host name alone is unique only per namespace.
	HostRef *infrav1beta1.NetworkClaimHostRef
}

// OrphanedState is what an uncached read found under an OrphanedRef.
type OrphanedState int

const (
	// OrphanedHeld: the claim exists with the ref's uid, matches its key,
	// names the ref's owner uid and binding, is not being deleted and is
	// Orphaned: it may be released with an approved request's proof.
	OrphanedHeld OrphanedState = iota
	// OrphanedGone: no claim of the ref's uid exists any more (the name is
	// free or holds another claim): it was released.
	OrphanedGone
	// OrphanedReleased: the claim of the ref's uid carries the manager's
	// release mark (phase Released): its release only needs completing.
	OrphanedReleased
	// OrphanedMismatch: the claim of the ref's uid is not one the request
	// may release (another owner or binding, another phase, being deleted
	// without the release mark, or not matching its key). It is never
	// released by the request.
	OrphanedMismatch
)

// String names the state.
func (s OrphanedState) String() string {
	return [...]string{"Held", "Gone", "Released", "Mismatch"}[s]
}

// InspectOrphaned reads the claim ref names from the API server and says
// what it found (why: for OrphanedMismatch, a message naming no other
// tenant's object). An API error other than NotFound is returned.
func (s *Store) InspectOrphaned(ctx context.Context, ref OrphanedRef) (*infrav1beta1.NetworkAddressClaim, OrphanedState,
	string, error) {
	c := &infrav1beta1.NetworkAddressClaim{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Name: ref.Name}, c); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, OrphanedGone, "", nil
		}
		return nil, OrphanedMismatch, "", fmt.Errorf("read claim %s: %w", ref.Name, err)
	}
	if string(c.UID) != ref.UID {
		return nil, OrphanedGone, "", nil
	}
	if _, err := Check(c); err != nil {
		return c, OrphanedMismatch, fmt.Sprintf("claim %s does not match its address key", ref.Name), nil
	}
	o := c.Spec.Owner
	switch {
	case o.UID != ref.OwnerUID:
		return c, OrphanedMismatch, fmt.Sprintf("claim %s was made for another VirtualMachine uid", ref.Name), nil
	case o.Binding != ref.Binding:
		return c, OrphanedMismatch, fmt.Sprintf("claim %s was made for another host binding", ref.Name), nil
	case ref.HostRef != nil && o.HostRef == nil:
		return c, OrphanedMismatch, fmt.Sprintf("claim %s does not record its Host's namespace and Provider (it was made by an "+
			"earlier manager), so no recovery request can tell its Host from a same-named Host elsewhere; it is not released", ref.Name), nil
	case ref.HostRef != nil && *o.HostRef != *ref.HostRef:
		return c, OrphanedMismatch, fmt.Sprintf("claim %s was made for a Host of another namespace or Provider", ref.Name), nil
	case c.Status.Phase == infrav1beta1.NetworkClaimPhaseReleased:
		return c, OrphanedReleased, "", nil
	case !c.DeletionTimestamp.IsZero():
		return c, OrphanedMismatch, fmt.Sprintf("claim %s was deleted without the manager's release mark; it is not released "+
			"(its finalizer keeps its address taken)", ref.Name), nil
	case c.Status.Phase != infrav1beta1.NetworkClaimPhaseOrphaned:
		return c, OrphanedMismatch, fmt.Sprintf("claim %s is %s, not Orphaned", ref.Name, normalPhase(c.Status.Phase)), nil
	}
	return c, OrphanedHeld, "", nil
}

// ReleaseOrphaned releases the claim ref names, which an approved recovery
// request with verified proof covers: read again from the API server, an
// Orphaned claim matching ref is released through the claim lifecycle
// (Decide with ProofRecoveryApproved, Apply), a Released one completed, a
// gone one is done. A claim that does not match ref is never touched
// (ErrNotHeld). A conflict (the claim changed since the read) is returned.
func (s *Store) ReleaseOrphaned(ctx context.Context, ref OrphanedRef) error {
	c, st, why, err := s.InspectOrphaned(ctx, ref)
	if err != nil {
		return err
	}
	switch st {
	case OrphanedGone:
		return nil
	case OrphanedMismatch:
		return fmt.Errorf("%s: %w", why, ErrNotHeld)
	}
	d := Decide(Facts{Phase: c.Status.Phase, Deleting: !c.DeletionTimestamp.IsZero(), Proof: ProofRecoveryApproved})
	if d.Action != ActionDelete && d.Action != ActionFinalize {
		return fmt.Errorf("claim %s: the release table gives %s: %w", ref.Name, d.Action, ErrNotHeld)
	}
	return s.Apply(ctx, c, d)
}
