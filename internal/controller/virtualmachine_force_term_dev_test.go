//go:build virtrigaud_dev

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
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity/hostidentitytest"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// enterFencingMode gives h a fencing-mode record of the same enrolment, so its
// answers verify under it.
func enterFencingMode(t *testing.T, h *testHost) {
	t.Helper()
	ca := hostidentitytest.NewCA(t)
	uris := hostidentity.RequestURIs(h.trust.HostURI, hostidentity.Record{EnrolmentID: h.trust.Enrolment.EnrolmentID,
		ProviderUID: h.providerUID, InstallID: h.trust.InstallID, Mode: hostidentity.ModeFencing, FenceFloor: 1})
	csr := hostidentitytest.NewCSR(t, h.key, hostidentitytest.CSROptions{URIs: uris})
	block, _ := pem.Decode(ca.Issue(t, csr, hostidentitytest.IssueOptions{URIs: uris}))
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cert, h.trust.Anchors, h.trust.FencingMode, h.trust.FenceFloor = block.Bytes, pool, true, 1
}

// A new manager term under host-scoped fencing starts with a force-delete
// already set and a delivery older than its bound; the host still runs the
// Delete and its answers verify. The VM is released only once the term has
// taken the Delete over (activated, then adopted): before, the release would
// stop the Delete at the host for good. Until then the VM says why.
func TestIdentityDelete_ForceWaitsForTheTermToTakeOver(t *testing.T) {
	stub := runningStub(contracts.OperationKindDelete)
	r, req := createdIdentityVM(t, stub)
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	d := findAttempt(idVM(t, r), contracts.OperationKindDelete)
	require.NotNil(t, d)
	host := stub.signed.host
	enterFencingMode(t, host)
	providerCR := providerOf(t, r)
	term := operation.Epoch{Counter: 7, Holder: fid(7)}
	r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(providerCR.UID): term}}
	setClock(r, 2*ForceReleaseDeleteAfter)

	waits := func(why string) {
		t.Helper()
		reconcileN(t, r, req, 2)
		require.False(t, vmGone(t, r))
		vm := idVM(t, r)
		assert.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(vm))
		assert.Contains(t, readyMsg(vm), "is not honoured yet: "+why)
	}
	waits("its host has not activated this manager's term yet")

	set := func(f func(st *hostFencingState)) {
		r.HostAnswers.updateFencing(providerCR, host.hostID, func(st *hostFencingState) {
			st.scopeTo(host.trust.Enrolment.EnrolmentID)
			st.activated, st.complete = term, true
			f(st)
		})
	}
	set(func(st *hostFencingState) { st.sent = map[string]bool{d.OpID: true} })
	waits("this manager's term has not taken over the operation at its host yet")
	set(func(st *hostFencingState) { st.sent, st.orphans = nil, map[string][]string{"uid-vm-id": {d.OpID}} })
	waits("its host refused to hand the operation over to this manager's term")

	set(func(st *hostFencingState) { st.orphans = nil })
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r), "taken over: the force-delete is honoured, its bound long past")
}

// Once the term has taken the Delete over, a poll without a usable answer
// releases the VM no more than before: the wait ends at the Delete's bound,
// counted from its delivery and not from the takeover.
func TestIdentityDelete_MissedAnswerAfterTheTakeoverDoesNotRelease(t *testing.T) {
	stub := runningStub(contracts.OperationKindDelete)
	r, req := createdIdentityVM(t, stub)
	markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
	reconcileN(t, r, req, 1)
	d := findAttempt(idVM(t, r), contracts.OperationKindDelete)
	require.NotNil(t, d)
	host := stub.signed.host
	enterFencingMode(t, host)
	providerCR := providerOf(t, r)
	term := operation.Epoch{Counter: 7, Holder: fid(7)}
	r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(providerCR.UID): term}}
	r.HostAnswers.updateFencing(providerCR, host.hostID, func(st *hostFencingState) {
		st.scopeTo(host.trust.Enrolment.EnrolmentID)
		st.activated, st.complete = term, true
	})
	setClock(r, 217*time.Second)
	reconcileN(t, r, req, 1)
	answered := idVM(t, r)
	require.Contains(t, readyMsg(answered), "honoured at "+d.LastTransitionTime.Add(ForceReleaseDeleteAfter).UTC().Format(time.RFC3339))

	stub.signed.unsigned = true
	reconcileN(t, r, req, 3)
	require.False(t, vmGone(t, r))
	assert.Equal(t, answered.ResourceVersion, idVM(t, r).ResourceVersion)
	setClock(r, ForceReleaseDeleteAfter+time.Second)
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r))
}

