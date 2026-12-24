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
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// confirmLedgerNS is the enrolment namespace of these tests.
const confirmLedgerNS = "virtrigaud-enrolment"

// confirmClocks are the clocks of a simulated host: the wall clock and the
// boot clock read the test's one clock, so no test here waits.
type confirmClocks struct {
	*invClock
	booted time.Time
}

func (c confirmClocks) BootTime() (time.Duration, error) { return c.Now().Sub(c.booted), nil }
func (c confirmClocks) BootID() (string, error)          { return "boot-a", nil }
func (c confirmClocks) CheckTimeNamespace() error        { return nil }

// committingFloorStore is a clock floor store whose every save is one commit
// of the host's operation store, as the agent's is.
type committingFloorStore struct {
	clockfloor.MemStore
	host *testHost
}

func (s *committingFloorStore) Save(ctx context.Context, st clockfloor.State) error {
	if err := s.MemStore.Save(ctx, st); err != nil {
		return err //nolint:wrapcheck
	}
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	s.host.seq++
	return nil
}

// awaitingAgent is a host whose agent awaits its first attestation: it signs
// its store's position, and the only commits of its store are those of a real
// clock floor at the agent's own persist interval.
type awaitingAgent struct {
	host    *testHost
	floor   *clockfloor.Floor
	queries []contracts.HostAnswerQuery
	polls   []time.Time
	// script, when set, says how the i-th poll is answered: 'G' an answer
	// that verifies, 'B' one that does not, 'E' a failed call.
	script func(i int) byte
	// onAnswer, when set, runs after an answer that showed position seq was
	// signed and before the manager sees it.
	onAnswer func(seq uint64)
}

// kind is how the i-th poll is answered.
func (a *awaitingAgent) kind(i int) byte {
	if a.script == nil {
		return 'G'
	}
	return a.script(i)
}

// confirmEnv is a Host controller with a host ledger, and its hosts, on one
// controlled clock.
type confirmEnv struct {
	*identityStub
	t        *testing.T
	start    time.Time
	clock    *invClock
	trust    *staticTrust
	r        *HostReconciler
	provider *infravirtrigaudiov1beta1.Provider
	keys     *HostLedgerKeys
	agents   map[string]*awaitingAgent
	next     map[string]time.Time
	lastWait map[string]time.Duration
}

// confirmHost is the name of the i-th host.
func confirmHost(i int) string { return fmt.Sprintf("host-%d", i) }

// newConfirmEnv has one agent per phase: the manager first polls it that long
// after the agent's clock floor started to commit.
func newConfirmEnv(t *testing.T, phases ...time.Duration) *confirmEnv {
	t.Helper()
	prev := buildVersion
	buildVersion = func() string { return "v0.5.0" }
	t.Cleanup(func() { buildVersion = prev })
	p := withRuntime(clusteredProviderCR("prov-cluster", clusteredNS))
	p.Spec.Type, p.UID = infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor, identityProviderUID
	e := &confirmEnv{identityStub: newIdentityStub(), t: t, start: time.Now().Truncate(time.Second), provider: p,
		trust: &staticTrust{hosts: map[string]*testHost{}}, agents: map[string]*awaitingAgent{},
		next: map[string]time.Time{}, lastWait: map[string]time.Duration{}}
	e.clock = &invClock{now: e.start}
	s := coverageTestScheme(t)
	b := fake.NewClientBuilder().WithScheme(s).WithObjects(p).WithStatusSubresource(&infravirtrigaudiov1beta1.Host{}).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementProviderIndex, placementProviderIndexValue).
		WithIndex(&infravirtrigaudiov1beta1.VirtualMachine{}, placementHostIndex, placementHostIndexValue)
	for i, phase := range phases {
		name := confirmHost(i)
		cr := readyHost(name, clusteredNS, "pool-a", p.Name)
		cr.UID, cr.Spec.Identity = types.UID("uid-"+name), "serial-"+name
		b = b.WithObjects(cr)
		h := newTestHost(t, p, name, bytes.Repeat([]byte{byte(i + 2)}, operation.IDLen),
			operation.Epoch{Counter: 1, Holder: bytes.Repeat([]byte{1}, operation.IDLen)})
		h.state = providerv1.AgentState_AGENT_STATE_UNATTESTED
		e.trust.hosts[name] = h
		clocks := confirmClocks{invClock: e.clock, booted: e.start.Add(-time.Hour)}
		floor, err := clockfloor.Open(context.Background(), clockfloor.Config{Store: &committingFloorStore{host: h}, Wall: clocks,
			Boot: clocks, BootID: clocks, TimeNS: clocks, FirstUse: true, PersistInterval: daemon.FloorPersistInterval})
		require.NoError(t, err)
		require.NoError(t, floor.StartPersisting(context.Background()))
		e.agents[name] = &awaitingAgent{host: h, floor: floor}
		e.next[name] = e.start.Add(phase)
	}
	e.r = &HostReconciler{Client: b.Build(), Scheme: s, RemoteResolver: &stubResolver{provider: e}}
	var err error
	e.keys, err = NewHostLedgerKeys(randomLedgerKey(t), nil, randomLedgerKey(t))
	require.NoError(t, err)
	e.startManager()
	return e
}

