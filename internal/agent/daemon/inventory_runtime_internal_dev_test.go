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
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/agent/clockfloor"
	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck/hostchecktest"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/wire"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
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

// TestRuntimeSourceRefusals: every refusal is asked about again only when an
// installation or a restart in progress explains it, and is a refusal unless
// it is about a draining helper.
func TestRuntimeSourceRefusals(t *testing.T) {
	special := map[pb.RuntimeFileReason]inventory.RuntimeResult{
		pb.RuntimeFileReason_RUNTIME_FILE_REASON_CHANGED:         {State: inventory.RuntimeRefused, Transient: true},
		pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_CHANGED:  {State: inventory.RuntimeRefused, Transient: true},
		pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_DRAINING: {State: inventory.RuntimeUnknown, Transient: true},
	}
	for n := range pb.RuntimeFileReason_name {
		reason := pb.RuntimeFileReason(n)
		want, ok := special[reason]
		if !ok {
			want = inventory.RuntimeResult{State: inventory.RuntimeRefused}
		}
		s := newRuntimeSource(&fakeChecker{files: []client.RuntimeFile{{File: pb.RuntimeFile_RUNTIME_FILE_LAUNCHER,
			State: pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED, Reason: reason}}}, logr.Discard())
		got, err := s.CheckRuntime(context.Background())
		require.NoError(t, err)
		assert.Equal(t, want, got[inventory.RuntimeLauncher], reason.String())
	}
}

// serveHelpers answers IDENTIFY and CHECK_RUNTIME (qemu-img OK with sum, the
// rest absent) on every required role's socket in a new directory.
func serveHelpers(t *testing.T, configDigest, sum []byte) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vhs") // short enough for a socket path
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	answer := func(r role.Role, req *pb.Request) *pb.Response {
		resp := &pb.Response{RequestId: req.GetRequestId(), Status: pb.Status_OK}
		if req.GetCheckRuntime() == nil {
			resp.Result = &pb.Response_Identity{Identity: &pb.Identity{ProtocolVersion: uint32(wire.ProtocolVersion), Role: r.String(),
				HelperVersion: "test", ConfigDigest: configDigest}}
			return resp
		}
		rep := &pb.RuntimeReport{}
		for _, f := range role.RuntimeFiles() {
			res := &pb.RuntimeFileResult{File: f, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_ABSENT}
			if f == pb.RuntimeFile_RUNTIME_FILE_QEMU_IMG {
				res.State, res.Sha256 = pb.RuntimeFileState_RUNTIME_FILE_STATE_OK, sum
			}
			rep.Files = append(rep.Files, res)
		}
		resp.Result = &pb.Response_Runtime{Runtime: rep}
		return resp
	}
	for _, r := range role.Required() {
		l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: filepath.Join(dir, r.String()+".sock"), Net: "unixpacket"})
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				c, err := l.AcceptUnix()
				if err != nil {
					return
				}
				if msg, _, err := wire.Recv(c, wire.MaxRequest, 0); err == nil {
					if req, err := wire.DecodeRequest(msg); err == nil {
						if b, err := wire.EncodeResponse(answer(r, req)); err == nil {
							_ = wire.Send(c, b, nil)
						}
					}
				}
				_ = c.Close()
			}
		}()
		t.Cleanup(func() { _ = l.Close(); <-done })
	}
	return dir
}

