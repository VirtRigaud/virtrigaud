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

package daemon_test

import (
	"bytes"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// fullDiskFS is the operating system's file system on which, once full is
// set, every write to the anchor log fails as on a full disk.
type fullDiskFS struct {
	journal.OSFS
	full atomic.Bool
}

func (f *fullDiskFS) OpenFile(name string, flag int, perm fs.FileMode) (journal.File, error) {
	file, err := f.OSFS.OpenFile(name, flag, perm)
	if err != nil || filepath.Base(name) != journal.AnchorFile {
		return file, err
	}
	return &fullDiskFile{File: file, fs: f}, nil
}

type fullDiskFile struct {
	journal.File
	fs *fullDiskFS
}

func (f *fullDiskFile) Write(p []byte) (int, error) {
	if f.fs.full.Load() {
		return 0, &fs.PathError{Op: "write", Path: journal.AnchorFile, Err: syscall.ENOSPC}
	}
	return f.File.Write(p)
}

// managerAnswer asks for a signed host answer as the manager does, naming the
// position it holds of the store, and verifies it as the manager does. ok is
// false when the host gave no signed answer.
func (r *running) managerAnswer(held hostidentity.StoreRecord) (v hostidentity.VerifiedAnswer, ok bool) {
	t := r.h.t
	t.Helper()
	nonce := bytes.Repeat([]byte{0x2a}, 16)
	info, err := providerv1.NewProviderClient(r.conn()).GetHostInfo(callCtx(t), &providerv1.GetHostInfoRequest{AnswerNonce: nonce,
		ContinuitySeq: held.ContinuitySeq(), LedgerVersion: 2, StoreCapacityVersion: hostidentity.StoreCapacityVersion, StorageVersion: 1, NetworkVersion: 1, ResidueVersion: 1})
	if err != nil {
		t.Fatalf("GetHostInfo: %v", err)
	}
	if info.GetHostAnswer() == nil {
		return hostidentity.VerifiedAnswer{}, false
	}
	pin, err := hostidentity.SPKIPin(r.h.pki.HostKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	rec := r.h.pki.Record
	v, err = hostidentity.VerifyAnswer(info.GetHostAnswer(), hostidentity.AnswerExpectation{BodyType: hostidentity.BodyTypeHostAnswer,
		Anchors: r.h.pki.HostCAPool(), HostURI: r.h.pki.HostURI, HostName: trusttest.HostName, HostID: trusttest.HostName, Pins: []string{pin},
		ProviderUID: rec.ProviderUID, InstallID: rec.InstallID, EnrolmentID: rec.EnrolmentID, Nonce: nonce, Now: time.Now(),
		ContinuitySeq: held.ContinuitySeq(), LedgerVersion: 2, StoreCapacityVersion: hostidentity.StoreCapacityVersion, StorageVersion: 1, NetworkVersion: 1, ResidueVersion: 1})
	if err != nil {
		t.Fatalf("the manager refuses the answer: %v", err)
	}
	return v, true
}

// pollUntil polls cond for a few seconds.
func pollUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// loseStore makes the running agent's next clock-floor commit fail for a full
// disk and waits for the quarantine.
func (r *running) loseStore(disk *fullDiskFS) {
	r.h.t.Helper()
	disk.full.Store(true)
	r.h.wallOff.Add(int64(time.Hour)) // the floor follows and is committed
	pollUntil(r.h.t, "the quarantine", func() bool { return strings.Contains(r.h.logs.text(), `"reason"="io_error"`) })
}

// TestLostStoreIsReportedByARunningAgent: a failed write quarantines the store
// of a running agent and closes its database. Without a restart, the host's
// next signed answer says QUARANTINED (io_error) at the last acknowledged
// position; the manager verifies it and finds the store's continuity, from any
// position it holds. After a restart the host answers the same, never at a
// lower position. The service status shows the quarantine too, and the log
// names the cause.
func TestLostStoreIsReportedByARunningAgent(t *testing.T) {
	h := newHost(t)
	disk := &fullDiskFS{}
	h.journalFS = disk
	r, _ := h.run()
	first, ok := r.managerAnswer(hostidentity.StoreRecord{})
	if !ok || first.Context.GetAgentState() == providerv1.AgentState_AGENT_STATE_QUARANTINED {
		t.Fatalf("a healthy agent answers %v (signed: %v)", first.Context, ok)
	}
	held := hostidentity.CheckContinuity(hostidentity.StoreRecord{}, first).Next
	// One more commit, so that the position the manager holds is not the
	// last one.
	h.wallOff.Add(int64(10 * time.Minute))
	var before hostidentity.VerifiedAnswer
	pollUntil(t, "a clock-floor commit", func() bool {
		before, ok = r.managerAnswer(held)
		return ok && before.Position.Seq > first.Position.Seq
	})

	r.loseStore(disk)
	check := func(when string, v hostidentity.VerifiedAnswer, held hostidentity.StoreRecord) {
		t.Helper()
		if v.Context.GetAgentState() != providerv1.AgentState_AGENT_STATE_QUARANTINED || v.Context.GetStateReason() != string(journal.LostIOError) {
			t.Fatalf("%s: state %v (%s), want QUARANTINED (io_error)", when, v.Context.GetAgentState(), v.Context.GetStateReason())
		}
		if c := hostidentity.CheckContinuity(held, v); c.Regressed {
			t.Fatalf("%s: the manager holds the host for a store regression: %s", when, c.Reason)
		}
		if len(v.Context.GetAttestationId()) != 0 || v.Host.GetLedger().GetState() != providerv1.LedgerSessionState_LEDGER_SESSION_STATE_AWAITING_ATTESTATION {
			t.Fatalf("%s: a quarantined host names an attestation session: %v", when, v.Host.GetLedger())
		}
		if l := v.Host.GetStoreCapacity().GetLevel(); l != providerv1.StoreLevel_STORE_LEVEL_NOT_MEASURED {
			t.Fatalf("%s: store capacity %v", when, l)
		}
		if l := v.Host.GetStoreCapacity().GetStateDisk().GetLevel(); l != providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED {
			t.Fatalf("%s: state filesystem %v", when, l)
		}
	}
	lost, ok := r.managerAnswer(held)
	if !ok {
		t.Fatal("the host gives no signed answer after the store was lost")
	}
	check("running, from an older position", lost, held)
	if lost.Position != before.Position {
		t.Fatalf("position %+v after the loss, last acknowledged %+v", lost.Position, before.Position)
	}
	held = hostidentity.CheckContinuity(held, before).Next
	lost, _ = r.managerAnswer(held)
	check("running, from the last position", lost, held)
	if h := r.hello(); h.GetContext().GetAgentState() != providerv1.AgentState_AGENT_STATE_QUARANTINED {
		t.Fatalf("Hello: %v", h.GetContext())
	}
	if !strings.Contains(h.logs.text(), syscall.ENOSPC.Error()) {
		t.Fatal("the log does not say why the write failed")
	}
	if code, reason := r.create(); code != codes.FailedPrecondition.String() || reason != opstore.ReasonQuarantined {
		t.Fatalf("Create = %s %s", code, reason)
	}
	// Nothing is said about an operation or a VM: the store cannot be read. The
	// refusal names the quarantine, so that no breaker takes the host for one
	// that cannot be reached. A release build runs no operation and answers
	// neither question at all.
	unread, breakerExempt := codes.Unimplemented, false
	if config.DevBuild {
		unread, breakerExempt = codes.Unavailable, true
	}
	wantUnread := func(call string, err error) {
		t.Helper()
		if status.Code(err) != unread || contracts.HasErrorInfoReason(err, contracts.QuarantinedReason) != breakerExempt ||
			contracts.HasPartAReason(err) != breakerExempt {
			t.Fatalf("%s: %v (%v)", call, err, status.Convert(err).Details())
		}
	}
	pc := providerv1.NewProviderClient(r.conn())
	id := bytes.Repeat([]byte{3}, 16)
	ts, err := pc.TaskStatus(callCtx(t), &providerv1.TaskStatusRequest{AnswerNonce: id, OpId: id, OpEnrolmentId: h.pki.Record.EnrolmentID,
		TargetHostId: trusttest.HostName})
	if ts != nil {
		t.Fatalf("TaskStatus = %v", ts)
	}
	wantUnread("TaskStatus", err)
	d, err := pc.Describe(callCtx(t), &providerv1.DescribeRequest{AnswerNonce: id, BindingId: id, TargetHostId: trusttest.HostName,
		Owner: &providerv1.ObjectIdentity{Uid: "7d1e0000-0000-4000-8000-00000000000a"}})
	if d != nil {
		t.Fatalf("Describe = %v", d)
	}
	wantUnread("Describe", err)

	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	disk.full.Store(false)
	r, st := h.run()
	if st != providerv1.AgentState_AGENT_STATE_QUARANTINED {
		t.Fatalf("a restart lifted the quarantine: %v", st)
	}
	held = hostidentity.CheckContinuity(held, lost).Next
	again, ok := r.managerAnswer(held)
	if !ok {
		t.Fatal("no signed answer after the restart")
	}
	check("restarted", again, held)
	if again.Position.Seq < lost.Position.Seq {
		t.Fatalf("the restart went back from %d to %d", lost.Position.Seq, again.Position.Seq)
	}
}

// TestLostStoreIsShownInTheServiceStatus: the service status says QUARANTINED
// after the store of a running agent is lost, without a restart or a reload,
// and is written once.
func TestLostStoreIsShownInTheServiceStatus(t *testing.T) {
	h := newHost(t)
	disk := &fullDiskFS{}
	h.journalFS = disk
	r, _ := h.run()
	const want = "AGENT_STATE_QUARANTINED (io_error)"
	r.loseStore(disk)
	count := func() (n int) {
		for _, s := range h.notes.snapshot() {
			if strings.Contains(s, want) {
				n++
			}
		}
		return n
	}
	pollUntil(t, "the service status "+want, func() bool { return count() > 0 })
	time.Sleep(200 * time.Millisecond) // ten periods
	if n := count(); n != 1 {
		t.Fatalf("the status was written %d times", n)
	}
	// A development build may say it before the loss, once it is attested.
	_, after, _ := strings.Cut(h.logs.text(), `"reason"="io_error"`)
	if strings.Contains(after, "the host accepts operations again") {
		t.Fatal("the log says that a quarantined host accepts operations")
	}
}
