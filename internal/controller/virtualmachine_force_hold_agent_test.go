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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// A real per-host agent holds a Create or a Delete of a VM being
// force-deleted, not started (its ledger mark is withheld). The heartbeat
// drives the host's ledger while the VM is polled, or the agent restarts: the
// poll's answer is not from the ledger's adopted session, so it is no answer,
// and the VM is kept. With and without host-scoped fencing (there for a Create;
// a Delete is covered by TestIdentityDelete_ForceWaitsForTheTermToTakeOver).
func TestForceDelete_AnswerOutsideTheSessionDoesNotRelease(t *testing.T) {
	envs := map[string]func(*testing.T) *agentEnv{"identity": newAgentEnv, "fencing": newFencingAgentEnv}
	faults := map[string]func(t *testing.T, e *agentEnv){
		"heartbeat overlap": func(_ *testing.T, e *agentEnv) {
			e.r.HostAnswers.updateLedger(e.provider, agentHost, func(st *hostLedgerState) { st.ready = false })
		},
		// The new process adopted no session of the host yet.
		"manager restart": func(t *testing.T, e *agentEnv) { e.restartManager(t) },
		"agent restart": func(t *testing.T, e *agentEnv) {
			require.NoError(t, e.host.Stop())
			_, _ = e.host.Wait(10 * time.Second)
			require.NoError(t, e.host.Restart())
		},
	}
	for mode, env := range envs {
		for fault, inject := range faults {
			for _, kind := range bothKinds {
				if mode == "fencing" && kind == contracts.OperationKindDelete {
					continue
				}
				t.Run(mode+"/"+fault+"/"+string(kind), func(t *testing.T) {
					e := env(t)
					ctx := context.Background()
					if kind == contracts.OperationKindDelete {
						e.waitCreated(t)
					}
					e.auth.dropMarks.Store(true)
					forceDelete := func() {
						vm := e.vm(t)
						vm.Annotations = map[string]string{forceDeleteAnnotation: "true"}
						require.NoError(t, e.r.Update(ctx, vm))
						e.markDeleted(t)
					}
					if kind == contracts.OperationKindDelete {
						forceDelete()
					}
					_, err := e.r.Reconcile(ctx, e.req)
					require.NoError(t, err)
					if kind == contracts.OperationKindCreate {
						forceDelete()
					}
					require.NotNil(t, e.vm(t))
					a := inFlightAttempt(e.vm(t))
					require.NotNil(t, a, "held at the host")
					require.True(t, attemptDelivered(a.Phase))

					inject(t, e)
					_, err = e.r.Reconcile(ctx, e.req)
					require.NoError(t, err)
					vm := e.vm(t)
					require.NotNil(t, vm, "a poll without a usable answer does not release the VM")
					assert.Equal(t, k8s.ReasonOperationStillExecuting, readyReason(vm))
					assert.Contains(t, readyMsg(vm), forceDeleteAnnotation+"=true is set")

					if mode == "fencing" {
						// The withheld ledger mark lets the host sign a
						// retirement of the Create soon after, which settles
						// it.
						return
					}
					for range 3 {
						_, err = e.r.Reconcile(ctx, e.req)
						require.NoError(t, err)
						require.NotNil(t, e.vm(t))
					}
				})
			}
		}
	}
}
