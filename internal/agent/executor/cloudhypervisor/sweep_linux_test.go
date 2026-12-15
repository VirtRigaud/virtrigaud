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
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The start-up sweep removes the temporary files a crash leaves (a record's
// "<vm>.json.tmp", a claim's ".claim-<vm>", including one left as a second
// link of a claim) and nothing else: every VM record and uid claim stays,
// and so do files of any other name or kind. A second sweep finds nothing.
func TestSweepTempsRemovesOnlyTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	r, err := newRecords(dir, 600000, 4)
	require.NoError(t, err)

	// A live VM: its record and its claim.
	require.NoError(t, r.write("vm-a", vmRecord{Binding: "b1", UnixUID: 600000, VCPUs: 1, MemoryMiB: 512}))
	uidA, err := r.claim("vm-a", "b1")
	require.NoError(t, err)
	vms, uids := filepath.Join(dir, vmsDir), filepath.Join(dir, uidsDir)
	claimA := filepath.Join(uids, strconv.FormatUint(uint64(uidA), 10))

	// Left by crashes: a record's temporary file of a VM since deleted, a
	// claim's temporary file before its link, and one after its link (a
	// second name of vm-a's claim).
	write := func(p string) {
		t.Helper()
		require.NoError(t, os.WriteFile(p, []byte(`{}`), recordPerm))
	}
	write(filepath.Join(vms, "vm-gone"+recordExt+tmpSuffix))
	write(filepath.Join(uids, claimLink+"vm-gone"))
	require.NoError(t, os.Link(claimA, filepath.Join(uids, claimLink+"vm-a")))

	// Never touched: names of another shape, a malformed VM UID, and a
	// directory of a temporary name.
	keep := []string{
		filepath.Join(vms, "notes"),
		filepath.Join(vms, "VM-UPPER"+recordExt+tmpSuffix),
		filepath.Join(uids, "claim-vm-b"),
		filepath.Join(uids, claimLink+"VM_BAD"),
	}
	for _, p := range keep {
		write(p)
	}
	require.NoError(t, os.Mkdir(filepath.Join(vms, "vm-dir"+recordExt+tmpSuffix), 0o700))
	keep = append(keep, filepath.Join(vms, "vm-dir"+recordExt+tmpSuffix))

	n, err := r.sweepTemps()
	require.NoError(t, err)
	assert.Equal(t, 3, n, "the three temporary files")

	for _, p := range []string{
		filepath.Join(vms, "vm-gone"+recordExt+tmpSuffix),
		filepath.Join(uids, claimLink+"vm-gone"),
		filepath.Join(uids, claimLink+"vm-a"),
	} {
		assert.NoFileExists(t, p)
	}
	for _, p := range keep {
		_, err := os.Lstat(p)
		assert.NoError(t, err, "%s is kept", p)
	}

	// The live VM's record and claim are intact.
	rec, ok, err := r.read("vm-a")
	require.NoError(t, err)
	require.True(t, ok, "the VM record is kept")
	assert.Equal(t, "b1", rec.Binding)
	got, c, ok, err := r.claimOf("vm-a")
	require.NoError(t, err)
	require.True(t, ok, "the uid claim is kept")
	assert.Equal(t, uidA, got)
	assert.Equal(t, uidClaim{VM: "vm-a", Binding: "b1"}, c)
	again, err := r.claim("vm-a", "b1")
	require.NoError(t, err)
	assert.Equal(t, uidA, again, "the VM keeps its uid")
	all, err := r.all()
	require.NoError(t, err)
	assert.Len(t, all, 1)

	n, err = r.sweepTemps()
	require.NoError(t, err)
	assert.Zero(t, n, "nothing is left to sweep")
}

// The sweep of an executor whose directories are missing fails, removing
// nothing: the agent then logs it and goes on.
func TestSweepTempsMissingDirectory(t *testing.T) {
	dir := t.TempDir()
	r, err := newRecords(dir, 600000, 4)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Join(dir, vmsDir)))
	n, err := r.sweepTemps()
	assert.Error(t, err)
	assert.Zero(t, n)
}
