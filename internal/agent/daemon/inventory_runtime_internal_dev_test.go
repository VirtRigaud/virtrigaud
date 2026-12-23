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
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
)

// fakeChecker answers CHECK_RUNTIME.
type fakeChecker struct {
	files []client.RuntimeFile
	err   error
}

func (f *fakeChecker) CheckRuntime(context.Context) ([]client.RuntimeFile, error) {
	return f.files, f.err
}

// TestRuntimeSourceAnswers: each outcome of the helper becomes the inventory's
// own, for the same file.
func TestRuntimeSourceAnswers(t *testing.T) {
	sum := bytes.Repeat([]byte{7}, 32)
	var lines []string
	log := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})
	c := &fakeChecker{files: []client.RuntimeFile{
		{File: pb.RuntimeFile_RUNTIME_FILE_LAUNCHER, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED, Reason: pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_CHANGED},
		{File: pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_OK, SHA256: sum},
		{File: pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR_FIRMWARE, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED, Reason: pb.RuntimeFileReason_RUNTIME_FILE_REASON_MODE},
		{File: pb.RuntimeFile_RUNTIME_FILE_QEMU_IMG, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_ABSENT},
	}}
	s := newRuntimeSource(c, log)
	want := map[inventory.RuntimeFile]inventory.RuntimeResult{
		inventory.RuntimeLauncher:        {State: inventory.RuntimeRefused, Transient: true},
		inventory.RuntimeCloudHypervisor: {State: inventory.RuntimeOK, SHA256: sum},
		inventory.RuntimeFirmware:        {State: inventory.RuntimeRefused},
		inventory.RuntimeQemuImg:         {State: inventory.RuntimeAbsent},
	}
	for range 2 {
		got, err := s.CheckRuntime(context.Background())
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	require.Len(t, lines, 1, "only a change is logged")
	assert.Contains(t, lines[0], "launcher=refused/helper_changed cloud-hypervisor=ok firmware=refused/mode qemu-img=absent")

	// A state a newer helper adds is not an answer about the file.
	c.files = []client.RuntimeFile{{File: pb.RuntimeFile_RUNTIME_FILE_LAUNCHER, State: 99}, {File: 99}}
	got, err := s.CheckRuntime(context.Background())
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestRuntimeSourceErrors: a helper that is too old, busy, out of time,
// unauthenticated or gone is an error, never an answer, and the log names its
// class without the error's text.
func TestRuntimeSourceErrors(t *testing.T) {
	const secret = "/run/some/path"
	for word, err := range map[string]error{
		"not_supported":   fmt.Errorf("%s: %w", secret, client.ErrNotSupported),
		"busy":            &client.StatusError{Status: pb.Status_BUSY, Reason: role.ReasonCheckRunning},
		"timeout":         &client.StatusError{Status: pb.Status_TIMEOUT, Reason: role.ReasonDeadline},
		"unauthenticated": fmt.Errorf("%s: %w", secret, client.ErrUnauthenticated),
		"protocol":        fmt.Errorf("%s: %w", secret, client.ErrProtocol),
		"unavailable":     errors.New("dial " + secret + ": connection refused"),
	} {
		var lines []string
		s := newRuntimeSource(&fakeChecker{err: err}, funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{}))
		got, gerr := s.CheckRuntime(context.Background())
		require.ErrorIs(t, gerr, err, word)
		assert.Nil(t, got, word)
		require.Len(t, lines, 1, word)
		assert.Contains(t, lines[0], "no answer: "+word)
		assert.NotContains(t, lines[0], secret)
	}
}

// TestRuntimeFilesAreAllMapped: the inventory knows every file the helper
// answers, each under its own name.
func TestRuntimeFilesAreAllMapped(t *testing.T) {
	names := map[inventory.RuntimeFile]bool{}
	for _, f := range role.RuntimeFiles() {
		names[runtimeFiles[f]] = true
	}
	assert.Len(t, names, len(role.RuntimeFiles()))
	assert.False(t, names[""])
	for v, name := range pb.RuntimeFileReason_name {
		assert.True(t, strings.HasPrefix(name, runtimeReasonPrefix), "%d", v)
	}
}

// TestNewInventoryAsksTheHelper: the collector the agent builds asks the
// source checkHostHelpers left, and without one runs none.
func TestNewInventoryAsksTheHelper(t *testing.T) {
	const unanswered = inventory.ReasonNotDeclared
	c := &fakeChecker{files: []client.RuntimeFile{
		{File: pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED, Reason: pb.RuntimeFileReason_RUNTIME_FILE_REASON_MODE},
	}}
	for _, tc := range []struct {
		src    inventory.RuntimeSource
		reason string
	}{{nil, unanswered}, {newRuntimeSource(c, funcr.New(func(_, _ string) {}, funcr.Options{})), inventory.ReasonPresentUndeclared}} {
		d := &daemon{o: Options{Config: &config.Config{}, InventoryRoot: t.TempDir()}, runtime: tc.src}
		coll, err := d.newInventory()
		require.NoError(t, err)
		coll.CollectNow(context.Background())
		found := false
		for _, comp := range coll.Inventory(1).GetComponents() {
			if comp.GetName() == "cloud-hypervisor" {
				found = true
				assert.Equal(t, tc.reason, comp.GetStateReason())
			}
		}
		assert.True(t, found)
	}
}
