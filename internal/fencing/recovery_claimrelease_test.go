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

package fencing

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	krand "k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// claimCRDOnce installs the NetworkAddressClaim CRD once.
var claimCRDOnce sync.Once

// fakeProver answers placement questions as a host whose answers verified:
// DELETED for the queried placement, unless edit or err says otherwise.
type fakeProver struct {
	mu    sync.Mutex
	now   func() time.Time
	err   error
	edit  func(*ClaimPlacementAnswer)
	calls int
	last  ClaimPlacementQuery
}

// PlacementAnswer implements ClaimProver.
func (p *fakeProver) PlacementAnswer(_ context.Context, q ClaimPlacementQuery) (ClaimPlacementAnswer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.last = q
	if p.err != nil {
		return ClaimPlacementAnswer{}, p.err
	}
	a := ClaimPlacementAnswer{Verified: true, HostID: q.HostID, EnrolmentID: bytes.Clone(haEnrolment), VMUID: q.VMUID,
		BindingID: bytes.Clone(q.BindingID), Presence: providerv1.VMPresence_VM_PRESENCE_DELETED,
		AnswerDigest: bytes.Repeat([]byte{0x5a}, 32), VerifiedAt: p.now()}
	if p.edit != nil {
		p.edit(&a)
	}
	return a, nil
}

// fakePolicy is the claims policy gate (err: not verified).
type fakePolicy struct{ err error }

// Verify implements ClaimPolicy.
func (p *fakePolicy) Verify(context.Context) error { return p.err }

// claimFixture is a host action fixture with the claim release executor,
// Orphaned claims of a gone VM, a fake prover and a fake policy gate.
type claimFixture struct {
	*hostActionFixture
	cx      *ClaimReleaseExecutor
	prover  *fakeProver
	policy  *fakePolicy
	store   *netclaim.Store
	owner   types.UID
	binding string
	// hostRef, when set, is the Host identity the claims record instead of
	// the fixture's; legacy makes claims that record none.
	hostRef *infrav1beta1.NetworkClaimHostRef
	legacy  bool
}

// newClaimFixture builds the fixture.
func newClaimFixture(t *testing.T) *claimFixture {
	t.Helper()
	f := &claimFixture{hostActionFixture: newHostActionFixture(t)}
	var err error
	claimCRDOnce.Do(func() {
		_, err = envtest.InstallCRDs(f.cfg, envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_networkaddressclaims.yaml")},
			ErrorIfPathMissing: true,
		})
	})
	require.NoError(t, err)
	vmCRDOnce.Do(func() {
		_, err = envtest.InstallCRDs(f.cfg, envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_virtualmachines.yaml")},
			ErrorIfPathMissing: true,
		})
	})
	require.NoError(t, err)
	f.prover = &fakeProver{now: func() time.Time { return f.now }}
	f.policy = &fakePolicy{}
	f.store = &netclaim.Store{Client: f.cl, Reader: f.cl}
	f.owner = types.UID(newUID())
	b := make([]byte, 16)
	_, err = rand.Read(b)
	require.NoError(t, err)
	f.binding = hex.EncodeToString(b)
	f.claimRestart()
	return f
}

// claimRestart replaces both executors (a manager restart).
func (f *claimFixture) claimRestart() {
	f.restart()
	f.cx = &ClaimReleaseExecutor{HostActions: f.x, Claims: f.store, Reader: f.cl, Policy: f.policy, Prover: f.prover,
		Now: func() time.Time { return f.now }}
	f.r.ClaimReleases = f.cx
}

// holder is the gone VM's claim holder on host, a Host of the fixture's
// Provider (hostRef, when set, replaces the Host's recorded identity; nil
// records it as the fixture's namespace and Provider).
func (f *claimFixture) holder(host string) netclaim.Holder {
	ref := f.hostRef
	if ref == nil {
		ref = &infrav1beta1.NetworkClaimHostRef{Namespace: f.ns, ProviderUID: string(f.provider.UID)}
	}
	if f.legacy {
		ref = nil
	}
	return netclaim.Holder{UID: f.owner, Namespace: f.ns, Name: "gone-vm",
		Binding: infrav1beta1.NetworkClaimBinding{Host: host, ID: f.binding}, HostRef: ref}
}

