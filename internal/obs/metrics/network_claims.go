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

// networkClaimsOrphanedTotal counts the address claims the manager marked
// Orphaned: their owner VirtualMachine is gone without proof that no host
// still authorises the address. Each is held until an approved recovery
// request releases it; every increment needs an administrator's attention.
// No labels (no tenant, VM or address).
var networkClaimsOrphanedTotal = registerer.NewCounter(prometheus.CounterOpts{
	Name: "virtrigaud_network_claims_orphaned_total",
	Help: "Network address claims marked Orphaned (owner VM gone without proof the address is unused); each is held until an approved recovery request releases it.",
})

// RecordNetworkClaimOrphaned counts one claim marked Orphaned.
func RecordNetworkClaimOrphaned() { networkClaimsOrphanedTotal.Inc() }
