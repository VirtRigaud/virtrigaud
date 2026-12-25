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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// What a reconcile of a force-deleted VM reports to decideForceDelete, end to
// end through the reconciler.

// hostAnswers makes the Host report that its answers verify.
func hostAnswers(t *testing.T, r *VirtualMachineReconciler) {
	t.Helper()
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		hostCond(h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	})
}

// forget makes the stub's host forget every operation it accepted: it signs
// NO_RECORD about them.
func forget(stub *identityStub) {
	stub.signed.amu.Lock()
	defer stub.signed.amu.Unlock()
	stub.signed.accepted = map[string]contracts.PreparedOperation{}
}

// waitsUntil checks that the VM is kept shortly before at (from now) and
// released at it.
func waitsUntil(t *testing.T, r *VirtualMachineReconciler, req ctrl.Request, at time.Duration) {
	t.Helper()
	setClock(r, at-time.Minute)
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r), "before its bound")
	setClock(r, at+2*time.Second)
	reconcileN(t, r, req, 1)
	require.True(t, vmGone(t, r), "at its bound: %s", at)
}

// The manager was down for longer than every bound while a force-delete was
// set. The first reconciles of the new process have no usable answer yet, and
// nobody refreshed the Host: a healthy guest is not released, and its Delete
// is sent as soon as the host is heard again.
func TestForceDelete_ManagerOutage(t *testing.T) {
	const outage = 40 * time.Minute
	t.Run("delete never sent", func(t *testing.T) {
		world := func(t *testing.T) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
			stub := newIdentityStub()
			r, req := createdIdentityVM(t, stub)
			hostAnswers(t, r)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			setClock(r, outage)
			r = newProcessOf(r)
			reconcileN(t, r, req, 1)
			require.False(t, vmGone(t, r))
			require.Zero(t, countKind(stub, contracts.OperationKindDelete), "it cannot be sent yet")
			return r, stub, req
		}
		t.Run("the host is heard again", func(t *testing.T) {
			r, stub, req := world(t)
			_, _, verdict, err := r.HostAnswers.RefreshHostAnswer(context.Background(), providerOf(t, r), stub, gateHost)
			require.NoError(t, err)
			require.Equal(t, answerVerified, verdict)
			setClock(r, outage+time.Minute)
			reconcileN(t, r, req, 2)
			assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete))
			assert.True(t, vmGone(t, r), "with its Delete")
		})
		t.Run("it is not", func(t *testing.T) {
			r, stub, req := world(t)
			waitsUntil(t, r, req, outage+forceWatch)
			assert.Zero(t, countKind(stub, contracts.OperationKindDelete))
		})
	})
	t.Run("create, a component that was unhealthy", func(t *testing.T) {
		for _, answered := range []bool{false, true} {
			stub := runningStub(contracts.OperationKindCreate)
			r, req := identityFixture(t, stub)
			reconcileN(t, r, req, 1)
			hostAnswers(t, r)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
				hostCond(h, infravirtrigaudiov1beta1.HostConditionComponentsReady, metav1.ConditionFalse,
					infravirtrigaudiov1beta1.HostReasonComponentsUnhealthy)
			})
			setClock(r, outage)
			r = newProcessOf(r)
			stub.signed.unsigned = !answered
			reconcileN(t, r, req, 1)
			require.False(t, vmGone(t, r), "answered %v: nobody refreshed the condition", answered)
			waitsUntil(t, r, req, outage+forceWatch)
		}
	})
}

// A Create delivered long ago and lost: its host signs that it holds no record
// of it, and it is delivered again. It counts as delivered now, whatever the
// next polls say.
func TestForceDelete_CreateDeliveredAgainIsNotGivenUp(t *testing.T) {
	stub := runningStub(contracts.OperationKindCreate)
	r, req := identityFixture(t, stub)
	reconcileN(t, r, req, 1)
	hostAnswers(t, r)
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	setClock(r, 25*time.Minute)
	forget(stub)
	accept := stub.onSend
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		stub.signed.unsigned = true // the poll after the delivery is missed
		return accept(p)
	}
	before := countKind(stub, contracts.OperationKindCreate)
	reconcileN(t, r, req, 1)
	require.Equal(t, before+1, countKind(stub, contracts.OperationKindCreate), "delivered again")
	require.False(t, vmGone(t, r))
	setClock(r, 50*time.Minute)
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r), "the host has it now")
	stub.signed.unsigned, stub.onSend, stub.onTask = false, accept, nil
	reconcileN(t, r, req, 2)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "the Create ended and the Delete follows")
	assert.True(t, vmGone(t, r))
}

