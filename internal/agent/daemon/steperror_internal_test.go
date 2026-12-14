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
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr/funcr"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestStepEvent_WarnRedacted: the WARN lines of a failed step and of its
// failed inspection carry the step's recorded error text, which holds no
// secret of the executor's error.
func TestStepEvent_WarnRedacted(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	log := funcr.New(func(prefix, args string) {
		mu.Lock()
		lines = append(lines, prefix+args)
		mu.Unlock()
	}, funcr.Options{Verbosity: 1})
	d := &daemon{log: log}
	runErr := errors.New("boot: vm.create: status 400: https://u:runpw42@h/x?sig=runsig42 Authorization: Basic cnVuY3JlZDQy " +
		"-----BEGIN EC PRIVATE KEY-----\nrunkey42\n-----END EC PRIVATE KEY-----")
	inspErr := errors.New("inspect: #cloud-config\npassword: insppw42\n")
	base := opstore.StepEvent{VMUID: "vm-1", Step: "boot", Index: 3, End: true, Failed: true}
	run, insp := base, base
	run.Err = opstore.StepErrorText(runErr)
	insp.Inspection, insp.Err = true, opstore.StepErrorText(inspErr)
	d.stepEvent(run)
	d.stepEvent(insp)
	mu.Lock()
	defer mu.Unlock()
	var warned int
	for _, l := range lines {
		for _, s := range []string{"runpw42", "runsig42", "cnVuY3JlZDQy", "runkey42", "insppw42"} {
			if strings.Contains(l, s) {
				t.Fatalf("secret %q logged: %s", s, l)
			}
		}
		if strings.Contains(l, "operation step failed") || strings.Contains(l, "operation step inspection failed") {
			warned++
			if !strings.Contains(l, "[REDACTED]") {
				t.Fatalf("no redaction marker: %s", l)
			}
		}
	}
	if warned != 2 {
		t.Fatalf("%d WARN lines, want 2: %q", warned, lines)
	}
}
