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
	"errors"
	"strings"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/inventory"
)

// runtimeChecker is the vmm helper's CHECK_RUNTIME.
type runtimeChecker interface {
	CheckRuntime(ctx context.Context) ([]client.RuntimeFile, error)
}

var _ runtimeChecker = (*client.Client)(nil)

// runtimeFiles are the inventory's names of the helper's runtime files.
var runtimeFiles = map[pb.RuntimeFile]inventory.RuntimeFile{
	pb.RuntimeFile_RUNTIME_FILE_LAUNCHER:                  inventory.RuntimeLauncher,
	pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR:          inventory.RuntimeCloudHypervisor,
	pb.RuntimeFile_RUNTIME_FILE_CLOUD_HYPERVISOR_FIRMWARE: inventory.RuntimeFirmware,
	pb.RuntimeFile_RUNTIME_FILE_QEMU_IMG:                  inventory.RuntimeQemuImg,
}

// runtimeReasonPrefix starts the refusal reasons' value names; the log leaves
// it out.
const runtimeReasonPrefix = "RUNTIME_FILE_REASON_"

// runtimeSource is the host inventory's view of the vmm helper. The collector
// asks it from one goroutine at a time.
type runtimeSource struct {
	helper runtimeChecker
	log    logr.Logger
	// last is the outcome logged last: only a change is logged.
	last string
}

var _ inventory.RuntimeSource = (*runtimeSource)(nil)

// newRuntimeSource returns the inventory's runtime source over helper.
func newRuntimeSource(helper runtimeChecker, log logr.Logger) *runtimeSource {
	return &runtimeSource{helper: helper, log: log.WithName("inventory")}
}

// CheckRuntime implements inventory.RuntimeSource. Every error, from a helper
// that does not know the verb to one that is busy (for whatever reason: rate
// limited, checking already, or draining for a restart), stays an error: it
// says nothing about the files.
func (s *runtimeSource) CheckRuntime(ctx context.Context) (map[inventory.RuntimeFile]inventory.RuntimeResult, error) {
	files, err := s.helper.CheckRuntime(ctx)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) { // not the agent stopping
			s.logOutcome("no answer: " + runtimeErrorClass(err))
		}
		return nil, err
	}
	out := make(map[inventory.RuntimeFile]inventory.RuntimeResult, len(files))
	words := make([]string, 0, len(files))
	for _, f := range files {
		name, ok := runtimeFiles[f.File]
		if !ok {
			continue // a file the inventory does not know
		}
		word := "unknown"
		switch f.State {
		case pb.RuntimeFileState_RUNTIME_FILE_STATE_ABSENT:
			out[name], word = inventory.RuntimeResult{State: inventory.RuntimeAbsent}, "absent"
		case pb.RuntimeFileState_RUNTIME_FILE_STATE_REFUSED:
			out[name] = refusedResult(f.Reason)
			word = "refused/" + strings.ToLower(strings.TrimPrefix(f.Reason.String(), runtimeReasonPrefix))
		case pb.RuntimeFileState_RUNTIME_FILE_STATE_OK:
			out[name], word = inventory.RuntimeResult{State: inventory.RuntimeOK, SHA256: f.SHA256}, "ok"
		}
		words = append(words, string(name)+"="+word)
	}
	s.logOutcome(strings.Join(words, " "))
	return out, nil
}

// refusedResult is the inventory's result for a file refused with r. The
// helper is asked again when an installation or a restart is in progress: the
// file was being written, or the helper's binary was replaced and the helper is
// not restarted yet. A helper that drains is about to restart: what it says
// is about itself, so the file is unknown.
func refusedResult(r pb.RuntimeFileReason) inventory.RuntimeResult {
	switch r {
	case pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_DRAINING:
		return inventory.RuntimeResult{State: inventory.RuntimeUnknown, Transient: true}
	case pb.RuntimeFileReason_RUNTIME_FILE_REASON_CHANGED, pb.RuntimeFileReason_RUNTIME_FILE_REASON_HELPER_CHANGED:
		return inventory.RuntimeResult{State: inventory.RuntimeRefused, Transient: true}
	}
	return inventory.RuntimeResult{State: inventory.RuntimeRefused}
}

// runtimeErrorClass names an error for the log: a word of a closed set, never
// the error's text.
func runtimeErrorClass(err error) string {
	var refused *client.StatusError
	switch {
	case errors.Is(err, client.ErrNotSupported):
		return "not_supported"
	case errors.Is(err, client.ErrUnauthenticated):
		return "unauthenticated"
	case errors.As(err, &refused):
		return strings.ToLower(refused.Status.String())
	case errors.Is(err, client.ErrProtocol):
		return "protocol"
	}
	return "unavailable"
}

// logOutcome logs the outcome of a check when it is not the last one's.
func (s *runtimeSource) logOutcome(outcome string) {
	if outcome == s.last {
		return
	}
	s.last = outcome
	s.log.Info("host helper check of the runtime files", "outcome", outcome)
}
