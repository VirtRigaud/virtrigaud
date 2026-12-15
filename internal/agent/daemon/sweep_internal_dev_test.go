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

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"
)

// The agent's start-up sweep reaches the cloudhypervisor executor: the
// temporary files a crash left in its state directory are removed (and
// logged), its other files are kept; an executor without a sweep is left
// alone.
func TestSweepExecutorTemps(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	rt, err := os.MkdirTemp(home, ".chd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(rt) })
	state := t.TempDir()
	e, err := chexec.New(chexec.Options{StateDir: state, RuntimeDir: rt, Pool: "pool-a", UIDBase: 300000, UIDCount: 10,
		Firmware: "/etc/passwd"})
	require.NoError(t, err)

	tmp := filepath.Join(state, "vms", "vm-gone.json.tmp")
	claimTmp := filepath.Join(state, "uids", ".claim-vm-gone")
	record := filepath.Join(state, "vms", "vm-a.json")
	for _, p := range []string{tmp, claimTmp, record} {
		require.NoError(t, os.WriteFile(p, []byte(`{}`), 0o600))
	}

	var logged []string
	log := funcr.New(func(prefix, args string) { logged = append(logged, args) }, funcr.Options{})
	sweepExecutorTemps(e, log)
	assert.NoFileExists(t, tmp)
	assert.NoFileExists(t, claimTmp)
	assert.FileExists(t, record, "a VM record is never swept")
	require.Len(t, logged, 1)
	assert.True(t, strings.Contains(logged[0], `"removed"=2`), logged[0])

	logged = nil
	sweepExecutorTemps(e, log)
	assert.Empty(t, logged, "nothing to sweep, nothing logged")

	// An executor without a sweep (the fakestorage one) is not an error.
	var _ tempSweeper = e
	fs, err := fakestorage.New(fakestorage.Options{Dir: t.TempDir(), Pool: "pool-a", UIDBase: 200000, UIDCount: 10})
	require.NoError(t, err)
	sweepExecutorTemps(fs, log)
	assert.Empty(t, logged)
}
