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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// newFencingRunEnv is newFencingAgentEnv whose agent takes the VM's
// operations: they are minted at the epoch the Provider side of the fixture
// signs at.
func newFencingRunEnv(t *testing.T) *agentEnv {
	t.Helper()
	e := newFencingAgentEnv(t)
	tr := e.trust.trusts[agentHost]
	tr.Enrolment.MintEpoch.Counter = max(tr.Enrolment.MintEpoch.Counter, e.tg.OperationIdentity().Epoch.Counter)
	e.trust.trusts[agentHost] = tr
	return e
}

// hostAnswersVerify makes the Host report that its answers verify.
func (e *agentEnv) hostAnswersVerify(t *testing.T) {
	t.Helper()
	h := &infravirtrigaudiov1beta1.Host{}
	require.NoError(t, e.r.Get(context.Background(), client.ObjectKey{Namespace: e.provider.Namespace, Name: agentHost}, h))
	hostCond(h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	require.NoError(t, e.r.Update(context.Background(), h))
}

// newTerm replaces the manager of e by a new process that leads at the next
// term: it knows nothing of what the old one held in memory, and its fencing
// authority gives it a higher epoch. The host has not activated it yet.
func (e *agentEnv) newTerm(t *testing.T) {
	t.Helper()
	old, tr := e.ledger, e.trust.trusts[agentHost]
	term := operation.Epoch{Counter: tr.Enrolment.Epoch.Counter + 1, Holder: fid(0xE7)}
	tr.Enrolment.Epoch = term
	e.trust.trusts[agentHost] = tr
	r := newProcessOf(e.r)
	r.HostAnswers = &HostAnswers{Trust: e.trust, AttestRetryInterval: time.Millisecond, VMs: r.Client,
		Fencing: &fakeFencingAuthority{epochs: map[string]operation.Epoch{string(e.provider.UID): term},
			head: fencing.LogPosition{Incarnation: 1, Seq: 2}}}
	_, _, verdict, err := r.HostAnswers.RefreshHostAnswer(context.Background(), e.provider, e.cli, agentHost)
	require.NoError(t, err)
	require.Equal(t, answerVerified, verdict)
	e.ledger = NewHostLedger(old.Client, old.APIReader, old.Trust, old.Keys, old.Config, nil)
	r.HostAnswers.AttachLedger(e.ledger)
	e.r = r
	require.False(t, r.HostAnswers.readyAtTerm(e.provider, agentHost, e.enrol), "not activated yet")
}

// park starts the VM's operation of kind (a Create, or a PowerOn or Delete of
// the created VM) and leaves it accepted at the real agent and not started (its
// ledger mark is withheld).
func (e *agentEnv) park(t *testing.T, kind contracts.OperationKind, annotations map[string]string) *infravirtrigaudiov1beta1.OperationAttempt {
	t.Helper()
	ctx := context.Background()
	if kind != contracts.OperationKindCreate {
		e.waitCreated(t)
	}
	e.hostAnswersVerify(t)
	e.auth.dropMarks.Store(true)
	vm := e.vm(t)
	if kind == contracts.OperationKindPowerOn {
		vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		require.NoError(t, e.r.Update(ctx, vm))
	}
	if kind == contracts.OperationKindDelete {
		vm.Annotations = annotations
		require.NoError(t, e.r.Update(ctx, vm))
		e.markDeleted(t)
	}
	for i := 0; i < 6 && inFlightAttempt(e.vm(t)) == nil; i++ {
		_, err := e.r.Reconcile(ctx, e.req)
		require.NoError(t, err)
	}
	if kind != contracts.OperationKindDelete {
		vm = e.vm(t)
		vm.Annotations = annotations
		require.NoError(t, e.r.Update(ctx, vm))
		e.markDeleted(t)
	}
	a := inFlightAttempt(e.vm(t))
	require.NotNil(t, a)
	require.Equal(t, attemptKindOf(kind), a.Kind)
	require.Equal(t, infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted, a.Phase, "held at the host")
	return a
}

// A real per-host agent holds a Create or a Delete of a VM being
// force-deleted, not started. The heartbeat drives the host's ledger while the
// VM is polled, or the agent or the manager restarts: the poll's answer is not
// from the ledger's adopted session, so it is no answer, and the VM is kept.
// With and without host-scoped fencing, where the new manager leads at a new
// term.
func TestForceDelete_AnswerOutsideTheSessionDoesNotRelease(t *testing.T) {
	envs := map[string]func(*testing.T) *agentEnv{"identity": newAgentEnv, "fencing": newFencingRunEnv}
	faults := map[string]func(t *testing.T, e *agentEnv){
		"heartbeat overlap": func(_ *testing.T, e *agentEnv) {
			e.r.HostAnswers.updateLedger(e.provider, agentHost, func(st *hostLedgerState) { st.ready = false })
		},
		// The new process adopted no session of the host yet.
		"manager restart": func(t *testing.T, e *agentEnv) {
			if e.r.HostAnswers.Fencing != nil {
				e.newTerm(t)
				return
			}
			e.restartManager(t)
		},
		"agent restart": func(t *testing.T, e *agentEnv) {
			require.NoError(t, e.host.Stop())
			_, _ = e.host.Wait(10 * time.Second)
			require.NoError(t, e.host.Restart())
		},
	}
	for mode, env := range envs {
		for fault, inject := range faults {
			for _, kind := range bothKinds {
				t.Run(mode+"/"+fault+"/"+string(kind), func(t *testing.T) {
					e := env(t)
					a := e.park(t, kind, map[string]string{forceDeleteAnnotation: "true"})
					inject(t, e)
					for range 4 {
						_, err := e.r.Reconcile(context.Background(), e.req)
						require.NoError(t, err)
						vm := e.vm(t)
						require.NotNil(t, vm, "a poll without a usable answer does not release the VM")
						assert.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(vm))
						assert.Contains(t, readyMsg(vm), forceDeleteAnnotation+"=true is set")
						got := inFlightAttempt(vm)
						require.NotNil(t, got)
						assert.Equal(t, a.OpID, got.OpID)
					}
				})
			}
		}
	}
}

