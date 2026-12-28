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

package main

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
)

// noUnits is a service manager that cannot be read.
type noUnits struct{}

func (noUnits) UnitState(context.Context, string) (systemd.UnitState, error) {
	return systemd.UnitState{}, errors.New("no bus")
}

// The daemon gets the check for an agent that systemd runs and that runs real VMs, and
// it says no when it cannot read the units; no other agent is judged by them.
func TestVMStopCheckOnlyForRealVMs(t *testing.T) {
	service := systemd.SocketNotifier{Addr: "/run/systemd/notify"}
	for _, tc := range []struct {
		executor string
		n        systemd.SocketNotifier
		checked  bool
	}{
		{config.ExecutorCloudHypervisor, service, true},
		{config.ExecutorCloudHypervisor, systemd.SocketNotifier{}, false},
		{config.ExecutorNone, service, false},
	} {
		check := daemonOptions(&config.Config{Executor: tc.executor}, tc.n, noUnits{}, logr.Discard()).VMStop
		if (check != nil) != tc.checked {
			t.Fatalf("%s, socket %q: checked %v", tc.executor, tc.n.Addr, check != nil)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // no pause between the reads
		if check != nil && check(ctx) {
			t.Error("units that cannot be read count as good")
		}
	}
}
