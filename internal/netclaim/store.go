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
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// Ownership is decided only through authoritative API operations:
//
//   - a claim is acquired by creating it under its deterministic name: the
//     API server lets exactly one create succeed (the others get
//     AlreadyExists), and a claim still being deleted also answers
//     AlreadyExists, so there is no window in which two owners hold one key;
//   - every read a decision rests on goes to the API server (Store.Reader
//     must be uncached);
//   - every status update, finalizer removal and delete carries the
//     resourceVersion of the read it was decided on, so a decision taken on
//     a stale object fails with a conflict instead of applying.
//
// Nothing is kept in memory between calls: a manager that restarts between
// any two steps finds the claims as the API server holds them.

// Store errors.
var (
	// ErrNotHeld: the claim is not (or no longer) held by the caller for
	// the binding and NIC it asked for, or it is being deleted. Nothing
	// carrying it may be sent.
	ErrNotHeld = errors.New("the claim is not held by this owner")
	// ErrDuplicateKey: the same key was wanted twice in one acquisition.
	ErrDuplicateKey = errors.New("the same address is wanted twice")
	// ErrHolder: the holder is incomplete.
	ErrHolder = errors.New("the claim holder is incomplete")
)

// Store acquires, marks and releases claims.
type Store struct {
	// Client writes claims, as the manager (the only identity the admission
	// policy lets write them).
	Client client.Client
	// Reader reads claims from the API server; it must not be a cache.
	Reader client.Reader
}

// Holder is the owner a claim is acquired for.
type Holder struct {
	// UID, Namespace and Name of the owner VirtualMachine.
	UID       types.UID
	Namespace string
	Name      string
	// Binding is the owner's host binding.
	Binding infrav1beta1.NetworkClaimBinding
	// HostRef is the binding Host's namespace and Provider uid, recorded on
	// the claims the holder creates (spec.owner.hostRef). It is not part of
	// whether a claim is held: claims made before it existed have none.
	HostRef *infrav1beta1.NetworkClaimHostRef
}

// validate checks h is complete.
func (h Holder) validate() error {
	if h.UID == "" || h.Namespace == "" || h.Name == "" || h.Binding.Host == "" || h.Binding.ID == "" {
		return ErrHolder
	}
	return nil
}

// Want is one address a holder wants on one NIC.
type Want struct {
	Key Key
	// Interface is spec.networks[].name of the NIC.
	Interface string
}

// Outcome is how an acquisition ended.
type Outcome int

const (
	// Held: every wanted claim is held by the holder.
	Held Outcome = iota
	// Conflict: a claim is held by another owner (another VM, or another
	// NIC of the same VM), or is being deleted. The first claim wins; a
	// holder is never pre-empted.
	Conflict
	// PreviousBinding: a claim is held by the same VM for another binding:
	// it is released (with proof about that binding) before the address is
	// claimed again.
	PreviousBinding
	// Collision: an object under the claim's name does not match its key
	// (fail closed).
	Collision
)

// AcquireResult is the outcome of an acquisition.
type AcquireResult struct {
	Outcome Outcome
	// Claims are the held claims, in acquisition order (sorted by name), as
	// read from or written to the API server. Set when Outcome is Held.
	Claims []*infrav1beta1.NetworkAddressClaim
	// Blocked is the want that stopped the acquisition (not Held).
	Blocked *Want
}