// A real agent in fencing mode holds an operation of a VM being deleted when a
// new manager term begins. Whatever its kind, the operation stays open until
// the new term adopts it; it then runs, the VM's signed Delete runs after it,
// and the VM is released with the host's word that it is gone. The same with
// and without a force-delete: superseding the operation, or releasing the VM,
// before the takeover would stop it at the host for good and leave the guest.
func TestDelete_NewTermAdoptsBeforeTheDelete(t *testing.T) {
	for name, annotations := range map[string]map[string]string{"plain": nil, "force": {forceDeleteAnnotation: "true"}} {
		for _, kind := range []contracts.OperationKind{contracts.OperationKindCreate, contracts.OperationKindPowerOn, contracts.OperationKindDelete} {
			for _, missed := range []bool{false, true} {
				if missed && kind != contracts.OperationKindPowerOn {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/missed answer before %v", name, kind, missed), func(t *testing.T) {
					e := newFencingRunEnv(t)
					ctx := context.Background()
					a := e.park(t, kind, annotations)
					if missed {
						// The old manager missed an answer while the host held it:
						// superseding it then would leave it to nobody.
						e.r.HostAnswers.updateLedger(e.provider, agentHost, func(st *hostLedgerState) { st.ready = false })
						_, err := e.r.Reconcile(ctx, e.req)
						require.NoError(t, err)
						require.NotNil(t, inFlightAttempt(e.vm(t)))
					}
					e.newTerm(t)
					e.auth.dropMarks.Store(false)
					// The agent runs to its end whatever it starts, now or later.
					stop, stopped := make(chan struct{}), make(chan struct{})
					go func() {
						defer close(stopped)
						for {
							select {
							case <-stop:
								return
							case <-time.After(50 * time.Millisecond):
								_ = e.tg.FinishTasks()
							}
						}
					}()
					defer func() { close(stop); <-stopped }()

					deleted := ""
					for i := 0; i < 150 && e.vm(t) != nil; i++ {
						// The backoff of a Delete refused while the operation
						// still runs passes; no force-delete bound does.
						skew := time.Duration(i) * 5 * time.Second
						e.r.clock = func() time.Time { return time.Now().Add(skew) }
						uncovered := e.r.termOf(ctx, e.provider, a).wait
						_, err := e.r.Reconcile(ctx, e.req)
						require.NoError(t, err)
						vm := e.vm(t)
						if vm == nil {
							break
						}
						if got := findAttempt(vm, kind); uncovered != "" && got.OpID == a.OpID {
							require.NotEqual(t, infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded, got.Outcome, "before the takeover")
						}
						if d := findAttempt(vm, contracts.OperationKindDelete); d != nil {
							deleted = d.OpID
						}
						e.r.HostAnswers.DriveHostLedger(ctx, e.provider, e.cli, agentHost)
						// Slower than the Provider's limit of host answers.
						time.Sleep(200 * time.Millisecond)
					}
					if vm := e.vm(t); vm != nil {
						t.Fatalf("still held: %s; attempts %+v", readyMsg(vm), vm.Status.OperationAttempts)
					}
					require.NotEmpty(t, deleted, "a Delete was sent")
					effects, err := e.host.Effects()
					require.NoError(t, err)
					ran := map[string]bool{}
					for _, ef := range effects {
						ran[ef.OpID] = true
					}
					assert.True(t, ran[a.OpID], "the operation ran once adopted: %+v", effects)
					assert.True(t, ran[deleted], "the Delete ran at the host: %+v", effects)
				})
			}
		}
	}
}

