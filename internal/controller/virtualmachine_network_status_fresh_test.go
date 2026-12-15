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
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// forget drops the fresh answer too: the stored status a failed write did
// not reach is no longer known to be confirmed.
func TestNetworkStatusPacer_ForgetDropsFresh(t *testing.T) {
	var p networkStatusPacer
	uid, now := types.UID("u"), time.Unix(1000, 0)
	p.noteFresh(uid, "h/b", now)
	p.forget(uid)
	if fresh, _, _ := p.freshness(uid, "h/b", now); fresh {
		t.Fatal("a forgotten VM has no fresh answer")
	}
}

// fresh is pruned on its own: entries with no refresh mark are dropped too.
func TestNetworkStatusPacer_PrunesFresh(t *testing.T) {
	var p networkStatusPacer
	old := time.Unix(1000, 0)
	for i := range networkStatusPacerPrune {
		p.noteFresh(types.UID(fmt.Sprintf("u%d", i)), "h/b", old)
	}
	now := old.Add(3 * networkStatusRefreshInterval)
	p.noteFresh("new", "h/b", now)
	p.mu.Lock()
	n := len(p.fresh)
	p.mu.Unlock()
	if n != 1 {
		t.Fatalf("fresh holds %d VMs after pruning, want 1", n)
	}
	// And from done(): fresh answers older than the window go with the
	// refresh marks.
	var q networkStatusPacer
	for i := range networkStatusPacerPrune {
		q.noteFresh(types.UID(fmt.Sprintf("f%d", i)), "h/b", old)
	}
	q.done("x", "k", now)
	q.mu.Lock()
	n = len(q.fresh)
	q.mu.Unlock()
	if n != 0 {
		t.Fatalf("fresh holds %d VMs after done() pruned, want 0", n)
	}
}

// freshness says how long the answer stays fresh.
func TestNetworkStatusPacer_FreshLeft(t *testing.T) {
	var p networkStatusPacer
	uid, now := types.UID("u"), time.Unix(1000, 0)
	p.noteFresh(uid, "h/b", now)
	if fresh, _, left := p.freshness(uid, "h/b", now.Add(30*time.Second)); !fresh ||
		left != networkStatusRefreshInterval-30*time.Second {
		t.Fatalf("fresh=%v left=%v", fresh, left)
	}
	if _, _, left := p.freshness(uid, "h/b", now.Add(networkStatusRefreshInterval+time.Second)); left != 0 {
		t.Fatalf("left after the window = %v", left)
	}
}

func TestCapForNetworkExpiry(t *testing.T) {
	left := 10 * time.Second
	limit := left + networkStatusExpiryMargin
	cases := []struct {
		name string
		res  ctrl.Result
		err  error
		left time.Duration
		want time.Duration
	}{
		{"no requeue gets the window", ctrl.Result{}, nil, left, limit},
		{"an immediate requeue stays immediate", ctrl.Result{Requeue: true}, nil, left, 0},
		{"a requeue with a longer RequeueAfter is capped", ctrl.Result{Requeue: true, RequeueAfter: time.Hour}, nil, left, limit},
		{"a longer requeue is capped", ctrl.Result{RequeueAfter: time.Hour}, nil, left, limit},
		{"a shorter requeue is kept", ctrl.Result{RequeueAfter: time.Second}, nil, left, time.Second},
		{"nothing fresh: unchanged", ctrl.Result{RequeueAfter: time.Hour}, nil, 0, time.Hour},
		{"an error result is unchanged", ctrl.Result{}, errors.New("x"), left, 0},
	}
	for _, c := range cases {
		if got := capForNetworkExpiry(c.res, c.err, c.left).RequeueAfter; got != c.want {
			t.Errorf("%s: RequeueAfter = %v, want %v", c.name, got, c.want)
		}
	}
}

// observedVM is a created, bound CH VM whose status shows Current
// enforcement.
func observedVM(deleting bool) *infrav1.VirtualMachine {
	vm := &infrav1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "ns", UID: "uid-1"},
		Status: infrav1.VirtualMachineStatus{ID: "vm-id",
			Placement: &infrav1.PlacementStatus{Host: "host-a", BindingID: "b1"},
			Networks: []infrav1.VMNetworkInterfaceStatus{{Name: "eth0",
				AntiSpoof: infrav1.NetworkAntiSpoofStrict, Enforcement: infrav1.NICEnforcementCurrent}}},
	}
	if deleting {
		vm.Finalizers = []string{infrav1.VirtualMachineFinalizer}
		vm.DeletionTimestamp = &metav1.Time{Time: time.Unix(500, 0)}
	}
	return vm
}

