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

package daemon_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/setaside"
)

// refusedStart starts the agent and wants the start refused with reason, and
// no store made.
func (h *host) refusedStart(when, reason string) {
	h.t.Helper()
	r := h.start()
	select {
	case err := <-r.done:
		if !errors.Is(err, daemon.ErrStartRefused) || !strings.Contains(err.Error(), reason) {
			h.t.Fatalf("%s: the agent stopped with %v, want a refusal %s", when, err, reason)
		}
	case <-time.After(10 * time.Second):
		h.t.Fatalf("%s: the agent started", when)
	}
	for _, name := range journal.StoreFiles() {
		if exists(h.t, filepath.Join(h.stateDir, name)) {
			h.t.Fatalf("%s: the refused start made %s", when, name)
		}
	}
}

// TestStartRefusedWhileAStoreIsSetAside: in every build, the agent starts no
// fresh store while the record of a set-aside says it is not finished, cannot
// be read, or names a store as late as the certificate.
func TestStartRefusedWhileAStoreIsSetAside(t *testing.T) {
	for name, content := range map[string]string{
		"unfinished": `{"version":1,"phase":"moving","archive":"a","reason":"io_error","enrolments":[],"lastStartEpoch":0,"startedAt":""}`,
		"unreadable": "{",
		"unknown":    `{"version":2,"phase":"moved","archive":"a","reason":"io_error","enrolments":[],"lastStartEpoch":0,"startedAt":""}`,
		"old":        `{"version":1,"phase":"moved","archive":"a","reason":"io_error","enrolments":[],"lastStartEpoch":1000,"startedAt":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			if err := os.WriteFile(filepath.Join(h.stateDir, setaside.RecordFile), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			h.refusedStart(name, daemon.ReasonStoreSetAside)
		})
	}
}