// startManager gives the controller a manager's fresh memory, as a restart
// does; the API objects and the pins stay.
func (e *confirmEnv) startManager() {
	answers := &HostAnswers{Trust: e.trust, Now: e.clock.Now}
	l := NewHostLedger(e.r.Client, e.r.Client, e.trust, e.keys, &HostEnrolmentConfig{Namespace: confirmLedgerNS,
		InstallID: bytes.Repeat([]byte{0x22}, 16)}, nil)
	l.Now = e.clock.Now
	answers.AttachLedger(l)
	e.r = &HostReconciler{Client: e.r.Client, Scheme: e.r.Scheme, RemoteResolver: e.r.RemoteResolver, HostAnswers: answers}
}

// HostAnswer signs the agent's answer, as the agent does for a request with a
// ledger version: the store's position now, the head it holds at the position
// the request names, and that it was never attested.
func (e *confirmEnv) HostAnswer(_ context.Context, q contracts.HostAnswerQuery) (contracts.HostInfo, contracts.SignedRead, error) {
	a := e.agents[q.HostID]
	a.queries, a.polls = append(a.queries, q), append(a.polls, e.clock.Now())
	kind := a.kind(len(a.polls) - 1)
	if kind == 'E' {
		return contracts.HostInfo{}, contracts.SignedRead{}, errors.New("the call failed")
	}
	h, nonce := a.host, drawNonce()
	h.mu.Lock()
	seq := h.seq
	h.mu.Unlock()
	pos := append(append(bytes.Clone(h.storeID[:]), binary.BigEndian.AppendUint64(nil, seq)...), headAt(seq)...)
	c := &providerv1.AnswerContext{Nonce: nonce, ProviderUid: h.providerUID, HostId: h.hostID, InstallId: h.trust.InstallID,
		EnrolmentId: h.trust.Enrolment.EnrolmentID, ChainPosition: pos, AgentState: h.state, AgentTime: timestamppb.New(e.clock.Now())}
	if q.ContinuitySeq > 0 && q.ContinuitySeq <= seq {
		c.ContinuityHead = headAt(q.ContinuitySeq)
	}
	body := &providerv1.HostAnswer{Context: c, AgentVersion: "test", AgentApiVersion: ledgerAgentAPIVersion, GrantVersions: []uint32{2},
		Mode: providerv1.AgentMode_AGENT_MODE_IDENTITY}
	if v := q.StoreCapacityVersion; v > 0 {
		body.StoreCapacity = &providerv1.StoreCapacity{RequestedVersion: v, Version: v,
			Level: providerv1.StoreLevel_STORE_LEVEL_NOT_MEASURED}
	}
	if q.LedgerVersion > 0 {
		c.LedgerVersionEcho = q.LedgerVersion
		body.Ledger = &providerv1.HostLedgerState{RequestedVersion: q.LedgerVersion, Version: hostidentity.StoreAttestedLedgerVersion,
			State:                  providerv1.LedgerSessionState_LEDGER_SESSION_STATE_AWAITING_ATTESTATION,
			StoreOriginEnrolmentId: h.trust.Enrolment.EnrolmentID, StoreEnrolmentCount: 1}
	}
	read := contracts.SignedRead{Nonce: nonce, Answer: h.signRaw(e.t, body)}
	if kind == 'B' {
		read.Answer.Signature = bytes.Repeat([]byte{1}, len(read.Answer.Signature))
	}
	if a.onAnswer != nil {
		a.onAnswer(seq)
	}
	return contracts.HostInfo{ID: q.HostID, Health: contracts.HostHealthNotReady}, read, nil
}

