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

package daemon_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fake"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal/journaltest"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/setaside"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust/trusttest"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// setAside runs the set-aside on the host with the new enrolment record.
func (h *host) setAside(rec hostidentity.Record) (setaside.Result, error) {
	return setaside.Run(setaside.Options{StateDir: h.stateDir, PKIDir: h.cfg.PKIDir(), UID: testUID, HostURI: h.pki.HostURI,
		Staged: rec, ScopeEmpty: func() error { return nil }, MountOf: h.probe.MountOf, Now: time.Now})
}

// TestQuarantinedHostRecovers is the whole recovery on one host: a store with
// a finished operation is lost, set aside, and a fresh store under
// the re-key's enrolment reaches READY by the manager's own checks. The old
// certificate, and the new one on the old store, never get there. The old
// store's evidence is still in the archive.
func TestQuarantinedHostRecovers(t *testing.T) {
	h := newHost(t)
	execDir := filepath.Join(h.stateDir, config.FakeExecutorDirName)
	exec, err := fake.New(execDir)
	if err != nil {
		t.Fatal(err)
	}
	h.exec = exec
	disk := &fullDiskFS{}
	h.journalFS = disk
	r, _ := h.run()
	first, ok := r.managerAnswer(hostidentity.StoreRecord{})
	if !ok {
		t.Fatal("no signed answer")
	}
	held := hostidentity.CheckContinuity(hostidentity.StoreRecord{}, first).Next
	oldRecord := h.pki.Record
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	// An operation the old store alone knows of.
	ctx := context.Background()
	st, err := opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: h.stateDir}, Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(st.EstablishContinuity(ctx), func() error { _, err := st.Recover(ctx); return err }()); err != nil {
		t.Fatal(err)
	}
	d := sha256.Sum256(randID())
	req := opstore.Request{ProviderUID: trusttest.ProviderUID, EnrolmentID: oldRecord.EnrolmentID, OpID: randID(), VMUID: "vm-1",
		BindingID: randID(), Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1, IntentDigest: d[:],
		MintEpoch: opstore.Epoch{Counter: h.dev.StartEpoch, Holder: randID()}, Actor: "test"}
	if a, err := st.Admit(ctx, req); err != nil || a.Outcome != opstore.OutcomeAccepted {
		t.Fatalf("admit: %+v %v", a, err)
	}
	ref := opstore.OpRef{EnrolmentID: req.EnrolmentID, OpID: req.OpID}
	if _, err := st.Execute(ctx, ref, nil); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	r, _ = h.run()
	r.loseStore(disk)

	newCert := certWithEnrolment(h, 0x55)
	newRecord := oldRecord
	newRecord.EnrolmentID, newRecord.StartEpoch = make([]byte, hostidentity.IDLen), 0x55
	for i := range newRecord.EnrolmentID {
		newRecord.EnrolmentID[i] = 0x55
	}
	// The agent runs: refused.
	if _, err := h.setAside(newRecord); !errors.Is(err, setaside.ErrRefused) {
		t.Fatalf("with a running agent: %v", err)
	}
	if err := setaside.CheckInstall(nil, h.stateDir, testUID); !errors.Is(err, setaside.ErrQuarantined) {
		t.Fatalf("enroll install on the quarantined store: %v", err)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	disk.full.Store(false)
	h.wallOff.Store(0) // the hour loseStore added
	if _, err := h.setAside(oldRecord); !errors.Is(err, setaside.ErrRefused) {
		t.Fatalf("with the old enrolment: %v", err)
	}
	res, err := h.setAside(newRecord)
	if err != nil {
		t.Fatal(err)
	}

	// Before the new certificate is installed the agent does not start.
	h.dev = nil
	if h.exec, err = fake.New(execDir); err != nil {
		t.Fatal(err)
	}
	h.refusedStart("with the old certificate", daemon.ReasonStoreSetAside)
	if err := setaside.CheckInstall(nil, h.stateDir, testUID); err != nil {
		t.Fatalf("enroll install after the set-aside: %v", err)
	}
	h.installCert(newCert)
	h.pki.Record = newRecord
	r, state := h.run()
	if state != providerv1.AgentState_AGENT_STATE_READY {
		t.Fatalf("the fresh store starts %v\n%s", state, h.logs.text())
	}
	v, ok := r.managerAnswer(hostidentity.StoreRecord{})
	if !ok || v.Context.GetAgentState() != providerv1.AgentState_AGENT_STATE_READY {
		t.Fatalf("the manager gets %v (signed: %v)", v.Context, ok)
	}
	if v.Position.StoreID == first.Position.StoreID {
		t.Fatal("the store is not a fresh one")
	}
	if c := hostidentity.CheckContinuity(held, v); c.Regressed {
		t.Fatalf("the manager holds the re-keyed host: %s", c.Reason)
	}
	// The old operation is unknown to the fresh store, not "never happened".
	ts, err := providerv1.NewProviderClient(r.conn()).TaskStatus(callCtx(t), &providerv1.TaskStatusRequest{AnswerNonce: randID(), OpId: ref.OpID,
		OpEnrolmentId: ref.EnrolmentID, TargetHostId: trusttest.HostName})
	if ts != nil || status.Code(err) != codes.NotFound {
		t.Fatalf("the fresh store answers the old operation %v, %v", ts, err)
	}
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	// The evidence is whole: the archived store still has the operation.
	copied := filepath.Join(t.TempDir(), "copy")
	if err := os.CopyFS(copied, os.DirFS(res.Archive)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(copied, 0o700); err != nil { // #nosec G302 -- a directory
		t.Fatal(err)
	}
	st, err = opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: copied}, Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if op, found, err := st.Lookup(ctx, ref); err != nil || !found || op.State != opstore.StateCompleted {
		t.Fatalf("the archived store says %+v %v %v", op, found, err)
	}
	if s, why := st.Journal().State(); s != journal.StateLost || why != journal.LostIOError {
		t.Fatalf("the archived store is %v (%s)", s, why)
	}
}

