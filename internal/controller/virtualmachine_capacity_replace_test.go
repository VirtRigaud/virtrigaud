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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// capRefusedVM is an unbound VM whose latest Create the host refused with outcome
// and reason at refused.
func capRefusedVM(outcome infravirtrigaudiov1beta1.OperationAttemptOutcome, reason string, refused time.Time) *infravirtrigaudiov1beta1.VirtualMachine {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{}
	vm.Status.Placement = &infravirtrigaudiov1beta1.PlacementStatus{PendingHost: "h2"}
	vm.Status.OperationAttempts = []infravirtrigaudiov1beta1.OperationAttempt{{Kind: infravirtrigaudiov1beta1.OperationAttemptKindCreate,
		Attempt: 3, HostID: "h2", Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal, Outcome: outcome,
		OutcomeReason: reason, LastTransitionTime: metav1.NewTime(refused)}}
	return vm
}

// Only a recent, signed capacity refusal of the latest Create of an unbound
// VM leaves its host out, and only while another schedulable host is left.
func TestCapacityExcludedHost(t *testing.T) {
	now := time.Now()
	clean := infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedClean
	assert.Equal(t, "h2", capacityExcludedHost(capRefusedVM(clean, operationOutcomeHostCapacity, now.Add(-time.Minute)), now))
	assert.Empty(t, capacityExcludedHost(capRefusedVM(clean, operationOutcomeHostCapacity, now.Add(-capacityExclusionWindow)), now), "window over")
	assert.Empty(t, capacityExcludedHost(capRefusedVM(clean, "not_performed", now), now), "another reason")
	assert.Empty(t, capacityExcludedHost(capRefusedVM(infravirtrigaudiov1beta1.OperationAttemptOutcomeFailedDirty, operationOutcomeHostCapacity, now), now))
	bound := capRefusedVM(clean, operationOutcomeHostCapacity, now)
	bound.Status.ID = "vm-1"
	assert.Empty(t, capacityExcludedHost(bound, now), "a VM with an id is never re-placed")
	inflight := capRefusedVM(clean, operationOutcomeHostCapacity, now)
	inflight.Status.OperationAttempts[0].Phase = infravirtrigaudiov1beta1.OperationAttemptPhaseSent
	assert.Empty(t, capacityExcludedHost(inflight, now), "an attempt in flight")

	host := func(name string, schedulable bool) infravirtrigaudiov1beta1.Host {
		h := infravirtrigaudiov1beta1.Host{}
		h.Name, h.Spec.Schedulable = name, schedulable
		return h
	}
	assert.Equal(t, []string{"x", "h2"}, withCapacityExclusion([]string{"x"}, "h2",
		[]infravirtrigaudiov1beta1.Host{host("h2", true), host("h3", true)}))
	assert.Equal(t, []string{"x"}, withCapacityExclusion([]string{"x"}, "h2",
		[]infravirtrigaudiov1beta1.Host{host("h2", true), host("h3", false), host("x", true)}), "no other schedulable, unexcluded host")
	assert.Nil(t, withCapacityExclusion(nil, "", []infravirtrigaudiov1beta1.Host{host("h3", true)}))
}
