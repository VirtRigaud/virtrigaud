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

package fencing

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
)

// notAfterDuringChecks moves the fixture's clock past req's notAfter during
// the next answer about the placement (the checks before a send).
func (f *pdExecFixture) notAfterDuringChecks(req *infrav1alpha1.FencingRecoveryRequest) {
	f.host.set(func() {
		f.host.onEvidence = func(int) { f.now = req.Spec.NotAfter.Add(time.Second) }
	})
}

// The notAfter is read again immediately before each send, after the
// checks (which ask the host and the API server): a request whose notAfter
// passes during them sends nothing and ends Failed with the finished record;
// a running Delete is not delivered again (guard
// fencing-placement-exec-not-after-at-send).
func TestPlacementDeleteExec_NotAfterAtSend(t *testing.T) {
	t.Run("deliver", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
		req := f.run(f.filePD("pd", false))
		_, ok := f.pdRecord(req)
		require.True(t, ok)
		f.host.set(func() { f.host.notReady = false })
		f.now = f.now.Add(placementDeleteSendMax)
		f.notAfterDuringChecks(req)
		req = f.reconcile(req)
		c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
		assert.Contains(t, c.Message, "nothing was sent")
		assert.Zero(t, f.host.delivered(), "nothing is sent after notAfter")
		completed, finished := f.finished(req)
		assert.True(t, finished)
		assert.False(t, completed)
	})
	t.Run("redeliver", func(t *testing.T) {
		f := newPDExecFixture(t)
		f.host.set(func() { f.host.exec.vmm = false })
		req := f.run(f.filePD("pd", false))
		require.Equal(t, 1, f.host.delivered())
		req = f.reconcile(req)
		f.now = f.now.Add(placementDeleteRedeliver + time.Second)
		f.notAfterDuringChecks(req)
		f.reconcile(req)
		assert.Equal(t, 1, f.host.delivered(), "a running Delete is not delivered again after notAfter")
	})
}

// failingRecords fails every read of a stored record.
type failingRecords struct{}

// RecordBlob implements HostActionRecordReader.
func (failingRecords) RecordBlob(context.Context, string, LogPosition) ([]byte, error) {
	return nil, errors.New("the log's object store cannot be read")
}

