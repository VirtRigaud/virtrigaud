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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// refused reports whether err is the admission policy's refusal.
func refused(err error) bool {
	return err != nil && (apierrors.IsInvalid(err) || apierrors.IsForbidden(err)) &&
		strings.Contains(err.Error(), "only the VirtRigaud manager")
}

// The policy refuses every create, update (metadata, spec or status) and
// delete of a claim by anyone but the manager: a cluster administrator
// (system:masters), a group granted every verb on claims by RBAC, and
// another ServiceAccount of the manager's namespace. The manager may do
// each.
func TestEnv_PolicyOnlyManager(t *testing.T) {
	testEnv(t)
	waitForPolicy(t)
	ctx := context.Background()
	others := map[string]client.Client{
		"cluster admin":   as(t, "alice", "system:masters"),
		"RBAC-granted":    as(t, "bob", "tenant-admin"),
		"sibling account": as(t, "system:serviceaccount:virtrigaud-system:default", "tenant-admin", "system:serviceaccounts"),
	}
	k := uniqueIP(t, 60)
	a := holder("a-"+rand.String(6), "h1")
	for who, cl := range others {
		err := cl.Create(ctx, newClaim(a, Want{Key: k, Interface: "net0"}, Name(k)))
		assert.True(t, refused(err), "%s create: %v", who, err)
	}
	s := managerStore(t)
	r, err := s.Acquire(ctx, a, []Want{{Key: k, Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, Held, r.Outcome)

	for who, cl := range others {
		c := read(t, k)
		c.Labels["x"] = "y"
		assert.True(t, refused(cl.Update(ctx, c)), "%s update", who)
		c = read(t, k)
		c.Finalizers = nil
		assert.True(t, refused(cl.Update(ctx, c)), "%s finalizer removal", who)
		c = read(t, k)
		c.Status.Phase = infrav1beta1.NetworkClaimPhaseReleasing
		assert.True(t, refused(cl.Status().Update(ctx, c)), "%s status update", who)
		assert.True(t, refused(cl.Status().Patch(ctx, c, client.MergeFrom(read(t, k)))), "%s status patch", who)
		assert.True(t, refused(cl.Delete(ctx, read(t, k))), "%s delete", who)
		assert.True(t, refused(cl.DeleteAllOf(ctx, &infrav1beta1.NetworkAddressClaim{},
			client.MatchingLabels{infrav1beta1.NetworkClaimOwnerUIDLabel: string(a.UID)})), "%s delete collection", who)
	}
	c := read(t, k)
	require.NotNil(t, c)
	assert.True(t, c.DeletionTimestamp.IsZero())
	assert.Equal(t, infrav1beta1.NetworkClaimPhaseReserved, c.Status.Phase)

	// The spec is immutable for the manager too (CRD rule).
	c.Spec.Owner.Interface = "net9"
	err = s.Client.Update(ctx, c)
	require.True(t, apierrors.IsInvalid(err), err)
	// The manager's own writes pass.
	require.NoError(t, s.MarkInUse(ctx, a, []string{Name(k)}))
	c = read(t, k)
	require.NoError(t, s.Apply(ctx, c, Decide(Facts{Phase: c.Status.Phase, OwnerPresent: true})))
	c = read(t, k)
	assert.Equal(t, infrav1beta1.NetworkClaimPhaseReleasing, c.Status.Phase)
	require.NoError(t, s.Apply(ctx, c, Decide(Facts{Phase: c.Status.Phase, OwnerPresent: true, Proof: ProofVMDeleted})))
	assert.Nil(t, read(t, k))
}

// CheckPolicy accepts the installed policy for its manager only.
func TestEnv_CheckPolicy(t *testing.T) {
	testEnv(t)
	cl := as(t, "alice", "system:masters")
	require.NoError(t, CheckPolicy(context.Background(), cl, testManager))
	assert.ErrorContains(t, CheckPolicy(context.Background(), cl, "system:serviceaccount:other:manager"), "validations differ")
	assert.Error(t, CheckPolicy(context.Background(), cl, "it's"))
}
