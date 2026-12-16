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

package server

import (
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// TestAuditTapListReadsKeepToTheirOwnBudget: a burst of successful TAP_LIST
// page reads (the pages of lists, at TAP_LIST's own rate) neither uses up the
// shared audit budget nor is written without bound: a refusal of a
// state-changing verb before its handler, and a refusal of TAP_LIST itself,
// that follow the burst still get their individual records, and the reads
// beyond their own budget are counted as suppressed.
func TestAuditTapListReadsKeepToTheirOwnBudget(t *testing.T) {
	var lines []string
	log := funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{})
	now := time.Unix(1000, 0)
	a := NewAuditor(log, role.Net, func() time.Time { return now })
	reads := int(auditBudget.Burst) * 3
	for i := 0; i < reads; i++ {
		a.Record(Record{Verb: role.VerbTapList, Status: pb.Status_OK, Dispatched: true})
	}
	written := len(lines)
	if written == 0 || written > int(listAuditBudget.Burst) {
		t.Fatalf("%d of %d list reads written, own budget %d", written, reads, int(listAuditBudget.Burst))
	}
	for i := 0; i < int(auditBudget.Burst); i++ {
		a.Record(Record{Verb: role.VerbTapEnsure, Status: pb.Status_BAD_REQUEST, Reason: role.ReasonDecode})
	}
	refused := 0
	for _, l := range lines[written:] {
		if strings.Contains(l, `"verb"="TAP_ENSURE"`) {
			refused++
		}
	}
	if refused != int(auditBudget.Burst) {
		t.Fatalf("%d of %d refusals written after the burst", refused, int(auditBudget.Burst))
	}
	a.Record(Record{Verb: role.VerbTapList, Status: pb.Status_BAD_REQUEST, Reason: role.ReasonInvalid, Dispatched: true})
	if !strings.Contains(lines[len(lines)-1], `"status"="BAD_REQUEST"`) {
		t.Fatalf("a refused TAP_LIST has no record: %q", lines[len(lines)-1])
	}
	a.mu.Lock()
	suppressed := a.suppressed
	a.mu.Unlock()
	if suppressed < uint64(reads-written) {
		t.Fatalf("%d suppressed, want at least %d", suppressed, reads-written)
	}
}
