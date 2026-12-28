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
	"flag"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/daemon"
	"github.com/projectbeskar/virtrigaud/internal/agent/systemd"
	"github.com/projectbeskar/virtrigaud/internal/version"
)

// shutdownReadEvery is how often the agent asks systemd whether the host is
// shutting down, while operations arrive.
const shutdownReadEvery = time.Second

// runCommand runs the agent until SIGTERM or SIGINT. Exit status 0 after a
// graceful stop, 1 when the start is refused or the agent fails, 2 for bad
// flags.
func runCommand(args []string, log logr.Logger, stderr io.Writer) int {
	// First: the descriptors systemd gave back from the file descriptor
	// store become close-on-exec before anything could start a child.
	held, err := systemd.ListenFDs()
	if err != nil {
		log.Error(err, "the descriptors systemd passed")
		return 1
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg := config.Register(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := cfg.Validate(); err != nil {
		log.Error(err, "invalid configuration")
		return 2
	}
	exec, err := cfg.NewExecutor()
	if err != nil {
		log.Error(err, "executor")
		return 1
	}
	dev, err := cfg.LoadDevEnrolment()
	if err != nil {
		log.Error(err, "development enrolment")
		return 1
	}
	log.Info("starting", "version", version.String(), "developmentBuild", config.DevBuild, "executor", cfg.Executor)

	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	watch := systemd.NewShutdownWatch(systemd.Systemctl{}, shutdownReadEvery)
	watch.OnReadError(func(err error) {
		log.Error(err, "cannot read systemd's state: the agent's refusal of new operations at a host shutdown is off until it can")
	})
	o := daemonOptions(cfg, systemd.NewNotifier(), systemd.Systemctl{}, log)
	o.Executor, o.DevEnrolment, o.HeldFDs, o.ShuttingDown = exec, dev, held, watch.ShuttingDown
	err = daemon.Run(context.Background(), o, signals)
	if err != nil {
		if !errors.Is(err, daemon.ErrStartRefused) {
			log.Error(err, "the agent stopped")
		}
		return 1
	}
	return 0
}

// daemonOptions returns the daemon's options that follow from the
// configuration and from how systemd runs the agent.
func daemonOptions(cfg *config.Config, n systemd.SocketNotifier, r systemd.UnitReader, log logr.Logger) daemon.Options {
	return daemon.Options{Config: cfg, Notifier: n, VMStop: vmStopCheck(cfg, n, r, log), Log: log, Version: version.Version}
}

// vmStopCheck returns the check that the unit that stops the agent's VMs at a
// host shutdown is loaded and active, or nil when there is nothing to check: an executor that runs no
// real VMs, or an agent that systemd does not run (it passes no notification
// socket), whose host's units say nothing about it.
func vmStopCheck(cfg *config.Config, n systemd.SocketNotifier, r systemd.UnitReader, log logr.Logger) func(context.Context) bool {
	if cfg.Executor != config.ExecutorCloudHypervisor || n.Addr == "" {
		return nil
	}
	return systemd.NewVMStopCheck(r, func(err error) {
		if err != nil {
			log.Error(err, "the host is reported not ready: the unit that stops the VMs at a host shutdown is not known to be loaded and active", "unit", systemd.VMShutdownUnit)
			return
		}
		log.Info("the unit that stops the VMs at a host shutdown is loaded and active", "unit", systemd.VMShutdownUnit)
	}).Armed
}