// TestDamagedPageTreeIsQuarantinedAndRecovers: an agent that starts on a store
// file with a page that refers to itself does not crash. The host is
// quarantined, and says so while its answer about itself can be read; the store
// can be set aside, and a fresh one reaches READY.
func TestDamagedPageTreeIsQuarantinedAndRecovers(t *testing.T) {
	if !journaltest.InChild(t, 3*time.Minute) {
		return
	}
	for _, tc := range []struct {
		name, bucket string
		answers      bool
	}{{"a record bucket", "ops", true}, {"the root", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			exec, err := fake.New(filepath.Join(h.stateDir, config.FakeExecutorDirName))
			if err != nil {
				t.Fatal(err)
			}
			h.exec = exec
			r, _ := h.run()
			if err := r.stop(); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			st, err := opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: h.stateDir}, Executor: exec})
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(st.EstablishContinuity(ctx), func() error { _, err := st.Recover(ctx); return err }()); err != nil {
				t.Fatal(err)
			}
			var ref opstore.OpRef
			for i := range 40 {
				d := sha256.Sum256(randID())
				req := opstore.Request{ProviderUID: trusttest.ProviderUID, EnrolmentID: h.pki.Record.EnrolmentID, OpID: randID(), VMUID: fmt.Sprintf("vm-%d", i),
					BindingID: randID(), Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1, IntentDigest: d[:],
					MintEpoch: opstore.Epoch{Counter: h.dev.StartEpoch, Holder: randID()}, Actor: "test"}
				if a, err := st.Admit(ctx, req); err != nil || a.Outcome != opstore.OutcomeAccepted {
					t.Fatalf("admit: %+v %v", a, err)
				}
				ref = opstore.OpRef{EnrolmentID: req.EnrolmentID, OpID: req.OpID}
				if _, err := st.Execute(ctx, ref, nil); err != nil {
					t.Fatal(err)
				}
			}
			_ = st.Close()
			journaltest.SelfReference(t, filepath.Join(h.stateDir, journal.StoreFile), tc.bucket)

			r, state := h.run()
			if state != providerv1.AgentState_AGENT_STATE_QUARANTINED {
				t.Fatalf("the agent starts %v", state)
			}
			v, ok := r.managerAnswer(hostidentity.StoreRecord{})
			if ok != tc.answers || ok && (v.Context.GetAgentState() != providerv1.AgentState_AGENT_STATE_QUARANTINED ||
				v.Context.GetStateReason() != string(journal.LostJournalCorrupt)) {
				t.Errorf("the host answers %v (signed: %v)", v.Context, ok)
			}
			ts, err := providerv1.NewProviderClient(r.conn()).TaskStatus(callCtx(t), &providerv1.TaskStatusRequest{AnswerNonce: randID(), OpId: ref.OpID,
				OpEnrolmentId: ref.EnrolmentID, TargetHostId: trusttest.HostName})
			if ts != nil || status.Code(err) != codes.Unavailable {
				t.Errorf("an operation of the damaged bucket is answered %v, %v", ts, err)
			}
			if err := r.stop(); err != nil {
				t.Fatal(err)
			}

			newRecord := h.pki.Record
			newRecord.EnrolmentID, newRecord.StartEpoch = bytes.Repeat([]byte{0x55}, hostidentity.IDLen), 0x55
			newCert := certWithEnrolment(h, 0x55)
			if _, err := h.setAside(newRecord); err != nil {
				t.Fatalf("set-aside: %v", err)
			}
			h.dev = nil
			if h.exec, err = fake.New(filepath.Join(h.stateDir, config.FakeExecutorDirName)); err != nil {
				t.Fatal(err)
			}
			h.installCert(newCert)
			h.pki.Record = newRecord
			r, state = h.run()
			if v, ok := r.managerAnswer(hostidentity.StoreRecord{}); state != providerv1.AgentState_AGENT_STATE_READY || !ok ||
				v.Context.GetAgentState() != providerv1.AgentState_AGENT_STATE_READY {
				t.Fatalf("the fresh store starts %v and answers %v", state, v.Context)
			}
		})
	}
}

