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
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
)

// shutdownConfig is the configuration of "vrtg-agent shutdown-vms" for the
// cloudhypervisor executor, as the shutdown unit's flags give it.
func shutdownConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	rt, err := os.MkdirTemp(home, ".chsd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(rt) })
	sc := filepath.Join(dir, "storage.json")
	require.NoError(t, os.WriteFile(sc, []byte(`{"pools":[{"name":"pool-a","path":"/srv/pool-a"}],"defaultPool":"pool-a",`+
		`"vmUIDBase":200000,"vmUIDCount":1000,"cloudHypervisor":{"firmware":"/etc/passwd","runtimeDir":"`+rt+`"}}`), 0o600))
	fs := flag.NewFlagSet("shutdown-vms", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cfg := config.Register(fs)
	require.NoError(t, fs.Parse([]string{"--executor=cloudhypervisor", "--dev-storage-config=" + sc,
		"--dev-host-helper=storage", "--state-dir=" + dir}))
	require.NoError(t, cfg.Validate())
	return cfg
}

// fakeScope is a VM scope directory with a vms/ parent, opened as cgroup v2.
func fakeScope(t *testing.T) (string, func() (cgroupfs.Dir, error)) {
	t.Helper()
	scope := filepath.Join(t.TempDir(), layout.ScopeUnit)
	require.NoError(t, os.MkdirAll(filepath.Join(scope, layout.VMsDir), 0o700))
	return scope, func() (cgroupfs.Dir, error) {
		return cgroupfs.Open(scope, cgroupfs.Options{Statfs: func(_ int, st *unix.Statfs_t) error {
			st.Type = unix.CGROUP2_SUPER_MAGIC
			return nil
		}})
	}
}

// The shutdown command's executor, built from the configuration as the
// shutdown unit builds it, has a VMM: its StopAll runs. The executor alone
// (what shutdown-vms built before) refuses StopAll with ErrNoVMM, so a host
// shutdown stopped no VM and the VM scope's stop killed them.
func TestShutdownStopperCloudHypervisor(t *testing.T) {
	ctx := context.Background()
	cfg := shutdownConfig(t)

	bare, err := cfg.NewExecutor()
	require.NoError(t, err)
	require.ErrorIs(t, bare.StopAll(ctx), chexec.ErrNoVMM, "the executor alone has no VMM")

	scope, open := fakeScope(t)
	x, err := newShutdownStopper(cfg, open, logr.Discard())
	require.NoError(t, err)
	s, ok := x.(*chexec.Executor)
	require.True(t, ok)
	require.NoError(t, s.StopAll(ctx), "no VM: nothing to stop")

	// Its VMM reads the leaves of the VM scope itself: an empty leaf is no
	// VM; a populated one is a VMM (here unreachable, so unknown).
	leaf := filepath.Join(scope, layout.VMsDir, "vm-a")
	require.NoError(t, os.Mkdir(leaf, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(leaf, layout.FileEvents), []byte("populated 0\n"), 0o600))
	st, err := s.Describe(ctx, "vm-a")
	require.NoError(t, err)
	assert.False(t, st.Exists)
	require.NoError(t, os.WriteFile(filepath.Join(leaf, layout.FileEvents), []byte("populated 1\n"), 0o600))
	_, err = s.Describe(ctx, "vm-a")
	assert.Error(t, err, "a populated leaf whose API socket does not answer is unknown")

	// A missing VM scope is unknown, never empty.
	require.NoError(t, os.RemoveAll(scope))
	_, err = s.Describe(ctx, "vm-a")
	assert.Error(t, err)

	// The production entry point builds the same.
	p, err := NewShutdownStopper(cfg, logr.Discard())
	require.NoError(t, err)
	assert.IsType(t, &chexec.Executor{}, p)
}

// The host-shutdown leaf reader never asks the vmm helper to kill.
func TestNoShutdownKills(t *testing.T) {
	assert.ErrorIs(t, noShutdownKills{}.KillLeaf(context.Background(), 1, layout.KindVM, "vm-a"), chexec.ErrShutdownOnly)
	assert.ErrorIs(t, noShutdownKills{}.KillHelpers(context.Background(), 1, nil), chexec.ErrShutdownOnly)
}
