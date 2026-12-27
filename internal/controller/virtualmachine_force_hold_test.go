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
	"slices"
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

// deletingWorld is a VM being force-deleted whose operation of kind (a Create
// or its Delete) the host runs without an end.
func deletingWorld(t *testing.T, kind contracts.OperationKind) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
	t.Helper()
	stub := runningStub(kind)
	var r *VirtualMachineReconciler
	var req ctrl.Request
	if kind == contracts.OperationKindCreate {
		r, req = identityFixture(t, stub)
		reconcileN(t, r, req, 1)
	} else {
		r, req = createdIdentityVM(t, stub)
	}
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		hostCond(h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	})
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	require.NotNil(t, findAttempt(idVM(t, r), kind))
	return r, stub, req
}

// hostSilent makes the Host report since at that no answer of it verifies.
func hostSilent(t *testing.T, r *VirtualMachineReconciler, at time.Time) {
	t.Helper()
	setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
		hostCond(h, HostConditionAgentAnswer, metav1.ConditionUnknown, reasonHostAnswerStale)
		for i := range h.Status.Conditions {
			if h.Status.Conditions[i].Type == HostConditionAgentAnswer {
				h.Status.Conditions[i].LastTransitionTime = metav1.NewTime(at)
			}
		}
	})
}

var bothKinds = []contracts.OperationKind{contracts.OperationKindDelete, contracts.OperationKindCreate}

// One poll, or many, whose answer cannot be used do not release a VM whose
// attempt was delivered. The Ready condition does not change with them: it
// keeps the reason and the release time, and an unchanged wait writes nothing.
func TestForceDelete_MissedAnswersDoNotRelease(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(string(kind), func(t *testing.T) {
			r, stub, req := deletingWorld(t, kind)
			bound := ForceReleaseDeleteAfter
			if kind == contracts.OperationKindCreate {
				bound = ForceReleaseCap
			}
			a := findAttempt(idVM(t, r), kind)
			at := a.LastTransitionTime.Add(bound).UTC().Format(time.RFC3339)
			setClock(r, 11*time.Minute)
			reconcileN(t, r, req, 1)
			answered := idVM(t, r)
			require.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(answered))
			require.Contains(t, readyMsg(answered), "honoured at "+at)

			stub.signed.unsigned = true
			reconcileN(t, r, req, 1)
			require.False(t, vmGone(t, r), "one missed answer")
			reconcileN(t, r, req, 5)
			require.False(t, vmGone(t, r), "repeated missed answers")
			missed := idVM(t, r)
			assert.Equal(t, answered.ResourceVersion, missed.ResourceVersion, "no status is written, so nothing flaps")

			stub.signed.unsigned = false
			reconcileN(t, r, req, 1)
			assert.Equal(t, answered.ResourceVersion, idVM(t, r).ResourceVersion)

			// Missed answers never lengthen the wait either.
			stub.signed.unsigned = true
			setClock(r, bound-time.Minute)
			reconcileN(t, r, req, 1)
			require.False(t, vmGone(t, r))
			setClock(r, bound+time.Second)
			reconcileN(t, r, req, 1)
			assert.True(t, vmGone(t, r))
		})
	}
}

