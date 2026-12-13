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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
)

// TestScanAfterStartIsFresh reproduces nested run 7's lost Create. Two VMs
// on one host: a SCAN_VMM about vm-a (vm-a's boot reading its VMM) walks
// /proc while vm-b's launcher is already in vm-b's leaf but not yet vm-b's
// VMM (it still runs as root). That walk is shared for ScanEvery; it must
// not answer the scan about vm-b that follows vm-b's SPAWN answer. That
// answer lists vm-b's VMM as it runs, with the VM's uid: never the
// launcher's uid 0, which the agent's VMM adapter reads as unknown, so that
// vm-b's boot step failed and its Create ended OutcomeUnknown{probe_error}
// with its VMM left in Created.
func TestScanAfterStartIsFresh(t *testing.T) {
	h, _ := newVMHarness(t, nil, func(o *VMMOptions) { o.ScanEvery = time.Hour })
	_ = h.mustCreateVM("vm-a")
	uidB := h.mustCreateVM("vm-b")
	h.aclDirFor(uidB)
	// Placed in its leaf, the launcher still runs as root.
	h.l.state = func(st *procState) { st.uid, st.gid = "0", "0" }
	var during *pb.ScanResult
	h.b.afterVMStart = func() {
		during = h.b.scan("vm-a")
		// The launcher then drops to the VM's uid and execs the VMM.
		pid := 40000 + h.l.starts()
		dir := filepath.Join(h.l.proc, strconv.Itoa(pid))
		for _, f := range []string{filepath.Join(dir, "status"), filepath.Join(dir, "task", strconv.Itoa(pid), "status")} {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			s := strings.ReplaceAll(string(b), "Uid:\t0\t0\t0\t0", fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d", uidB, uidB, uidB, uidB))
			s = strings.ReplaceAll(s, "Gid:\t0\t0\t0\t0", fmt.Sprintf("Gid:\t%d\t%d\t%d\t%d", uidB, uidB, uidB, uidB))
			if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	fds := h.vmFDs()
	o := h.b.spawn(context.Background(), h.gen, nil, vmReq("vm-b", uidB, len(fds)), fds)
	expectSpawn(t, "spawn vm-b", o, pb.Status_OK, "")
	_ = unix.Close(o.pidfd)
	if during == nil || len(during.GetVmms()) != 0 {
		t.Fatalf("the scan about vm-a during vm-b's start: %+v", during.GetVmms())
	}

	res := h.b.scan("vm-b")
	if len(res.GetVmms()) != 1 {
		t.Fatalf("the scan about vm-b after its SPAWN answer: %+v", res.GetVmms())
	}
	if e := res.GetVmms()[0]; e.GetPid() == 0 || e.GetUid() != uidB {
		t.Fatalf("the scan about vm-b answers %+v: not vm-b's VMM as it runs (uid %d)", e, uidB)
	}
}