// claimsOf creates, for the gone VM on host, an IPv4 and a MAC claim on a
// physical network of their own, sent (InUse) and then left Orphaned as the
// claim controller leaves them; it returns them and their keys.
func (f *claimFixture) claimsOf(host string, orphan bool) ([]*infrav1beta1.NetworkAddressClaim, []netclaim.Key) {
	f.t.Helper()
	ctx := context.Background()
	physnet := "t-" + krand.String(8)
	ip, err := netclaim.IPKey(physnet, 0, "198.51.100.7")
	require.NoError(f.t, err)
	mac, err := netclaim.MACKey(physnet, "0a:00:00:00:00:07")
	require.NoError(f.t, err)
	h := f.holder(host)
	res, err := f.store.Acquire(ctx, h, []netclaim.Want{{Key: ip, Interface: "net0"}, {Key: mac, Interface: "net0"}})
	require.NoError(f.t, err)
	require.Equal(f.t, netclaim.Held, res.Outcome)
	names := []string{netclaim.Name(ip), netclaim.Name(mac)}
	require.NoError(f.t, f.store.MarkInUse(ctx, h, names))
	var out []*infrav1beta1.NetworkAddressClaim
	for _, n := range names {
		c, err := f.store.Get(ctx, n)
		require.NoError(f.t, err)
		if orphan {
			require.NoError(f.t, f.store.Apply(ctx, c, netclaim.Decision{Action: netclaim.ActionOrphan,
				HoldReason: infrav1beta1.NetworkClaimHoldOwnerGone}))
			c, err = f.store.Get(ctx, n)
			require.NoError(f.t, err)
			require.Equal(f.t, infrav1beta1.NetworkClaimPhaseOrphaned, c.Status.Phase)
		}
		out = append(out, c)
	}
	return out, []netclaim.Key{ip, mac}
}

// claimParams names claims in a claim_release of the gone VM.
func (f *claimFixture) claimParams(claims []*infrav1beta1.NetworkAddressClaim) func(*infrav1alpha1.FencingRecoveryRequest) {
	return func(r *infrav1alpha1.FencingRecoveryRequest) {
		cr := &infrav1alpha1.ClaimReleaseParameters{OwnerUID: string(f.owner), BindingID: f.binding}
		for _, c := range claims {
			cr.Claims = append(cr.Claims, infrav1alpha1.RecoveryClaimRef{Name: c.Name, UID: string(c.UID)})
		}
		r.Spec.Parameters = &infrav1alpha1.RecoveryParameters{ClaimRelease: cr}
	}
}

// file files an approved claim_release of claims on host.
func (f *claimFixture) file(name, host string, claims []*infrav1beta1.NetworkAddressClaim) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	return f.fileApproved(name, infrav1alpha1.ActionClaimRelease, []string{host}, f.claimParams(claims))
}

// run reconciles req, lets the APIService settle, and reconciles it again.
func (f *claimFixture) run(req *infrav1alpha1.FencingRecoveryRequest) *infrav1alpha1.FencingRecoveryRequest {
	f.t.Helper()
	req = f.reconcile(req)
	f.settle()
	return f.reconcile(req)
}

// claimGone reports whether the claim c (by name and uid) is gone.
func (f *claimFixture) claimGone(c *infrav1beta1.NetworkAddressClaim) bool {
	f.t.Helper()
	got := &infrav1beta1.NetworkAddressClaim{}
	err := f.cl.Get(context.Background(), client.ObjectKey{Name: c.Name}, got)
	if apierrors.IsNotFound(err) {
		return true
	}
	require.NoError(f.t, err)
	return got.UID != c.UID
}

