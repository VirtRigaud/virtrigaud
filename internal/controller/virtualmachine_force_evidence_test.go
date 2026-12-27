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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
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

// The Create a deletion waits for ends dirty, for any reason: the signed Delete
// is sent, as when the Create had ended before the deletion. The host decides
// whether it takes it.
func TestForceDelete_CreateEndsDirty(t *testing.T) {
	for _, reason := range []string{operationOutcomeNotPerformed, "effect_error"} {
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
	t.Run("an entry that changed", func(t *testing.T) {
		r, stub, req := createHeldWorld(t)
		forget(stub)
		setAdoptionCatalogue(t, r, adoptionEntryDef(9000))
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		reconcileN(t, r, req, 2)
		require.False(t, vmGone(t, r), "the entry may change back")
		waitsUntil(t, r, req, ForceReleaseDeleteAfter)
	})
}

// createHeldWorld is adoptionCatalogueWorld with the VM's Create running on its
// host.
func createHeldWorld(t *testing.T) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
	t.Helper()
	r, stub, req := adoptionCatalogueWorld(t)
	stub.onSend = runningStub(contracts.OperationKindCreate).onSend
	stub.onTask = runningStub().onTask
	reconcileN(t, r, req, 2)
	require.Equal(t, 1, countKind(stub, contracts.OperationKindCreate))
	return r, stub, req
}

// waits checks that the VM is kept, that its condition says when the
// force-delete is honoured, or why not yet, and that a second reconcile writes
// nothing.
func waits(t *testing.T, r *VirtualMachineReconciler, req ctrl.Request) {
	t.Helper()
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	vm := idVM(t, r)
	require.Contains(t, readyMsg(vm), forceDeleteAnnotation+"=true is set")
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	assert.Equal(t, vm.ResourceVersion, idVM(t, r).ResourceVersion, "an unchanged wait writes nothing: %s: %s", readyReason(vm), readyMsg(vm))
}

// A setting of the manager or the Provider may come back with the next rollout.
func TestForceDelete_MissingSetupWaits(t *testing.T) {
	for name, remove := range map[string]func(r *VirtualMachineReconciler, stub *identityStub) (restore func()){
		"no enrolment of the host": func(r *VirtualMachineReconciler, _ *identityStub) func() {
			was := r.HostAnswers.Trust
			r.HostAnswers.Trust = &staticTrust{}
			return func() { r.HostAnswers.Trust = was }
		},
		"no source of host answers": func(r *VirtualMachineReconciler, _ *identityStub) func() {
			was := r.HostAnswers
			r.HostAnswers = nil
			return func() { r.HostAnswers = was }
		},
		"no signer": func(r *VirtualMachineReconciler, _ *identityStub) func() {
			was := r.OperationIntentAuth
			r.OperationIntentAuth = nil
			return func() { r.OperationIntentAuth = was }
		},
		"capabilities without operation identity": func(_ *VirtualMachineReconciler, stub *identityStub) func() {
			stub.caps.SupportsOperationIdentity = false
			return func() { stub.caps.SupportsOperationIdentity = true }
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newIdentityStub()
			r, req := createdIdentityVM(t, stub)
			hostAnswers(t, r)
			restore := remove(r, stub)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			waits(t, r, req)
			restore()
			reconcileN(t, r, req, 2)
			assert.True(t, vmGone(t, r))
			assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "with its Delete")
		})
	}
	t.Run("while a Create runs", func(t *testing.T) {
		r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
		stub.caps.SupportsOperationIdentity = false
		waits(t, r, req)
		waitsUntil(t, r, req, ForceReleaseCap)
	})
}

// The Provider refuses the first delivery of the Delete without a signature.
func TestForceDelete_UnsignedRefusalWaits(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	hostAnswers(t, r)
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{}, providerErr(codes.FailedPrecondition, contracts.ProviderMismatchReason)
	}
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	waits(t, r, req)
	require.Equal(t, k8s.ReasonOperationProviderMismatch, readyReason(idVM(t, r)))
	stub.onSend = nil
	reconcileN(t, r, req, 2)
	assert.True(t, vmGone(t, r), "deleted once the Provider takes it")
}

