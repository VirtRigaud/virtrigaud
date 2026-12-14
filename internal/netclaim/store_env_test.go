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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// uniqueIP returns a key on a physical network of its own (tests share one
// API server).
func uniqueIP(t *testing.T, last int) Key {
	t.Helper()
	k, err := IPKey("t-"+rand.String(8), 120, fmt.Sprintf("192.0.2.%d", last))
	require.NoError(t, err)
	return k
}

// read reads a claim as the API server holds it (nil: gone).
func read(t *testing.T, k Key) *infrav1beta1.NetworkAddressClaim {
	t.Helper()
	c := &infrav1beta1.NetworkAddressClaim{}
	err := as(t, testManager).Get(context.Background(), client.ObjectKey{Name: Name(k)}, c)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return c
}

// 50 owners, each through its own manager instance, race for one key:
// exactly one holds it, the others see Conflict and none of them leaves
// anything behind.
func TestEnv_ConcurrentCreators(t *testing.T) {
	testEnv(t)
	k := uniqueIP(t, 10)
	const n = 50
	results := make([]AcquireResult, n)
	errs := make([]error, n)
	stores := make([]*Store, n)
	for i := range stores {
		stores[i] = managerStore(t)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = stores[i].Acquire(context.Background(), holder(fmt.Sprintf("uid-%02d", i), "h1"),
				[]Want{{Key: k, Interface: "net0"}})
		}(i)
	}
	close(start)
	wg.Wait()
	winner := -1
	for i := 0; i < n; i++ {
		require.NoError(t, errs[i], i)
		if results[i].Outcome == Held {
			require.Equal(t, -1, winner, "two holders: %d and %d", winner, i)
			winner = i
		} else {
			assert.Equal(t, Conflict, results[i].Outcome, i)
		}
	}
	require.NotEqual(t, -1, winner)
	c := read(t, k)
	require.NotNil(t, c)
	assert.Equal(t, fmt.Sprintf("uid-%02d", winner), c.Spec.Owner.UID)
	assert.Equal(t, infrav1beta1.NetworkClaimPhaseReserved, c.Status.Phase)
	assert.Equal(t, []string{infrav1beta1.NetworkClaimFinalizer}, c.Finalizers)
}

// Two VMs want overlapping sets in opposite orders, many times, each
// through two manager instances at once: one VM holds every key, the other
// holds none and its abandoned claims are gone.
func TestEnv_OverlappingSets(t *testing.T) {
	testEnv(t)
	for round := 0; round < 10; round++ {
		k1, k2, k3 := uniqueIP(t, 1), uniqueIP(t, 2), uniqueIP(t, 3)
		a, b := holder("a-"+rand.String(6), "h1"), holder("b-"+rand.String(6), "h2")
		wantA := []Want{{Key: k1, Interface: "net0"}, {Key: k2, Interface: "net0"}, {Key: k3, Interface: "net1"}}
		wantB := []Want{{Key: k3, Interface: "net0"}, {Key: k2, Interface: "net1"}, {Key: k1, Interface: "net2"}}
		var wg sync.WaitGroup
		type res struct {
			who string
			r   AcquireResult
			err error
		}
		out := make(chan res, 4)
		for _, w := range []struct {
			who string
			h   Holder
			ws  []Want
		}{{"a", a, wantA}, {"a", a, wantA}, {"b", b, wantB}, {"b", b, wantB}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := managerStore(t).Acquire(context.Background(), w.h, w.ws)
				out <- res{w.who, r, err}
			}()
		}
		wg.Wait()
		close(out)
		for r := range out {
			require.NoError(t, r.err)
		}
		owners := map[string]bool{}
		for _, k := range []Key{k1, k2, k3} {
			c := read(t, k)
			if c != nil && c.DeletionTimestamp.IsZero() {
				owners[c.Spec.Owner.UID] = true
			}
		}
		// Every key is held by at most one VM, and never split between them.
		assert.LessOrEqual(t, len(owners), 1, "round %d: keys split between %v", round, owners)
		// Retrying settles it: one VM holds all three.
		ra, err := managerStore(t).Acquire(context.Background(), a, wantA)
		require.NoError(t, err)
		rb, err := managerStore(t).Acquire(context.Background(), b, wantB)
		require.NoError(t, err)
		assert.True(t, (ra.Outcome == Held) != (rb.Outcome == Held), "round %d: exactly one VM holds the set (%v, %v)",
			round, ra.Outcome, rb.Outcome)
	}
}

