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

package server_test

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/projectbeskar/virtrigaud/internal/agent/answer"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The states of stateDisk.
const (
	diskPlenty int32 = iota
	diskLow
	diskFails
)

// stateDisk is the measured state filesystem of a test's store.
type stateDisk struct{ state atomic.Int32 }

func (d *stateDisk) StateDisk() (opstore.DiskSpace, error) {
	switch d.state.Load() {
	case diskLow:
		return opstore.DiskSpace{TotalBytes: 1 << 40}, nil
	case diskFails:
		return opstore.DiskSpace{}, errors.New("statfs /private/path: input/output error")
	}
	return opstore.DiskSpace{FreeBytes: 1 << 39, TotalBytes: 1 << 40}, nil
}

// errorInfo is the ErrorInfo of err's status.
func errorInfo(t *testing.T, err error) *errdetails.ErrorInfo {
	t.Helper()
	for _, d := range status.Convert(err).Details() {
		if i, ok := d.(*errdetails.ErrorInfo); ok {
			return i
		}
	}
	t.Fatalf("no ErrorInfo: %v", err)
	return nil
}

// TestStateDiskLow_Refused: a new operation is refused RESOURCE_EXHAUSTED
// STATE_DISK_LOW while the state filesystem is low or cannot be measured, the
// message tells the two apart and names neither a re-key nor the error, a
// known op_id is answered, and a retire-if-unknown is REFUSED store_busy as
// for a full store. The same operation is accepted once space is free. The
// reason is unknown to the provider contract, which must never decide on it.
func TestStateDiskLow_Refused(t *testing.T) {
	disk := &stateDisk{}
	e := newAuthEnvWith(t, func(o *opstore.Options) { o.StateDisk = disk })
	c := e.attestAt(t)
	known := e.newOp(kCreate, "vm-1", randID(), 1, createReq("vm-1", nil))
	_, err := e.send(known)
	require.NoError(t, err)
	o := e.newOp(kCreate, "vm-2", randID(), 1, createReq("vm-2", nil))
	before := e.store.Position()
	for _, tc := range []struct {
		state      int32
		msg, cause string
	}{
		{diskLow, "low on free space or inodes", ""},
		{diskFails, "cannot be measured", server.CauseStateDiskNotMeasured},
	} {
		disk.state.Store(tc.state)
		_, err = e.send(o)
		require.Error(t, err)
		assert.Equal(t, codes.ResourceExhausted, status.Code(err))
		info := errorInfo(t, err)
		assert.Equal(t, server.ReasonStateDiskLow, info.GetReason())
		assert.Equal(t, server.ErrorInfoDomain, info.GetDomain())
		assert.Equal(t, tc.cause, info.GetMetadata()[server.MetadataCause])
		msg := status.Convert(err).Message()
		assert.Contains(t, msg, tc.msg)
		assert.Contains(t, msg, "was not performed")
		assert.NotContains(t, msg, "re-key")
		assert.NotContains(t, msg, "/private/path", "the error stays in the host's log")
		assert.False(t, contracts.IsDefiniteNotPerformedReason(info.GetReason()))
		assert.False(t, contracts.HasPartAReason(err))
		_, err = e.send(known)
		require.NoError(t, err, "a known op_id")
		wantOutcome(t, e.retire(t, e.retireGrant(t, o, c, nil)), providerv1.AuthorityOutcome_AUTHORITY_OUTCOME_REFUSED, answer.ReasonStoreBusy)
	}
	assert.Equal(t, before, e.store.Position(), "nothing was written")
	disk.state.Store(diskPlenty)
	_, err = e.send(o)
	require.NoError(t, err)
}
