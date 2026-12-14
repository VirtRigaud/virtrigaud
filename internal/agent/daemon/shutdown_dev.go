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
	"fmt"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/cgroupfs"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/layout"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/vmmfence"
)

// shutdownVMMExecutor is an executor whose VMs are real processes and that
// can stop them outside the agent (the cloudhypervisor executor).
type shutdownVMMExecutor interface {
	AttachShutdownVMM(leaves chexec.LeafReader, log logr.Logger) error
}

var _ shutdownVMMExecutor = (*chexec.Executor)(nil)

// NewShutdownStopper returns the executor of "vrtg-agent shutdown-vms": the
// configured executor, and for an executor of real VMMs (cloudhypervisor)
// its host-shutdown VMM attached, whose leaves are read by this process
// itself from the VM scope (layout.ScopeDir). The host
// helpers are not asked: they serve the agent's unit only. Without it the
// executor has no VMM and its StopAll stops nothing.
func NewShutdownStopper(cfg *config.Config, log logr.Logger) (config.Executor, error) {
	return newShutdownStopper(cfg, nil, log)
}

// newShutdownStopper is NewShutdownStopper with the VM scope's opener.
func newShutdownStopper(cfg *config.Config, openScope func() (cgroupfs.Dir, error), log logr.Logger) (config.Executor, error) {
	exec, err := cfg.NewExecutor()
	if err != nil {
		return nil, err
	}
	sx, ok := exec.(shutdownVMMExecutor)
	if !ok {
		return exec, nil
	}
	if openScope == nil {
		openScope = func() (cgroupfs.Dir, error) { return cgroupfs.Open(layout.ScopeDir, cgroupfs.Options{}) }
	}
	leaves, err := vmmfence.NewScope(vmmfence.ScopeOptions{
		VMM:       noShutdownKills{},
		Source:    ownScopeRead{open: openScope},
		OpenScope: openScope,
		Wait:      -1,
	})
	if err != nil {
		return nil, fmt.Errorf("the host-shutdown VMM's leaves: %w", err)
	}
	if err := sx.AttachShutdownVMM(leaves, log); err != nil {
		return nil, err
	}
	return exec, nil
}

// ownScopeRead is the scope source of the host-shutdown leaf reader: the
// scope directory's own inode, read by this process. Nothing is asked of the
// scope helper, and no generation is ever sent to a helper: the reader only
// reads leaves' emptiness (Absent), and its kills are refused.
type ownScopeRead struct {
	open func() (cgroupfs.Dir, error)
}

// VerifiedScope implements vmmfence.ScopeSource.
func (s ownScopeRead) VerifiedScope() (uint64, bool) {
	d, err := s.open()
	if err != nil {
		return 0, false
	}
	defer func() { _ = d.Close() }()
	ino, err := d.Ino()
	if err != nil {
		return 0, false
	}
	return ino, true
}

// noShutdownKills refuses the vmm helper's kill verbs: the host-shutdown
// stop never asks the helpers.
type noShutdownKills struct{}

// KillLeaf implements vmmfence.VMM: refused.
func (noShutdownKills) KillLeaf(context.Context, uint64, layout.Kind, string) error {
	return chexec.ErrShutdownOnly
}

// KillHelpers implements vmmfence.VMM: refused.
func (noShutdownKills) KillHelpers(context.Context, uint64, []byte) error {
	return chexec.ErrShutdownOnly
}
