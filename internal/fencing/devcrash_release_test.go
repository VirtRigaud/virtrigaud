//go:build !virtrigaud_dev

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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
)

// TestArmDevCrash_ReleaseBuildRefuses: a release build never arms a
// term-start crash point.
func TestArmDevCrash_ReleaseBuildRefuses(t *testing.T) {
	cs, ns := testClient(t)
	l := newTestLock(t, cs, ns, "a")
	becomeLeader(t, l)
	a := newTestAuthority(t, cs, l, &DirLog{Dir: t.TempDir()})
	for _, p := range DevCrashTermPoints {
		require.ErrorIs(t, a.ArmDevCrash(p, 1, func(string) {}), devgate.ErrNotCompiled)
	}
	require.Nil(t, a.hook)
}