// Acquire acquires the wanted claims for h, in the order of their names (a
// global order, so two owners wanting overlapping sets cannot hold each
// other off forever). Each claim is created; an AlreadyExists is resolved by
// an uncached read: held when it is h's for the same binding and NIC,
// otherwise the acquisition stops and the claims it created that are still
// Reserved are deleted again. Claims held before the call are left as they
// are. Any other API error is returned (the claim store is unavailable:
// nothing may be sent); claims created by the call are then deleted on a
// best-effort basis (a leftover is a Reserved claim the next pass adopts or
// abandons).
func (s *Store) Acquire(ctx context.Context, h Holder, wants []Want) (AcquireResult, error) {
	if err := h.validate(); err != nil {
		return AcquireResult{}, err
	}
	type item struct {
		w    Want
		name string
	}
	items := make([]item, 0, len(wants))
	seen := map[string]bool{}
	for _, w := range wants {
		if err := w.Key.Validate(); err != nil {
			return AcquireResult{}, err
		}
		if w.Interface == "" {
			return AcquireResult{}, ErrHolder
		}
		n := Name(w.Key)
		if seen[n] {
			return AcquireResult{}, ErrDuplicateKey
		}
		seen[n] = true
		items = append(items, item{w: w, name: n})
	}
	slices.SortFunc(items, func(a, b item) int {
		switch {
		case a.name < b.name:
			return -1
		case a.name > b.name:
			return 1
		}
		return 0
	})

	var created []*infrav1beta1.NetworkAddressClaim
	res := AcquireResult{}
	for _, it := range items {
		c, isNew, outcome, err := s.acquireOne(ctx, h, it.w, it.name)
		if err != nil {
			s.abandon(ctx, h, created)
			return AcquireResult{}, err
		}
		if outcome != Held {
			s.abandon(ctx, h, created)
			w := it.w
			return AcquireResult{Outcome: outcome, Blocked: &w}, nil
		}
		if isNew {
			created = append(created, c)
		}
		res.Claims = append(res.Claims, c)
	}
	return res, nil
}

// newClaim builds the claim of w for h.
func newClaim(h Holder, w Want, name string) *infrav1beta1.NetworkAddressClaim {
	return &infrav1beta1.NetworkAddressClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Labels:     map[string]string{infrav1beta1.NetworkClaimOwnerUIDLabel: string(h.UID)},
			Finalizers: []string{infrav1beta1.NetworkClaimFinalizer},
		},
		Spec: infrav1beta1.NetworkAddressClaimSpec{
			Type:    w.Key.Type,
			Segment: SegmentOf(w.Key),
			Address: w.Key.Address,
			Owner: infrav1beta1.NetworkClaimOwner{
				UID: string(h.UID), Namespace: h.Namespace, Name: h.Name, Binding: h.Binding, Interface: w.Interface,
				HostRef: h.HostRef.DeepCopy(),
			},
		},
	}
}

// acquireOne creates the claim of w or resolves who holds it.
func (s *Store) acquireOne(ctx context.Context, h Holder, w Want, name string) (*infrav1beta1.NetworkAddressClaim, bool,
	Outcome, error) {
	c := newClaim(h, w, name)
	err := s.Client.Create(ctx, c)
	if err == nil {
		// The first status write; an empty phase already means Reserved,
		// so a conflict (another instance of this owner's reconcile moved
		// it on) is not an error.
		c.Status.Phase = infrav1beta1.NetworkClaimPhaseReserved
		if err := s.Client.Status().Update(ctx, c); err != nil && !apierrors.IsConflict(err) {
			return c, true, Held, fmt.Errorf("record claim %s as Reserved: %w", name, err)
		}
		return c, true, Held, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, false, Held, fmt.Errorf("create claim %s: %w", name, err)
	}
	got := &infrav1beta1.NetworkAddressClaim{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Name: name}, got); err != nil {
		if apierrors.IsNotFound(err) {
			// Deleted between the create and the read: the next pass
			// creates it. Report a conflict now rather than racing.
			return nil, false, Conflict, nil
		}
		return nil, false, Held, fmt.Errorf("read claim %s: %w", name, err)
	}
	return got, false, classify(got, h, w), nil
}

// classify says whether got, read under w's name, is held by h for w.
func classify(got *infrav1beta1.NetworkAddressClaim, h Holder, w Want) Outcome {
	k, err := Check(got)
	if err != nil || k != w.Key {
		return Collision
	}
	o := got.Spec.Owner
	switch {
	case !got.DeletionTimestamp.IsZero():
		return Conflict
	case o.UID != string(h.UID):
		return Conflict
	case got.Status.Phase == infrav1beta1.NetworkClaimPhaseOrphaned,
		got.Status.Phase == infrav1beta1.NetworkClaimPhaseReleased:
		return Conflict
	case o.Binding != h.Binding:
		return PreviousBinding
	case o.Interface != w.Interface || o.Namespace != h.Namespace || o.Name != h.Name:
		return Conflict
	}
	return Held
}

