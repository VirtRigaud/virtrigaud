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
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// testManager is the manager identity of the envtest policy.
const testManager = "system:serviceaccount:virtrigaud-system:virtrigaud-manager"

var (
	envOnce sync.Once
	env     *envtest.Environment
	envCfg  *rest.Config
	envErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if env != nil {
		_ = env.Stop()
	}
	os.Exit(code)
}

// testScheme is the scheme of the tests' clients.
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, infrav1beta1.AddToScheme(s))
	return s
}

// testEnv starts (once) an API server with the claim CRD, the claims
// admission policy for testManager, and RBAC granting testManager what the
// chart grants the manager and the "tenant-admin" group every verb on
// claims (the policy, not RBAC, must stop it). It skips without
// KUBEBUILDER_ASSETS.
func testEnv(t *testing.T) *rest.Config {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	envOnce.Do(func() {
		env = &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases", "infra.virtrigaud.io_networkaddressclaims.yaml")},
			ErrorIfCRDPathMissing: true,
		}
		envCfg, envErr = env.Start()
		if envErr == nil {
			envErr = installPolicy(envCfg)
		}
	})
	require.NoError(t, envErr)
	return envCfg
}

// installPolicy installs the policy, its binding and the test RBAC.
func installPolicy(cfg *rest.Config) error {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctx := context.Background()
	p, b := Policy(testManager)
	if _, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, p, metav1.CreateOptions{}); err != nil {
		return err
	}
	if _, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, b, metav1.CreateOptions{}); err != nil {
		return err
	}
	g := infrav1beta1.GroupVersion.Group
	roles := map[string][]rbacv1.PolicyRule{
		"claims-manager": {
			{APIGroups: []string{g}, Resources: []string{ClaimResource}, Verbs: []string{"get", "list", "watch", "create", "update", "delete"}},
			{APIGroups: []string{g}, Resources: []string{ClaimResource + "/status"}, Verbs: []string{"update", "patch"}},
		},
		"claims-everything": {
			{APIGroups: []string{g}, Resources: []string{ClaimResource, ClaimResource + "/status"}, Verbs: []string{"*"}},
		},
	}
	subjects := map[string]rbacv1.Subject{
		"claims-manager":    {Kind: rbacv1.UserKind, Name: testManager},
		"claims-everything": {Kind: rbacv1.GroupKind, Name: "tenant-admin"},
	}
	for name, rules := range roles {
		if _, err := cs.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules},
			metav1.CreateOptions{}); err != nil {
			return err
		}
		if _, err := cs.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
			Subjects:   []rbacv1.Subject{subjects[name]},
		}, metav1.CreateOptions{}); err != nil {
			return err
		}
	}
	return nil
}

// as returns a fresh client acting as user (in groups): each call is a new
// connection, as a separate manager instance would have.
func as(t *testing.T, user string, groups ...string) client.Client {
	t.Helper()
	c := rest.CopyConfig(testEnv(t))
	c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
	c.QPS, c.Burst = 200, 400
	cl, err := client.New(c, client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)
	return cl
}

// managerStore returns a Store of a new manager instance: its own
// connection, its reads uncached.
func managerStore(t *testing.T) *Store {
	t.Helper()
	cl := as(t, testManager)
	return &Store{Client: cl, Reader: cl}
}

// waitForPolicy waits until the policy refuses a non-manager create (it
// takes effect asynchronously).
func waitForPolicy(t *testing.T) {
	t.Helper()
	admin := as(t, "policy-probe", "system:masters")
	k, err := MACKey("probe", "02:00:00:00:00:99")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		c := newClaim(holder("probe-uid", "h"), Want{Key: k, Interface: "net0"}, Name(k))
		c.Finalizers = nil
		err := admin.Create(context.Background(), c)
		if err == nil {
			_ = admin.Delete(context.Background(), c)
			return false
		}
		return apierrors.IsInvalid(err) || apierrors.IsForbidden(err)
	}, 30*time.Second, 200*time.Millisecond)
}

// holder is a test holder of uid bound to host.
func holder(uid, host string) Holder {
	return Holder{UID: typesUID(uid), Namespace: "ns-" + uid, Name: "vm-" + uid, Binding: testBinding(host)}
}

// typesUID converts a test uid.
func typesUID(s string) types.UID { return types.UID(s) }
