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

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseDevCrash_ReleaseBuildRefuses: a release build refuses every
// non-empty --dev-crash-at value, valid or not, and never arms a hook.
func TestParseDevCrash_ReleaseBuildRefuses(t *testing.T) {
	c, err := ParseDevCrash("")
	require.NoError(t, err)
	assert.Nil(t, c)
	for _, v := range []string{"after-send", "after-prepared:2", "nonsense"} {
		_, err := ParseDevCrash(v)
		require.ErrorIs(t, err, errDevCrashNotCompiled, v)
	}
	r := &VirtualMachineReconciler{}
	r.ArmDevCrash(&DevCrash{point: crashAfterSend, hits: 1}, func(int) { t.Fatal("a release build never exits at a crash point") })
	assert.Nil(t, r.operationCrashHook, "nothing armed")
	assert.False(t, r.operationCrashed(t.Context(), crashAfterSend))
}