// abandon deletes the claims an acquisition created that are still
// Reserved and still h's, each with the resourceVersion read just before.
func (s *Store) abandon(ctx context.Context, h Holder, created []*infrav1beta1.NetworkAddressClaim) {
	for _, c := range created {
		got := &infrav1beta1.NetworkAddressClaim{}
		if err := s.Reader.Get(ctx, client.ObjectKey{Name: c.Name}, got); err != nil {
			continue
		}
		if got.Spec.Owner.UID != string(h.UID) || normalPhase(got.Status.Phase) != infrav1beta1.NetworkClaimPhaseReserved {
			continue
		}
		_ = s.Apply(ctx, got, Decision{Action: ActionDelete})
	}
}

// MarkInUse records, for each claim, that a request carrying it may reach a
// host. It must succeed before such a request is sent. Each claim is read
// from the API server and must still be h's for its binding (any NIC), not
// being deleted and not Orphaned; it is then written with the read's
// resourceVersion. An error means: send nothing.
func (s *Store) MarkInUse(ctx context.Context, h Holder, names []string) error {
	if err := h.validate(); err != nil {
		return err
	}
	for _, n := range names {
		got := &infrav1beta1.NetworkAddressClaim{}
		if err := s.Reader.Get(ctx, client.ObjectKey{Name: n}, got); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("claim %s: %w", n, ErrNotHeld)
			}
			return fmt.Errorf("read claim %s: %w", n, err)
		}
		if _, err := Check(got); err != nil {
			return fmt.Errorf("claim %s: %w", n, err)
		}
		o := got.Spec.Owner
		if !got.DeletionTimestamp.IsZero() || o.UID != string(h.UID) || o.Binding != h.Binding ||
			got.Status.Phase == infrav1beta1.NetworkClaimPhaseOrphaned ||
			got.Status.Phase == infrav1beta1.NetworkClaimPhaseReleased {
			return fmt.Errorf("claim %s: %w", n, ErrNotHeld)
		}
		if got.Status.Phase == infrav1beta1.NetworkClaimPhaseInUse && got.Status.HoldReason == "" {
			continue
		}
		got.Status.Phase, got.Status.HoldReason = infrav1beta1.NetworkClaimPhaseInUse, ""
		if err := s.Client.Status().Update(ctx, got); err != nil {
			return fmt.Errorf("mark claim %s InUse: %w", n, err)
		}
	}
	return nil
}

// Get reads a claim from the API server.
func (s *Store) Get(ctx context.Context, name string) (*infrav1beta1.NetworkAddressClaim, error) {
	c := &infrav1beta1.NetworkAddressClaim{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Name: name}, c); err != nil {
		return nil, err
	}
	return c, nil
}

// ListOwned lists, from the API server, the claims labelled with owner uid.
// Callers still check spec.owner.uid of each.
func (s *Store) ListOwned(ctx context.Context, uid types.UID) ([]infrav1beta1.NetworkAddressClaim, error) {
	l := &infrav1beta1.NetworkAddressClaimList{}
	if err := s.Reader.List(ctx, l, client.MatchingLabels{infrav1beta1.NetworkClaimOwnerUIDLabel: string(uid)}); err != nil {
		return nil, fmt.Errorf("list claims of %s: %w", uid, err)
	}
	return l.Items, nil
}