// TestUnreadableStoreRecovers: a disk that keeps failing to read a page of a
// store without a quarantine record refuses the agent's start, and so does not
// quarantine a store that may be sound. The store is set aside only when asked
// for, and a fresh one reaches READY. With a quarantine record the agent starts,
// quarantined.
func TestUnreadableStoreRecovers(t *testing.T) {
	for _, quarantined := range []bool{false, true} {
		t.Run(fmt.Sprintf("quarantined %v", quarantined), func(t *testing.T) {
			h := newHost(t)
			d := &journaltest.FailingDisk{Page: 3}
			h.journalFS = d
			r, _ := h.run()
			if err := r.stop(); err != nil {
				t.Fatal(err)
			}
			d.Fails.Store(2) // goes away: not noticed
			r, state := h.run()
			if state != providerv1.AgentState_AGENT_STATE_READY {
				t.Fatalf("after a read error that went away: %v", state)
			}
			if err := r.stop(); err != nil {
				t.Fatal(err)
			}
			if quarantined {
				if err := os.WriteFile(filepath.Join(h.stateDir, journal.QuarantineFile), []byte(journal.LostRolledBack), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			d.Fails.Store(-1)
			if quarantined {
				r, state = h.run()
				if state != providerv1.AgentState_AGENT_STATE_QUARANTINED {
					t.Fatalf("the agent starts %v", state)
				}
				if _, ok := r.managerAnswer(hostidentity.StoreRecord{}); ok {
					t.Error("the host signs an answer from a store it cannot read")
				}
				if err := r.stop(); err != nil {
					t.Fatal(err)
				}
			} else {
				select {
				case err := <-h.start().done:
					if !errors.Is(err, daemon.ErrStartRefused) || !strings.Contains(err.Error(), daemon.ReasonStoreUnreadable) {
						t.Fatalf("the start: %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the agent started")
				}
				if exists(t, filepath.Join(h.stateDir, journal.QuarantineFile)) {
					t.Fatal("a read error was recorded as a quarantine")
				}
			}
			newRecord := h.pki.Record
			newRecord.EnrolmentID, newRecord.StartEpoch = bytes.Repeat([]byte{0x55}, hostidentity.IDLen), 0x55
			newCert := certWithEnrolment(h, 0x55)
			o := setaside.Options{StateDir: h.stateDir, PKIDir: h.cfg.PKIDir(), UID: testUID, HostURI: h.pki.HostURI, JournalFS: d,
				Staged: newRecord, ScopeEmpty: func() error { return nil }, MountOf: h.probe.MountOf, Now: time.Now}
			if !quarantined {
				if _, err := setaside.Run(o); !errors.Is(err, setaside.ErrRefused) || !strings.Contains(err.Error(), setaside.UnreadableFlag) {
					t.Fatalf("set-aside without the flag: %v", err)
				}
				o.AcceptUnreadable = true
			}
			if _, err := setaside.Run(o); err != nil {
				t.Fatal(err)
			}
			d.Fails.Store(0) // the fresh store lies elsewhere on the disk
			h.dev = nil
			h.refusedStart("with the old certificate", daemon.ReasonStoreSetAside)
			h.installCert(newCert)
			h.pki.Record = newRecord
			r, state = h.run()
			if v, ok := r.managerAnswer(hostidentity.StoreRecord{}); state != providerv1.AgentState_AGENT_STATE_READY || !ok ||
				v.Context.GetAgentState() != providerv1.AgentState_AGENT_STATE_READY {
				t.Fatalf("the fresh store starts %v and answers %v", state, v.Context)
			}
		})
	}
}
