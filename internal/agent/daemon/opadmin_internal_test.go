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

package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor/none"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	"github.com/projectbeskar/virtrigaud/internal/operation/grantverify"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The server serves operation_reinspect and operation_release only when its
// Authority implements server.OperationAdministrator, and otherwise refuses
// them store_busy. The agent's Authority is its attestation adapter: an
// operation action must reach the operation store through it, and be
// decided by the store (here: a store that is not in fencing mode), never
// refused by the adapter's missing method.
func TestAttestationServesOperationActions(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(dir, 0o700))
	st, err := opstore.Open(ctx, opstore.Options{Journal: journal.Options{Dir: dir}, Executor: none.Executor{}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	var auth server.Authority = newAttestation(st)
	adm, ok := auth.(server.OperationAdministrator)
	require.True(t, ok, "the agent's Authority serves operation actions")

	id := func(b byte) []byte { return bytes.Repeat([]byte{b}, 16) }
	for _, action := range []string{grantverify.AdminActionOperationReinspect, grantverify.AdminActionOperationRelease} {
		r := opstore.OperationAdminRequest{Admin: opstore.AdminRequest{EnrolmentID: id(1), Epoch: opstore.Epoch{Counter: 2, Holder: id(2)},
			Generation: 1, Action: action, RequestUID: "req-" + action, StoreID: id(3)},
			OpID: id(4), BindingID: id(5), VMUID: "vm-1", Kind: providerv1.OperationKind_OPERATION_KIND_CREATE, Attempt: 1}
		_, got := adm.OperationAdmin(ctx, r)
		_, want := st.OperationAdmin(ctx, r)
		require.Error(t, want, action)
		assert.Equal(t, want.Error(), got.Error(), "%s: the store decides", action)
		assert.False(t, errors.Is(got, opstore.ErrInvalidRequest), "%s: a well-formed request", action)
	}
}
