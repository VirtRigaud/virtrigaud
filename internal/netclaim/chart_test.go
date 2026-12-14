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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// chartManager is the manager user of a render of release "rel" in
// chartNamespace.
const (
	chartNamespace = "virtrigaud-system"
	chartManager   = "system:serviceaccount:" + chartNamespace + ":rel-virtrigaud"
)

// renderChart runs helm template on the chart; it skips without helm.
func renderChart(t *testing.T, args ...string) (string, error) {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	all := append([]string{"template", "rel", filepath.Join("..", "..", "charts", "virtrigaud"), "--namespace", chartNamespace}, args...)
	out, err := exec.Command(helm, all...).CombinedOutput() // #nosec G204 -- test-controlled arguments
	return string(out), err
}

// chartDocs splits a render into documents by kind.
func chartDocs(t *testing.T, raw string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, doc := range strings.Split(raw, "\n---\n") {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil || head.Kind == "" {
			continue
		}
		out[head.Kind] = append(out[head.Kind], doc)
	}
	return out
}

// The chart's networkClaims values render the policy exactly as Policy
// builds it for the chart's manager, the manager's grants (no wildcard, the
// policy readable by name only), the manager flag, and a viewer role bound to
// nobody; nothing grants anyone else a write on claims. The default values
// render none of it; the values fail without developmentBuild and before
// Kubernetes 1.30.
func TestChart_NetworkClaims(t *testing.T) {
	on := []string{"--set", "experimental.networkClaims.enabled=true", "--set", "experimental.networkClaims.developmentBuild=true"}
	raw, err := renderChart(t, on...)
	require.NoError(t, err, raw)
	docs := chartDocs(t, raw)

	want, wantBinding := Policy(chartManager)
	var got *admissionregistrationv1.ValidatingAdmissionPolicy
	for _, d := range docs["ValidatingAdmissionPolicy"] {
		var p admissionregistrationv1.ValidatingAdmissionPolicy
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), &p))
		if p.Name == PolicyName {
			got = &p
		}
	}
	require.NotNil(t, got)
	assert.Equal(t, want.Spec, got.Spec)
	var gotBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	for _, d := range docs["ValidatingAdmissionPolicyBinding"] {
		var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), &b))
		if b.Name == PolicyName {
			gotBinding = &b
		}
	}
	require.NotNil(t, gotBinding)
	assert.Equal(t, wantBinding.Spec, gotBinding.Spec)

	roles := map[string]rbacv1.ClusterRole{}
	for _, d := range docs["ClusterRole"] {
		var r rbacv1.ClusterRole
		require.NoError(t, yaml.Unmarshal([]byte(d), &r))
		roles[r.Name] = r
	}
	mgr, ok := roles["rel-virtrigaud-network-claims"]
	require.True(t, ok)
	for _, r := range mgr.Rules {
		for _, s := range slices.Concat(r.Verbs, r.Resources, r.APIGroups) {
			assert.NotEqual(t, "*", s)
		}
		if slices.Contains(r.Resources, "validatingadmissionpolicies") {
			assert.Equal(t, []string{PolicyName}, r.ResourceNames)
			assert.Equal(t, []string{"get"}, r.Verbs)
		}
	}
	viewer, ok := roles["virtrigaud-network-claims-viewer"]
	require.True(t, ok)
	require.Len(t, viewer.Rules, 1)
	assert.Equal(t, []string{"get", "list", "watch"}, viewer.Rules[0].Verbs)
	for _, kind := range []string{"ClusterRoleBinding", "RoleBinding"} {
		for _, d := range docs[kind] {
			assert.NotContains(t, d, "name: virtrigaud-network-claims-viewer\n", "bound to nobody")
		}
	}
	// No other role of the render grants a write on claims.
	for name, r := range roles {
		if name == mgr.Name {
			continue
		}
		for _, rule := range r.Rules {
			if slices.Contains(rule.Resources, ClaimResource) || slices.Contains(rule.Resources, ClaimResource+"/status") ||
				slices.Contains(rule.Resources, "*") {
				for _, v := range rule.Verbs {
					assert.Contains(t, []string{"get", "list", "watch"}, v, "%s grants %s on claims", name, v)
				}
			}
		}
	}
	assert.Contains(t, raw, "- --dev-network-claims\n")

	raw, err = renderChart(t)
	require.NoError(t, err, raw)
	assert.NotContains(t, raw, PolicyName)
	assert.NotContains(t, raw, "--dev-network-claims")

	out, err := renderChart(t, "--set", "experimental.networkClaims.enabled=true")
	require.Error(t, err)
	assert.Contains(t, out, "developmentBuild")
	out, err = renderChart(t, append(slices.Clone(on), "--kube-version", "1.29.0")...)
	require.Error(t, err)
	assert.Contains(t, out, "Kubernetes 1.30")
}