// The Create a deletion waits for ends dirty. Where its host takes a Delete of
// the VM all the same, the signed Delete is sent, as for a plain delete;
// otherwise the force-delete releases the VM at once.
func TestForceDelete_CreateEndsDirty(t *testing.T) {
	for reason, deletes := range map[string]int{operationOutcomeNotPerformed: 1, "effect_error": 0} {
		t.Run(reason, func(t *testing.T) {
			stub := runningStub(contracts.OperationKindCreate, contracts.OperationKindDelete)
			r, req := identityFixture(t, stub)
			reconcileN(t, r, req, 1)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			stub.onTask = func(ref string) (contracts.TaskStatus, error) {
				if ref == "task-"+string(contracts.OperationKindCreate) {
					return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedDirty, IsCompleted: true, OutcomeReason: reason}, nil
				}
				return contracts.TaskStatus{Outcome: contracts.TaskOutcomeRunning}, nil
			}
			res := reconcileN(t, r, req, 1)
			if deletes == 0 {
				assert.True(t, vmGone(t, r))
				assert.Zero(t, countKind(stub, contracts.OperationKindDelete))
				return
			}
			require.False(t, vmGone(t, r))
			assert.True(t, res.Requeue || res.RequeueAfter <= time.Second, "the Delete follows at once") //nolint:staticcheck // the controller returns Requeue
			reconcileN(t, r, req, 1)
			require.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "the signed Delete is sent")
			waitsUntil(t, r, req, ForceReleaseDeleteAfter)
		})
	}
}

// A Create its host completed, whose provider id the manager cannot learn yet:
// the guest runs, and the next delivery may tell the id.
func TestForceDelete_CreateWithoutItsIDWaits(t *testing.T) {
	stub := runningStub(contracts.OperationKindCreate)
	r, req := identityFixture(t, stub)
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{TaskRef: "task-" + string(p.Kind)}, nil
	}
	reconcileN(t, r, req, 1)
	hostAnswers(t, r)
	stub.onTask = nil // the host signs the Create completed
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	require.Equal(t, k8s.ReasonOperationIntentLost, readyReason(idVM(t, r)))
	assert.Contains(t, readyMsg(idVM(t, r)), "it is honoured at ")
	stub.onSend = nil // the id is told
	reconcileN(t, r, req, 3)
	assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete))
	assert.True(t, vmGone(t, r))
}

// The claims of a Create cannot be read (the API server does not answer) while
// it is to be adopted, or delivered again.
func TestForceDelete_UnreadableClaimsAreNoRefusal(t *testing.T) {
	fault := func(t *testing.T, r *VirtualMachineReconciler) *claimFaults {
		f := &claimFaults{}
		c, _ := faultyClaimStore(t, f)
		r.NetworkClaims, r.NetworkClaimPolicy = c.NetworkClaims, c.NetworkClaimPolicy
		f.getAll.Store(true)
		f.list.Store(true)
		return f
	}
	t.Run("adoption", func(t *testing.T) {
		r, stub, req := createAdoptionWorld(t)
		fault(t, r)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		reconcileN(t, r, req, 2)
		require.False(t, vmGone(t, r))
		msg := readyMsg(idVM(t, r))
		assert.Contains(t, msg, k8s.ReasonNetworkClaimStoreUnavailable)
		assert.Contains(t, msg, forceDeleteAnnotation+"=true is set")
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindCreate), "not adopted")
	})
	t.Run("redelivery", func(t *testing.T) {
		r, stub, req := adoptionCatalogueWorld(t)
		stub.onSend = runningStub(contracts.OperationKindCreate).onSend
		stub.onTask = runningStub().onTask
		reconcileN(t, r, req, 2)
		require.Equal(t, 1, countKind(stub, contracts.OperationKindCreate))
		forget(stub)
		fault(t, r)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		setClock(r, time.Hour)
		reconcileN(t, r, req, 2)
		require.False(t, vmGone(t, r), "one failed read, long after the delivery")
		// The host keeps signing that it holds nothing of it.
		waitsUntil(t, r, req, time.Hour+ForceReleaseDeleteAfter)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindCreate), "never delivered again")
	})
	t.Run("a refusal releases at once", func(t *testing.T) {
		r, stub, req := adoptionCatalogueWorld(t)
		stub.onSend = runningStub(contracts.OperationKindCreate).onSend
		stub.onTask = runningStub().onTask
		reconcileN(t, r, req, 2)
		forget(stub)
		setAdoptionCatalogue(t, r, adoptionEntryDef(9000))
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r), "the host holds nothing of it, and it is not delivered again")
	})
}