// requireOrphaned requires every claim to be there, Orphaned.
func (f *claimFixture) requireOrphaned(claims []*infrav1beta1.NetworkAddressClaim) {
	f.t.Helper()
	for _, c := range claims {
		got := &infrav1beta1.NetworkAddressClaim{}
		require.NoError(f.t, f.cl.Get(context.Background(), client.ObjectKey{Name: c.Name}, got))
		require.Equal(f.t, c.UID, got.UID)
		require.Equal(f.t, infrav1beta1.NetworkClaimPhaseOrphaned, got.Status.Phase)
	}
}

// requireRefused requires req to be in phase, unconsumed, with reason on
// its Execution condition, and its claims still Orphaned.
func (f *claimFixture) requireRefused(req *infrav1alpha1.FencingRecoveryRequest, claims []*infrav1beta1.NetworkAddressClaim,
	phase infrav1alpha1.FencingRecoveryPhase, reason, contains string) {
	f.t.Helper()
	c := execCond(f.t, req)
	require.Equal(f.t, phase, req.Status.Phase, c.Message)
	assert.Equal(f.t, reason, c.Reason, c.Message)
	if contains != "" {
		assert.Contains(f.t, c.Message, contains)
	}
	assert.False(f.t, f.consumed(req), "a refused request is never consumed")
	f.requireOrphaned(claims)
}

// consumedRecord returns req's request_consumed record.
func (f *claimFixture) consumedRecord(req *infrav1alpha1.FencingRecoveryRequest) *ConsumedRequest {
	f.t.Helper()
	uid := string(f.provider.UID)
	mu := f.auth.lockProvider(uid)
	defer mu.Unlock()
	v, err := f.auth.readHistory(context.Background(), uid)
	require.NoError(f.t, err)
	for _, r := range v.recs {
		if r.Kind == LogRecordRequestConsumed && r.Consumed != nil && r.Consumed.RequestUID == string(req.UID) {
			return r.Consumed
		}
	}
	return nil
}

// finishedRecord returns req's finished record.
func (f *claimFixture) finishedRecord(req *infrav1alpha1.FencingRecoveryRequest) LogRecord {
	f.t.Helper()
	uid := string(f.provider.UID)
	mu := f.auth.lockProvider(uid)
	defer mu.Unlock()
	v, err := f.auth.readHistory(context.Background(), uid)
	require.NoError(f.t, err)
	for _, r := range v.recs {
		if r.Kind == LogRecordHostAction && r.HostAction != nil && r.HostAction.RequestUID == string(req.UID) && r.HostAction.Finished {
			return r
		}
	}
	f.t.Fatalf("no finished record of %s", req.Name)
	return LogRecord{}
}

