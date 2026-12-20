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