// Apply carries out d on c, which the caller read from the API server and
// decided on: every write carries c's resourceVersion, so a decision taken
// on an object that changed since fails with a conflict. A claim already
// gone is not an error.
//
// A release (ActionDelete) records phase Released first, then deletes with
// the resourceVersion of that write, then removes the finalizer. A claim is
// finalized only in phase Released: a delete nobody recorded as a release
// (ActionUnreleasedDelete) leaves the finalizer, and the address taken.
func (s *Store) Apply(ctx context.Context, c *infrav1beta1.NetworkAddressClaim, d Decision) error {
	switch d.Action {
	case ActionKeep, ActionUnreleasedDelete:
		return nil
	case ActionDelete:
		if c.Status.Phase != infrav1beta1.NetworkClaimPhaseReleased {
			if !c.DeletionTimestamp.IsZero() {
				// Deleted by someone else: never marked afterwards.
				return nil
			}
			c.Status.Phase, c.Status.HoldReason = infrav1beta1.NetworkClaimPhaseReleased, ""
			if err := s.Client.Status().Update(ctx, c); err != nil {
				return client.IgnoreNotFound(fmt.Errorf("record claim %s as Released: %w", c.Name, err))
			}
		}
		rv, uid := c.ResourceVersion, c.UID
		if c.DeletionTimestamp.IsZero() {
			err := s.Client.Delete(ctx, c, client.Preconditions{UID: &uid, ResourceVersion: &rv})
			if apierrors.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("delete claim %s: %w", c.Name, err)
			}
		}
		got := &infrav1beta1.NetworkAddressClaim{}
		if err := s.Reader.Get(ctx, client.ObjectKey{Name: c.Name}, got); err != nil {
			return client.IgnoreNotFound(err)
		}
		if got.UID != uid {
			return nil
		}
		return s.finalize(ctx, got)
	case ActionFinalize:
		return s.finalize(ctx, c)
	case ActionReleasing, ActionHold, ActionOrphan:
		phase := infrav1beta1.NetworkClaimPhaseReleasing
		if d.Action == ActionOrphan {
			phase = infrav1beta1.NetworkClaimPhaseOrphaned
		}
		recovery := d.Action == ActionOrphan && !orphanConditionSet(c)
		if c.Status.Phase == phase && c.Status.HoldReason == d.HoldReason && !recovery {
			return nil
		}
		c.Status.Phase, c.Status.HoldReason = phase, d.HoldReason
		if d.Action == ActionOrphan {
			meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{Type: ConditionRecoveryRequired, Status: metav1.ConditionTrue,
				Reason: infrav1beta1.NetworkClaimHoldOwnerGone, Message: MsgOrphanedRecovery, ObservedGeneration: c.Generation})
		}
		if err := s.Client.Status().Update(ctx, c); err != nil {
			return fmt.Errorf("set claim %s %s: %w", c.Name, phase, err)
		}
		return nil
	}
	return fmt.Errorf("unknown claim action %d", d.Action)
}

// ConditionRecoveryRequired is True on an Orphaned claim: only an approved
// claim_release recovery request releases it.
const ConditionRecoveryRequired = "RecoveryRequired"

// MsgOrphanedRecovery is the RecoveryRequired message of an Orphaned claim
// (it names no tenant object).
const MsgOrphanedRecovery = "the owner VirtualMachine is gone without proof that no host still authorises this address; it is " +
	"never reused until an approved claim_release FencingRecoveryRequest (naming this claim, its owner uid and binding, and the " +
	"binding's host) releases it on that host's signed answer that the VM's placement is deleted (docs/network-address-claims.md)"

// orphanConditionSet reports whether c carries the RecoveryRequired
// condition as an Orphaned claim does.
func orphanConditionSet(c *infrav1beta1.NetworkAddressClaim) bool {
	cond := meta.FindStatusCondition(c.Status.Conditions, ConditionRecoveryRequired)
	return cond != nil && cond.Status == metav1.ConditionTrue && cond.Message == MsgOrphanedRecovery
}

// finalize removes the claim finalizer from c, which the manager released
// (phase Released) and is being deleted.
func (s *Store) finalize(ctx context.Context, c *infrav1beta1.NetworkAddressClaim) error {
	if c.DeletionTimestamp.IsZero() || c.Status.Phase != infrav1beta1.NetworkClaimPhaseReleased ||
		!controllerutil.RemoveFinalizer(c, infrav1beta1.NetworkClaimFinalizer) {
		return nil
	}
	if err := s.Client.Update(ctx, c); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("remove the finalizer of claim %s: %w", c.Name, err))
	}
	return nil
}