// poll reconciles the Host name now and schedules its next poll as the
// controller asked, plus lag (the time a reconcile takes).
func (e *confirmEnv) poll(name string, lag time.Duration) {
	e.t.Helper()
	logger := testr.New(e.t)
	if e.agents[name].script != nil {
		logger = logr.Discard() // these tests poll thousands of times
	}
	res, err := e.r.Reconcile(ctrllog.IntoContext(context.Background(), logger), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: clusteredNS, Name: name}})
	require.NoError(e.t, err)
	h := &infravirtrigaudiov1beta1.Host{}
	require.NoError(e.t, e.r.Get(context.Background(), types.NamespacedName{Namespace: clusteredNS, Name: name}, h))
	switch a := e.agents[name]; a.kind(len(a.polls) - 1) {
	case 'G':
		requireCond(e.t, h, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified)
	case 'B':
		requireCond(e.t, h, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing)
	}
	require.Positive(e.t, res.RequeueAfter)
	e.lastWait[name] = res.RequeueAfter
	e.next[name] = e.clock.Now().Add(res.RequeueAfter + lag)
}

// run advances the clock by d in steps of 100 ms: the agents observe their
// clock floors at the agent's period, and every Host is polled when it is
// due. It stops early once done reports true, and returns whether it did.
func (e *confirmEnv) run(d, lag time.Duration, done func() bool) bool {
	e.t.Helper()
	const step = 100 * time.Millisecond
	for end := e.clock.Now().Add(d); e.clock.Now().Before(end); e.clock.advance(step) {
		now, polled := e.clock.Now(), false
		for i := range len(e.agents) {
			name := confirmHost(i)
			if now.Sub(e.start)%daemon.DefaultObserveEvery == 0 {
				require.NoError(e.t, e.agents[name].floor.Observe(context.Background()))
			}
			if !now.Before(e.next[name]) {
				e.poll(name, lag)
				polled = true
			}
		}
		if polled && done != nil && done() {
			return true
		}
	}
	return false
}

// ledger returns the host's ledger, nil when it has none that is usable.
func (e *confirmEnv) ledger(name string) *HostLedgerRecord {
	e.t.Helper()
	rec, err := e.r.HostAnswers.Ledger.Load(context.Background(), e.provider, name, e.agents[name].host.storeID)
	if err != nil {
		return nil
	}
	return rec
}

// held is the reason the host's ledger holds the host, or "".
func (e *confirmEnv) held(name string) string {
	return e.r.HostAnswers.Ledger.HeldReason(e.provider, name)
}

// neverConfirms makes another writer persist the position every answer of the
// host name shows before the manager sees the answer, and the store move
// after it: no answer ever confirms the position the ledger would start from,
// and each shows a position close to it.
func (e *confirmEnv) neverConfirms(name string) {
	a := e.agents[name]
	a.onAnswer = func(seq uint64) {
		require.NoError(e.t, e.trust.UpdateStoreState(context.Background(), e.provider, name, func(st *HostStoreState) {
			next := hostidentity.StoreRecord{StoreID: a.host.storeID, Seq: seq}
			copy(next.Head[:], headAt(seq))
			st.Current = hostidentity.MergeStoreRecords(st.Current, next)
		}))
		a.host.mu.Lock()
		a.host.seq++
		a.host.mu.Unlock()
	}
}