// A new manager term starts with a force-delete already set and an old
// delivery, and cannot use the host's answers yet. While the Host reports
// that its agent answers, the VM is kept, and says why. A host that does not
// answer never lets the term take over: the VM is released once that has
// lasted ForceReleaseHostGoneAfter. Orphan-on-delete never waits.
func TestIdentityDelete_ForceWaitsForTheTermWhileHeld(t *testing.T) {
	world := func(t *testing.T, answers metav1.ConditionStatus) (*VirtualMachineReconciler, ctrl.Request) {
		stub := runningStub(contracts.OperationKindDelete)
		r, req := createdIdentityVM(t, stub)
		markDeleted(t, r, map[string]string{forceDeleteAnnotation: "true"})
		reconcileN(t, r, req, 1)
		setHostConditions(t, r, func(h *infravirtrigaudiov1beta1.Host) { hostCond(h, HostConditionAgentAnswer, answers, "Test") })
		r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{}}
		// The host is in fencing mode; the fixture's answers do not verify
		// under that, as the answers of a session not adopted yet.
		stub.signed.host.trust.FencingMode = true
		setClock(r, 2*ForceReleaseDeleteAfter)
		return r, req
	}
	t.Run("the host answers", func(t *testing.T) {
		r, req := world(t, metav1.ConditionTrue)
		reconcileN(t, r, req, 2)
		require.False(t, vmGone(t, r))
		vm := idVM(t, r)
		assert.Contains(t, readyMsg(vm), "is not honoured yet: its host has not activated this manager's term yet")
		vm.Annotations[infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation] = "true"
		require.NoError(t, r.Update(context.Background(), vm))
		reconcileN(t, r, req, 1)
		assert.True(t, vmGone(t, r), "orphan-on-delete never waits")
	})
	t.Run("the host does not answer", func(t *testing.T) {
		r, req := world(t, metav1.ConditionUnknown)
		silent := time.Now().Add(2 * ForceReleaseDeleteAfter)
		hostSilent(t, r, silent)
		reconcileN(t, r, req, 1)
		require.False(t, vmGone(t, r), "however old the Delete is, the silence counts")
		assert.Contains(t, readyMsg(idVM(t, r)), "No answer of its host verifies since "+silent.UTC().Format(time.RFC3339))
		waitsUntil(t, r, req, 2*ForceReleaseDeleteAfter+ForceReleaseHostGoneAfter)
	})
}

