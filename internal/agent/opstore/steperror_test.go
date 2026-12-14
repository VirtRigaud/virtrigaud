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
	"time"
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

// secretErr returns the secrets and an executor error that quotes them: secrets a helper, a library or
// the VMM could put in an error text: an image URL with userinfo and a
// presigned query, an Authorization header, a key=value credential, a PEM
// private key and a cloud-config body.
func secretErr() ([]string, error) {
	secrets := []string{"hunter2", "sigvalue42", "tokvalue42", "pwvalue42", "MIIEkeybody42", "chpasswd-root-42"}
	return secrets, errors.New("prepare: fetch https://alice:hunter2@img.example/a.img?X-Amz-Signature=sigvalue42: " +
		"Authorization: Bearer tokvalue42tokvalue42\nexec helper PGPASSWORD=pwvalue42 exit status 1 " +
		"-----BEGIN PRIVATE KEY-----\nMIIEkeybody42\n-----END PRIVATE KEY----- user data #cloud-config\nchpasswd-root-42\n")
}

// TestExecute_StepErrorRedacted: a step's run error and its inspection's
// error are redacted before they are recorded with the step and traced (the
// trace is what the agent logs at WARN): no secret in the executor's error
// reaches the store or the log, and the diagnosis around it is kept.
func TestExecute_StepErrorRedacted(t *testing.T) {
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
	secrets, runErr := secretErr()
	h.exec.fail["prepare"] = runErr
	h.exec.probe = errors.New("find the VMM: GET http://bob:inspectpw42@localhost/api?token=inspecttok42")
	secrets = append(secrets, "inspectpw42", "inspecttok42")
	v := h.run(r)
	if v.State != opstore.StateOutcomeUnknown || v.Reason != opstore.ReasonProbeError {
		t.Fatalf("state %v reason %s", v.State, v.Reason)
	}
	steps, err := opstore.StepRecords(context.Background(), h.s, opstore.OpRef{EnrolmentID: r.EnrolmentID, OpID: r.OpID})
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{steps[0].GetError(), steps[0].GetInspectError()}
	mu.Lock()
	for _, ev := range got {
		texts = append(texts, ev.Err)
	}
	mu.Unlock()
	for _, text := range texts {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Fatalf("secret %q recorded or traced: %q", s, text)
			}
		}
	}
	if !strings.HasPrefix(steps[0].GetError(), "prepare: fetch https://[REDACTED]@img.example/a.img?X-Amz-Signature=[REDACTED]") ||
		!strings.Contains(steps[0].GetError(), "exit status 1") {
		t.Fatalf("diagnosis lost: %q", steps[0].GetError())
	}
	if steps[0].GetInspectError() != "find the VMM: GET http://[REDACTED]@localhost/api?token=[REDACTED]" {
		t.Fatalf("inspection: %q", steps[0].GetInspectError())
	}
}

// TestStepErrorText_RedactBeforeBound: a secret that crosses the 512-byte
// bound is redacted whole (the text is redacted before it is cut), and the
// cut never ends in part of a redaction marker.
func TestStepErrorText_RedactBeforeBound(t *testing.T) {
	for pad := 480; pad <= 512; pad++ {
		in := strings.Repeat("p", pad) + " password=" + strings.Repeat("S", 40) + " tail"
		got := opstore.StepErrorText(errors.New(in))
		if strings.Contains(got, "SSS") || strings.Contains(got, "password=S") {
			t.Fatalf("pad %d: secret survives the cut: %q", pad, got[len(got)-40:])
		}
		if len(got) > 512 {
			t.Fatalf("pad %d: %d bytes", pad, len(got))
		}
		body := strings.TrimSuffix(got, "...")
		if i := strings.LastIndex(body, "["); i >= 0 && !strings.HasPrefix(body[i:], "[REDACTED]") {
			t.Fatalf("pad %d: the cut splits a marker: %q", pad, body[i:])
		}
	}
}

// TestStepErrorText_LargeInput: a very large error text costs a bounded scan
// and is still redacted and bounded.
func TestStepErrorText_LargeInput(t *testing.T) {
	in := "boot: password=hunter2 " + strings.Repeat("a=", 2<<20)
	start := time.Now()
	got := opstore.StepErrorText(errors.New(in))
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("%v for %d bytes", d, len(in))
	}
	if strings.Contains(got, "hunter2") || len(got) > 512 || !strings.HasPrefix(got, "boot: password=[REDACTED] a=") {
		t.Fatalf("%q", got)
	}
}