// kustomizeManager is the manager identity of a config/default install.
const kustomizeManager = "system:serviceaccount:virtrigaud-system:virtrigaud-controller-manager"

// The default manager role grants nothing on claims (a release install
// cannot write them); the opt-in overlay config/rbac/network-claims grants
// what the chart grants, with the policy exactly as Policy builds it, and
// nothing in config/ references the overlay.
func TestKustomize_NetworkClaims(t *testing.T) {
	root := filepath.Join("..", "..", "config")
	def, err := os.ReadFile(filepath.Join(root, "rbac", "role.yaml"))
	require.NoError(t, err)
	assert.NotContains(t, string(def), ClaimResource, "the default manager role grants nothing on claims")
	for _, k := range []string{filepath.Join(root, "rbac", "kustomization.yaml"), filepath.Join(root, "default", "kustomization.yaml")} {
		raw, err := os.ReadFile(k)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "network-claims", k)
	}

	dir := filepath.Join(root, "rbac", "network-claims")
	read := func(name string) map[string][]string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return chartDocs(t, string(raw))
	}
	policy := read("policy.yaml")
	require.Len(t, policy["ValidatingAdmissionPolicy"], 1)
	require.Len(t, policy["ValidatingAdmissionPolicyBinding"], 1)
	var p admissionregistrationv1.ValidatingAdmissionPolicy
	require.NoError(t, yaml.UnmarshalStrict([]byte(policy["ValidatingAdmissionPolicy"][0]), &p))
	var b admissionregistrationv1.ValidatingAdmissionPolicyBinding
	require.NoError(t, yaml.UnmarshalStrict([]byte(policy["ValidatingAdmissionPolicyBinding"][0]), &b))
	want, wantBinding := Policy(kustomizeManager)
	assert.Equal(t, PolicyName, p.Name)
	assert.Equal(t, want.Spec, p.Spec)
	assert.Equal(t, wantBinding.Spec, b.Spec)

	roles := read("role.yaml")
	raw, err := renderChart(t, "--set", "experimental.networkClaims.enabled=true", "--set", "experimental.networkClaims.developmentBuild=true")
	require.NoError(t, err, raw)
	chartRoles := map[string]rbacv1.ClusterRole{}
	for _, d := range chartDocs(t, raw)["ClusterRole"] {
		var r rbacv1.ClusterRole
		require.NoError(t, yaml.Unmarshal([]byte(d), &r))
		chartRoles[r.Name] = r
	}
	got := map[string]rbacv1.ClusterRole{}
	for _, d := range roles["ClusterRole"] {
		var r rbacv1.ClusterRole
		require.NoError(t, yaml.UnmarshalStrict([]byte(d), &r))
		got[r.Name] = r
	}
	assert.Equal(t, chartRoles["rel-virtrigaud-network-claims"].Rules, got["virtrigaud-network-claims"].Rules)
	assert.Equal(t, chartRoles["virtrigaud-network-claims-viewer"].Rules, got["virtrigaud-network-claims-viewer"].Rules)
	require.Len(t, roles["ClusterRoleBinding"], 1)
	var rb rbacv1.ClusterRoleBinding
	require.NoError(t, yaml.UnmarshalStrict([]byte(roles["ClusterRoleBinding"][0]), &rb))
	assert.Equal(t, "virtrigaud-network-claims", rb.RoleRef.Name)
	assert.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Name: "virtrigaud-controller-manager", Namespace: "virtrigaud-system"}},
		rb.Subjects)
}