// The wait for the host's network report began before an outage of the manager
// longer than its bound, so the new process holds the Create as outcome unknown
// at once.
func TestForceDelete_HostReportWaitAcrossAnOutage(t *testing.T) {
	const outage = 70 * time.Minute
	for _, mode := range []string{"adoption", "redelivery"} {
		t.Run(mode, func(t *testing.T) {
			r, stub, req := createAdoptionWorld(t)
			if mode == "redelivery" {
				forget(stub)
				r.HostAnswers.Fencing = nil
			}
			setHostAgentAPI(t, r, 0, time.Time{})
			reconcileN(t, r, req, 1)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			setClock(r, outage)
			fencing := r.HostAnswers.Fencing
			r = newProcessOf(r)
			if mode == "adoption" {
				r.HostAnswers.Fencing = fencing
				pendAdoption(t, r, stub, findAttempt(idVM(t, r), contracts.OperationKindCreate).OpID)
			}
			waits(t, r, req)
			require.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(idVM(t, r)))
			if mode == "redelivery" {
				waitsUntil(t, r, req, outage+ForceReleaseDeleteAfter)
			} else {
				waitsUntil(t, r, req, ForceReleaseCap)
			}
			assert.Equal(t, 1, countKind(stub, contracts.OperationKindCreate), "never delivered again")
		})
	}
}

// One verified report of the host without the VM's entry, and the VM's network
// attachment deleted with it: neither says anything about the Create the host
// holds or lost.
func TestForceDelete_NetworkRefusalWaits(t *testing.T) {
	for name, refuse := range map[string]func(t *testing.T, r *VirtualMachineReconciler){
		"entry missing in one report": func(t *testing.T, r *VirtualMachineReconciler) {
			setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) { h.Status.ReportedLabels = nil })
		},
		"attachment deleted": func(t *testing.T, r *VirtualMachineReconciler) {
			require.NoError(t, r.Delete(context.Background(), &infravirtrigaudiov1beta1.VMNetworkAttachment{
				ObjectMeta: metav1.ObjectMeta{Name: "infra-net", Namespace: clusteredNS}}))
		},
	} {
		t.Run(name+"/adoption", func(t *testing.T) {
			r, stub, req := createAdoptionWorld(t)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			refuse(t, r)
			waits(t, r, req)
			require.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(idVM(t, r)))
			waitsUntil(t, r, req, ForceReleaseCap)
			assert.Equal(t, 1, countKind(stub, contracts.OperationKindCreate), "never adopted")
		})
		t.Run(name+"/redelivery", func(t *testing.T) {
			r, stub, req := createHeldWorld(t)
			forget(stub)
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			refuse(t, r)
			waits(t, r, req)
			waitsUntil(t, r, req, ForceReleaseDeleteAfter)
			assert.Equal(t, 1, countKind(stub, contracts.OperationKindCreate), "never delivered again")
		})
	}
}

// The host keeps asking for the request of a Delete it accepted: the manager
// stops delivering it after about ten minutes, which says nothing about the
// host. The Delete keeps its bound.
func TestForceDelete_SpentRedeliveryKeepsTheBound(t *testing.T) {
	r, stub, _ := deletingWorld(t, contracts.OperationKindDelete)
	ctx := context.Background()
	vm := idVM(t, r)
	a, prov := findAttempt(vm, contracts.OperationKindDelete), providerOf(t, r)
	prepared, _, err := r.loadIntent(ctx, vm, a.OpID, prov.Namespace)
	require.NoError(t, err)
	fctx := withForceHold(ctx, r.newForceHold(vm, prov, a.HostID, true))
	ia := identityAttempt{providerCR: prov, sender: stub, reader: stub, result: &attemptResult{}, force: true}
	poll := awaitingPoll(providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, true)
	for i := range 19 {
		setClock(r, time.Duration(i)*time.Minute)
		step, res, _, err := r.redeliverAwaiting(fctx, vm, ia, a, prepared, poll, false, false)
		require.NoError(t, err)
		_, err = r.forceHeld(fctx, vm, a.Kind, step, res, nil)
		require.NoError(t, err)
		require.False(t, vmGone(t, r), "after %d minutes", i)
	}
	require.Equal(t, k8s.ReasonOperationOutcomeUnknown, readyReason(idVM(t, r)), "the re-send cap is spent")
	setClock(r, ForceReleaseDeleteAfter+time.Second)
	_, err = r.forceHeld(fctx, idVM(t, r), a.Kind, stepHeld, ctrl.Result{}, nil)
	require.NoError(t, err)
	assert.True(t, vmGone(t, r))
}