// The cause: the agent's clock floor commits once in every heartbeat
// interval, so at the heartbeat's cadence alone each answer confirms the
// position before the last one, and the ledger never starts.
func TestLedgerConfirm_ClockFloorCommitsAtTheHeartbeatsPace(t *testing.T) {
	e := newConfirmEnv(t, 24*time.Hour) // polled by hand below, whatever the controller asks for
	name := confirmHost(0)
	e.run(13*time.Second, 0, nil)
	const polls = 60
	for range polls {
		e.poll(name, 24*time.Hour)
		e.run(hostHeartbeatInterval, 0, nil)
	}
	a := e.agents[name]
	require.Len(t, a.queries, polls)
	for i := 2; i < polls; i++ {
		require.Equal(t, a.queries[i-1].ContinuitySeq+1, a.queries[i].ContinuitySeq, "poll %d: the store moved by one commit", i)
	}
	assert.Nil(t, e.ledger(name))
	assert.Equal(t, LedgerReasonUnconfirmed, e.held(name))
}

// A host whose clock floor commits between two heartbeats gets its ledger
// five seconds after the first refusal, whatever the phase of the commits,
// and only from the position its last answer confirmed.
func TestLedgerConfirm_AskedAgainSoon(t *testing.T) {
	const lag = 100 * time.Millisecond
	for phase := time.Duration(0); phase < daemon.FloorPersistInterval; phase += 1300 * time.Millisecond {
		t.Run(phase.String(), func(t *testing.T) {
			e := newConfirmEnv(t, phase)
			name := confirmHost(0)
			a := e.agents[name]
			require.True(t, e.run(30*time.Minute, lag, func() bool { return e.ledger(name) != nil }), "the ledger starts")
			assert.LessOrEqual(t, len(a.polls), 3)
			assert.LessOrEqual(t, a.polls[len(a.polls)-1].Sub(a.polls[0]), hostHeartbeatInterval+5*time.Second+2*lag)
			rec, named := e.ledger(name), a.queries[len(a.queries)-1].ContinuitySeq
			assert.Equal(t, named, rec.Position.Seq, "the ledger starts at exactly the position the last request named")
			assert.Equal(t, headAt(named), rec.Position.Head[:])
			assert.Equal(t, hostHeartbeatInterval, e.lastWait[name], "back to the heartbeat")
			assert.Empty(t, e.held(name))
		})
	}
}

// Once the ledger is started the clock floor's commits hold nothing, and the
// host is polled at the heartbeat only, also by a restarted manager.
func TestLedgerConfirm_StartedLedgerIsNotHeldByCommits(t *testing.T) {
	e := newConfirmEnv(t, 13*time.Second)
	name := confirmHost(0)
	require.True(t, e.run(10*time.Minute, 0, func() bool { return e.ledger(name) != nil }))
	started := *e.ledger(name)
	for _, restart := range []bool{false, true} {
		if restart {
			e.startManager()
		}
		e.run(20*time.Minute, 0, func() bool {
			require.Empty(t, e.held(name))
			require.Equal(t, hostHeartbeatInterval, e.lastWait[name])
			return false
		})
	}
	assert.Equal(t, started.Position, e.ledger(name).Position, "never started again")
	assert.Equal(t, started.Generation, e.ledger(name).Generation)
}

// A manager restarted while the start is held loses its count and nothing
// else: the ledger starts as soon after its first refusal.
func TestLedgerConfirm_ManagerRestart(t *testing.T) {
	e := newConfirmEnv(t, 13*time.Second)
	name := confirmHost(0)
	require.True(t, e.run(10*time.Minute, 0, func() bool { return e.held(name) == LedgerReasonUnconfirmed }))
	e.startManager()
	a, from := e.agents[name], e.clock.Now()
	require.Nil(t, e.ledger(name))
	require.True(t, e.run(30*time.Minute, 0, func() bool { return e.ledger(name) != nil }))
	assert.LessOrEqual(t, a.polls[len(a.polls)-1].Sub(from), hostHeartbeatInterval+10*time.Second)
	assert.Equal(t, a.queries[len(a.queries)-1].ContinuitySeq, e.ledger(name).Position.Seq)
}

