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

package fencing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	"github.com/projectbeskar/virtrigaud/internal/obs/metrics"
)

// recoveryOutcomeCount reads virtrigaud_fencing_recovery_action_outcomes_total
// for exactly the given labels from the shared registry.
func recoveryOutcomeCount(t *testing.T, provider, action, outcome string) float64 {
	t.Helper()
	families, err := metrics.GetRegistry().Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != "virtrigaud_fencing_recovery_action_outcomes_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			l := map[string]string{}
			for _, lp := range m.GetLabel() {
				l[lp.GetName()] = lp.GetValue()
			}
			if l["provider"] == provider && l["action"] == action && l["outcome"] == outcome {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// A request that reaches a final phase is counted once, by Provider, action
// and phase; a second reconcile of the final request does not count it again.
func TestRecovery_FinalPhaseIsCountedOnce(t *testing.T) {
	f := newRecFixture(t)
	req := f.file(alice, "restore", nil)
	provider := f.ns + "/" + req.Spec.ProviderRef.Name
	action := string(req.Spec.Action)
	before := recoveryOutcomeCount(t, provider, action, "Rejected")

	f.approve(carol, req, infrav1alpha1.DecisionReject, nil)
	key := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.ns, Name: req.Name}}
	for i := 0; i < 2; i++ {
		_, err := f.r.Reconcile(context.Background(), key)
		require.NoError(t, err)
	}
	assert.Equal(t, infrav1alpha1.PhaseRejected, f.get(req).Status.Phase)
	assert.Equal(t, before+1, recoveryOutcomeCount(t, provider, action, "Rejected"))
}

// The scrape-time gauge groups requests by Provider, action and phase, and
// names a request without a phase "None"; no label carries a request name.
func TestCountRecoveryRequests(t *testing.T) {
	mk := func(ns, name, provider string, action infrav1alpha1.FencingRecoveryAction,
		phase infrav1alpha1.FencingRecoveryPhase) infrav1alpha1.FencingRecoveryRequest {
		return infrav1alpha1.FencingRecoveryRequest{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: infrav1alpha1.FencingRecoveryRequestSpec{
				Action: action, ProviderRef: infrav1alpha1.RecoveryProviderRef{Name: provider}},
			Status: infrav1alpha1.FencingRecoveryRequestStatus{Phase: phase},
		}
	}
	got := countRecoveryRequests([]infrav1alpha1.FencingRecoveryRequest{
		mk("a", "r1", "p", infrav1alpha1.ActionPlacementDelete, infrav1alpha1.PhaseCompleted),
		mk("a", "r2", "p", infrav1alpha1.ActionPlacementDelete, infrav1alpha1.PhaseCompleted),
		mk("a", "r3", "p", infrav1alpha1.ActionClaimRelease, ""),
		mk("b", "r4", "p", infrav1alpha1.ActionClaimRelease, infrav1alpha1.PhaseFailed),
	})
	assert.Equal(t, map[metrics.RecoveryRequestKey]int{
		{Provider: "a/p", Action: "placement_delete", Phase: "Completed"}: 2,
		{Provider: "a/p", Action: "claim_release", Phase: "None"}:         1,
		{Provider: "b/p", Action: "claim_release", Phase: "Failed"}:       1,
	}, got)
}
