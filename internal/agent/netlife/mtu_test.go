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

package netlife

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestAllowSetEmptyIgnoresExpectMTU: the MTU an endpoint must have is no part
// of the anti-spoofing allow-set, so an allow-set that carries only it still
// enforces nothing (a backend that has no filter must not refuse it).
func TestAllowSetEmptyIgnoresExpectMTU(t *testing.T) {
	if !(AllowSet{ExpectMTU: 9000}).Empty() {
		t.Fatal("an allow-set with only an expected MTU is not empty")
	}
}

// TestPlanFlagsAnEndpointWhoseMTUIsNotItsEntrys: a running endpoint whose MTU
// is not its recorded entry's is flagged as drift and re-asserted; when it
// cannot be re-asserted it is set down (never left forwarding with an MTU its
// guest was not told); one whose MTU is the entry's, or whose entry records
// none, is not flagged.
func TestPlanFlagsAnEndpointWhoseMTUIsNotItsEntrys(t *testing.T) {
	a := testAttachment(testVM, 1)
	a.Segment = Segment{MTU: 9000}
	obs := observedOf(a, true)
	obs.MTU = 1500
	p := Plan([]Desired{{Attachment: a, Active: true}}, []Observed{obs})
	if len(p.Drift) != 1 || !strings.Contains(p.Drift[0].Detail, "MTU") || len(p.Actions) != 1 || !p.Actions[0].MTUDrift {
		t.Fatalf("plan %+v", p)
	}
	// Re-asserted: attach runs, and nothing is set down.
	r := &recorder{}
	if rep, err := RunPlan(context.Background(), r, p); err != nil || len(rep.Deactivated) != 0 {
		t.Fatalf("run: %v %+v %v", err, rep, r.calls)
	}
	// Cannot be re-asserted: set down.
	r = &recorder{fail: map[string]error{"attach": errors.New("refused")}}
	rep, err := RunPlan(context.Background(), r, p)
	if err == nil || len(rep.Deactivated) != 1 || len(r.calls) != 2 || !strings.HasPrefix(r.calls[1], "deactivate") {
		t.Fatalf("a failed re-assertion: %v %+v %v", err, rep, r.calls)
	}
	// The entry's MTU, or none recorded: nothing to flag.
	obs.MTU = 9000
	if p := Plan([]Desired{{Attachment: a, Active: true}}, []Observed{obs}); len(p.Drift) != 0 || p.Actions[0].MTUDrift {
		t.Fatalf("an endpoint with its entry's MTU: %+v", p)
	}
	a.Segment = Segment{}
	obs.MTU = 1500
	if p := Plan([]Desired{{Attachment: a, Active: true}}, []Observed{obs}); len(p.Drift) != 0 {
		t.Fatalf("an entry with no MTU: %+v", p)
	}
}
