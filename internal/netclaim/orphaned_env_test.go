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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// orphanedRefOf is the ref a recovery request would name for c.
func orphanedRefOf(c *infrav1beta1.NetworkAddressClaim) OrphanedRef {
	return OrphanedRef{Name: c.Name, UID: string(c.UID), OwnerUID: c.Spec.Owner.UID, Binding: c.Spec.Owner.Binding}
}

// An Orphaned claim carries the RecoveryRequired condition naming the way
// out. ReleaseOrphaned releases it only when it is Orphaned with the ref's
// uid, owner and binding (anything else is ErrNotHeld and changes nothing),
// through the lifecycle (Released, then deleted, then finalized); once the
// address is claimed again by another owner, the old ref finds it gone and
// never touches the new claim.
func TestEnv_ReleaseOrphaned(t *testing.T) {
	testEnv(t)
	ctx := context.Background()
	s := managerStore(t)
	a := holder("a-"+rand.String(6), "h1")
	k := uniqueIP(t, 90)
	_, err := s.Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.NoError(t, s.MarkInUse(ctx, a, []string{Name(k)}))
	c := read(t, k)
	ref := orphanedRefOf(c)

	_, st, why, err := s.InspectOrphaned(ctx, ref)
	require.NoError(t, err)
	assert.Equal(t, OrphanedMismatch, st)
	assert.Contains(t, why, "not Orphaned")
	require.ErrorIs(t, s.ReleaseOrphaned(ctx, ref), ErrNotHeld, "an InUse claim is never released by a recovery request")
	require.NotNil(t, read(t, k))

	require.NoError(t, s.Apply(ctx, c, Decide(Facts{Phase: c.Status.Phase})))
	c = read(t, k)
	require.Equal(t, infrav1beta1.NetworkClaimPhaseOrphaned, c.Status.Phase)
	cond := meta.FindStatusCondition(c.Status.Conditions, ConditionRecoveryRequired)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, infrav1beta1.NetworkClaimHoldOwnerGone, cond.Reason)
	assert.Contains(t, cond.Message, "claim_release")

	for name, edit := range map[string]func(*OrphanedRef){
		"other owner":   func(r *OrphanedRef) { r.OwnerUID = "someone-else" },
		"other binding": func(r *OrphanedRef) { r.Binding.ID = "ffffffffffffffffffffffffffffffff" },
		"other host":    func(r *OrphanedRef) { r.Binding.Host = "h2" },
	} {
		r := ref
		edit(&r)
		require.ErrorIs(t, s.ReleaseOrphaned(ctx, r), ErrNotHeld, name)
		require.NotNil(t, read(t, k), name)
	}
	other := ref
	other.UID = "00000000-0000-0000-0000-000000000000"
	_, st, _, err = s.InspectOrphaned(ctx, other)
	require.NoError(t, err)
	assert.Equal(t, OrphanedGone, st, "another uid is not the claim named")

	_, st, _, err = s.InspectOrphaned(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, OrphanedHeld, st)
	require.NoError(t, s.ReleaseOrphaned(ctx, ref))
	assert.Nil(t, read(t, k), "released and finalized")

	b := holder("b-"+rand.String(6), "h2")
	r, err := s.Acquire(ctx, b, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, Held, r.Outcome)
	require.NoError(t, s.ReleaseOrphaned(ctx, ref), "the old ref finds its claim gone")
	got := read(t, k)
	require.NotNil(t, got)
	assert.Equal(t, string(b.UID), got.Spec.Owner.UID, "the new owner's claim is untouched")
}
