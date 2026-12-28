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
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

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

// lostOnce is a service manager that lost the shutdown unit's file at the first
// reading and has it again after that.
type lostOnce struct{ reads int }

func (l *lostOnce) UnitState(context.Context, string) (systemd.UnitState, error) {
	l.reads++
	if l.reads == 1 {
		return systemd.UnitState{Load: "not-found", Active: "active"}, nil
	}
	return systemd.UnitState{Load: "loaded", Active: "active"}, nil
}

// The daemon's check stays no for the life of the agent once the unit's file was
// gone, and the log says what to do.
func TestVMStopCheckStaysNoAfterAnUnmerge(t *testing.T) {
	var lines []string
	log := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})
	units := &lostOnce{}
	cfg, service := &config.Config{Executor: config.ExecutorCloudHypervisor}, systemd.SocketNotifier{Addr: "/run/systemd/notify"}
	check := daemonOptions(cfg, service, units, log).VMStop
	for i := range 3 {
		if check(context.Background()) {
			t.Errorf("collection %d after the unmerge is good", i+1)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "unmerge recovery") || !strings.Contains(lines[0], "until it is restarted") {
		t.Errorf("log: %q", lines)
	}
	if !daemonOptions(cfg, service, units, log).VMStop(context.Background()) {
		t.Error("a restarted agent does not start clean")
	}
}
