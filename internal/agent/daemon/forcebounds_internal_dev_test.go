//go:build virtrigaud_dev && linux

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

package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/controller"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The manager's bounds of a force-delete over a running operation hold
// against the deadlines this agent really gives its steps. Raising a deadline
// past its bound fails here: raise the bound (and what
// docs/operation-grants-manager.md says of it) with it.
func TestForceDeleteBoundsCoverTheStepDeadlines(t *testing.T) {
	deadlines := func(maxImage uint64) map[providerv1.OperationKind]time.Duration {
		return (&agentStorage{sc: &config.StorageConfig{MaxImageBytes: maxImage}}).stepDeadlines(nil)
	}
	const margin = 5 * time.Minute
	def := deadlines(0)
	del, create := def[providerv1.OperationKind_OPERATION_KIND_DELETE], def[providerv1.OperationKind_OPERATION_KIND_CREATE]
	assert.GreaterOrEqual(t, controller.ForceReleaseDeleteAfter, del+margin, "a Delete")

	assert.Greater(t, create, controller.ForceReleaseDeleteAfter, "why a Create has a bound of its own")
	assert.GreaterOrEqual(t, controller.ForceReleaseCap, 2*create, "a Create with the default image cap (%s)", create)
	assert.GreaterOrEqual(t, controller.ForceReleaseCap, deadlines(2_000_000_000_000)[providerv1.OperationKind_OPERATION_KIND_CREATE],
		"a Create with an image cap of 2 TB")
}

// The manager takes a residue snapshot's content to be at most this much older
// than the snapshot's date.
func TestResidueSnapshotTakeMax(t *testing.T) {
	assert.GreaterOrEqual(t, fencing.PlacementResidueSnapshotTakeMax, residueTimeout)
}
