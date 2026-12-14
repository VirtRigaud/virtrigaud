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

// networkClaimsUnreleasedDeletesTotal counts reconciles that found a claim
// deleted without the manager's release mark (by someone else while the
// claims admission policy was absent, or by the API server deleting the
// CRD). The claim keeps its finalizer and its address stays taken; an
// administrator must find out who deleted it.
var networkClaimsUnreleasedDeletesTotal = registerer.NewCounter(prometheus.CounterOpts{
	Name: "virtrigaud_network_claims_unreleased_deletes_total",
	Help: "Reconciles of network address claims deleted without the manager's release mark; the claim keeps its finalizer and its address stays taken.",
})

// RecordNetworkClaimUnreleasedDelete counts one such reconcile.
func RecordNetworkClaimUnreleasedDelete() { networkClaimsUnreleasedDeletesTotal.Inc() }

// networkClaimsPolicyUnverifiedTotal counts claim changes the manager did
// not make because the claims admission policy is missing or differs from
// the expected one.
var networkClaimsPolicyUnverifiedTotal = registerer.NewCounter(prometheus.CounterOpts{
	Name: "virtrigaud_network_claims_policy_unverified_total",
	Help: "Network address claim changes not made because the claims admission policy is missing or not as expected.",
})

// RecordNetworkClaimPolicyUnverified counts one claim change not made.
func RecordNetworkClaimPolicyUnverified() { networkClaimsPolicyUnverifiedTotal.Inc() }
