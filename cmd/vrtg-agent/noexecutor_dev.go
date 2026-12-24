//go:build virtrigaud_dev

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
	"log/slog"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
)

// logNoExecutor reports, in a development build, that shutdown-vms has no
// executor: it stopped nothing and did not look for VMs. The advice is for
// an agent that runs a real executor through a drop-in.
func logNoExecutor(log logr.Logger) {
	slog.New(logr.ToSlogHandler(log)).Warn("no executor is configured for shutdown-vms, so it stopped nothing and did not look for VMs; "+
		"if this host runs VMs through the agent, give this unit the same executor flags as vrtg-agent.service "+
		"in a drop-in that resets ExecStop (see docs/per-host-agent-development.md), or the VM scope's stop will kill them",
		"executor", config.ExecutorNone)
}
