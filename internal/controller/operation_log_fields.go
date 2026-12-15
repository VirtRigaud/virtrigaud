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

package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

// Structured log field names that attribute a mutation to its operation and
// fencing term. The manager, the Provider and the host agent use the same
// names, so one operation is followed across the three logs with one filter.
const (
	// logKeyOpID is the operation id, lower-case hex.
	logKeyOpID = "op_id"
	// logKeyEpoch is the counter of the fencing term epoch the manager holds
	// for the Provider when the line is logged (0: none held, or a Provider
	// that does not use fencing).
	logKeyEpoch = "epoch"
)

// opLogFields returns the log fields that attribute a line to the operation
// opID (hex) of provider: op_id and epoch. The epoch is the fencing term epoch
// the manager holds for the Provider (0 when none). Safe on a reconciler
// without host answers.
func (r *VirtualMachineReconciler) opLogFields(provider *infravirtrigaudiov1beta1.Provider, opID string) []any {
	return []any{logKeyOpID, opID, logKeyEpoch, termEpochCounter(r.HostAnswers, provider)}
}

// termEpochCounter returns the counter of the fencing term epoch h holds for
// provider, or 0 when there is no host-answer state, no Provider, or no epoch.
func termEpochCounter(h *HostAnswers, provider *infravirtrigaudiov1beta1.Provider) uint64 {
	if h == nil || provider == nil {
		return 0
	}
	e, ok := h.termEpoch(provider)
	if !ok {
		return 0
	}
	return e.Counter
}

// providerLabel is the metric label of provider: "namespace/name".
func providerLabel(provider *infravirtrigaudiov1beta1.Provider) string {
	if provider == nil {
		return ""
	}
	return provider.Namespace + "/" + provider.Name
}

// observeOutcomeUnknown records whether vm is held OutcomeUnknown (Ready=False
// with reason OperationOutcomeUnknown) in virtrigaud_operation_outcome_unknown_vms,
// and counts the entry into the hold as an OutcomeUnknown outcome of the kind
// of its attempt in flight.
func observeOutcomeUnknown(vm *infravirtrigaudiov1beta1.VirtualMachine) {
	c := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionReady)
	held := c != nil && c.Status == metav1.ConditionFalse && c.Reason == k8s.ReasonOperationOutcomeUnknown
	provider := placementProviderKey(vm).String()
	if !metrics.ObserveOutcomeUnknownHold(client.ObjectKeyFromObject(vm).String(), provider, held) {
		return
	}
	kind := "unknown"
	if a := inFlightAttempt(vm); a != nil {
		kind = string(a.Kind)
	}
	metrics.RecordOperationOutcome(provider, kind, metrics.OutcomeUnknown)
}