// A Create recorded not performed, whose host does not confirm that now.
func TestForceDelete_NotPerformedMissedPoll(t *testing.T) {
	stub := runningStub(contracts.OperationKindCreate)
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedClean, IsCompleted: true}, nil
	}
	world := func(t *testing.T) (*VirtualMachineReconciler, ctrl.Request) {
		stub.signed = nil
		r, req := identityFixture(t, stub)
		reconcileN(t, r, req, 1)
		hostAnswers(t, r)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		stub.signed.unsigned = true
		waits(t, r, req)
		return r, req
	}
	t.Run("confirmed", func(t *testing.T) {
		r, req := world(t)
		rec := record.NewFakeRecorder(10)
		r.Recorder = rec
		stub.signed.unsigned = false
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
		assert.Zero(t, countPrefixed(eventsOf(rec.Events), "Warning "+eventReasonVMLeftOnHypervisor), "nothing is left")
	})
	t.Run("never confirmed", func(t *testing.T) {
		r, req := world(t)
		waitsUntil(t, r, req, ForceReleaseDeleteAfter)
	})
}

// A Delete recorded Succeeded, whose host does not confirm it now.
func TestForceDelete_SucceededDeleteNotConfirmed(t *testing.T) {
	r, stub, req := deletingWorld(t, contracts.OperationKindDelete)
	stub.onTask = nil
	r.operationCrashHook = func(_ context.Context, p operationCrashPoint) bool { return p == crashAfterTerminal }
	setClock(r, 15*time.Minute)
	_, err := r.Reconcile(context.Background(), req)
	require.ErrorIs(t, err, errOperationCrashed)
	r.operationCrashHook = nil
	stub.signed.unsigned = true
	waits(t, r, req)
	// From its end, not from the deletion.
	waitsUntil(t, r, req, 15*time.Minute+ForceReleaseDeleteAfter)
}

// secretsUnreadable is a client.Reader that cannot read Secrets.
type secretsUnreadable struct{ client.Reader }

func (s secretsUnreadable) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		return errors.New("the API server is unreachable")
	}
	return s.Reader.Get(ctx, key, obj, opts...)
}

// The stored request of a Delete recorded Succeeded cannot be read: the wait
// for its confirmation keeps its bound.
func TestForceDelete_SucceededDeleteRequestNotReadable(t *testing.T) {
	r, stub, req := deletingWorld(t, contracts.OperationKindDelete)
	stub.onTask = nil
	r.operationCrashHook = func(_ context.Context, p operationCrashPoint) bool { return p == crashAfterTerminal }
	_, err := r.Reconcile(context.Background(), req)
	require.ErrorIs(t, err, errOperationCrashed)
	r.operationCrashHook = nil
	r.APIReader = secretsUnreadable{r.Client}
	waitsUntil(t, r, req, ForceReleaseDeleteAfter)
}

// A Delete an approved operation_release ended at its host is followed by a
// new one under a force-delete too: the host takes it, so the VM is not given
// up. A Delete that ended dirty for any other reason releases the VM.
func TestForceDelete_ReleasedDeleteIsSentAgain(t *testing.T) {
	for reason, again := range map[string]bool{outcomeOperationRelease: true, "effect_error": false} {
		t.Run(reason, func(t *testing.T) {
			r, stub, req := deletingWorld(t, contracts.OperationKindDelete)
			rec := record.NewFakeRecorder(20)
			r.Recorder = rec
			first := findAttempt(idVM(t, r), contracts.OperationKindDelete)
			stub.onTask = func(string) (contracts.TaskStatus, error) {
				return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedDirty, IsCompleted: true, OutcomeReason: reason}, nil
			}
			reconcileN(t, r, req, 1)
			if !again {
				require.True(t, vmGone(t, r))
				assert.Equal(t, 1, countPrefixed(eventsOf(rec.Events), "Warning "+eventReasonVMLeftOnHypervisor))
				assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete))
				return
			}
			require.False(t, vmGone(t, r))
			// The hold is not one that releases at once, which would say no
			// time.
			assert.Contains(t, readyMsg(idVM(t, r)), "it is honoured at ")
			stub.onTask = func(string) (contracts.TaskStatus, error) {
				return contracts.TaskStatus{Outcome: contracts.TaskOutcomeRunning}, nil
			}
			reconcileN(t, r, req, 1)
			require.Equal(t, 2, countKind(stub, contracts.OperationKindDelete), "a new Delete is sent")
			second := inFlightAttempt(idVM(t, r))
			require.NotNil(t, second)
			assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptKindDelete, second.Kind)
			assert.NotEqual(t, first.OpID, second.OpID)
			stub.onTask = nil // it succeeds
			reconcileN(t, r, req, 1)
			assert.True(t, vmGone(t, r))
			assert.Zero(t, countPrefixed(eventsOf(rec.Events), "Warning "+eventReasonVMLeftOnHypervisor), "released with its Delete")
		})
	}
}

