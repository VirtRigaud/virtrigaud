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
	"crypto/rand"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// uid returns a Kubernetes-shaped uid (36 characters), the length a real
// VirtualMachine or Provider uid has.
func uid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// churnKinds are the lifecycle types of the agent lab's soak loops: A
// Create, Delete; B Create, PowerOff, PowerOn, Delete; C Create, PowerOff,
// Delete.
var churnKinds = [][]providerv1.OperationKind{
	{kCreate, kDelete},
	{kCreate, kPowerOff, kPowerOn, kDelete},
	{kCreate, kPowerOff, kDelete},
}

// churn runs lifecycle i (type i%3) on a new VM to its end and returns its
// operations.
func churn(h *harness, i int) []opstore.Request {
	vm, b := uid(), rid()
	out := make([]opstore.Request, 0, 4)
	for _, k := range churnKinds[i%len(churnKinds)] {
		r := h.req(vm, b, k, 1)
		h.do(r)
		out = append(out, r)
	}
	return out
}

// TestRetentionMeasure reports what the store keeps per lifecycle of the
// soak mix, with Kubernetes-shaped uids, the default audit window and a
// compaction every 40 lifecycles (the agent's hourly compaction at the
// lab's rate), in page bytes by bucket. VIRTRIGAUD_GROWTH_CYCLES sets the
// lifecycles (900 by default).
func TestRetentionMeasure(t *testing.T) {
	cycles := 900
	if v, err := strconv.Atoi(os.Getenv("VIRTRIGAUD_GROWTH_CYCLES")); err == nil && v > 0 {
		cycles = v
	}
	h := newHarness(t)
	h.provider = uid()
	h.fresh()
	ctx := context.Background()
	statsBefore := h.s.Journal().BucketStats()
	liveBefore := h.s.Journal().LiveSize()
	ops := 0
	for i := 0; i < cycles; i++ {
		ops += len(churn(h, i))
		if i%40 == 39 {
			if _, err := h.s.Compact(ctx, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := h.s.TrimAudit(ctx, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	stats := h.s.Journal().BucketStats()
	names := make([]string, 0, len(stats))
	for n := range stats {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		d := stats[n].Allocated - statsBefore[n].Allocated
		if d == 0 && stats[n].Keys == statsBefore[n].Keys {
			continue
		}
		t.Logf("%-20s keys %+7d in use %+9d allocated %+9d = %7.1f B/lifecycle %6.1f B/op", n,
			stats[n].Keys-statsBefore[n].Keys, stats[n].InUse-statsBefore[n].InUse, d,
			float64(d)/float64(cycles), float64(d)/float64(ops))
	}
	growth := h.s.Journal().LiveSize() - liveBefore
	t.Logf("live size %+d B = %.1f B/lifecycle = %.1f B/op (%d lifecycles, %d ops)", growth,
		float64(growth)/float64(cycles), float64(growth)/float64(ops), cycles, ops)
}