// A real agent in fencing mode holds an operation of a force-deleted VM when a
// new term begins, and the ledger says that its store was replaced. What the
// operation did cannot be learned, but the host still holds it: the VM is kept
// until the term covers the operation, however long that takes, and then
// released at once.
func TestForceDelete_ReplacedStoreWaitsForTheTakeover(t *testing.T) {
	for _, kind := range bothKinds {
		t.Run(string(kind), func(t *testing.T) {
			e := newFencingRunEnv(t)
			ctx := context.Background()
			a := e.park(t, kind, map[string]string{forceDeleteAnnotation: "true"})
			store := e.r.HostAnswers.ledgerOf(e.provider, agentHost).store
			e.newTerm(t)
			lh, err := e.ledger.resolve(ctx, e.provider, agentHost)
			require.NoError(t, err)
			_, err = e.ledger.archive(ctx, lh, store, [16]byte{0xff})
			require.NoError(t, err)

			for _, at := range []time.Duration{0, 2 * ForceReleaseCap} {
				e.r.clock = func() time.Time { return time.Now().Add(at) }
				_, err = e.r.Reconcile(ctx, e.req)
				require.NoError(t, err)
				vm := e.vm(t)
				require.NotNil(t, vm, "released %s after the delivery, before the takeover", at)
				assert.Contains(t, readyMsg(vm), outcomeStoreLost)
				assert.Contains(t, readyMsg(vm), "is not honoured yet: its host has not activated this manager's term yet")
				got := inFlightAttempt(vm)
				require.NotNil(t, got)
				assert.Equal(t, a.OpID, got.OpID)
			}

			// The term covers the operation. The test sets it, because the
			// host does not activate a term from an archived ledger.
			term := e.trust.trusts[agentHost].Enrolment.Epoch
			e.r.HostAnswers.updateFencing(e.provider, agentHost, func(st *hostFencingState) {
				st.scopeTo(e.enrol)
				st.activated, st.complete = term, true
			})
			require.Empty(t, e.r.termOf(ctx, e.provider, a).wait)
			e.r.clock = nil // before every bound
			_, err = e.r.Reconcile(ctx, e.req)
			require.NoError(t, err)
			assert.Nil(t, e.vm(t))
		})
	}
}