// Each answer of the host that settles the operation releases the VM in the
// reconcile that gets it, however new the process and the force-delete are.
func TestForceDelete_SignedEvidenceReleasesAtOnce(t *testing.T) {
	states := map[string]func(a *providerv1.OperationAnswer){
		"outcome unknown": func(a *providerv1.OperationAnswer) {
			a.State = providerv1.OperationRecordState_OPERATION_RECORD_STATE_OUTCOME_UNKNOWN
		},
		"unknown to the agent": func(a *providerv1.OperationAnswer) {
			*a = providerv1.OperationAnswer{Context: a.Context, OpId: a.OpId, OpEnrolmentId: a.OpEnrolmentId, //nolint:govet // a fresh answer of the stub
				State: providerv1.OperationRecordState_OPERATION_RECORD_STATE_UNKNOWN_TO_AGENT}
		},
		"quarantined agent": func(a *providerv1.OperationAnswer) {
			a.Context.AgentState, a.Context.StateReason = providerv1.AgentState_AGENT_STATE_QUARANTINED, "rolled_back"
		},
	}
	for name, edit := range states {
		for _, kind := range bothKinds {
			t.Run(name+"/"+string(kind), func(t *testing.T) {
				r, stub, req := deletingWorld(t, kind)
				r = newProcessOf(r)
				stub.signed.editAnswer = edit
				reconcileN(t, r, req, 1)
				assert.True(t, vmGone(t, r))
			})
		}
	}
	t.Run("a Delete that ended dirty", func(t *testing.T) {
		r, stub, req := deletingWorld(t, contracts.OperationKindDelete)
		stub.onTask = func(string) (contracts.TaskStatus, error) {
			return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedDirty, IsCompleted: true}, nil
		}
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
	})
	t.Run("a Create retired under an earlier enrolment", func(t *testing.T) {
		r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
		old := stub.signed.host
		h := newTestHost(t, providerOf(t, r), gateHost, bytes.Repeat([]byte{0x44}, 16), old.trust.Enrolment.Epoch)
		h.trust.Predecessors = [][]byte{old.trust.Enrolment.EnrolmentID}
		r.HostAnswers.Trust = &staticTrust{hosts: map[string]*testHost{gateHost: h}}
		stub.signed.host, stub.signed.predecessors = h, [][]byte{old.trust.Enrolment.EnrolmentID}
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r), "running")
		stub.onTask = func(string) (contracts.TaskStatus, error) {
			return contracts.TaskStatus{Outcome: contracts.TaskOutcomeRetired, IsCompleted: true}, nil
		}
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
	})
	t.Run("a status without the Create", func(t *testing.T) {
		stub := newIdentityStub()
		r, req := createdIdentityVM(t, stub)
		vm := idVM(t, r)
		vm.Status.OperationAttempts = nil
		require.NoError(t, r.Status().Update(context.Background(), vm))
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
	})
	t.Run("a state this manager does not know", func(t *testing.T) {
		r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
		stub.signed.editAnswer = func(a *providerv1.OperationAnswer) { a.State = 99 }
		waits(t, r, req)
	})
}

