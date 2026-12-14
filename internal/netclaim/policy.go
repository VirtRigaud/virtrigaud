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
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// PolicyName names the ValidatingAdmissionPolicy (and its binding) that lets
// only the manager write claims.
const PolicyName = "virtrigaud-network-claims"

// ClaimResource is the claim kind's resource name.
const ClaimResource = "networkaddressclaims"

// Policy returns the ValidatingAdmissionPolicy that lets only the manager,
// running as managerUsername, create, change (spec, metadata or status) or
// delete a NetworkAddressClaim, and its binding. Nobody else may delete a
// claim, administrators included: an orphaned or held claim is released
// only by the manager acting on an approved recovery request. The chart
// renders the same policy (charts/virtrigaud/templates/network-claims.yaml).
// managerUsername cannot hold a quote or a backslash (a ServiceAccount user
// name).
func Policy(managerUsername string) (*admissionregistrationv1.ValidatingAdmissionPolicy,
	*admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	fail := admissionregistrationv1.Fail
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: PolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create,
							admissionregistrationv1.Update, admissionregistrationv1.Delete},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{infrav1beta1.GroupVersion.Group},
							APIVersions: []string{infrav1beta1.GroupVersion.Version},
							Resources:   []string{ClaimResource, ClaimResource + "/status"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "request.userInfo.username == '" + managerUsername + "'",
				Message:    "only the VirtRigaud manager may create, change or delete a NetworkAddressClaim",
			}},
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: PolicyName},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        PolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	return policy, binding
}

// CheckPolicy verifies that the claims policy and its binding are installed
// as Policy builds them for managerUsername: failure policy Fail, no match
// conditions or parameters, the same rules, variables and validations, an
// Equivalent match policy, and a binding that Denies and narrows nothing.
// The manager acquires no claim while it fails. r must read from the API
// server.
func CheckPolicy(ctx context.Context, r client.Reader, managerUsername string) error {
	if strings.ContainsAny(managerUsername, `'\`) || managerUsername == "" {
		return fmt.Errorf("the manager user name %q cannot be checked", managerUsername)
	}
	want, wantBinding := Policy(managerUsername)
	got := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Name: PolicyName}, got); err != nil {
		return fmt.Errorf("read ValidatingAdmissionPolicy %s: %w", PolicyName, err)
	}
	gotBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	if err := r.Get(ctx, client.ObjectKey{Name: PolicyName}, gotBinding); err != nil {
		return fmt.Errorf("read ValidatingAdmissionPolicyBinding %s: %w", PolicyName, err)
	}
	var problems []string
	s := got.Spec
	if s.FailurePolicy == nil || *s.FailurePolicy != admissionregistrationv1.Fail {
		problems = append(problems, "failurePolicy is not Fail")
	}
	if len(s.MatchConditions) > 0 || s.ParamKind != nil || len(s.AuditAnnotations) > 0 {
		problems = append(problems, "the policy has match conditions, a paramKind or audit annotations")
	}
	mc := s.MatchConstraints
	if mc == nil || (mc.MatchPolicy != nil && *mc.MatchPolicy != admissionregistrationv1.Equivalent) ||
		!sameRules(mc.ResourceRules, want.Spec.MatchConstraints.ResourceRules) || len(mc.ExcludeResourceRules) > 0 ||
		!emptySelector(mc.NamespaceSelector) || !emptySelector(mc.ObjectSelector) {
		problems = append(problems, "the match constraints differ")
	}
	if len(s.Variables) > 0 {
		problems = append(problems, "the policy has variables")
	}
	if len(s.Validations) != len(want.Spec.Validations) || !slices.EqualFunc(s.Validations, want.Spec.Validations,
		func(a, b admissionregistrationv1.Validation) bool {
			return a.Expression == b.Expression && a.Message == b.Message && a.MessageExpression == b.MessageExpression
		}) {
		problems = append(problems, "the validations differ")
	}
	b := gotBinding.Spec
	if b.PolicyName != wantBinding.Spec.PolicyName {
		problems = append(problems, "the binding names another policy")
	}
	if !slices.Equal(b.ValidationActions, wantBinding.Spec.ValidationActions) {
		problems = append(problems, "the binding does not Deny alone")
	}
	if b.ParamRef != nil {
		problems = append(problems, "the binding has a paramRef")
	}
	if m := b.MatchResources; m != nil && (len(m.ResourceRules) > 0 || len(m.ExcludeResourceRules) > 0 ||
		!emptySelector(m.NamespaceSelector) || !emptySelector(m.ObjectSelector)) {
		problems = append(problems, "the binding narrows what the policy matches")
	}
	if len(problems) > 0 {
		return fmt.Errorf("the network claims admission policy is not as expected: %s", strings.Join(problems, "; "))
	}
	return nil
}

// emptySelector reports whether s selects everything.
func emptySelector(s *metav1.LabelSelector) bool {
	return s == nil || (len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0)
}

// sameRules compares resource rules, ignoring the API server's scope
// default.
func sameRules(got, want []admissionregistrationv1.NamedRuleWithOperations) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		g, w := got[i], want[i]
		if len(g.ResourceNames) > 0 || !slices.Equal(g.Operations, w.Operations) ||
			!equality.Semantic.DeepEqual(g.APIGroups, w.APIGroups) ||
			!equality.Semantic.DeepEqual(g.APIVersions, w.APIVersions) ||
			!equality.Semantic.DeepEqual(g.Resources, w.Resources) ||
			(g.Scope != nil && *g.Scope != admissionregistrationv1.AllScopes && *g.Scope != admissionregistrationv1.ClusterScope) {
			return false
		}
	}
	return true
}

// policyGateTTL is how long a successful policy check is trusted. A failed
// check is never cached.
const policyGateTTL = 30 * time.Second

// PolicyGate checks the claims admission policy before the manager changes
// a claim: no claim is acquired, released, orphaned or finalized while the
// policy is missing or differs from Policy (fail closed). A successful check
// is reused for policyGateTTL. Safe for concurrent use.
type PolicyGate struct {
	// Reader reads from the API server (uncached).
	Reader client.Reader
	// ManagerUsername is the manager's user name (a SelfSubjectReview).
	ManagerUsername string
	// Now returns the current time (nil: time.Now).
	Now func() time.Time

	mu     sync.Mutex
	okTill time.Time
}

// Verify returns nil when the policy is installed as expected.
func (g *PolicyGate) Verify(ctx context.Context) error {
	now := time.Now
	if g.Now != nil {
		now = g.Now
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if now().Before(g.okTill) {
		return nil
	}
	if err := CheckPolicy(ctx, g.Reader, g.ManagerUsername); err != nil {
		g.okTill = time.Time{}
		return err
	}
	g.okTill = now().Add(policyGateTTL)
	return nil
}
