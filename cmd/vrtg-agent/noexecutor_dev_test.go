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

package main

import (
	"strings"
	"testing"
)

// checkNoExecutorLog: a development build warns, and the advice is the one
// that works (the unit's flags are the agent's, in a drop-in that resets
// ExecStop), not a single flag that fails validation.
func checkNoExecutorLog(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{`"level":"WARN"`, "no executor is configured", "same executor flags as vrtg-agent.service", "resets ExecStop", "docs/per-host-agent-development.md"} {
		if !strings.Contains(out, want) {
			t.Errorf("development log lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "--executor=cloudhypervisor") {
		t.Errorf("development log advises a flag that fails validation alone: %s", out)
	}
}