// What the condition says of an attempt that has not ended is what its marker
// records: only an Accepted one was accepted by its host. It does not change
// with an answer of the host, or a missed one.
func TestForceDelete_SaysWhetherTheHostAccepted(t *testing.T) {
	const sent, accepted = infravirtrigaudiov1beta1.OperationAttemptPhaseSent, infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted
	for phase, want := range map[infravirtrigaudiov1beta1.OperationAttemptPhase]string{
		sent:     "; no receipt of its host is recorded, and its host has not reported its end",
		accepted: " and accepted by its host, which has not reported its end",
	} {
		t.Run(string(phase), func(t *testing.T) {
			r, stub, req := deletingWorld(t, contracts.OperationKindDelete)
			vm := idVM(t, r)
			i := slices.IndexFunc(vm.Status.OperationAttempts, func(a infravirtrigaudiov1beta1.OperationAttempt) bool {
				return a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindDelete
			})
			require.GreaterOrEqual(t, i, 0)
			vm.Status.OperationAttempts[i].Phase = phase
			at := vm.Status.OperationAttempts[i].LastTransitionTime.UTC().Format(time.RFC3339)
			require.NoError(t, r.Status().Update(context.Background(), vm))
			setClock(r, 11*time.Minute)
			stub.signed.unsigned = true
			reconcileN(t, r, req, 1)
			missed := idVM(t, r)
			require.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(missed))
			assert.Contains(t, readyMsg(missed), "Delete attempt 1 was sent at "+at+want)
			assert.NotContains(t, readyMsg(missed), "delivered")
			stub.signed.unsigned = false
			reconcileN(t, r, req, 1)
			assert.Equal(t, missed.ResourceVersion, idVM(t, r).ResourceVersion)
		})
	}
	a := &infravirtrigaudiov1beta1.OperationAttempt{Kind: infravirtrigaudiov1beta1.OperationAttemptKindDelete, Attempt: 1,
		Phase: infravirtrigaudiov1beta1.OperationAttemptPhasePrepared}
	assert.Contains(t, unendedMessage(a), "whether it was sent is not recorded")
}

// A host that is really gone: the Host has reported for
// ForceReleaseHostGoneAfter that no answer of it verifies. A Delete is
// released at its own bound, which is no later; a Create long before its cap.
func TestForceDelete_DeadHostReachesItsBound(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(string(kind), func(t *testing.T) {
			r, stub, req := deletingWorld(t, kind)
			stub.signed.unsigned = true
			sent := findAttempt(idVM(t, r), kind).LastTransitionTime.Time
			silentAfter := time.Hour
			if kind == contracts.OperationKindDelete {
				silentAfter = 0
			}
			hostSilent(t, r, sent.Add(silentAfter))
			end := silentAfter + ForceReleaseHostGoneAfter
			setClock(r, end-3*time.Minute)
			reconcileN(t, r, req, 1)
			require.False(t, vmGone(t, r))
			msg := readyMsg(idVM(t, r))
			since := sent.Add(silentAfter)
			if last := r.attemptAnswers.of(findAttempt(idVM(t, r), kind).OpID).at; last.After(since) {
				since = last // it answered a poll since
			}
			assert.Contains(t, msg, "No answer of its host verifies since "+since.UTC().Format(time.RFC3339))
			assert.Contains(t, msg, "honoured at "+sent.Add(end).UTC().Format(time.RFC3339)+", unless")
			setClock(r, end+2*time.Second)
			reconcileN(t, r, req, 1)
			assert.True(t, vmGone(t, r))
		})
	}
}

// newProcessOf is r as a new manager process has it: the cluster's objects and
// nothing of what r held in memory.
func newProcessOf(r *VirtualMachineReconciler) *VirtualMachineReconciler {
	n := &VirtualMachineReconciler{Client: r.Client, Scheme: r.Scheme, RemoteResolver: r.RemoteResolver, APIReader: r.APIReader,
		Recorder: r.Recorder, OperationIntentAuth: r.OperationIntentAuth, clock: r.clock}
	n.HostAnswers = &HostAnswers{Trust: r.HostAnswers.Trust, Fencing: r.HostAnswers.Fencing}
	return n
}

