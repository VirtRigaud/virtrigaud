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

package server_test

import (
	"context"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/runner"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// haltStart is the test executor whose Create "start" step, while halted,
// runs until its context ends (an agent stopping in the middle of it).
type haltStart struct {
	*testExec
	halted atomic.Bool
	// entered is closed when a halted run of "start" began waiting.
	entered chan struct{}
	once    sync.Once
}

func (h *haltStart) Run(ctx context.Context, op executor.Operation, st executor.Step) error {
	if st.Name == "start" && h.halted.Load() {
		h.once.Do(func() { close(h.entered) })
		<-ctx.Done()
		return ctx.Err()
	}
	return h.testExec.Run(ctx, op, st)
}

// restart stops the agent (its runs end between steps, left to recovery),
// opens the store again from its directory, recovers, attests it again and
// starts the recovered operations without request bytes, as the daemon
// does.
func (e *authEnv) restart(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	e.stopPool()
	require.NoError(t, e.store.Close())
	st, err := opstore.Open(ctx, e.storeOpts)
	require.NoError(t, err)
	require.NoError(t, st.EstablishContinuity(ctx))
	refs, err := st.Recover(ctx)
	require.NoError(t, err)
	poolCtx, stop := context.WithCancel(ctx)
	pool := runner.New(poolCtx, st, logr.Discard(), runner.Options{})
	e.ops.mu.Lock()
	e.ops.store, e.ops.pool = st, pool
	e.ops.mu.Unlock()
	e.auth.mu.Lock()
	e.auth.st = st
	e.auth.mu.Unlock()
	e.store, e.pool = st, pool
	e.stopPool = func() { stop(); pool.Drain(context.Background()) }
	e.syncView()
	e.attestAt(t)
	for _, r := range refs {
		require.NoError(t, pool.Start(r, nil))
	}
}

// TestRedelivery_ResumesExecutingCreate: through the server, a Create that a
// restart left executing (its Once step done, its next step's intent
// recorded) without its request bytes waits: its signed answer says
// awaiting_request. A delivery of another request under the op_id is
// refused and resumes nothing; the same request delivered again (operate →
// Start → DepositRequest) resumes it to its end, each step run once.
func TestRedelivery_ResumesExecutingCreate(t *testing.T) {
	var halt *haltStart
	e := newAuthEnvWith(t, func(o *opstore.Options) {
		x, ok := o.Executor.(*testExec)
		require.True(t, ok, "the environment's executor")
		halt = &haltStart{testExec: x, entered: make(chan struct{})}
		halt.halted.Store(true)
		o.Executor = halt
	})
	c := e.attestAt(t)
	o := e.newOp(kCreate, "vm-1", randID(), 1, createReq("vm-1", []byte("#cloud-config\n")))
	resp, _, err := e.create(t, o, false)
	require.NoError(t, err)
	e.ledgerMark(t, e.ledgerMarkGrant(t, c, e.store.Position(), nil))
	key := hex.EncodeToString(o.id.OpID)
	select {
	case <-halt.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the Create did not reach its start step")
	}
	e.exec.mu.Lock()
	require.Equal(t, 1, e.exec.effects[key+"/define"], "the Once step ran")
	e.exec.mu.Unlock()

	halt.halted.Store(false)
	e.restart(t)
	var oa *providerv1.OperationAnswer
	require.Eventually(t, func() bool {
		oa = e.ledgerStatus(t, o)
		return oa.GetAwaitingRequest()
	}, 10*time.Second, 10*time.Millisecond, "the resumed Create says awaiting_request")
	assert.Equal(t, providerv1.OperationRecordState_OPERATION_RECORD_STATE_EXECUTING, oa.GetState())

	// Another request under the same op_id is not the same operation.
	other := *o
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(createReq("vm-1", []byte("#cloud-config\nother\n")))
	require.NoError(t, err)
	other.request = b
	_, _, err = e.create(t, &other, false)
	require.Error(t, err)
	assert.True(t, e.ledgerStatus(t, o).GetAwaitingRequest(), "still awaiting after a refused delivery")

	// The same request again resumes it.
	_, _, err = e.create(t, o, false)
	require.NoError(t, err)
	st := e.waitDone(resp.GetTask().GetId())
	assert.Equal(t, providerv1.TaskOutcome_TASK_OUTCOME_SUCCEEDED, st.GetOutcome())
	e.exec.mu.Lock()
	defer e.exec.mu.Unlock()
	assert.Equal(t, 1, e.exec.effects[key+"/define"], "the Once step never ran again")
	assert.Equal(t, 1, e.exec.effects[key+"/start"])
}
