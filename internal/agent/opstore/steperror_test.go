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
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestExecute_StepErrorRecorded: a step whose run fails in doubt and whose
// inspection fails too (OutcomeUnknown{probe_error}, nested run 7's
// outcome) keeps both error texts with the step, bounded and printable, and
// traces them: the cause is visible on the host.
func TestExecute_StepErrorRecorded(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var got []opstore.StepEvent
	h.opts = func(o *opstore.Options) {
		o.StepTrace = func(ev opstore.StepEvent) {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		}
	}
	h.fresh()
	r := h.req("vm", rid(), kCreate, 1)
	h.mustAccept(r)
	runErr := errors.New("boot: the VMM of vm runs as uid 0,\nnot 300006\x00" + strings.Repeat("x", 2000))
	h.exec.fail["prepare"] = runErr
	h.exec.probe = errors.New("find the VMM: the scan could not complete")
	v := h.run(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProbeError {
		t.Fatalf("state %v reason %s", v.State, v.Reason)
	}
	steps, err := opstore.StepRecords(context.Background(), h.s, opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID})
	if err != nil {
		t.Fatal(err)
	}
	want := opstore.StepErrorText(runErr)
	if steps[0].GetError() != want || steps[0].GetInspectError() != "find the VMM: the scan could not complete" {
		t.Fatalf("recorded %q / %q", steps[0].GetError(), steps[0].GetInspectError())
	}
	if !strings.HasPrefix(want, "boot: the VMM of vm runs as uid 0,?not 300006?xx") || len(want) > 512 || !strings.HasSuffix(want, "...") {
		t.Fatalf("error text not bounded or not printable: %q (%d bytes)", want, len(want))
	}
	mu.Lock()
	defer mu.Unlock()
	var end, insp *opstore.StepEvent
	for i := range got {
		switch ev := &got[i]; {
		case ev.Inspection:
			insp = ev
		case ev.End:
			end = ev
		}
	}
	if end == nil || !end.Failed || end.Err != want {
		t.Fatalf("the step's end: %+v", end)
	}
	if insp == nil || !insp.Failed || insp.Evidence != "error" || insp.Err != "find the VMM: the scan could not complete" || insp.Step != "prepare" {
		t.Fatalf("the inspection: %+v", insp)
	}
}

// TestStepErrorText: the recorded text is one printable line of at most 512
// bytes, valid UTF-8, cut at a rune boundary; nil is empty.
func TestStepErrorText(t *testing.T) {
	if got := opstore.StepErrorText(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
	for _, in := range []string{"short", "a\tb\nc\x1b[31m", strings.Repeat("é", 400), "bad \xff\xfe bytes", strings.Repeat("y", 511)} {
		got := opstore.StepErrorText(errors.New(in))
		if len(got) > 512 || !utf8.ValidString(got) {
			t.Fatalf("%q: %q", in, got)
		}
		for _, r := range got {
			if !unicode.IsPrint(r) {
				t.Fatalf("%q: non-printable %q in %q", in, r, got)
			}
		}
	}
	if got := opstore.StepErrorText(errors.New("a\tb")); got != "a?b" {
		t.Fatalf("tab: %q", got)
	}
	if in := strings.Repeat("z", 512); opstore.StepErrorText(errors.New(in)) != in {
		t.Fatal("a text at the bound is cut")
	}
	if got := opstore.StepErrorText(errors.New(strings.Repeat("é", 300))); len(got) > 512 || !strings.HasSuffix(got, "é...") {
		t.Fatalf("cut not at a rune boundary: %q", got[len(got)-8:])
	}
}