// A host that never confirms gets no ledger, and over hours is polled three
// times in 75 seconds; it changes nothing for another host held at the same
// time.
func TestLedgerConfirm_NeverConfirming(t *testing.T) {
	e := newConfirmEnv(t, 13*time.Second, 13*time.Second)
	never, other := confirmHost(0), confirmHost(1)
	e.neverConfirms(never)
	require.True(t, e.run(10*time.Minute, 0, func() bool { return e.ledger(other) != nil }), "the other host's ledger starts")
	assert.Len(t, e.agents[other].polls, 3)
	e.run(4*time.Hour, 0, nil)
	assert.Nil(t, e.ledger(never), "no ledger from a position near the confirmed one")
	assert.Equal(t, LedgerReasonUnconfirmed, e.held(never))
	assert.Empty(t, e.held(other))
	polls := e.agents[never].polls
	require.Greater(t, len(polls), 100)
	for i := 1; i+3 < len(polls); i++ {
		require.Equal(t, 75*time.Second, polls[i+3].Sub(polls[i]), "polls %d to %d", i, i+3)
	}
}

// A host whose answers stop verifying while its start is held is polled at
// the heartbeat again, not at the pace of a host that may confirm.
func TestLedgerConfirm_UnverifiedAnswersOnly(t *testing.T) {
	e := newConfirmEnv(t, 13*time.Second)
	a := e.agents[confirmHost(0)]
	a.script = func(i int) byte {
		if i < 2 {
			return 'G'
		}
		return 'B'
	}
	e.run(2*time.Hour, 0, nil)
	require.Greater(t, len(a.polls), 100)
	for i := 4; i < len(a.polls); i++ {
		require.Equal(t, hostHeartbeatInterval, a.polls[i].Sub(a.polls[i-1]), "poll %d", i)
	}
}

// startAfter runs a new host whose first two polls verify (the second is
// refused), then history, then answers by the rule then, and returns how long
// after the last poll of history the ledger started. ok is false when history
// itself confirmed the position.
func startAfter(t *testing.T, history string, then func(i int) byte) (d time.Duration, ok bool) {
	t.Helper()
	e := newConfirmEnv(t, 13*time.Second)
	name := confirmHost(0)
	a, first := e.agents[name], 2+len(history)
	a.script = func(i int) byte {
		switch {
		case i < 2:
			return 'G'
		case i < first:
			return history[i-2]
		}
		return then(i - first)
	}
	require.True(t, e.run(2*time.Hour, 0, func() bool { return e.ledger(name) != nil }), "after %q the ledger never starts", history)
	if len(a.polls) <= first {
		return 0, false
	}
	require.Equal(t, a.queries[len(a.queries)-1].ContinuitySeq, e.ledger(name).Position.Seq, "only from the position confirmed")
	return a.polls[len(a.polls)-1].Sub(a.polls[first-1]), true
}

// allGood answers every poll with an answer that verifies.
func allGood(int) byte { return 'G' }

// Unverified answers after the first refusal do not leave the host without a
// poll that can confirm: a sound agent confirms within 80 seconds.
func TestLedgerConfirm_UnverifiedAnswersFirst(t *testing.T) {
	for n := range 7 {
		t.Run(fmt.Sprintf("%d unverified", n), func(t *testing.T) {
			d, ok := startAfter(t, strings.Repeat("B", n), allGood)
			require.True(t, ok)
			assert.LessOrEqual(t, d, 80*time.Second)
		})
	}
}

