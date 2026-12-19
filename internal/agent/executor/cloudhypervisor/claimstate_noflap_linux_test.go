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
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClaimStateDoesNotFlap: the host-level claim state follows the full read
// of every claim, not the outcome of one VM's lookup: while a claim is
// unreadable, a VM whose own claim is readable does not make the state
// "readable again", and the transitions are logged once each.
func TestClaimStateDoesNotFlap(t *testing.T) {
	dir := t.TempDir()
	r, err := newRecords(dir, 400000, 100)
	require.NoError(t, err)
	_, err = r.claim("vm-a", "b1")
	require.NoError(t, err)
	var mu sync.Mutex
	var lines []string
	e := &Executor{rec: r, log: funcr.New(func(prefix, args string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, args)
	}, funcr.Options{})}
	bad := filepath.Join(dir, uidsDir, "99999999")
	require.NoError(t, os.WriteFile(bad, []byte("{not json"), 0o600))
	assert.NotEmpty(t, e.CheckClaimState())
	for i := 0; i < 3; i++ {
		_, _, ok, err := r.claimOf("vm-a")
		require.NoError(t, err, "the VM's own claim is readable")
		require.True(t, ok)
		e.noteClaimState()
		assert.NotEmpty(t, r.claimsUnreadable())
	}
	mu.Lock()
	assert.Len(t, lines, 1, "one line for the beginning, none for a lookup that found its claim: %v", lines)
	mu.Unlock()
	require.NoError(t, os.Remove(bad))
	assert.Empty(t, e.CheckClaimState())
	mu.Lock()
	assert.Len(t, lines, 2, "one line for the end")
	mu.Unlock()
}