// A claim release with a fresh signed DELETED proof: nothing is consumed
// before the APIService settled; then the request is consumed (the
// requester's and the approver's identity digests in the authority log),
// the per-host claim release record is written (guard
// fencing-claim-release-audit-record) naming the host, the enrolment that
// signed the proof, the VM uid, the binding, every claim, the proof kind and
// the answer digest, the claims are released, and the request completes.
// Until then another VM's claim of the address is refused (the claim name is
// the lock); after, it succeeds. A re-run, a restart and a second request
// for the same claims change nothing.
func TestClaimRelease_EndToEnd(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	claims, keys := f.claimsOf("h1", true)
	other := netclaim.Holder{UID: types.UID(newUID()), Namespace: f.ns, Name: "new-vm",
		Binding: infrav1beta1.NetworkClaimBinding{Host: "h2", ID: f.binding}}
	res, err := f.store.Acquire(ctx, other, []netclaim.Want{{Key: keys[0], Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, netclaim.Conflict, res.Outcome, "an Orphaned claim keeps its address")

	req := f.file("release", "h1", claims)
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseApproved, req.Status.Phase)
	assert.Equal(t, ReasonAPIServiceSettling, execCond(t, req).Reason)
	assert.False(t, f.consumed(req))
	f.requireOrphaned(claims)
	res, err = f.store.Acquire(ctx, other, []netclaim.Want{{Key: keys[0], Interface: "net0"}})
	require.NoError(t, err)
	require.Equal(t, netclaim.Conflict, res.Outcome, "approved but not executed: the address stays taken")

	f.settle()
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
	require.True(t, f.consumed(req))
	for _, c := range claims {
		assert.True(t, f.claimGone(c), "claim %s released", c.Name)
	}
	assert.Equal(t, "h1", f.prover.last.HostID)
	assert.Equal(t, string(f.owner), f.prover.last.VMUID)
	assert.Equal(t, "gone-vm", f.prover.last.VMName)

	uid := string(f.provider.UID)
	recs, err := f.auth.HostActionRecords(ctx, uid, string(req.UID))
	require.NoError(t, err)
	require.Contains(t, recs, "h1")
	rec := recs["h1"]
	assert.Equal(t, hex.EncodeToString(haEnrolment), rec.EnrolmentID, "the enrolment that signed the proof")
	require.NotNil(t, rec.HostAction.ClaimRelease)
	cr := rec.HostAction.ClaimRelease
	names := []string{claims[0].Name, claims[1].Name}
	sort.Strings(names)
	assert.Equal(t, names, cr.Claims)
	assert.Equal(t, string(f.owner), cr.VMUID)
	assert.Equal(t, f.binding, hex.EncodeToString(cr.BindingID))
	assert.Equal(t, ClaimProofPlacementDeleted, cr.Proof)
	assert.Equal(t, bytes.Repeat([]byte{0x5a}, 32), cr.AnswerDigest)
	completed, finished, err := f.auth.HostActionFinished(ctx, uid, string(req.UID))
	require.NoError(t, err)
	assert.True(t, finished && completed)
	fin := f.finishedRecord(req)
	require.NotNil(t, fin.HostAction.ClaimRelease, "the finished record names the proof the claims were released on")
	assert.Equal(t, haEnrolment, fin.HostAction.ClaimRelease.EnrolmentID)
	assert.Equal(t, cr.AnswerDigest, fin.HostAction.ClaimRelease.AnswerDigest)
	assert.Contains(t, execCond(t, req).Message, "released 2 claims")
	assert.Contains(t, execCond(t, req).Message, "0 were already released")
	consumed := f.consumedRecord(req)
	require.NotNil(t, consumed)
	require.Len(t, consumed.Approvals, 2, "the requester and the approver")
	assert.NotEqual(t, consumed.Approvals[0].IdentityDigest, consumed.Approvals[1].IdentityDigest)
	assert.Equal(t, IdentityDigest(testInstallID, req.Spec.Requester.Username, req.Spec.Requester.UID),
		consumed.Approvals[0].IdentityDigest, "the requester first")

	res, err = f.store.Acquire(ctx, other, []netclaim.Want{{Key: keys[0], Interface: "net0"}})
	require.NoError(t, err)
	assert.Equal(t, netclaim.Held, res.Outcome, "a released address is claimed by the next VM")

	// Idempotent: again, after a restart, and with its status lost.
	calls := f.prover.calls
	req = f.reconcile(req)
	assert.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase)
	f.claimRestart()
	req.Status = infrav1alpha1.FencingRecoveryRequestStatus{Phase: infrav1alpha1.PhaseExecuting}
	require.NoError(t, f.cl.Status().Update(ctx, req))
	req = f.reconcile(req)
	assert.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
	assert.Equal(t, calls, f.prover.calls, "a finished request asks nothing more")
	got := &infrav1beta1.NetworkAddressClaim{}
	require.NoError(t, f.cl.Get(ctx, client.ObjectKey{Name: claims[0].Name}, got))
	assert.Equal(t, string(other.UID), got.Spec.Owner.UID, "the new owner's claim is never touched")

	again := f.file("release-again", "h1", claims)
	again = f.run(again)
	assert.Equal(t, infrav1alpha1.PhaseRejected, again.Status.Phase)
	assert.Equal(t, ReasonClaimNotReleasable, execCond(t, again).Reason)
	assert.False(t, f.consumed(again))
}