// A new manager term under host-scoped fencing finds a power operation its
// host still runs, on a VM being deleted. Its first poll has no usable answer.
// The operation is not superseded before the term adopts it (it would stay at
// the host for good, which then refuses every Delete), with or without a
// force-delete; once the term covers it, it is, and the Delete is sent.
func TestIdentityDelete_PowerOperationIsNotSupersededBeforeTheTakeover(t *testing.T) {
	for name, annotations := range map[string]map[string]string{"plain": nil, "force": {forceDeleteAnnotation: "true"}} {
		t.Run(name, func(t *testing.T) {
			stub := runningStub(contracts.OperationKindPowerOff)
			r, req := createdIdentityVM(t, stub)
			stub.describeResp.PowerState = "On"
			reconcileN(t, r, req, 2)
			a := findAttempt(idVM(t, r), contracts.OperationKindPowerOff)
			require.NotNil(t, a)
			require.True(t, attemptDelivered(a.Phase))
			markDeleted(t, r, annotations)
			hostAnswers(t, r)
			host := stub.signed.host
			enterFencingMode(t, host)
			providerCR := providerOf(t, r)
			term := operation.Epoch{Counter: 7, Holder: fid(7)}
			r = newProcessOf(r)
			r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(providerCR.UID): term}}
			r.HostAnswers.VMs = r.Client
			open := func(why string) {
				t.Helper()
				reconcileN(t, r, req, 1)
				require.False(t, vmGone(t, r))
				version := idVM(t, r).ResourceVersion
				reconcileN(t, r, req, 1)
				require.False(t, vmGone(t, r))
				assert.Equal(t, version, idVM(t, r).ResourceVersion, "an unchanged wait writes nothing %s", why)
				if r.termOf(context.Background(), providerCR, a).wait != "" {
					// With and without a force-delete the VM says why it
					// waits and what else releases it.
					msg := readyMsg(idVM(t, r))
					assert.Contains(t, msg, "this manager's term", why)
					assert.NotContains(t, msg, "(or "+forceDeleteAnnotation, why)
					assert.Contains(t, msg, infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation+"=true releases the VirtualMachine at once", why)
				}
				got := inFlightAttempt(idVM(t, r))
				require.NotNil(t, got, "superseded %s", why)
				require.Equal(t, a.OpID, got.OpID)
				assert.Zero(t, countKind(stub, contracts.OperationKindDelete))
			}
			stub.signed.unsigned = true
			open("before the activation")
			// Long past every bound: its outcome counts as unknown.
			setClock(r, 2*sentAttemptDeadline)
			open("before the activation, by an unusable answer")
			stub.signed.unsigned = false
			open("before the activation, past its deadline")

			// The host activates the term and lists the operation: the
			// manager classifies it as one to adopt, not as an orphan.
			opID, err := hex.DecodeString(a.OpID)
			require.NoError(t, err)
			bind, err := hex.DecodeString(a.BindingID)
			require.NoError(t, err)
			r.HostAnswers.updateFencing(providerCR, host.hostID, func(st *hostFencingState) {
				st.scopeTo(host.trust.Enrolment.EnrolmentID)
				st.activated = term
			})
			require.NoError(t, r.HostAnswers.classifyInherited(context.Background(), providerCR, host.hostID, []*providerv1.InheritedOperation{{
				OpId: opID, VmUid: "uid-vm-id", Kind: int32(wireKinds[contracts.OperationKindPowerOff]), Attempt: uint64(a.Attempt), // #nosec G115 -- a test's attempt number
				BindingId: bind}}, nil))
			r.HostAnswers.updateFencing(providerCR, host.hostID, func(st *hostFencingState) {
				assert.Empty(t, st.runOrphans)
				assert.True(t, st.runAdopt[a.OpID])
				st.complete, st.sent = true, st.runAdopt
			})
			stub.signed.unsigned = true
			open("before its adoption is confirmed")

			r.HostAnswers.updateFencing(providerCR, host.hostID, func(st *hostFencingState) { st.sent = nil })
			// The host still runs it, and refuses the Delete meanwhile: it is
			// not superseded for a missed answer, nor for the time it takes.
			setClock(r, 10*time.Minute)
			open("on a missed answer after the takeover")
			if annotations == nil {
				stub.signed.unsigned = false
				setClock(r, 2*sentAttemptDeadline)
				open("while the host runs it")
				assert.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(idVM(t, r)))
			}
			// The host ends it as unknown: only then the Delete goes first.
			stub.signed.unsigned = false
			stub.onTask = func(string) (contracts.TaskStatus, error) {
				return contracts.TaskStatus{Outcome: contracts.TaskOutcomeUnknown, IsCompleted: true}, nil
			}
			reconcileN(t, r, req, 1)
			got := findAttempt(idVM(t, r), contracts.OperationKindPowerOff)
			require.NotNil(t, got)
			assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded, got.Outcome, "the Delete goes first now")
		})
	}
}

