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

package opstore_test

import (
	"fmt"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// errNoRoom is a capacity refusal: definitely not performed, the host has no
// room for the step now.
var errNoRoom = fmt.Errorf("the VM leaf cap is reached: %w: %w", executor.ErrNotPerformed, executor.ErrNoCapacity)

// A capacity refusal before any once or irreversible step is a clean
// failure with the capacity reason: the placement is forgotten and a new
// attempt is admitted and runs. The same refusal of a once step (after its
// intent) is a dirty failure with reason not_performed, which does not hold
// the VM: the capacity reason never marks a dirty failure. A capacity error
// that is not also not-performed leaves the effect in doubt.
func TestExecute_CapacityRefusal(t *testing.T) {
	t.Run("before the once step: clean, retryable", func(t *testing.T) {
		h := newHarness(t)
		h.fresh()
		b := rid()
		r := h.req("vm", b, kCreate, 1)
		h.mustAccept(r)
		h.exec.fail["prepare"] = errNoRoom
		if v := h.run(r); v.State != opstore.StateFailedClean || v.Reason != opstore.ReasonHostCapacity || v.Irrev {
			t.Fatalf("state %v{%s} irrev=%v", v.State, v.Reason, v.Irrev)
		}
		r2 := h.req("vm", b, kCreate, 2)
		h.do(r2)
		if v, _ := h.lookup(r2); v.State != opstore.StateCompleted {
			t.Fatalf("retry %v{%s}", v.State, v.Reason)
		}
	})
	t.Run("of the once step: dirty, not_performed", func(t *testing.T) {
		h := newHarness(t)
		h.fresh()
		b := rid()
		r := h.req("vm", b, kCreate, 1)
		h.mustAccept(r)
		h.exec.fail["start"] = errNoRoom
		if v := h.run(r); v.State != opstore.StateFailedDirty || v.Reason != opstore.ReasonNotPerformed || !v.Irrev {
			t.Fatalf("state %v{%s} irrev=%v", v.State, v.Reason, v.Irrev)
		}
		del := h.req("vm", b, kDelete, 1)
		h.do(del)
		if v, _ := h.lookup(del); v.State != opstore.StateCompleted {
			t.Fatalf("delete %v{%s}", v.State, v.Reason)
		}
	})
	t.Run("capacity without not performed: in doubt", func(t *testing.T) {
		h := newHarness(t)
		h.fresh()
		b := rid()
		r := h.req("vm", b, kCreate, 1)
		h.mustAccept(r)
		h.exec.fail["prepare"] = fmt.Errorf("lost: %w", executor.ErrNoCapacity)
		if v := h.run(r); v.Reason == opstore.ReasonHostCapacity || v.State == opstore.StateCompleted {
			t.Fatalf("state %v{%s}", v.State, v.Reason)
		}
	})
}
