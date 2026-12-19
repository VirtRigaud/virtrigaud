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

package cloudhypervisor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClaimOfReadsEveryClaim: a readable claim of the VM is found whatever
// unreadable claims sit beside it, a VM with none is in doubt (an error)
// while any is unreadable, and the host-level state follows the latest full
// read.
func TestClaimOfReadsEveryClaim(t *testing.T) {
	dir := t.TempDir()
	r, err := newRecords(dir, 400000, 100)
	require.NoError(t, err)
	uid, err := r.claim("vm-a", "b1")
	require.NoError(t, err)
	assert.Empty(t, r.claimsUnreadable())
	// Corrupt claims that sort before the VM's own and after it.
	uids := filepath.Join(dir, uidsDir)
	require.NoError(t, os.WriteFile(filepath.Join(uids, "1"), []byte("{not json"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(uids, "99999999"), []byte("{not json"), 0o600))
	got, _, ok, err := r.claimOf("vm-a")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, uid, got)
	assert.NotEmpty(t, r.claimsUnreadable(), "two unreadable claims are one host-level state")
	_, _, ok, err = r.claimOf("vm-other")
	require.Error(t, err)
	assert.False(t, ok)
	_, err = r.claim("vm-other", "b2")
	require.Error(t, err, "no uid is claimed while a claim cannot be read")
	require.NoError(t, os.Remove(filepath.Join(uids, "1")))
	require.NoError(t, os.Remove(filepath.Join(uids, "99999999")))
	_, _, ok, err = r.claimOf("vm-other")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, r.claimsUnreadable())
	// The directory itself cannot be listed.
	require.NoError(t, os.RemoveAll(uids))
	_, _, _, err = r.claimOf("vm-other")
	require.Error(t, err)
	assert.NotEmpty(t, r.claimsUnreadable())
}

// TestNoTraceOfVM: a VM with a record has a trace; one whose leaf and VMM
// cannot be asked has one too (unknown is a trace).
func TestNoTraceOfVM(t *testing.T) {
	r, err := newRecords(t.TempDir(), 400000, 100)
	require.NoError(t, err)
	require.NoError(t, r.write("vm-a", vmRecord{Binding: "b1"}))
	e := &Executor{rec: r}
	ctx := context.Background()
	assert.False(t, e.noTraceOfVM(ctx, "vm-a"), "a VM with a record")
	assert.False(t, e.noTraceOfVM(ctx, "vm-b"), "no VMM to ask: unknown")
}