// The same for a PowerOn whose host signs that it holds no record of it and is
// not Ready, so it is not delivered: before the takeover the force-delete
// waits, and does not release the VM without its Delete.
func TestIdentityDelete_HeldPowerOnWaitsForTheTakeover(t *testing.T) {
	stub := runningStub(contracts.OperationKindPowerOn)
	r, req := createdIdentityVM(t, stub)
	stub.describeResp.PowerState = "Off"
	setVMSpec(t, r, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
	})
	reconcileN(t, r, req, 2)
	a := findAttempt(idVM(t, r), contracts.OperationKindPowerOn)
	require.NotNil(t, a)
	hostAnswers(t, r)
	setHostConditions(t, r, recovering)
	forget(stub)
	enterFencingMode(t, stub.signed.host)
	term := operation.Epoch{Counter: 7, Holder: fid(7)}
	r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(providerOf(t, r).UID): term}}
	markDeleted(t, r, nil)
	reconcileN(t, r, req, 1)
	require.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(idVM(t, r)))
	assert.Contains(t, readyMsg(idVM(t, r)), "Its deletion waits: its host has not activated this manager's term yet")
	setForce(t, r)
	reconcileN(t, r, req, 2)
	require.False(t, vmGone(t, r))
	vm := idVM(t, r)
	require.Equal(t, k8s.ReasonWaitingForHostReady, readyReason(vm))
	assert.Contains(t, readyMsg(vm), "is not honoured yet: its host has not activated this manager's term yet")

	r.HostAnswers.updateFencing(providerOf(t, r), stub.signed.host.hostID, func(st *hostFencingState) {
		st.scopeTo(stub.signed.host.trust.Enrolment.EnrolmentID)
		st.activated, st.complete = term, true
	})
	reconcileN(t, r, req, 1)
	require.False(t, vmGone(t, r))
	assert.Equal(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded,
		findAttempt(idVM(t, r), contracts.OperationKindPowerOn).Outcome, "the Delete goes first now")
}

// A Create whose stored request is lost when a new term begins cannot be taken
// over, so a force-delete is not honoured. The message names only the way out
// that works; once the term is no reason to wait it names both.
func TestIdentityDelete_LostRequestNamesOnlyOrphanWhileTheTermWaits(t *testing.T) {
	r, stub, req := deletingWorld(t, contracts.OperationKindCreate)
	for _, s := range intentSecrets(t, r) {
		require.NoError(t, r.Delete(context.Background(), &s))
	}
	both := "set " + infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation + "=true (or " + forceDeleteAnnotation + "=true) and delete it"
	only := "set " + infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation + "=true and delete it"
	reconcileN(t, r, req, 1)
	require.Equal(t, k8s.ReasonOperationIntentLost, readyReason(idVM(t, r)))
	assert.Contains(t, readyMsg(idVM(t, r)), both)

	enterFencingMode(t, stub.signed.host)
	r.HostAnswers.Fencing = &fakeFencingAuthority{}
	setClock(r, 2*ForceReleaseCap)
	waits(t, r, req)
	msg := readyMsg(idVM(t, r))
	assert.Contains(t, msg, only)
	assert.NotContains(t, msg, both)
	assert.Contains(t, msg, "is not honoured yet: its host has not activated this manager's term yet")
}

// The VM's status lost its Create while its Delete runs, and a new term begins.
// That record is no answer of the host: the VM is kept until the term covers
// the Delete, however long that takes, and then released at once.
func TestIdentityDelete_LostRecordWaitsForTheTakeover(t *testing.T) {
	r, stub, req := deletingWorld(t, contracts.OperationKindDelete)
	vm := idVM(t, r)
	vm.Status.OperationAttempts = slices.DeleteFunc(vm.Status.OperationAttempts, func(a infravirtrigaudiov1beta1.OperationAttempt) bool {
		return a.Kind == infravirtrigaudiov1beta1.OperationAttemptKindCreate
	})
	require.NoError(t, r.Status().Update(context.Background(), vm))
	host := stub.signed.host
	enterFencingMode(t, host)
	providerCR := providerOf(t, r)
	term := operation.Epoch{Counter: 7, Holder: fid(7)}
	r.HostAnswers.Fencing = &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(providerCR.UID): term}}
	waits(t, r, req)
	setClock(r, 2*ForceReleaseCap)
	waits(t, r, req)
	require.Equal(t, k8s.ReasonOperationStateLost, readyReason(idVM(t, r)))
	assert.Contains(t, readyMsg(idVM(t, r)), "is not honoured yet: its host has not activated this manager's term yet")

	r.clock = nil // before every bound
	r.HostAnswers.updateFencing(providerCR, host.hostID, func(st *hostFencingState) {
		st.scopeTo(host.trust.Enrolment.EnrolmentID)
		st.activated, st.complete = term, true
	})
	reconcileN(t, r, req, 1)
	assert.True(t, vmGone(t, r))
}
