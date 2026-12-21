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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// TestParseDevCrash_TermStartPoints: the fencing term-start points are
// accepted (with a count) and are not operation-attempt points, so the
// reconciler hook never fires at them.
func TestParseDevCrash_TermStartPoints(t *testing.T) {
	for _, name := range fencing.DevCrashTermPoints {
		c, err := ParseDevCrash(name + ":2")
		require.NoError(t, err, name)
		assert.True(t, c.IsTermStart(), name)
		assert.Equal(t, name+":2", c.String())
		r := &VirtualMachineReconciler{}
		var codes []int
		r.ArmDevCrash(c, func(code int) { codes = append(codes, code) })
		for _, p := range devCrashPoints {
			assert.False(t, r.operationCrashed(t.Context(), p), "%s must not fire at %s", name, p)
		}
		assert.Empty(t, codes)
	}
	c, err := ParseDevCrash("after-send")
	require.NoError(t, err)
	assert.False(t, c.IsTermStart())
}

// TestDevCrash_ArmFencingRefusals: only a term-start point arms on a fencing
// authority, and a missing authority or exit is refused, never ignored.
func TestDevCrash_ArmFencingRefusals(t *testing.T) {
	exit := func(int) {}
	op, err := ParseDevCrash("after-send")
	require.NoError(t, err)
	assert.Error(t, op.ArmFencing(&fencing.Authority{}, exit), "an operation point is not a term-start point")
	term, err := ParseDevCrash(fencing.DevCrashTermAfterFloor)
	require.NoError(t, err)
	assert.Error(t, term.ArmFencing(nil, exit), "no authority")
	assert.Error(t, term.ArmFencing(&fencing.Authority{}, nil), "no exit")
	assert.NoError(t, term.ArmFencing(&fencing.Authority{}, exit))
}