func statusReconciler(t *testing.T, failStatus bool, now time.Time, objs ...client.Object) *VirtualMachineReconciler {
	t.Helper()
	b := fake.NewClientBuilder().WithScheme(coverageTestScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&infrav1.VirtualMachine{})
	if failStatus {
		b = b.WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return errors.New("injected status write failure")
			},
		})
	}
	return &VirtualMachineReconciler{Client: b.Build(), clock: func() time.Time { return now }}
}

// A fresh answer is noted only once the stored status shows it: a failed
// write leaves the VM with no fresh answer (so its stored, unconfirmed
// status is expired), a successful or unneeded one notes it.
func TestCommitObservedNetworks_FreshOnlyAfterWrite(t *testing.T) {
	now := time.Unix(1000, 0)
	next := []infrav1.VMNetworkInterfaceStatus{{Name: "eth0", AntiSpoof: infrav1.NetworkAntiSpoofMACOnly,
		Enforcement: infrav1.NICEnforcementDegraded}}
	ctx := context.Background()

	vm := observedVM(false)
	r := statusReconciler(t, true, now, vm.DeepCopy())
	stored := &infrav1.VirtualMachine{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(vm), stored); err != nil {
		t.Fatal(err)
	}
	r.networkStatus.noteFresh(vm.UID, networkBindingKey(vm), now.Add(-time.Second))
	r.commitObservedNetworks(ctx, stored, next, true, now)
	if fresh, _, _ := r.networkStatus.freshness(vm.UID, networkBindingKey(vm), now); fresh {
		t.Fatal("a failed status write noted a fresh answer")
	}

	r = statusReconciler(t, false, now, vm.DeepCopy())
	stored = &infrav1.VirtualMachine{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(vm), stored); err != nil {
		t.Fatal(err)
	}
	r.commitObservedNetworks(ctx, stored, next, true, now)
	if fresh, _, _ := r.networkStatus.freshness(vm.UID, networkBindingKey(vm), now); !fresh {
		t.Fatal("a written status with a fresh answer is fresh")
	}

	r = statusReconciler(t, true, now, vm.DeepCopy())
	r.commitObservedNetworks(ctx, vm.DeepCopy(), vm.Status.Networks, true, now)
	if fresh, _, _ := r.networkStatus.freshness(vm.UID, networkBindingKey(vm), now); !fresh {
		t.Fatal("an unchanged status with a fresh answer is fresh")
	}
}

// A VM being deleted has its unconfirmed NIC state expired too.
func TestExpireNetworkStatus_DeletionPath(t *testing.T) {
	now := time.Unix(1000, 0)
	vm := observedVM(true)
	r := statusReconciler(t, false, now, vm.DeepCopy())
	ctx := context.Background()
	if left := r.expireNetworkStatus(ctx, vm); left != 0 {
		t.Fatalf("left = %v for an unconfirmed status", left)
	}
	stored := &infrav1.VirtualMachine{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(vm), stored); err != nil {
		t.Fatal(err)
	}
	if got := stored.Status.Networks[0].Enforcement; got != infrav1.NICEnforcementStale {
		t.Fatalf("enforcement of a deleting VM = %q, want Stale", got)
	}

	// Fresh: kept, and the reconcile is requeued no later than the window.
	vm = observedVM(true)
	r = statusReconciler(t, false, now, vm.DeepCopy())
	r.networkStatus.noteFresh(vm.UID, networkBindingKey(vm), now.Add(-30*time.Second))
	if left := r.expireNetworkStatus(ctx, vm); left != networkStatusRefreshInterval-30*time.Second {
		t.Fatalf("left = %v", left)
	}
}

// A VM that is gone is forgotten.
func TestExpireNetworkStatus_GoneForgotten(t *testing.T) {
	now := time.Unix(1000, 0)
	vm := observedVM(false)
	r := statusReconciler(t, false, now)
	r.networkStatus.noteFresh(vm.UID, networkBindingKey(vm), now)
	r.networkStatus.done(vm.UID, "k", now)
	r.expireNetworkStatus(context.Background(), vm)
	if fresh, _, _ := r.networkStatus.freshness(vm.UID, networkBindingKey(vm), now); fresh {
		t.Fatal("a VM that is gone keeps its fresh answer")
	}
	if !r.networkStatus.due(vm.UID, "k", now) {
		t.Fatal("a VM that is gone keeps its refresh mark")
	}
}