// TestHostHelperModesGiveTheInventoryItsSource: with --dev-host-helper=identify
// and storage alike, the inventory asks the vmm helper that identified; off, it
// has no source, and helpers that do not identify leave none.
func TestHostHelperModesGiveTheInventoryItsSource(t *testing.T) {
	sample, err := os.ReadFile("../../../packaging/helper/helper.json")
	require.NoError(t, err)
	probe := &hostchecktest.Fake{Files: map[string]hostcheck.FileInfo{
		"/":                     {Mode: fs.ModeDir | 0o755},
		"/usr":                  {Mode: fs.ModeDir | 0o755},
		"/usr/share":            {Mode: fs.ModeDir | 0o755},
		"/usr/share/virtrigaud": {Mode: fs.ModeDir | 0o755},
		hsconfig.ImagePath:      {Mode: 0o644},
	}, Content: map[string][]byte{hsconfig.ImagePath: sample}}
	hc, err := loadHelperConfig(probe)
	require.NoError(t, err)
	sum := bytes.Repeat([]byte{9}, 32)
	dir := serveHelpers(t, hc.Digest(), sum)
	old := newHelperClient
	t.Cleanup(func() { newHelperClient = old })
	newHelperClient = func(o client.Options) *client.Client {
		o.Dir, o.ServerUID = dir, func(*net.UnixConn) (uint32, error) { return 0, nil }
		o.Labels = hsconfig.HelperLabels{}
		return client.New(o)
	}
	run := func(mode string) (*daemon, error) {
		d := &daemon{o: Options{Config: &config.Config{DevHostHelper: mode}, Probe: probe}, log: logr.Discard()}
		_, err := d.checkHostHelpers(context.Background())
		return d, err
	}
	for _, mode := range []string{config.HostHelperIdentify, config.HostHelperStorage} {
		d, err := run(mode)
		require.NoError(t, err, mode)
		require.NotNil(t, d.runtime, mode)
		got, err := d.runtime.CheckRuntime(context.Background())
		require.NoError(t, err, mode)
		assert.Equal(t, inventory.RuntimeResult{State: inventory.RuntimeOK, SHA256: sum}, got[inventory.RuntimeQemuImg], mode)
	}
	d, err := run(config.HostHelperOff)
	require.NoError(t, err)
	assert.Nil(t, d.runtime)
	dir = t.TempDir()
	for _, mode := range []string{config.HostHelperIdentify, config.HostHelperStorage} {
		d, err := run(mode)
		require.Error(t, err, mode)
		assert.Nil(t, d.runtime, mode)
	}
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

// drainingChecker is a helper that drains for its restart until it was asked
// drains times, then answers that every file is OK with digest sum.
type drainingChecker struct {
	draining func() ([]client.RuntimeFile, error)
	drains   int
	calls    int
	sums     map[pb.RuntimeFile][]byte
}

func (d *drainingChecker) CheckRuntime(context.Context) ([]client.RuntimeFile, error) {
	d.calls++
	if d.calls <= d.drains {
		return d.draining()
	}
	return d.answer(), nil
}

func (d *drainingChecker) answer() []client.RuntimeFile {
	var out []client.RuntimeFile
	for _, f := range role.RuntimeFiles() {
		out = append(out, client.RuntimeFile{File: f, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_OK, SHA256: d.sums[f]})
	}
	return out
}

// TestRuntimeSourceDrainingHelper: a helper that drains for its restart says
// so for the whole request (BUSY), or for the launcher only. Either way the
// launcher is unknown, never refused, good or absent, and the collector asks
// again until the restarted helper answers.
func TestRuntimeSourceDrainingHelper(t *testing.T) {
	launcher := bytes.Repeat([]byte{7}, 32)
	for name, whole := range map[string]bool{"the whole request is busy": true, "the launcher's reason": false} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				drains int
				state  providerv1.ComponentState
				reason string
			}{
				{1, providerv1.ComponentState_COMPONENT_STATE_READY, ""},
				{1 << 30, providerv1.ComponentState_COMPONENT_STATE_UNHEALTHY, inventory.ReasonSocketUnanswered},
			} {
				h := &drainingChecker{drains: tc.drains, sums: map[pb.RuntimeFile][]byte{pb.RuntimeFile_RUNTIME_FILE_LAUNCHER: launcher}}
				h.draining = func() ([]client.RuntimeFile, error) {
					if whole {
						return nil, &client.StatusError{Status: pb.Status_BUSY, Reason: role.ReasonDraining}
					}
					files := h.answer()
					files[0] = client.RuntimeFile{File: pb.RuntimeFile_RUNTIME_FILE_LAUNCHER, State: pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED,
						Reason: pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_DRAINING}
					return files, nil
				}
				root := t.TempDir()
				dir := filepath.Join(root, inventory.ReadOnlyManifestDir)
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "launcher.json"), []byte(fmt.Sprintf(
					`{"schemaVersion":1,"component":"virtrigaud-launcher","version":"1.0","files":{"vrtg-launcher":"sha256:%x"}}`, launcher)), 0o600))
				window := time.Duration(0) // the default: longer than one pause
				if tc.drains > 1 {
					window = time.Nanosecond
				}
				c, err := inventory.New(inventory.Options{FS: inventory.OSFS{Root: root}, Host: inventory.SystemHost{}, Boot: clockfloor.SystemBootClock{},
					Runtime: newRuntimeSource(h, logr.Discard()), RuntimeWindow: window})
				require.NoError(t, err)
				c.CollectNow(context.Background())
				found := false
				for _, comp := range c.Inventory(1).GetComponents() {
					if comp.GetName() == "virtrigaud-launcher" {
						found = true
						assert.Equal(t, tc.state, comp.GetState())
						assert.Equal(t, tc.reason, comp.GetStateReason())
					}
				}
				assert.True(t, found)
			}
		})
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