// Refused, nothing consumed and the claims kept, without a proof: no
// answer, an unverified one, or a verified one that is not a proof for these
// claims (another host, VM or binding; not DELETED; older than the reading
// of the claims; stale). Each refusal names its reason.
func TestClaimRelease_RefusedWithoutProof(t *testing.T) {
	for _, tc := range []struct {
		name, contains string
		err            error
		edit           func(f *claimFixture, a *ClaimPlacementAnswer)
	}{
		{name: "no-answer", err: errors.New("host unreachable"), contains: "host unreachable"},
		{name: "unverified", contains: "no verified signed answer",
			edit: func(_ *claimFixture, a *ClaimPlacementAnswer) { a.Verified = false }},
		{name: "other-host", contains: "not from the claims' binding host", // guard fencing-claim-proof-host
			edit: func(_ *claimFixture, a *ClaimPlacementAnswer) { a.HostID = "h2" }},
		{name: "other-binding", contains: "another VM or binding", // guard fencing-claim-proof-binding
			edit: func(_ *claimFixture, a *ClaimPlacementAnswer) { a.BindingID = bytes.Repeat([]byte{0x01}, 16) }},
		{name: "other-vm", contains: "another VM or binding",
			edit: func(_ *claimFixture, a *ClaimPlacementAnswer) { a.VMUID = newUID() }},
		{name: "present", contains: "signs the placement PRESENT", // guard fencing-claim-proof-deleted
			edit: func(_ *claimFixture, a *ClaimPlacementAnswer) { a.Presence = providerv1.VMPresence_VM_PRESENCE_PRESENT }},
		{name: "no-record", contains: "signs the placement NO_RECORD",
			edit: func(_ *claimFixture, a *ClaimPlacementAnswer) {
				a.Presence = providerv1.VMPresence_VM_PRESENCE_NO_RECORD
			}},
		{name: "before-read", contains: "predates this reading", // guard fencing-claim-proof-after-read
			edit: func(f *claimFixture, a *ClaimPlacementAnswer) { a.VerifiedAt = f.now.Add(-time.Second) }},
		{name: "stale", contains: "older than", // guard fencing-claim-proof-fresh
			// Verified after the claims were read, but judged once the clock
			// moved past the proof's lifetime.
			edit: func(f *claimFixture, a *ClaimPlacementAnswer) {
				a.VerifiedAt = f.now
				f.now = f.now.Add(ClaimProofMaxAge + time.Second)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimFixture(t)
			claims, _ := f.claimsOf("h1", true)
			f.prover.err = tc.err
			if tc.edit != nil {
				f.prover.edit = func(a *ClaimPlacementAnswer) { tc.edit(f, a) }
			}
			req := f.run(f.file("release-"+tc.name, "h1", claims))
			f.requireRefused(req, claims, infrav1alpha1.PhaseApproved, ReasonClaimProofMissing, tc.contains)
		})
	}
}

// A placement the host does not sign DELETED is refused with a reason that
// says when a DELETED proof exists and names the step that gets one:
// placement_delete for a placement the host holds, none for one it does not
// (a placement_delete is refused there).
func TestJudgeClaimProof_NamesTheWayOut(t *testing.T) {
	binding := bytes.Repeat([]byte{0x02}, 16)
	tgt := claimTarget{host: "h1", ownerUID: "uid-1", bindingID: binding}
	now := time.Now()
	for p, held := range map[providerv1.VMPresence]bool{providerv1.VMPresence_VM_PRESENCE_PRESENT: true,
		providerv1.VMPresence_VM_PRESENCE_CREATING: true, providerv1.VMPresence_VM_PRESENCE_NO_RECORD: false,
		providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING: false} {
		why := judgeClaimProof(ClaimPlacementAnswer{Verified: true, HostID: "h1", VMUID: "uid-1", BindingID: binding,
			Presence: p, VerifiedAt: now}, tgt, now.Add(-time.Second), now)
		assert.Contains(t, why, "signs the placement "+presenceName(p)+", not DELETED")
		assert.Contains(t, why, "only for a placement it completed a Delete of")
		assert.NotContains(t, why, "no operator action", p)
		assert.Equal(t, held, strings.Contains(why, "File a placement_delete for it"), "%s: %s", p, why)
		assert.Equal(t, !held, strings.Contains(why, "stay Orphaned"), "%s: %s", p, why)
	}
}