// An error of a reconcile, too, leaves the time of the release in the
// condition.
func TestForceDelete_ErrorSaysWhenItIsHonoured(t *testing.T) {
	stub := runningStub(contracts.OperationKindDelete)
	r, req := createdIdentityVM(t, stub)
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 1)
	setForce(t, r)
	stub.onTask = nil
	r.operationCrashHook = func(_ context.Context, p operationCrashPoint) bool { return p == crashAfterReply }
	_, err := r.Reconcile(context.Background(), req)
	require.ErrorIs(t, err, errOperationCrashed)
	assert.Contains(t, readyMsg(idVM(t, r)), "it is honoured at ")
}

// A Delete that cannot be built waits as one that cannot be sent.
func TestForceDelete_DeleteNotBuilt(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	hostAnswers(t, r)
	stub.buildErr = errors.New("no")
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	waits(t, r, req)
	waitsUntil(t, r, req, ForceReleaseDeleteAfter)
}

// A running operation is superseded only on a host that is not in fencing
// mode, where no term could lose it.
func TestSupersedeNow(t *testing.T) {
	r, _, _ := deletingWorld(t, contracts.OperationKindDelete)
	a := findAttempt(idVM(t, r), contracts.OperationKindDelete)
	ia := identityAttempt{providerCR: providerOf(t, r)}
	may := func(running bool) bool {
		return r.supersedeNow(withForceHold(context.Background(), &forceHold{r: r, running: running}), ia, a)
	}
	assert.True(t, may(false))
	assert.True(t, may(true))
	fence := func(st func(*hostFencingState)) {
		trust, ok := r.HostAnswers.Trust.(*staticTrust)
		require.True(t, ok)
		h := trust.hosts[gateHost]
		h.trust.FencingMode = true
		r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(ia.providerCR.UID): {Counter: 7, Holder: fid(7)}}}
		r.HostAnswers.updateFencing(ia.providerCR, gateHost, func(s *hostFencingState) {
			s.scopeTo(h.trust.Enrolment.EnrolmentID)
			st(s)
		})
	}
	fence(func(*hostFencingState) {})
	assert.False(t, may(false), "the term is not activated")
	fence(func(s *hostFencingState) { s.activated, s.complete = operation.Epoch{Counter: 7, Holder: fid(7)}, true })
	assert.True(t, may(false))
	assert.False(t, may(true), "the host still holds it")
}

// A force-delete set on an old plain deletion whose Delete was never sent: the
// Delete gets its whole bound from then, unless the host is long silent.
func TestForceDelete_LateForceGivesTheDeleteItsChance(t *testing.T) {
	const late = time.Hour
	world := func(t *testing.T) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
		stub := newIdentityStub()
		r, req := createdIdentityVM(t, stub)
		hostAnswers(t, r)
		r.HostAnswers.Now = func() time.Time { return time.Now().Add(late + time.Hour) } // no answer is recent enough
		markDeleted(t, r, nil)
		reconcileN(t, r, req, 1)
		setClock(r, late)
		reconcileN(t, r, req, 1)
		setForce(t, r)
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r))
		require.Zero(t, countKind(stub, contracts.OperationKindDelete))
		return r, stub, req
	}
	t.Run("the Delete can be sent", func(t *testing.T) {
		r, stub, req := world(t)
		r.HostAnswers.Now, r.clock = nil, nil
		reconcileN(t, r, req, 2)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete))
		assert.True(t, vmGone(t, r))
	})
	t.Run("it never can", func(t *testing.T) {
		r, _, req := world(t)
		waitsUntil(t, r, req, late+ForceReleaseDeleteAfter)
	})
	t.Run("the Provider was unavailable until then", func(t *testing.T) {
		stub := newIdentityStub()
		r, req := createdIdentityVM(t, stub)
		hostAnswers(t, r)
		r.HostAnswers.Now = func() time.Time { return time.Now().Add(late + time.Hour) }
		back := r.RemoteResolver
		r.RemoteResolver = &stubResolver{err: errors.New("connection refused")}
		markDeleted(t, r, nil)
		reconcileN(t, r, req, 1)
		setClock(r, late)
		r.RemoteResolver = back
		setForce(t, r)
		reconcileN(t, r, req, 1)
		waitsUntil(t, r, req, late+ForceReleaseDeleteAfter)
	})
	t.Run("the host is long silent", func(t *testing.T) {
		r, _, req := world(t)
		hostSilent(t, r, time.Now().Add(-time.Hour))
		waitsUntil(t, r, req, late+forceWatch)
	})
}

