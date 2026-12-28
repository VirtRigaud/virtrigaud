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

// notTakenAttempt is a delivered Delete without a receipt.
func notTakenAttempt() *infravirtrigaudiov1beta1.OperationAttempt {
	return &infravirtrigaudiov1beta1.OperationAttempt{OpID: "op", Kind: infravirtrigaudiov1beta1.OperationAttemptKindDelete, Attempt: 1,
		HostID: "host-alpha", Phase: infravirtrigaudiov1beta1.OperationAttemptPhaseSent}
}

// The manager says that a host has not taken an operation only on what the
// host signed: a NO_RECORD, and with it a verified Host condition that it
// refuses new operations, or its signed store_busy. A condition alone, a
// NO_RECORD alone, a receipt, a silent host and a Create say nothing.
func TestUnended_NotTaken(t *testing.T) {
	now := time.Now()
	withCond := func(typ, reason string) *infravirtrigaudiov1beta1.Host {
		h := &infravirtrigaudiov1beta1.Host{}
		hostCond(h, typ, metav1.ConditionTrue, reason)
		return h
	}
	low := withCond(HostConditionAgentStateDiskPressure, reasonStateDiskLow)
	noRecord := func(r *VirtualMachineReconciler) {
		r.attemptAnswers.answered("op", now, true)
		r.attemptAnswers.holdsRecord("op", false)
	}
	for name, tc := range map[string]struct {
		host   *infravirtrigaudiov1beta1.Host
		signed func(r *VirtualMachineReconciler)
		edit   func(a *infravirtrigaudiov1beta1.OperationAttempt, in *forceFacts)
		want   string // empty: nothing is said
	}{
		"low filesystem": {host: low, signed: noRecord, want: "is low on free space (Host condition AgentStateDiskPressure)"},
		"filesystem not measured": {host: withCond(HostConditionAgentStateDiskPressure, reasonStateDiskNotMeasured), signed: noRecord,
			want: "was not measured (Host condition AgentStateDiskPressure)"},
		"full store": {host: withCond(HostConditionAgentStorePressure, reasonStoreFull), signed: noRecord,
			want: "operation store is above its size threshold (Host condition AgentStorePressure)"},
		"store_busy, no condition": {host: &infravirtrigaudiov1beta1.Host{}, signed: func(r *VirtualMachineReconciler) {
			noRecord(r)
			r.attemptAnswers.refusedBusy("op")
		}, want: "store_busy"},
		"the filesystem is only nearly low": {host: withCond(HostConditionAgentStateDiskPressure, reasonStateDiskNearlyLow), signed: noRecord},
		"NO_RECORD alone":                   {host: &infravirtrigaudiov1beta1.Host{}, signed: noRecord},
		"the condition alone":               {host: low, signed: func(*VirtualMachineReconciler) {}},
		"the host shows a record later": {host: low, signed: func(r *VirtualMachineReconciler) {
			noRecord(r)
			r.attemptAnswers.refusedBusy("op")
			r.attemptAnswers.answered("op", now, false)
			r.attemptAnswers.holdsRecord("op", true)
		}},
		"delivered again since": {host: low, signed: func(r *VirtualMachineReconciler) {
			noRecord(r)
			r.attemptAnswers.delivered("op")
		}},
		"accepted": {host: low, signed: noRecord, edit: func(a *infravirtrigaudiov1beta1.OperationAttempt, _ *forceFacts) {
			a.Phase = infravirtrigaudiov1beta1.OperationAttemptPhaseAccepted
		}},
		"a receipt": {host: low, signed: noRecord, edit: func(a *infravirtrigaudiov1beta1.OperationAttempt, _ *forceFacts) {
			a.Receipt = &infravirtrigaudiov1beta1.OperationAttemptReceipt{}
		}},
		"a Create": {host: low, signed: noRecord, edit: func(a *infravirtrigaudiov1beta1.OperationAttempt, _ *forceFacts) {
			a.Kind = infravirtrigaudiov1beta1.OperationAttemptKindCreate
		}},
		"a silent host": {host: low, signed: noRecord, edit: func(_ *infravirtrigaudiov1beta1.OperationAttempt, in *forceFacts) { in.silentSince = now }},
		"no Host":       {signed: noRecord},
	} {
		t.Run(name, func(t *testing.T) {
			r, a, in := &VirtualMachineReconciler{}, notTakenAttempt(), forceFacts{}
			tc.signed(r)
			if tc.edit != nil {
				tc.edit(a, &in)
			}
			got := r.notTaken(a, in, tc.host)
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}

// The message about an operation the host has not taken warns of both
// annotations instead of offering them, and still says when one that is set is
// honoured.
func TestUnended_NotTakenMessage(t *testing.T) {
	bound := forceTime{at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	plain := notTakenMessage("CAUSE", bound, false)
	assert.Contains(t, plain, "has not taken it: the host signed that it holds no record of it, and CAUSE")
	assert.Contains(t, plain, "Free space there")
	assert.Contains(t, plain, "Do not set "+forceDeleteAnnotation+"=true or "+infravirtrigaudiov1beta1.VirtualMachineOrphanOnDeleteAnnotation+"=true")
	assert.NotContains(t, plain, "To release the VirtualMachine without waiting")
	assert.NotContains(t, plain, "honoured")
	forced := notTakenMessage("CAUSE", bound, true)
	assert.Contains(t, forced, "=true is set; it is honoured at 2026-01-02T03:04:05Z")
	assert.Contains(t, forced, "to keep it managed, remove "+forceDeleteAnnotation)
}
