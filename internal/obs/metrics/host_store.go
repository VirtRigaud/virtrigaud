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

package metrics

import "github.com/prometheus/client_golang/prometheus"

// Operation store capacity of the per-host agents (development builds only):
// for each Host, the live size and the size threshold its agent's last
// verified answer reported (HostAnswer.store_capacity), the same report the
// AgentStorePressure condition is set from. A Host has a series only while
// its last verified answer measured the store: an answer that does not
// measure it, a heartbeat without a verified answer, a Host no longer polled
// for signed answers and a deleted Host remove its series, so a value is
// never older than the last verified answer. The labels are the Host's
// namespace and name only.
var (
	hostAgentStoreLiveBytes = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_store_live_bytes",
			Help: "Live size in bytes of a Host's per-host agent operation store, from the agent's last verified answer; above virtrigaud_host_agent_store_threshold_bytes the agent refuses new operations (STORE_FULL). By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
	hostAgentStoreThresholdBytes = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_store_threshold_bytes",
			Help: "Size threshold in bytes of a Host's per-host agent operation store, from the agent's last verified answer. By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
)

// SetHostAgentStore publishes the live size and the threshold of the Host
// namespace/host's agent store, as its last verified answer measured them.
func SetHostAgentStore(namespace, host string, liveBytes, thresholdBytes uint64) {
	hostAgentStoreLiveBytes.WithLabelValues(namespace, host).Set(float64(liveBytes))
	hostAgentStoreThresholdBytes.WithLabelValues(namespace, host).Set(float64(thresholdBytes))
}

// DeleteHostAgentStore removes the store capacity series of the Host
// namespace/host: its size is no longer known as of a verified answer.
func DeleteHostAgentStore(namespace, host string) {
	hostAgentStoreLiveBytes.DeleteLabelValues(namespace, host)
	hostAgentStoreThresholdBytes.DeleteLabelValues(namespace, host)
}

// Free space of the filesystem of the per-host agents' state directories
// (development builds only), from the same verified answers and with the same
// life as the store capacity series above: a Host has them only while its
// last verified answer measured the filesystem (AgentStateDiskPressure is
// then True or False); while the measurement fails on a ready agent it has
// the refusing and not_measured series only. A filesystem without a fixed number of inodes has no
// inode series.
var (
	hostAgentStateDiskFreeBytes = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_state_disk_free_bytes",
			Help: "Free space in bytes of the filesystem of a Host's per-host agent state directory, from the agent's last verified answer. By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
	hostAgentStateDiskReserveBytes = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_state_disk_reserve_bytes",
			Help: "Free space in bytes below which a Host's per-host agent refuses new operations (STATE_DISK_LOW), until twice as much is free, from the agent's last verified answer. By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
	hostAgentStateDiskFreeInodes = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_state_disk_free_inodes",
			Help: "Free inodes of the filesystem of a Host's per-host agent state directory, from the agent's last verified answer; no series for a filesystem without a fixed number of inodes. By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
	hostAgentStateDiskReserveInodes = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_state_disk_reserve_inodes",
			Help: "Free inodes below which a Host's per-host agent refuses new operations (STATE_DISK_LOW), until twice as many are free, from the agent's last verified answer. By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
	hostAgentStateDiskRefusing = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_state_disk_refusing",
			Help: "1 while a Host's per-host agent refuses new operations because its state directory's filesystem is low on free space or inodes, or cannot be measured (STATE_DISK_LOW), otherwise 0, from the agent's last verified answer. By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
	hostAgentStateDiskNotMeasured = registerer.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "virtrigaud_host_agent_state_disk_not_measured",
			Help: "1 while a Host's ready per-host agent cannot measure the filesystem of its state directory and refuses new operations for it, 0 while it measures it, from the agent's last verified answer; no series for an agent that takes no operation anyway (quarantined, not ready, a release build). By namespace and host (development builds only).",
		},
		[]string{"namespace", "host"},
	)
	hostAgentStateDiskGauges = []*prometheus.GaugeVec{hostAgentStateDiskFreeBytes, hostAgentStateDiskReserveBytes,
		hostAgentStateDiskFreeInodes, hostAgentStateDiskReserveInodes, hostAgentStateDiskRefusing,
		hostAgentStateDiskNotMeasured}
)

// HostAgentStateDisk is one measured state filesystem report.
type HostAgentStateDisk struct {
	FreeBytes, ReserveBytes, FreeInodes, ReserveInodes uint64
	// InodesLimited is false for a filesystem without a fixed number of
	// inodes.
	InodesLimited bool
	// Refusing: the agent refuses new operations for it.
	Refusing bool
}

// SetHostAgentStateDisk publishes the state filesystem of the Host
// namespace/host as its last verified answer measured it.
func SetHostAgentStateDisk(namespace, host string, d HostAgentStateDisk) {
	hostAgentStateDiskFreeBytes.WithLabelValues(namespace, host).Set(float64(d.FreeBytes))
	hostAgentStateDiskReserveBytes.WithLabelValues(namespace, host).Set(float64(d.ReserveBytes))
	refusing := 0.0
	if d.Refusing {
		refusing = 1
	}
	hostAgentStateDiskRefusing.WithLabelValues(namespace, host).Set(refusing)
	hostAgentStateDiskNotMeasured.WithLabelValues(namespace, host).Set(0)
	if !d.InodesLimited {
		hostAgentStateDiskFreeInodes.DeleteLabelValues(namespace, host)
		hostAgentStateDiskReserveInodes.DeleteLabelValues(namespace, host)
		return
	}
	hostAgentStateDiskFreeInodes.WithLabelValues(namespace, host).Set(float64(d.FreeInodes))
	hostAgentStateDiskReserveInodes.WithLabelValues(namespace, host).Set(float64(d.ReserveInodes))
}

// SetHostAgentStateDiskNotMeasured publishes that the ready agent of the Host
// namespace/host cannot measure its state filesystem: it refuses new
// operations, and its numbers are not known, so their series are removed.
func SetHostAgentStateDiskNotMeasured(namespace, host string) {
	for _, g := range hostAgentStateDiskGauges {
		if g != hostAgentStateDiskNotMeasured && g != hostAgentStateDiskRefusing {
			g.DeleteLabelValues(namespace, host)
		}
	}
	hostAgentStateDiskRefusing.WithLabelValues(namespace, host).Set(1)
	hostAgentStateDiskNotMeasured.WithLabelValues(namespace, host).Set(1)
}

// DeleteHostAgentStateDisk removes the state filesystem series of the Host
// namespace/host.
func DeleteHostAgentStateDisk(namespace, host string) {
	for _, g := range hostAgentStateDiskGauges {
		g.DeleteLabelValues(namespace, host)
	}
}