// A manager restart in the middle of the wait does not move the release: the
// time is read from the delivery and the Host. A Create of a host that was
// silent before the manager went down is not released by the first reconcile
// after it: the Host's condition may be out of date, and is given one answer
// lifetime to be corrected.
func TestForceDelete_ManagerRestart(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		r, stub, req := deletingWorld(t, contracts.OperationKindDelete)
		setClock(r, 11*time.Minute)
		reconcileN(t, r, req, 1)
		before := readyMsg(idVM(t, r))
		stub.signed.unsigned = true
		r = newProcessOf(r)
		reconcileN(t, r, req, 2)
		require.False(t, vmGone(t, r))
		assert.Equal(t, before, readyMsg(idVM(t, r)), "the same time is announced")
		setClock(r, ForceReleaseDeleteAfter+time.Second)
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
	})
	t.Run("create, a silence nobody confirmed", func(t *testing.T) {
		r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
		stub.signed.unsigned = true
		sent := findAttempt(idVM(t, r), contracts.OperationKindCreate).LastTransitionTime.Time
		hostSilent(t, r, sent)
		setClock(r, 2*time.Hour)
		r = newProcessOf(r)
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r))
		// The host answers again: it was never gone.
		setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) {
			hostCond(h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
		})
		setClock(r, 2*time.Hour+10*time.Minute)
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r))
		// Silent for good.
		hostSilent(t, r, sent.Add(3*time.Hour))
		setClock(r, 3*time.Hour+ForceReleaseHostGoneAfter+2*time.Second)
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
	})
}

// Orphan-on-delete stays immediate through missed answers.
func TestForceDelete_OrphanIsImmediateThroughMissedAnswers(t *testing.T) {
	r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
	stub.signed.unsigned = true
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	vm := idVM(t, r)
	vm.Annotations[infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation] = "true"
	require.NoError(t, r.Update(context.Background(), vm))
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r))
}

// The Provider's connection fails, or its capabilities cannot be read, while
// the host runs a Create: neither says anything about the host.
func TestForceDelete_ProviderOutageDoesNotRelease(t *testing.T) {
	for name, fail := range map[string]func(r *VirtualMachineReconciler, stub *identityStub){
		"no client": func(r *VirtualMachineReconciler, _ *identityStub) {
			r.RemoteResolver = &stubResolver{err: errors.New("connection refused")}
		},
		"no capabilities": func(_ *VirtualMachineReconciler, stub *identityStub) { stub.capsErr = errors.New("connection reset") },
	} {
		t.Run(name, func(t *testing.T) {
			r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
			sent := findAttempt(idVM(t, r), contracts.OperationKindCreate).LastTransitionTime.Time
			fail(r, stub)
			reconcileN(t, r, req, 3)
			require.False(t, vmGone(t, r))
			vm := idVM(t, r)
			assert.Contains(t, readyMsg(vm), "honoured at "+sent.Add(ForceReleaseCap).UTC().Format(time.RFC3339))
			reconcileN(t, r, req, 2)
			assert.Equal(t, vm.ResourceVersion, idVM(t, r).ResourceVersion)
			hostSilent(t, r, sent)
			setClock(r, ForceReleaseHostGoneAfter-3*time.Minute)
			reconcileN(t, r, req, 1)
			require.False(t, vmGone(t, r))
			setClock(r, ForceReleaseHostGoneAfter+2*time.Second)
			reconcileN(t, r, req, 1)
			assert.True(t, vmGone(t, r))
		})
	}
}