// Whatever sequence of verified answers, unverified ones and failed calls
// came before, a sound agent confirms within 80 seconds, and one of whose
// answers every second verifies (the others do not verify, or fail), within
// three minutes.
func TestLedgerConfirm_NoAbsorbingState(t *testing.T) {
	histories := []string{""}
	for i := 0; len(histories[i]) < 4; i++ {
		for _, k := range "GBE" {
			histories = append(histories, histories[i]+string(k))
		}
	}
	require.Len(t, histories, 1+3+9+27+81)
	var sound, alternating time.Duration
	for _, h := range histories {
		if d, ok := startAfter(t, h, allGood); ok {
			sound = max(sound, d)
			require.LessOrEqual(t, d, 80*time.Second, "after %q", h)
		}
		for _, pair := range []string{"BG", "GB", "EG", "GE"} {
			if d, ok := startAfter(t, h, func(i int) byte { return pair[i%2] }); ok {
				alternating = max(alternating, d)
				require.LessOrEqual(t, d, 3*time.Minute, "%s after %q", pair, h)
			}
		}
	}
	t.Logf("longest: sound %s, alternating %s", sound, alternating)
}

// The controller keeps no count of a Host whose hold is gone, that is not
// polled, or that is deleted.
func TestLedgerConfirm_CountDropped(t *testing.T) {
	name := confirmHost(0)
	key := types.NamespacedName{Namespace: clusteredNS, Name: name}
	counted := func(e *confirmEnv) bool {
		_, ok := e.r.ledgerUnconfirmed.Load(key)
		return ok
	}
	heldEnv := func(t *testing.T) (*confirmEnv, *infravirtrigaudiov1beta1.Host) {
		t.Helper()
		e := newConfirmEnv(t, 13*time.Second)
		require.True(t, e.run(10*time.Minute, 0, func() bool { return e.held(name) == LedgerReasonUnconfirmed }))
		require.True(t, counted(e))
		h := &infravirtrigaudiov1beta1.Host{}
		require.NoError(t, e.r.Get(context.Background(), key, h))
		return e, h
	}
	reconcile := func(t *testing.T, e *confirmEnv) {
		t.Helper()
		_, err := e.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
	}
	t.Run("the hold is gone", func(t *testing.T) {
		e, _ := heldEnv(t)
		require.True(t, e.run(10*time.Minute, 0, func() bool { return e.ledger(name) != nil }))
		assert.False(t, counted(e))
	})
	t.Run("the Host is revoked", func(t *testing.T) {
		if !devgate.Compiled {
			t.Skip("a release build has no per-host agent identity to revoke")
		}
		e, h := heldEnv(t)
		h.Spec.Revoked = true
		require.NoError(t, e.r.Update(context.Background(), h))
		reconcile(t, e)
		assert.False(t, counted(e))
	})
	t.Run("the Host is deleted", func(t *testing.T) {
		e, h := heldEnv(t)
		require.NoError(t, e.r.Delete(context.Background(), h))
		reconcile(t, e)
		require.True(t, apierrors.IsNotFound(e.r.Get(context.Background(), key, h)))
		reconcile(t, e)
		assert.False(t, counted(e))
	})
}

// A ledger whose object is lost holds the host and is never started again;
// that hold is not one the host can confirm, so it is not asked sooner.
func TestLedgerConfirm_LostLedgerNotRestarted(t *testing.T) {
	e := newConfirmEnv(t, 13*time.Second)
	name := confirmHost(0)
	require.True(t, e.run(10*time.Minute, 0, func() bool { return e.ledger(name) != nil }))
	sec := &corev1.Secret{}
	key := client.ObjectKey{Namespace: confirmLedgerNS, Name: hostLedgerSecretName(e.agents[name].host.storeID)}
	require.NoError(t, e.r.Get(context.Background(), key, sec))
	require.NoError(t, e.r.Delete(context.Background(), sec))
	e.startManager()
	e.run(20*time.Minute, 0, func() bool {
		require.Equal(t, hostHeartbeatInterval, e.lastWait[name])
		return false
	})
	assert.True(t, apierrors.IsNotFound(e.r.Get(context.Background(), key, sec)))
	assert.Equal(t, LedgerReasonMissing, e.held(name))
}
