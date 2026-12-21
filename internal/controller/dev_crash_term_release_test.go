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

// TestParseDevCrash_ReleaseBuildRefusesTermStart: the term-start points are
// refused by a release build as well.
func TestParseDevCrash_ReleaseBuildRefusesTermStart(t *testing.T) {
	for _, v := range []string{"term-after-floor", "term-after-leader-record:2"} {
		_, err := ParseDevCrash(v)
		require.ErrorIs(t, err, errDevCrashNotCompiled, v)
	}
	var c *DevCrash
	assert.Error(t, c.ArmFencing(nil, nil))
}