// Refused by the authorisation every recovery request gets: a request
// nobody approved, or one only its requester approved, is never consumed.
func TestClaimRelease_RefusedUnapprovedOrSelfApproved(t *testing.T) {
	f := newClaimFixture(t)
	claims, _ := f.claimsOf("h1", true)
	req := f.recFixture.file(alice, "unapproved", func(r *infrav1alpha1.FencingRecoveryRequest) {
		r.Spec.Action, r.Spec.Hosts = infrav1alpha1.ActionClaimRelease, []string{"h1"}
		f.claimParams(claims)(r)
	})
	req = f.reconcile(req)
	f.settle()
	req = f.reconcile(req)
	requirePhase(t, req.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.False(t, f.consumed(req))

	f.approve(alice, req, infrav1alpha1.DecisionApprove, nil)
	req = f.reconcile(req)
	requirePhase(t, req.Status, infrav1alpha1.PhasePending, ReasonAwaitingApprovals)
	assert.False(t, f.consumed(req), "a requester's own approval does not count")
	f.requireOrphaned(claims)
	assert.Zero(t, f.prover.calls, "an unapproved request asks no host")
}

// Refused before consumption when the claims or their host are not ones
// the request may release: a claim not Orphaned (guard
// fencing-claim-release-orphaned-only; kept Approved, its owner may still be
// going away), an owner VM that still exists (guard
// fencing-claim-release-owner-gone), a host of another Provider (guard
// fencing-claim-release-host-of-provider), claims of another binding or
// owner, a claim replaced under its name, and an unverified claims
// admission policy (guard fencing-claim-release-policy).
func TestClaimRelease_RefusedPreconditions(t *testing.T) {
	t.Run("not-orphaned", func(t *testing.T) {
		f := newClaimFixture(t)
		claims, _ := f.claimsOf("h1", false)
		req := f.run(f.file("inuse", "h1", claims))
		c := execCond(t, req)
		require.Equal(t, infrav1alpha1.PhaseApproved, req.Status.Phase, c.Message)
		assert.Equal(t, ReasonClaimNotReleasable, c.Reason)
		assert.Contains(t, c.Message, "not Orphaned")
		assert.False(t, f.consumed(req))
		for _, cl := range claims {
			assert.False(t, f.claimGone(cl))
		}
	})
	t.Run("owner-present", func(t *testing.T) {
		f := newClaimFixture(t)
		vm := &infrav1beta1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "gone-vm"},
			Spec: infrav1beta1.VirtualMachineSpec{ProviderRef: infrav1beta1.ObjectRef{Name: f.provider.Name},
				ClassRef: infrav1beta1.ObjectRef{Name: "small"}, ImageRef: &infrav1beta1.ObjectRef{Name: "image"}}}
		require.NoError(t, f.cl.Create(context.Background(), vm))
		f.owner = vm.UID
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.file("owner", "h1", claims))
		f.requireRefused(req, claims, infrav1alpha1.PhaseApproved, ReasonClaimNotReleasable, "still exists")
	})
	t.Run("host-of-other-provider", func(t *testing.T) {
		f := newClaimFixture(t)
		claims, _ := f.claimsOf("h-other", true)
		req := f.run(f.file("other-provider", "h-other", claims))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "another Provider")
	})
	t.Run("other-binding", func(t *testing.T) {
		f := newClaimFixture(t)
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.fileApproved("other-binding", infrav1alpha1.ActionClaimRelease, []string{"h1"},
			func(r *infrav1alpha1.FencingRecoveryRequest) {
				f.claimParams(claims)(r)
				r.Spec.Parameters.ClaimRelease.BindingID = hex.EncodeToString(bytes.Repeat([]byte{0x02}, 16))
			}))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "another host binding")
	})
	t.Run("other-host", func(t *testing.T) {
		f := newClaimFixture(t)
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.file("other-host", "h2", claims))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "another host binding")
	})
	t.Run("other-owner", func(t *testing.T) {
		f := newClaimFixture(t)
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.fileApproved("other-owner", infrav1alpha1.ActionClaimRelease, []string{"h1"},
			func(r *infrav1alpha1.FencingRecoveryRequest) {
				f.claimParams(claims)(r)
				r.Spec.Parameters.ClaimRelease.OwnerUID = newUID()
			}))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "another VirtualMachine uid")
	})
	t.Run("replaced-claim", func(t *testing.T) {
		f := newClaimFixture(t)
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.fileApproved("replaced", infrav1alpha1.ActionClaimRelease, []string{"h1"},
			func(r *infrav1alpha1.FencingRecoveryRequest) {
				f.claimParams(claims)(r)
				r.Spec.Parameters.ClaimRelease.Claims[0].UID = newUID()
			}))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "no longer exists")
	})
	t.Run("same-named-host-of-another-namespace", func(t *testing.T) {
		// The claims were made for Host h1 of another namespace's Provider
		// (guard fencing-claim-release-host-identity): this namespace's h1,
		// of this Provider, cannot release them, whatever it signs.
		f := newClaimFixture(t)
		f.hostRef = &infrav1beta1.NetworkClaimHostRef{Namespace: "tenant-elsewhere", ProviderUID: newUID()}
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.file("same-name", "h1", claims))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "another namespace or Provider")
	})
	t.Run("same-namespace-other-provider", func(t *testing.T) {
		f := newClaimFixture(t)
		f.hostRef = &infrav1beta1.NetworkClaimHostRef{Namespace: f.ns, ProviderUID: newUID()}
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.file("other-provider-uid", "h1", claims))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "another namespace or Provider")
	})
	t.Run("claim-without-host-identity", func(t *testing.T) {
		f := newClaimFixture(t)
		f.legacy = true
		claims, _ := f.claimsOf("h1", true)
		req := f.run(f.file("legacy", "h1", claims))
		f.requireRefused(req, claims, infrav1alpha1.PhaseRejected, ReasonClaimNotReleasable, "does not record its Host")
	})
	t.Run("policy-unverified", func(t *testing.T) {
		f := newClaimFixture(t)
		claims, _ := f.claimsOf("h1", true)
		f.policy.err = errors.New("the policy is missing")
		req := f.run(f.file("policy", "h1", claims))
		f.requireRefused(req, claims, infrav1alpha1.PhaseApproved, ReasonClaimPolicyUnverified, "")
	})
}