// A record that cannot be read keeps the request Executing until its
// notAfter, then ends it Failed with the finished record (guard
// fencing-placement-exec-record-unreadable).
func TestPlacementDeleteExec_RecordUnreadable(t *testing.T) {
	f := newPDExecFixture(t)
	f.host.set(func() { f.host.exec.vmm, f.host.notReady = false, true })
	req := f.run(f.filePD("pd", false))
	_, ok := f.pdRecord(req)
	require.True(t, ok)
	f.x.Records = failingRecords{}
	req = f.reconcile(req)
	assert.Equal(t, infrav1alpha1.PhaseExecuting, req.Status.Phase)
	f.now = req.Spec.NotAfter.Add(time.Second)
	req = f.reconcile(req)
	c := requirePD(t, req, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	assert.Contains(t, c.Message, "could not be read")
	completed, finished := f.finished(req)
	assert.True(t, finished)
	assert.False(t, completed)
	assert.Zero(t, f.host.delivered())
}

// finishedRecord is req's finished record in the log (nil when none).
func (f *pdExecFixture) finishedRecord(req *infrav1alpha1.FencingRecoveryRequest) *HostActionRecord {
	f.t.Helper()
	uid := string(f.provider.UID)
	mu := f.auth.lockProvider(uid)
	defer mu.Unlock()
	v, err := f.auth.readHistory(context.Background(), uid)
	require.NoError(f.t, err)
	for _, r := range v.recs {
		if r.Kind == LogRecordHostAction && r.HostAction != nil && r.HostID == "" && r.HostAction.Finished &&
			r.HostAction.RequestUID == string(req.UID) {
			return r.HostAction
		}
	}
	return nil
}

// A completed placement delete's finished record carries the request's
// placement delete with the host's DELETED answer digest and its signing
// enrolment, as a claim release's carries its proof; a failed one carries
// none.
func TestPlacementDeleteExec_FinishedRecordProof(t *testing.T) {
	f := newPDExecFixture(t)
	f.host.set(func() { f.host.exec.vmm = false })
	req := f.run(f.filePD("pd", false))
	rec, ok := f.pdRecord(req)
	require.True(t, ok)
	f.host.runAll()
	req = f.reconcile(req)
	requirePD(t, req, infrav1alpha1.PhaseCompleted, ReasonPlacementDeleted)
	fin := f.finishedRecord(req)
	require.NotNil(t, fin)
	assert.True(t, fin.Completed)
	require.NotNil(t, fin.PlacementDelete)
	pd := fin.PlacementDelete
	assert.Equal(t, rec.HostAction.PlacementDelete.OpID, pd.OpID)
	assert.Len(t, pd.DeletedAnswerDigest, 32)
	assert.Equal(t, f.host.enrol, pd.DeletedEnrolmentID, "the enrolment that signed DELETED")
	assert.NotEqual(t, pd.PlacementAnswerDigest, pd.DeletedAnswerDigest)

	refused := newPDExecFixture(t)
	failed := refused.run(refused.filePD("pd", false))
	requirePD(t, failed, infrav1alpha1.PhaseFailed, ReasonHostActionFailed)
	fin = refused.finishedRecord(failed)
	require.NotNil(t, fin)
	assert.Nil(t, fin.PlacementDelete, "a failed request's finished record names no proof")
}

// The DELETED proof is allowed only on a completed placement delete's
// finished record and required there (guard
// fencing-placement-exec-finished-proof); a per-host record never names
// one.
func TestPlacementDeleteRecord_FinishedProof(t *testing.T) {
	pa, ra := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	enrol := bytes.Repeat([]byte{3}, 16)
	pd := func(proof bool) *PlacementDeleteRecord {
		d := &PlacementDeleteRecord{VMUID: "vm", BindingID: bytes.Repeat([]byte{4}, 16), OpID: bytes.Repeat([]byte{5}, 16),
			PlacementAnswerDigest: pa, ResidueAnswerDigest: ra, PlacementEnrolmentID: enrol, ResidueEnrolmentID: enrol,
			EvidenceDigest: PlacementEvidenceDigest(pa, ra)}
		if proof {
			d.DeletedAnswerDigest, d.DeletedEnrolmentID = bytes.Repeat([]byte{9}, 32), enrol
		}
		return d
	}
	spec := hex.EncodeToString(bytes.Repeat([]byte{6}, 32))
	finished := func(completed bool, d *PlacementDeleteRecord) LogRecord {
		return LogRecord{HostAction: &HostActionRecord{Action: HostActionPlacementDelete, RequestUID: "req", SpecDigest: spec,
			Finished: true, Completed: completed, PlacementDelete: d}}
	}
	require.NoError(t, checkHostAction(finished(true, pd(true))))
	require.NoError(t, checkHostAction(finished(false, nil)))
	assert.Error(t, checkHostAction(finished(true, nil)), "a completed delete names its proof")
	assert.Error(t, checkHostAction(finished(true, pd(false))), "a proof without the DELETED answer")
	assert.Error(t, checkHostAction(finished(false, pd(true))), "a failed delete names no proof")
	other := finished(true, pd(true))
	other.HostAction.Action = HostActionClaimRelease
	assert.Error(t, checkHostAction(other), "only a placement delete's finished record")
	perHost := LogRecord{HostID: "h1", EnrolmentID: hex.EncodeToString(enrol), HostAction: &HostActionRecord{
		Action: HostActionPlacementDelete, RequestUID: "req", SpecDigest: spec, StoreID: hex.EncodeToString(bytes.Repeat([]byte{7}, 16)),
		PlacementDelete: pd(true)}}
	assert.Error(t, checkHostAction(perHost), "a per-host record names no proof")

	m, err := hostActionMessage(*finished(true, pd(true)).HostAction)
	require.NoError(t, err)
	back := hostActionRecordOf(m, "req", bytes.Repeat([]byte{6}, 32))
	assert.True(t, back.Equal(*finished(true, pd(true)).HostAction), "the proof round-trips")
}
