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

package fencing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
)

// crashFixture is a leader's authority armed at one term-start point.
type crashFixture struct {
	a       *Authority
	cs      kubernetes.Interface
	ns      string
	crashed []string
}

// newCrashFixture returns a term's authority armed at name for the hits-th
// reach of it.
func newCrashFixture(t *testing.T, name string, hits int64) *crashFixture {
	t.Helper()
	f := &crashFixture{}
	f.cs, f.ns = testClient(t)
	l := newTestLock(t, f.cs, f.ns, "a")
	becomeLeader(t, l)
	f.a = newTestAuthority(t, f.cs, l, &DirLog{Dir: t.TempDir()})
	require.NoError(t, f.a.ArmDevCrash(name, hits, func(p string) { f.crashed = append(f.crashed, p) }))
	return f
}

// TestArmDevCrash_TermAfterFloor: the point stops an acquisition with the
// floor record raised and the Lease epoch not committed.
func TestArmDevCrash_TermAfterFloor(t *testing.T) {
	f := newCrashFixture(t, DevCrashTermAfterFloor, 1)
	uid := newUID()
	st := f.a.Evaluate(context.Background(), uid)
	assert.Equal(t, []string{DevCrashTermAfterFloor}, f.crashed)
	assert.True(t, st.Held, "the stopped acquisition grants nothing")
	assert.Equal(t, uint64(2), floorOf(t, f.cs, f.ns, uid).issued, "F written")
	assert.Zero(t, leaseEpoch(t, f.cs, f.ns, uid), "L not committed")
}

// TestArmDevCrash_TermAfterLeaderRecord: the point stops an acquisition with
// both the floor record and the Lease epoch written and no epoch returned.
func TestArmDevCrash_TermAfterLeaderRecord(t *testing.T) {
	f := newCrashFixture(t, DevCrashTermAfterLeaderRecord, 1)
	uid := newUID()
	st := f.a.Evaluate(context.Background(), uid)
	assert.Equal(t, []string{DevCrashTermAfterLeaderRecord}, f.crashed)
	assert.True(t, st.Held)
	assert.Equal(t, uint64(2), floorOf(t, f.cs, f.ns, uid).issued, "F written")
	assert.Equal(t, uint64(2), leaseEpoch(t, f.cs, f.ns, uid), "L committed")
}

// TestArmDevCrash_NthHitOnly: the count selects the acquisition; the others
// complete.
func TestArmDevCrash_NthHitOnly(t *testing.T) {
	f := newCrashFixture(t, DevCrashTermAfterFloor, 2)
	assert.Equal(t, uint64(2), requireEpoch(t, f.a, newUID()), "the first acquisition is not the armed hit")
	assert.Empty(t, f.crashed)
	st := f.a.Evaluate(context.Background(), newUID())
	assert.Equal(t, []string{DevCrashTermAfterFloor}, f.crashed)
	assert.True(t, st.Held)
}

// TestArmDevCrash_UnarmedNoEffect: an authority that was not armed acquires
// normally.
func TestArmDevCrash_UnarmedNoEffect(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	a := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()})
	assert.Equal(t, uint64(2), requireEpoch(t, a, newUID()))
}

// TestArmDevCrash_Refusals: bad arguments and a double arming are refused.
func TestArmDevCrash_Refusals(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	a := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()})
	noop := func(string) {}
	require.Error(t, a.ArmDevCrash("after-send", 1, noop))
	require.Error(t, a.ArmDevCrash(DevCrashTermAfterFloor, 0, noop))
	require.Error(t, a.ArmDevCrash(DevCrashTermAfterFloor, 1, nil))
	require.NoError(t, a.ArmDevCrash(DevCrashTermAfterFloor, 1, noop))
	require.Error(t, a.ArmDevCrash(DevCrashTermAfterLeaderRecord, 1, noop), "one hook only")
}