// After consumption a proof is asked for again before any claim is
// released (a restart between consumption and release, the host lost
// meanwhile): the request stays Executing, nothing released and no record
// written, until a proof is had; with none by the request's notAfter it
// fails, the finished record says so and the claims stay Orphaned.
func TestClaimRelease_ProofAskedAgainAfterConsumption(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	claims, _ := f.claimsOf("h1", true)
	req := f.file("consumed", "h1", claims)
	req = f.reconcile(req)
	f.settle()
	// The proof is had before consumption only: then the host goes away.
	f.cx.Prover = &onceProver{p: f.prover}
	req = f.reconcile(req)
	require.True(t, f.consumed(req))
	c := execCond(t, req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, c.Message)
	assert.Equal(t, ReasonClaimProofMissing, c.Reason)
	f.requireOrphaned(claims)
	recs, err := f.auth.HostActionRecords(ctx, string(f.provider.UID), string(req.UID))
	require.NoError(t, err)
	assert.Empty(t, recs, "no record before a proof")

	f.now = req.Spec.NotAfter.Add(time.Second)
	f.prover.now = func() time.Time { return f.now }
	req = f.reconcile(req)
	c = execCond(t, req)
	require.Equal(t, infrav1alpha1.PhaseFailed, req.Status.Phase, c.Message)
	assert.Equal(t, ReasonClaimProofMissing, c.Reason)
	f.requireOrphaned(claims)
	completed, finished, err := f.auth.HostActionFinished(ctx, string(f.provider.UID), string(req.UID))
	require.NoError(t, err)
	assert.True(t, finished)
	assert.False(t, completed)
}