// The Provider is gone, or no longer granted: that may pass.
func TestForceDelete_ProviderGoneWaits(t *testing.T) {
	r, _, req := deletingWorld(t, contracts.OperationKindCreate)
	require.NoError(t, r.Delete(context.Background(), providerOf(t, r)))
	waits(t, r, req)
	waitsUntil(t, r, req, ForceReleaseCap)
}

// What makes a host silent for good, and what does not: only a Host that is
// revoked, or being deleted with its enrolment gone, releases at once.
func TestForceDelete_HostGoneForGood(t *testing.T) {
	for name, tc := range map[string]struct {
		revoked, deleting bool
		trust             HostTrustSource
		gone              bool
	}{
		"revoked":                              {revoked: true, trust: &staticTrust{}, gone: true},
		"deleting, enrolment gone":             {deleting: true, trust: &staticTrust{}, gone: true},
		"deleting, enrolment not readable":     {deleting: true, trust: unreadableTrust{}},
		"not deleting, enrolment gone":         {trust: &staticTrust{}},
		"not deleting, enrolment not readable": {trust: unreadableTrust{}},
	} {
		for _, sent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/delete sent %v", name, sent), func(t *testing.T) {
				stub := runningStub(contracts.OperationKindDelete)
				r, req := createdIdentityVM(t, stub)
				hostAnswers(t, r)
				if sent {
					markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
					reconcileN(t, r, req, 1)
				}
				h := getGateHost(t, r)
				h.Finalizers, h.Spec.Revoked = []string{infravirtrigaudiov1beta1.HostInUseFinalizer}, tc.revoked
				require.NoError(t, r.Update(context.Background(), h))
				if tc.deleting {
					require.NoError(t, r.Delete(context.Background(), h))
				}
				r.HostAnswers.Trust = tc.trust
				if !sent {
					markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
				}
				if tc.gone {
					reconcileN(t, r, req, 1)
					assert.True(t, vmGone(t, r))
					return
				}
				waits(t, r, req)
				waitsUntil(t, r, req, ForceReleaseDeleteAfter)
			})
		}
	}
}

// Only a component reported unhealthy shortens the wait for a Create.
func TestForceDelete_OtherComponentReasonsDoNotShorten(t *testing.T) {
	r, _, req := deletingWorld(t, contracts.OperationKindCreate)
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		hostCond(h, infravirtrigaudiov1beta1.HostConditionComponentsReady, metav1.ConditionFalse,
			infravirtrigaudiov1beta1.HostReasonComponentsDigestNotAllowListed)
	})
	setClock(r, time.Hour)
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	waitsUntil(t, r, req, ForceReleaseCap)
}

// A host that answers NO_RECORD right after every delivery says nothing: each
// delivery may still arrive.
func TestForceDelete_NoRecordRightAfterADelivery(t *testing.T) {
	r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
	accept := stub.onSend
	stub.onSend = func(p contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		_, _ = accept(p)
		return contracts.OperationAnswer{}, errors.New("lost")
	}
	forget(stub)
	for i := range 40 {
		setClock(r, time.Duration(i)*time.Minute)
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r), "after %d minutes", i)
	}
	a := findAttempt(idVM(t, r), contracts.OperationKindCreate)
	assert.Zero(t, r.attemptAnswers.of(a.OpID).noRecordSince)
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
// counts as silent from its deletion, while it is not known that its enrolment
// is gone. With an unavailable Provider and a host in fencing mode, nothing else
// would ever end the wait. So does a Host that no longer exists.
func TestForceDelete_HostBeingDeleted(t *testing.T) {
	for _, gone := range []bool{false, true} {
		r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
		h := getGateHost(t, r)
		if !gone {
			h.Finalizers = []string{infravirtrigaudiov1beta1.HostInUseFinalizer}
			require.NoError(t, r.Update(context.Background(), h))
		}
		r.HostAnswers.Fencing = &fakeFencingAuthority{}
		r.HostAnswers.Trust = unreadableTrust{}
		if gone {
			r.HostAnswers.Trust = &staticTrust{} // its enrolment is removed
		}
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