// What the manager is not set up for does not change by waiting.
func TestForceDelete_MissingSetupReleasesAtOnce(t *testing.T) {
	for name, remove := range map[string]func(r *VirtualMachineReconciler){
		"no enrolment of the host":  func(r *VirtualMachineReconciler) { r.HostAnswers.Trust = &staticTrust{} },
		"no source of host answers": func(r *VirtualMachineReconciler) { r.HostAnswers = nil },
	} {
		t.Run(name, func(t *testing.T) {
			stub := newIdentityStub()
			r, req := createdIdentityVM(t, stub)
			hostAnswers(t, r)
			remove(r)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			reconcileN(t, r, req, 1)
			assert.True(t, vmGone(t, r))
		})
	}
}

// The bound of a Delete that is not performed also ends its backoff.
func TestForceDelete_BoundDuringABackoff(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	hostAnswers(t, r)
	stub.onSend = runningStub(contracts.OperationKindDelete).onSend
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedClean, IsCompleted: true}, nil
	}
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	setClock(r, ForceReleaseDeleteAfter-3*time.Second)
	res := reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	require.LessOrEqual(t, res.RequeueAfter, 4*time.Second, "looks again at the bound, not after the backoff")
	sent := countKind(stub, contracts.OperationKindDelete)
	setClock(r, ForceReleaseDeleteAfter+time.Second)
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r))
	assert.Equal(t, sent, countKind(stub, contracts.OperationKindDelete), "it was in its backoff")
}

// A deletion that had to wait for a long Create gives its Delete the whole
// bound, counted from the end of the Create.
func TestForceDelete_DeleteIsDueAfterTheLastOtherOperation(t *testing.T) {
	stub := runningStub(contracts.OperationKindCreate)
	r, req := identityFixture(t, stub)
	reconcileN(t, r, req, 1)
	hostAnswers(t, r)
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	setClock(r, time.Hour)
	reconcileN(t, r, req, 1)
	stub.onTask = nil
	reconcileN(t, r, req, 1)
	require.NotEmpty(t, idVM(t, r).Status.ID, "the Create ended")
	// The Delete cannot be sent: the last host answer is too old.
	r.HostAnswers.Now = func() time.Time { return time.Now().Add(time.Hour) }
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	waitsUntil(t, r, req, time.Hour+ForceReleaseDeleteAfter)
	assert.Zero(t, countKind(stub, contracts.OperationKindDelete))
}

// The Host object is gone: nobody will ever say again that the host is silent,
// so the last usable answer counts. A Host that is being replaced does not
// release a VM whose host just answered.
func TestForceDelete_HostObjectGone(t *testing.T) {
	r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
	setClock(r, time.Hour)
	reconcileN(t, r, req, 1)
	require.NoError(t, r.Delete(context.Background(), getGateHost(t, r)))
	stub.signed.unsigned = true
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	assert.Contains(t, readyMsg(idVM(t, r)), "Its host has no Host object")
	waitsUntil(t, r, req, time.Hour+ForceReleaseHostGoneAfter)
}

// A Host being deleted is not asked any more, so its conditions stay True. It
// counts as silent from its deletion. With an unavailable Provider and a host
// in fencing mode, nothing else would ever end the wait.
func TestForceDelete_HostBeingDeleted(t *testing.T) {
	for _, gone := range []bool{false, true} {
		r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
		h := getGateHost(t, r)
		if !gone {
			h.Finalizers = []string{infravirtrigaudiov1beta1.HostInUseFinalizer}
			require.NoError(t, r.Update(context.Background(), h))
		}
		r.HostAnswers.Fencing = &fakeFencingAuthority{}
		r.HostAnswers.Trust = &staticTrust{} // its enrolment is removed
		stub.capsErr = errors.New("connection refused")
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r))
		require.Contains(t, readyMsg(idVM(t, r)), "is not honoured yet: ")
		require.NoError(t, r.Delete(context.Background(), h))
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r))
		waitsUntil(t, r, req, ForceReleaseHostGoneAfter)
	}
}