// onceProver answers through p once, then fails.
type onceProver struct {
	p    ClaimProver
	used bool
}

// PlacementAnswer implements ClaimProver.
func (o *onceProver) PlacementAnswer(ctx context.Context, q ClaimPlacementQuery) (ClaimPlacementAnswer, error) {
	if o.used {
		return ClaimPlacementAnswer{}, errors.New("host unreachable")
	}
	o.used = true
	return o.p.PlacementAnswer(ctx, q)
}

// A claim release interrupted after its record (a restart before the
// claims were released) completes from the record with a fresh proof and
// writes no second record; a claim carrying the release mark is completed.
func TestClaimRelease_ResumesAfterRecord(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	claims, _ := f.claimsOf("h1", true)
	req := f.file("resume", "h1", claims)
	req = f.reconcile(req)
	f.settle()
	// The release of the claims fails (a conflict): the record is written,
	// nothing released.
	f.cx.Claims = &netclaim.Store{Client: conflictClient{f.cl}, Reader: f.cl}
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase, execCond(t, req).Message)
	recs, err := f.auth.HostActionRecords(ctx, string(f.provider.UID), string(req.UID))
	require.NoError(t, err)
	require.Contains(t, recs, "h1")
	first := recs["h1"]
	f.requireOrphaned(claims)

	// One claim carries the release mark (a release interrupted after it).
	c, err := f.store.Get(ctx, claims[0].Name)
	require.NoError(t, err)
	c.Status.Phase = infrav1beta1.NetworkClaimPhaseReleased
	require.NoError(t, f.cl.Status().Update(ctx, c))

	f.claimRestart()
	f.prover.edit = func(a *ClaimPlacementAnswer) {
		a.AnswerDigest, a.EnrolmentID = bytes.Repeat([]byte{0x6b}, 32), bytes.Clone(haEnrolment2)
	}
	calls := f.prover.calls
	req = f.reconcile(req)
	require.Equal(t, infrav1alpha1.PhaseCompleted, req.Status.Phase, execCond(t, req).Message)
	assert.Equal(t, calls+1, f.prover.calls, "a fresh proof before the rest is released")
	for _, cl := range claims {
		assert.True(t, f.claimGone(cl))
	}
	recs, err = f.auth.HostActionRecords(ctx, string(f.provider.UID), string(req.UID))
	require.NoError(t, err)
	assert.True(t, recs["h1"].HostAction.Equal(*first.HostAction), "the first record stays the record")
	assert.Equal(t, first.Position, recs["h1"].Position)
	fin := f.finishedRecord(req)
	require.NotNil(t, fin.HostAction.ClaimRelease)
	assert.Equal(t, bytes.Repeat([]byte{0x6b}, 32), fin.HostAction.ClaimRelease.AnswerDigest,
		"the finished record names the proof the resumed pass released on, not the record's")
	assert.Equal(t, haEnrolment2, fin.HostAction.ClaimRelease.EnrolmentID)
	assert.Contains(t, execCond(t, req).Message, "released 2 claims")
}

// conflictClient fails every status write with a conflict.
type conflictClient struct{ client.Client }

// Status implements client.Client.
func (c conflictClient) Status() client.SubResourceWriter { return conflictStatus{c.Client.Status()} }

// conflictStatus fails every Update with a conflict.
type conflictStatus struct{ client.SubResourceWriter }

// Update implements client.SubResourceWriter.
func (conflictStatus) Update(_ context.Context, obj client.Object, _ ...client.SubResourceUpdateOption) error {
	return apierrors.NewConflict(infrav1beta1.GroupVersion.WithResource("networkaddressclaims").GroupResource(), obj.GetName(),
		fmt.Errorf("test conflict"))
}
