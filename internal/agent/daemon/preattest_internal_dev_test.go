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
	"context"
	"testing"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// countingFence counts the helper kills it is asked for.
type countingFence struct {
	vmmfence.Unknown
	kills int
}

func (f *countingFence) KillHelpers(context.Context, []byte) error {
	f.kills++
	return nil
}

// TestPreAttestWaitsForTheVerifiedScope: over the host helpers, the orphan
// helper kill before attestation is left to the storage's start (after the
// scope watcher's first pass): asked earlier, the real fence can only wait
// and answer unknown. Without the host helpers (the development fence) it
// runs at once, as before.
func TestPreAttestWaitsForTheVerifiedScope(t *testing.T) {
	f := &countingFence{}
	s := &agentStorage{d: &daemon{log: logr.Discard()}, fence: f, helpers: &hostHelpers{log: logr.Discard()}}
	s.preAttest(context.Background())
	if f.kills != 0 || !s.killHelpersAtStart {
		t.Fatalf("before the watcher: kills %d, deferred %v", f.kills, s.killHelpersAtStart)
	}

	f = &countingFence{}
	s = &agentStorage{d: &daemon{log: logr.Discard()}, fence: f}
	s.preAttest(context.Background())
	if f.kills != 1 || s.killHelpersAtStart {
		t.Fatalf("without the host helpers: kills %d, deferred %v", f.kills, s.killHelpersAtStart)
	}
}