// A claim being deleted answers AlreadyExists: the next owner sees a
// conflict until it is gone, then acquires it.
func TestEnv_AlreadyExistsWhileDeleting(t *testing.T) {
	testEnv(t)
	k := uniqueIP(t, 20)
	a, b := holder("a-"+rand.String(6), "h1"), holder("b-"+rand.String(6), "h1")
	s := managerStore(t)
	r, err := s.Acquire(context.Background(), a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, Held, r.Outcome)
	// The manager released it (recorded Released, deleted); the finalizer
	// is not removed yet (a crash between the two steps).
	c0 := read(t, k)
	c0.Status.Phase = infrav1beta1.NetworkClaimPhaseReleased
	require.NoError(t, s.Client.Status().Update(context.Background(), c0))
	require.NoError(t, s.Client.Delete(context.Background(), c0))
	require.False(t, read(t, k).DeletionTimestamp.IsZero())

	r, err = managerStore(t).Acquire(context.Background(), b, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	assert.Equal(t, Conflict, r.Outcome)
	// Even its former owner does not get it back.
	r, err = managerStore(t).Acquire(context.Background(), a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	assert.Equal(t, Conflict, r.Outcome)
	require.Error(t, managerStore(t).MarkInUse(context.Background(), a, []string{Name(k)}))

	// A restarted manager finishes the delete (Decide: Finalize).
	c := read(t, k)
	require.NoError(t, managerStore(t).Apply(context.Background(), c, Decide(Facts{Phase: c.Status.Phase, Deleting: true})))
	require.Nil(t, read(t, k))
	r, err = managerStore(t).Acquire(context.Background(), b, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	assert.Equal(t, Held, r.Outcome)
}

// A new manager instance between any two steps adopts what the API server
// holds: a claim created without its first status write, a Reserved one and
// an InUse one; Acquire never moves an InUse claim back.
func TestEnv_RestartBetweenSteps(t *testing.T) {
	testEnv(t)
	ctx := context.Background()
	a := holder("a-"+rand.String(6), "h1")

	// Crash right after the create, before the status write.
	k := uniqueIP(t, 30)
	require.NoError(t, as(t, testManager).Create(ctx, newClaim(a, Want{Key: k, Interface: "net0"}, Name(k))))
	assert.Empty(t, read(t, k).Status.Phase)
	r, err := managerStore(t).Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, Held, r.Outcome, "adopted")
	assert.Equal(t, Decision{Action: ActionKeep}, Decide(Facts{Phase: read(t, k).Status.Phase, OwnerPresent: true, Wanted: true}))
	// Owner gone before anything was sent: the empty phase is Reserved,
	// released at once.
	assert.Equal(t, ActionDelete, Decide(Facts{Phase: read(t, k).Status.Phase}).Action)

	// Crash after Reserved, before InUse: a new instance marks it InUse.
	require.NoError(t, managerStore(t).MarkInUse(ctx, a, []string{Name(k)}))
	assert.Equal(t, infrav1beta1.NetworkClaimPhaseInUse, read(t, k).Status.Phase)

	// Crash after InUse, before the send: the next pass re-acquires
	// (adopts) and keeps it InUse.
	r, err = managerStore(t).Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, Held, r.Outcome)
	assert.Equal(t, infrav1beta1.NetworkClaimPhaseInUse, read(t, k).Status.Phase)
	require.NoError(t, managerStore(t).MarkInUse(ctx, a, []string{Name(k)}))

	// The VM re-placed on another binding does not inherit the claim.
	r, err = managerStore(t).Acquire(ctx, holder(string(a.UID), "h2"), []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	assert.Equal(t, PreviousBinding, r.Outcome)
	require.ErrorIs(t, managerStore(t).MarkInUse(ctx, holder(string(a.UID), "h2"), []string{Name(k)}), ErrNotHeld)
	// Nor does another NIC of the same VM.
	r, err = managerStore(t).Acquire(ctx, a, []Want{{Key: k, Interface: "net1"}})
	require.NoError(t, err)
	assert.Equal(t, Conflict, r.Outcome)
}

// staleReader answers every Get from a snapshot taken earlier: a stale
// informer cache.
type staleReader struct {
	client.Reader
	snap map[string]*infrav1beta1.NetworkAddressClaim
}

func (s staleReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	c, ok := s.snap[key.Name]
	if !ok {
		return apierrors.NewNotFound(infrav1beta1.GroupVersion.WithResource(ClaimResource).GroupResource(), key.Name)
	}
	out, ok := obj.(*infrav1beta1.NetworkAddressClaim)
	if !ok {
		return fmt.Errorf("staleReader reads claims only, not %T", obj)
	}
	c.DeepCopyInto(out)
	return nil
}

// A decision taken on a stale read never applies: VM a's claim is released
// and VM b acquires the address; a manager instance reading a's old claim
// from a stale cache believes a still holds it, but marking it InUse (the
// step before any send), deleting it or orphaning it all fail on the
// resourceVersion precondition, and b's claim is untouched.
func TestEnv_StaleCache(t *testing.T) {
	testEnv(t)
	ctx := context.Background()
	k := uniqueIP(t, 40)
	a, b := holder("a-"+rand.String(6), "h1"), holder("b-"+rand.String(6), "h1")
	s := managerStore(t)
	r, err := s.Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, Held, r.Outcome)
	stale := read(t, k)

	// a releases (abandoned while Reserved); b acquires and sends.
	require.NoError(t, s.Apply(ctx, read(t, k), Decide(Facts{Phase: stale.Status.Phase, OwnerPresent: true})))
	require.Nil(t, read(t, k))
	r, err = managerStore(t).Acquire(ctx, b, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, Held, r.Outcome)
	require.NoError(t, managerStore(t).MarkInUse(ctx, b, []string{Name(k)}))
	fresh := read(t, k)

	cl := as(t, testManager)
	staleStore := &Store{Client: cl, Reader: staleReader{Reader: cl, snap: map[string]*infrav1beta1.NetworkAddressClaim{Name(k): stale}}}
	r, err = staleStore.Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	assert.Equal(t, Held, r.Outcome, "the stale read believes a holds it")
	err = staleStore.MarkInUse(ctx, a, []string{Name(k)})
	require.Error(t, err, "but the InUse write before any send fails")
	assert.True(t, apierrors.IsConflict(err) || apierrors.IsNotFound(err) || apierrors.IsInvalid(err), err)
	require.Error(t, staleStore.Apply(ctx, stale.DeepCopy(), Decision{Action: ActionDelete}))
	require.Error(t, staleStore.Apply(ctx, stale.DeepCopy(), Decision{Action: ActionOrphan,
		HoldReason: infrav1beta1.NetworkClaimHoldOwnerGone}))

	after := read(t, k)
	require.NotNil(t, after)
	assert.Equal(t, fresh.ResourceVersion, after.ResourceVersion, "b's claim is untouched")
	assert.Equal(t, string(b.UID), after.Spec.Owner.UID)
	assert.Equal(t, infrav1beta1.NetworkClaimPhaseInUse, after.Status.Phase)
}

// A conflict deletes only the claims created in this pass that are still
// Reserved: a claim held before the pass, and one another instance of the
// same owner moved to InUse meanwhile, stay.
func TestEnv_AbandonOnlyThisPass(t *testing.T) {
	testEnv(t)
	ctx := context.Background()
	a, b := holder("a-"+rand.String(6), "h1"), holder("b-"+rand.String(6), "h1")
	// Keys ordered by name: pre (a's, held before), mid (created this
	// pass), last (b's: the conflict).
	var keys []Key
	for len(keys) < 3 {
		keys = append(keys, uniqueIP(t, 50+len(keys)))
	}
	sortKeys(keys)
	pre, mid, last := keys[0], keys[1], keys[2]
	_, err := managerStore(t).Acquire(ctx, a, []Want{{Key: pre, Interface: "net0"}})
	require.NoError(t, err)
	_, err = managerStore(t).Acquire(ctx, b, []Want{{Key: last, Interface: "net0"}})
	require.NoError(t, err)

	r, err := managerStore(t).Acquire(ctx, a, []Want{{Key: pre, Interface: "net0"}, {Key: mid, Interface: "net1"},
		{Key: last, Interface: "net2"}})
	require.NoError(t, err)
	assert.Equal(t, Conflict, r.Outcome)
	assert.Equal(t, last, r.Blocked.Key)
	assert.NotNil(t, read(t, pre), "held before the pass: kept")
	assert.Nil(t, read(t, mid), "created this pass, still Reserved: abandoned")
	assert.Equal(t, string(b.UID), read(t, last).Spec.Owner.UID)

	// The same, with mid marked InUse by a concurrent instance of a before
	// the abandonment reads it: abandonment skips it.
	s := managerStore(t)
	created := []*infrav1beta1.NetworkAddressClaim{}
	r, err = s.Acquire(ctx, a, []Want{{Key: mid, Interface: "net1"}})
	require.NoError(t, err)
	created = append(created, r.Claims...)
	require.NoError(t, managerStore(t).MarkInUse(ctx, a, []string{Name(mid)}))
	s.abandon(ctx, a, created)
	assert.Equal(t, infrav1beta1.NetworkClaimPhaseInUse, read(t, mid).Status.Phase)
}

// sortKeys orders keys by claim name.
func sortKeys(ks []Key) {
	for i := range ks {
		for j := i + 1; j < len(ks); j++ {
			if Name(ks[j]) < Name(ks[i]) {
				ks[i], ks[j] = ks[j], ks[i]
			}
		}
	}
}

// A claim deleted without the manager's release mark (the API server
// deleting the CRD, or anyone while the admission policy was absent; here
// simulated by a plain delete) keeps its finalizer whatever its phase: no
// decision finalizes it, a release attempt does not mark it afterwards, and
// its address stays taken.
func TestEnv_UnreleasedDeleteKeepsFinalizer(t *testing.T) {
	testEnv(t)
	ctx := context.Background()
	a, b := holder("a-"+rand.String(6), "h1"), holder("b-"+rand.String(6), "h1")
	for _, phase := range []string{infrav1beta1.NetworkClaimPhaseReserved, infrav1beta1.NetworkClaimPhaseInUse,
		infrav1beta1.NetworkClaimPhaseOrphaned} {
		k := uniqueIP(t, 70)
		s := managerStore(t)
		_, err := s.Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
		require.NoError(t, err)
		if phase != infrav1beta1.NetworkClaimPhaseReserved {
			require.NoError(t, s.MarkInUse(ctx, a, []string{Name(k)}))
		}
		if phase == infrav1beta1.NetworkClaimPhaseOrphaned {
			require.NoError(t, s.Apply(ctx, read(t, k), Decision{Action: ActionOrphan, HoldReason: infrav1beta1.NetworkClaimHoldOwnerGone}))
		}
		require.NoError(t, s.Client.Delete(ctx, read(t, k)))

		c := read(t, k)
		d := Decide(Facts{Phase: c.Status.Phase, Deleting: true, Proof: ProofRecoveryApproved})
		assert.Equal(t, ActionUnreleasedDelete, d.Action, phase)
		require.NoError(t, managerStore(t).Apply(ctx, c, d))
		require.NoError(t, managerStore(t).Apply(ctx, read(t, k), Decision{Action: ActionDelete}))
		require.NoError(t, managerStore(t).Apply(ctx, read(t, k), Decision{Action: ActionFinalize}))
		c = read(t, k)
		require.NotNil(t, c, phase)
		assert.Equal(t, []string{infrav1beta1.NetworkClaimFinalizer}, c.Finalizers, phase)
		assert.Equal(t, phase, c.Status.Phase, "never marked Released afterwards")
		r, err := managerStore(t).Acquire(ctx, b, []Want{{Key: k, Interface: "net0"}})
		require.NoError(t, err)
		assert.Equal(t, Conflict, r.Outcome, "the address stays taken")
	}
}

// The manager's release records Released before it deletes: a crash after
// the mark resumes to the end, and a Released claim is never adopted again.
func TestEnv_ReleaseMarksFirst(t *testing.T) {
	testEnv(t)
	ctx := context.Background()
	a := holder("a-"+rand.String(6), "h1")
	k := uniqueIP(t, 80)
	s := managerStore(t)
	_, err := s.Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	c := read(t, k)
	c.Status.Phase = infrav1beta1.NetworkClaimPhaseReleased
	require.NoError(t, s.Client.Status().Update(ctx, c))
	// Crash here. The owner's next pass does not adopt it...
	r, err := managerStore(t).Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	assert.Equal(t, Conflict, r.Outcome)
	require.ErrorIs(t, managerStore(t).MarkInUse(ctx, a, []string{Name(k)}), ErrNotHeld)
	// ...and the release resumes to the end.
	c = read(t, k)
	require.NoError(t, managerStore(t).Apply(ctx, c, Decide(Facts{Phase: c.Status.Phase, OwnerPresent: true, Wanted: true})))
	assert.Nil(t, read(t, k))
}
