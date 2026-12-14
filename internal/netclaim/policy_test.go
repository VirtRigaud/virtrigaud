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

package netclaim

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Every weakening of the installed policy or binding fails CheckPolicy.
func TestCheckPolicy_Tampered(t *testing.T) {
	const mgr = "system:serviceaccount:ns:mgr"
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	check := func(mutP func(*admissionregistrationv1.ValidatingAdmissionPolicy),
		mutB func(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)) error {
		p, b := Policy(mgr)
		mutP(p)
		mutB(b)
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(p, b).Build()
		return CheckPolicy(context.Background(), c, mgr)
	}
	noP := func(*admissionregistrationv1.ValidatingAdmissionPolicy) {}
	noB := func(*admissionregistrationv1.ValidatingAdmissionPolicyBinding) {}
	require.NoError(t, check(noP, noB))
	ignore := admissionregistrationv1.Ignore
	exact := admissionregistrationv1.Exact
	ns := admissionregistrationv1.NamespacedScope
	for name, m := range map[string]func(*admissionregistrationv1.ValidatingAdmissionPolicy){
		"ignore": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) { p.Spec.FailurePolicy = &ignore },
		"exact": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.MatchPolicy = &exact
		},
		"no delete": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ResourceRules[0].Operations = p.Spec.MatchConstraints.ResourceRules[0].Operations[:2]
		},
		"no status": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ResourceRules[0].Resources = []string{ClaimResource}
		},
		"scope": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ResourceRules[0].Scope = &ns
		},
		"names": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ResourceRules[0].ResourceNames = []string{"x"}
		},
		"objsel": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}
		},
		"exclude": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConstraints.ExcludeResourceRules = p.Spec.MatchConstraints.ResourceRules
		},
		"condition": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) { p.Spec.MatchConstraints = nil },
		"match cond": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "n", Expression: "false"}}
		},
		"validation": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) { p.Spec.Validations[0].Expression = "true" },
		"variables": func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			p.Spec.Variables = []admissionregistrationv1.Variable{{Name: "v", Expression: "1"}}
		},
	} {
		assert.Error(t, check(m, noB), name)
	}
	for name, m := range map[string]func(*admissionregistrationv1.ValidatingAdmissionPolicyBinding){
		"warn": func(b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
			b.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn}
		},
		"other": func(b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) { b.Spec.PolicyName = "x" },
		"narrowed": func(b *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
			b.Spec.MatchResources = &admissionregistrationv1.MatchResources{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}}
		},
	} {
		assert.Error(t, check(noP, m), name)
	}
	empty := fake.NewClientBuilder().WithScheme(s).Build()
	assert.Error(t, CheckPolicy(context.Background(), empty, mgr), "missing")
}

// The gate trusts a successful check for policyGateTTL, never a failed one,
// and sees a policy removed once the TTL has passed.
func TestPolicyGate(t *testing.T) {
	const mgr = "system:serviceaccount:ns:mgr"
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	p, b := Policy(mgr)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	now := time.Unix(1000, 0)
	g := &PolicyGate{Reader: c, ManagerUsername: mgr, Now: func() time.Time { return now }}
	require.Error(t, g.Verify(context.Background()), "missing")
	require.NoError(t, c.Create(context.Background(), p))
	require.NoError(t, c.Create(context.Background(), b))
	require.NoError(t, g.Verify(context.Background()), "a failure is not cached")
	require.NoError(t, c.Delete(context.Background(), b))
	require.NoError(t, g.Verify(context.Background()), "within the TTL")
	now = now.Add(policyGateTTL)
	require.Error(t, g.Verify(context.Background()), "the TTL has passed")
}
