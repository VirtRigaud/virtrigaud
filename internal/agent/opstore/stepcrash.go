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

package opstore

import (
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// StepPointSeparator separates a step crash point's name from its
// qualifier in a step-qualified crash point, as in "after-effect@delete/kill".
const StepPointSeparator = "@"

// StepCrashPoint returns the step-qualified form of p, the crash point the
// store reaches right after p for the step named step of an operation of
// kind: "<p>@<kind>/<step>", where kind is the operation kind in lower case
// with dashes ("delete", "power-on") and step is the executor plan's step
// name ("kill", "storage-delete", "forget"). A crash hook that names it
// stops the store at p for that one step only.
func StepCrashPoint(p journal.Point, kind providerv1.OperationKind, step string) journal.Point {
	k := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(kind.String(), "OPERATION_KIND_"), "_", "-"))
	return journal.Point(string(p) + StepPointSeparator + k + "/" + step)
}

// stepCrashPoint reaches the crash point p of a step: first p itself, then
// its step-qualified form, so that a hook can stop at one named step of one
// operation kind (StepCrashPoint). The qualified point is a point of its own:
// a hook that names p alone is not advanced by it.
func (s *Store) stepCrashPoint(p journal.Point, kind providerv1.OperationKind, step string) error {
	if err := s.j.CrashPoint(p); err != nil {
		return err
	}
	return s.j.CrashPoint(StepCrashPoint(p, kind, step))
}