// A VM that runs on its host and whose Delete cannot be sent now is not
// released before the Delete had its chance.
func TestForceDelete_DeleteNotSentYet(t *testing.T) {
	world := func(t *testing.T) (*VirtualMachineReconciler, *identityStub, ctrl.Request) {
		stub := newIdentityStub()
		r, req := createdIdentityVM(t, stub)
		// The host's last verified answer is too old to sign a Delete for.
		r.HostAnswers.Now = func() time.Time { return time.Now().Add(hostAnswerTTL + time.Minute) }
		setClock(r, hostAnswerTTL+time.Minute)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r))
		require.Nil(t, findAttempt(idVM(t, r), contracts.OperationKindDelete), "nothing was sent")
		require.Equal(t, k8s.ReasonOperationHostAnswerUnavailable, readyReason(idVM(t, r)))
		assert.Contains(t, readyMsg(idVM(t, r)), forceDeleteAnnotation+"=true is set; it is honoured at ")
		return r, stub, req
	}
	t.Run("sent once it can be", func(t *testing.T) {
		r, stub, req := world(t)
		r.clock, r.HostAnswers.Now = nil, nil
		reconcileN(t, r, req, 2)
		assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete))
		assert.True(t, vmGone(t, r))
	})
	t.Run("never", func(t *testing.T) {
		r, stub, req := world(t)
		setClock(r, ForceReleaseDeleteAfter+time.Minute)
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r))
		assert.Zero(t, countKind(stub, contracts.OperationKindDelete))
	})
	t.Run("host long silent", func(t *testing.T) {
		r, _, req := world(t)
		// However long the host was silent before the deletion, the VM gets
		// the whole bound from it.
		hostSilent(t, r, time.Now().Add(-24*time.Hour))
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r))
		waitsUntil(t, r, req, ForceReleaseHostGoneAfter)
	})
}

// A power operation in the way of the Delete never makes a force-delete
// release the VM without its Delete: one whose outcome its host cannot tell is
// superseded, one that ended lets it go.
func TestForceDelete_PowerOperationLetsTheDeleteGo(t *testing.T) {
	for name, end := range map[string]func(stub *identityStub){
		"missed answer": func(stub *identityStub) { stub.signed.unsigned = true },
		"outcome unknown": func(stub *identityStub) {
			stub.onTask = func(string) (contracts.TaskStatus, error) {
				return contracts.TaskStatus{Outcome: contracts.TaskOutcomeUnknown, IsCompleted: true}, nil
			}
		},
		"not performed": func(stub *identityStub) {
			stub.onTask = func(string) (contracts.TaskStatus, error) {
				return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedClean, IsCompleted: true}, nil
			}
		},
		"failed dirty": func(stub *identityStub) {
			stub.onTask = func(string) (contracts.TaskStatus, error) {
				return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedDirty, IsCompleted: true}, nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub := runningStub(contracts.OperationKindPowerOff)
			r, req := createdIdentityVM(t, stub)
			stub.describeResp.PowerState = "On"
			reconcileN(t, r, req, 2)
			require.NotNil(t, findAttempt(idVM(t, r), contracts.OperationKindPowerOff))
			markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
			end(stub)
			reconcileN(t, r, req, 1)
			require.False(t, vmGone(t, r))
			if stub.signed.unsigned {
				// Not superseded: its host may still run it, and refuses the
				// Delete meanwhile.
				require.NotNil(t, inFlightAttempt(idVM(t, r)))
				stub.signed.unsigned, stub.onTask = false, nil
			}
			reconcileN(t, r, req, 2)
			assert.Equal(t, 1, countKind(stub, contracts.OperationKindDelete), "the signed Delete is sent")
			assert.True(t, vmGone(t, r))
		})
	}
}

// A Delete its host did not perform is tried again under a force-delete, until
// the bound counted from the deletion: the attempts do not restart it.
func TestForceDelete_DeleteNotPerformedIsTriedAgain(t *testing.T) {
	stub := newIdentityStub()
	r, req := createdIdentityVM(t, stub)
	stub.onSend = func(contracts.PreparedOperation) (contracts.OperationAnswer, error) {
		return contracts.OperationAnswer{TaskRef: "del-task"}, nil
	}
	stub.onTask = func(string) (contracts.TaskStatus, error) {
		return contracts.TaskStatus{Outcome: contracts.TaskOutcomeFailedClean, IsCompleted: true}, nil
	}
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r), "one refusal does not leave the VM on its host")
	assert.Contains(t, readyMsg(idVM(t, r)), "it is honoured at ")
	reconcileN(t, r, req, 2)
	require.False(t, vmGone(t, r))
	assert.Contains(t, readyMsg(idVM(t, r)), "it is honoured at ")
	setClock(r, ForceReleaseDeleteAfter+time.Minute)
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r))
}
