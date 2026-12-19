//go:build virtrigaud_dev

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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
	"github.com/projectbeskar/virtrigaud/test/conformance/clustered/fake"
)

// These specs run the network catalogue authorisation of a Cloud Hypervisor
// VM end to end (development build): a real API server, the VirtualMachine
// manager and the instrumented fake clustered Provider (agent API 8) behind
// TLS gRPC. The VM lives in a tenant namespace and uses the Provider (and
// its HostPool catalogue) in the infrastructure namespace.

const (
	netEnvTenantLabel = "virtrigaud.io/test-tenant"
	netEnvGrantLabel  = "virtrigaud.io/test-network"
	netEnvEntry       = "prod"
	netEnvPhysnet     = "datacenter"
)

// netEnv is one spec's world: an identityEnv whose Provider grants the
// tenant namespace, whose HostPool has the catalogue entry netEnvEntry
// (MACOnly, Access VLAN vlan, granted to namespaces labelled
// netEnvGrantLabel=yes), and whose host reports that entry.
type netEnv struct {
	*identityEnv
	tenant string
}

func catalogueEntry(vlan int32) infravirtrigaudiov1beta1.PoolNetworkRef {
	return infravirtrigaudiov1beta1.PoolNetworkRef{Name: netEnvEntry, PhysicalNetwork: netEnvPhysnet,
		Segmentation: &infravirtrigaudiov1beta1.NetworkSegmentation{Mode: infrav1Access, VLANID: ptr.To(vlan)},
		MTU:          ptr.To[int32](1500), AntiSpoof: infravirtrigaudiov1beta1.NetworkAntiSpoofMACOnly,
		ConsumerNamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{netEnvGrantLabel: "yes"}}}
}

const infrav1Access = infravirtrigaudiov1beta1.NetworkSegmentationAccess

func newNetEnv(ctx context.Context, granted bool) *netEnv {
	return newNetEnvWith(ctx, granted, true)
}

// newNetEnvWith is newNetEnv whose host's agent takes network authorisations
// (API 8, with its network report) only when agentTakesNetwork.
func newNetEnvWith(ctx context.Context, granted, agentTakesNetwork bool, extra ...fake.Option) *netEnv {
	opts := append([]fake.Option(nil), extra...)
	if agentTakesNetwork {
		opts = append(opts, fake.WithHostNetwork(&providerv1.PhysnetState{Name: netEnvPhysnet,
			Ready: true, Mtu: 1500, AccessVlans: []*providerv1.VLANRange{{First: 100, Last: 200}}}))
	}
	e := &netEnv{identityEnv: newIdentityEnv(ctx, opts...)}
	labels := map[string]string{netEnvTenantLabel: "yes"}
	if granted {
		labels[netEnvGrantLabel] = "yes"
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "net-tenant-", Labels: labels}}
	Expect(k8sClient.Create(ctx, ns)).To(Succeed())
	e.tenant = ns.Name
	Expect(k8sClient.Create(ctx, envtestClass(e.tenant, "small", nil))).To(Succeed())
	Expect(k8sClient.Create(ctx, minimalVMImage(e.tenant))).To(Succeed())
	Expect(k8sClient.Create(ctx, &infravirtrigaudiov1beta1.VMNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-net", Namespace: e.tenant},
		Spec: infravirtrigaudiov1beta1.VMNetworkAttachmentSpec{Network: infravirtrigaudiov1beta1.NetworkConfig{
			CloudHypervisor: &infravirtrigaudiov1beta1.CloudHypervisorNetworkConfig{CatalogEntry: netEnvEntry}}},
	})).To(Succeed())

	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p := &infravirtrigaudiov1beta1.Provider{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(e.provider), p)).To(Succeed())
		p.Spec.ConsumerNamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{netEnvTenantLabel: "yes"}}
		return k8sClient.Update(ctx, p)
	})).To(Succeed())
	e.setCatalogue(ctx, catalogueEntry(120))
	// What the Host controller derives from the host's verified network
	// report and the catalogue.
	e.setReportedEntry(ctx, true)
	DeferCleanup(func() {
		var vms infravirtrigaudiov1beta1.VirtualMachineList
		Expect(k8sClient.List(ctx, &vms, client.InNamespace(e.tenant))).To(Succeed())
		for i := range vms.Items {
			key := client.ObjectKeyFromObject(&vms.Items[i])
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				vm := &infravirtrigaudiov1beta1.VirtualMachine{}
				if err := k8sClient.Get(ctx, key, vm); err != nil {
					return client.IgnoreNotFound(err)
				}
				vm.Finalizers = nil
				return k8sClient.Update(ctx, vm)
			})).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &vms.Items[i]))).To(Succeed())
		}
	})
	return e
}

// setReportedEntry sets or removes the entry label in host-a's verified
// reportedLabels, as the Host controller derives it.
func (e *netEnv) setReportedEntry(ctx context.Context, reported bool) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		h := &infravirtrigaudiov1beta1.Host{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "host-a"}, h)).To(Succeed())
		h.Status.ReportedLabels = map[string]string{}
		if reported {
			h.Status.ReportedLabels[netcatalog.EntryLabel(netEnvEntry)] = netcatalog.LabelValueTrue
		}
		meta.SetStatusCondition(&h.Status.Conditions, metav1.Condition{Type: HostConditionAgentAnswer,
			Status: metav1.ConditionTrue, Reason: "Verified", Message: "verified"})
		return k8sClient.Status().Update(ctx, h)
	})).To(Succeed())
}

// setCatalogue replaces the HostPool's networks.
func (e *netEnv) setCatalogue(ctx context.Context, entries ...infravirtrigaudiov1beta1.PoolNetworkRef) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pool := &infravirtrigaudiov1beta1.HostPool{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: e.ns, Name: "pool"}, pool)).To(Succeed())
		pool.Spec.Networks = entries
		return k8sClient.Update(ctx, pool)
	})).To(Succeed())
}

// setGrantLabel sets or removes the tenant namespace's grant label.
func (e *netEnv) setGrantLabel(ctx context.Context, granted bool) {
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		ns := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: e.tenant}, ns)).To(Succeed())
		if granted {
			ns.Labels[netEnvGrantLabel] = "yes"
		} else {
			delete(ns.Labels, netEnvGrantLabel)
		}
		return k8sClient.Update(ctx, ns)
	})).To(Succeed())
}

// createTenantVM creates a VM in the tenant namespace with one NIC on the
// catalogue entry, using the Provider across namespaces.
func (e *netEnv) createTenantVM(ctx context.Context, name string, power infravirtrigaudiov1beta1.PowerState) client.ObjectKey {
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: e.tenant},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: e.provider.Name, Namespace: e.ns},
			ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "small"},
			ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: "test-image"},
			PowerState:  power,
			Networks: []infravirtrigaudiov1beta1.VMNetworkRef{{Name: "eth0",
				NetworkRef: &infravirtrigaudiov1beta1.ObjectRef{Name: "prod-net"}}},
		},
	}
	Expect(k8sClient.Create(ctx, vm)).To(Succeed())
	return client.ObjectKeyFromObject(vm)
}

// networkCondition is the VM's NetworkAuthorized condition (nil: none).
func networkCondition(ctx context.Context, g Gomega, key client.ObjectKey) *metav1.Condition {
	return meta.FindStatusCondition(getIdentityVM(ctx, g, key).Status.Conditions, k8s.ConditionNetworkAuthorized)
}

// expectNetworkReason waits until the VM's NetworkAuthorized reason is
// reason.
func expectNetworkReason(ctx context.Context, key client.ObjectKey, reason string) {
	Eventually(func(g Gomega) {
		c := networkCondition(ctx, g, key)
		g.Expect(c).NotTo(BeNil())
		g.Expect(c.Reason).To(Equal(reason), c.Message)
	}, "30s", "100ms").Should(Succeed())
}

// waitPowerState waits until the VM is observed in power state.
func (e *netEnv) waitPowerState(ctx context.Context, key client.ObjectKey, state infravirtrigaudiov1beta1.ObservedPowerState) {
	Eventually(func(g Gomega) {
		g.Expect(e.target.FinishTasks()).To(Succeed())
		g.Expect(getIdentityVM(ctx, g, key).Status.PowerState).To(Equal(state))
	}, "30s", "100ms").Should(Succeed())
}

var _ = Describe("Network catalogue authorisation of Cloud Hypervisor VMs (envtest, development build)", func() {
	ctx := context.Background()

	It("never sends a VM whose namespace is not granted, and creates it once a namespace label grants it", func() {
		e := newNetEnv(ctx, false)
		e.startManager(ctx, nil)
		key := e.createTenantVM(ctx, "refused", infravirtrigaudiov1beta1.PowerStateOff)

		expectNetworkReason(ctx, key, k8s.ReasonNetworkNotGranted)
		Consistently(func(g Gomega) {
			g.Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing is sent")
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Placement == nil || vm.Status.Placement.PendingHost == "").To(BeTrue(), "nothing is placed")
			g.Expect(vm.Status.Networks).To(BeEmpty())
			c := networkCondition(ctx, g, key)
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Message).NotTo(ContainSubstring(e.ns), "the message names no other namespace")
			g.Expect(c.Message).NotTo(ContainSubstring(netEnvPhysnet))
		}, "3s", "200ms").Should(Succeed())

		// Labelling the namespace re-drives the VM at once (Namespace
		// watch), well before the refusal's slow recheck.
		e.setGrantLabel(ctx, true)
		vm := e.waitCreated(ctx, key)
		Expect(meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionNetworkAuthorized).Reason).
			To(Equal(k8s.ReasonNetworkAuthorized))
		Expect(vm.Status.Networks).To(HaveLen(1))
		Expect(vm.Status.Networks[0].Name).To(Equal("eth0"))
		Expect(vm.Status.Networks[0].CatalogEntry).To(Equal(netEnvEntry))
		Expect(vm.Status.Networks[0].EntryIdentity).To(HavePrefix(netcatalog.EntryIdentityVersion))
		Expect(vm.Status.Networks[0].EntryIdentity).To(HaveLen(len(netcatalog.EntryIdentityVersion) + 32))

		auths := e.netAuthsOf(providerv1.Provider_Create_FullMethodName)
		Expect(auths).To(HaveLen(1))
		Expect(auths[0].GetVersion()).To(Equal(uint32(1)))
		Expect(auths[0].GetNics()).To(HaveLen(1))
		nic := auths[0].GetNics()[0]
		Expect(nic.GetName()).To(Equal("eth0"))
		Expect(nic.GetCatalogEntry()).To(Equal(netEnvEntry))
		Expect(nic.GetPhysicalNetwork()).To(Equal(netEnvPhysnet))
		Expect(nic.GetAccessVlan()).To(Equal(uint32(120)))
		Expect(nic.GetMtu()).To(Equal(uint32(1500)))
		Expect(nic.GetGuestMtu()).To(Equal(uint32(1500)))
		Expect(nic.GetAntiSpoof()).To(Equal(providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_MAC_ONLY))
		Expect(nic.GetMac()).To(BeEmpty())
	})

	It("keeps a running VM whose grant is revoked, and does not start it again", func() {
		e := newNetEnv(ctx, true)
		e.startManager(ctx, nil)
		key := e.createTenantVM(ctx, "revoked", infravirtrigaudiov1beta1.PowerStateOff)
		e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		offBefore := e.delivered(providerv1.Provider_Power_FullMethodName)

		e.setGrantLabel(ctx, false)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkGrantRevoked)
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(Equal(offBefore), "the running VM is not stopped")
			g.Expect(e.called(providerv1.Provider_Delete_FullMethodName)).To(BeZero())
			g.Expect(getIdentityVM(ctx, g, key).Status.PowerState).To(Equal(infravirtrigaudiov1beta1.ObservedPowerStateOn))
		}, "3s", "200ms").Should(Succeed())

		// Stopping is never held; starting again is.
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOff)
		powerCalls := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(Equal(powerCalls), "the power-on is not sent")
			c := networkCondition(ctx, g, key)
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkGrantRevoked))
		}, "3s", "200ms").Should(Succeed())

		// Restoring the grant lets the power-on through, with the NIC's
		// authorisation in the signed request.
		e.setGrantLabel(ctx, true)
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		auths := e.netAuthsOf(providerv1.Provider_Power_FullMethodName)
		last := auths[len(auths)-1]
		Expect(last.GetNics()).To(HaveLen(1))
		Expect(last.GetNics()[0].GetAccessVlan()).To(Equal(uint32(120)))
	})

	It("refuses to start a VM whose entry was deleted and re-added with another VLAN (EntryChanged)", func() {
		e := newNetEnv(ctx, true)
		e.startManager(ctx, nil)
		key := e.createTenantVM(ctx, "changed", infravirtrigaudiov1beta1.PowerStateOff)
		e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOff)
		recorded := getIdentityVM(ctx, Default, key).Status.Networks

		// Per-name immutability holds on one update; removing the entry and
		// adding it back with VLAN 121 is two updates the API server accepts.
		e.setCatalogue(ctx, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "descriptive"})
		expectNetworkReason(ctx, key, k8s.ReasonNetworkEntryNotFound)
		e.setCatalogue(ctx, catalogueEntry(121))
		expectNetworkReason(ctx, key, k8s.ReasonNetworkEntryChanged)

		powerCalls := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(Equal(powerCalls), "nothing is sent")
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.Networks).To(Equal(recorded), "the record is kept, never rewritten to the new entry")
			c := networkCondition(ctx, g, key)
			g.Expect(c.Reason).To(Equal(k8s.ReasonNetworkEntryChanged))
			g.Expect(c.Message).NotTo(ContainSubstring("121"))
		}, "3s", "200ms").Should(Succeed())

		// Restoring the original definition lets it start.
		e.setCatalogue(ctx, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "descriptive"})
		e.setCatalogue(ctx, catalogueEntry(120))
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkAuthorized)
	})
	// startedThenOff creates a granted VM, starts it once (recording its
	// entries) and stops it.
	startedThenOff := func(e *netEnv, name string) client.ObjectKey {
		key := e.createTenantVM(ctx, name, infravirtrigaudiov1beta1.PowerStateOff)
		e.waitCreated(ctx, key)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOff
		})
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOff)
		return key
	}

	// lostPowerOn asks key's VM to run while every signed Power is lost
	// before its host (which then signs NO_RECORD), until the PowerOn
	// attempt is in flight.
	lostPowerOn := func(e *netEnv, key client.ObjectKey) *infravirtrigaudiov1beta1.OperationAttempt {
		lost := status.Error(codes.Unavailable, "lost in transit")
		e.failPower.Store(&lost)
		before := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		var a *infravirtrigaudiov1beta1.OperationAttempt
		Eventually(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(BeNumerically(">", before))
			a = findAttempt(getIdentityVM(ctx, g, key), contracts.OperationKindPowerOn)
			g.Expect(a).NotTo(BeNil())
			g.Expect(a.Phase).NotTo(Equal(infravirtrigaudiov1beta1.OperationAttemptPhaseTerminal))
		}, "30s", "100ms").Should(Succeed())
		return a
	}

	// expectNotRedelivered: the in-flight PowerOn a is superseded, never
	// delivered again (the loss is lifted, so a delivery would run it), and
	// the VM stays off with NetworkAuthorized reason.
	expectNotRedelivered := func(e *netEnv, key client.ObjectKey, a *infravirtrigaudiov1beta1.OperationAttempt, reason string) {
		Eventually(func(g Gomega) {
			got := findAttempt(getIdentityVM(ctx, g, key), contracts.OperationKindPowerOn)
			g.Expect(got.OpID).To(Equal(a.OpID))
			g.Expect(got.Outcome).To(Equal(infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded))
		}, "40s", "100ms").Should(Succeed())
		e.failPower.Store(nil)
		powerCalls := e.delivered(providerv1.Provider_Power_FullMethodName)
		// The refusal is reported by the reconcile after the one that
		// superseded the attempt, in a write of its own.
		expectNetworkReason(ctx, key, reason)
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(Equal(powerCalls), "nothing is sent")
			g.Expect(e.target.FinishTasks()).To(Succeed())
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.Status.PowerState).To(Equal(infravirtrigaudiov1beta1.ObservedPowerStateOff))
			c := networkCondition(ctx, g, key)
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Reason).To(Equal(reason))
		}, "20s", "250ms").Should(Succeed())
	}

	It("does not deliver again a lost PowerOn whose entry was deleted and re-added with another VLAN", func() {
		e := newNetEnv(ctx, true)
		e.startManager(ctx, nil)
		key := startedThenOff(e, "lost-changed")
		a := lostPowerOn(e, key)

		e.setCatalogue(ctx, infravirtrigaudiov1beta1.PoolNetworkRef{Name: "descriptive"})
		e.setCatalogue(ctx, catalogueEntry(121))
		expectNotRedelivered(e, key, a, k8s.ReasonNetworkEntryChanged)
	})

	It("does not deliver again a lost PowerOn whose namespace grant was revoked", func() {
		e := newNetEnv(ctx, true)
		e.startManager(ctx, nil)
		key := startedThenOff(e, "lost-revoked")
		a := lostPowerOn(e, key)

		e.setGrantLabel(ctx, false)
		expectNotRedelivered(e, key, a, k8s.ReasonNetworkGrantRevoked)
	})

	It("does not send a power-on to a host whose verified report lacks the VM's entry (HostCannotEnforce)", func() {
		e := newNetEnv(ctx, true)
		e.startManager(ctx, nil)
		key := startedThenOff(e, "unreported")
		e.setReportedEntry(ctx, false)
		powerCalls := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		expectNetworkReason(ctx, key, k8s.ReasonNetworkHostCannotEnforce)
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)).To(Equal(powerCalls), "nothing is sent")
		}, "3s", "200ms").Should(Succeed())
		Expect(networkCondition(ctx, Default, key).Message).To(ContainSubstring(netcatalog.EntryLabel(netEnvEntry)))

		// The report shows the entry again: the power-on is sent.
		e.setReportedEntry(ctx, true)
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkAuthorized)
	})

	It("stops delivering a power-on whose network authorisation the host's agent refused", func() {
		e := newNetEnv(ctx, true)
		e.startManager(ctx, nil)
		key := startedThenOff(e, "agent-refused")
		st, err := status.New(codes.FailedPrecondition, "NIC 0 asks for what this agent does not realise").WithDetails(
			&errdetails.ErrorInfo{Reason: contracts.GrantMismatchReason, Domain: contracts.ErrorInfoDomain,
				Metadata: map[string]string{contracts.GrantMismatchCauseKey: contracts.GrantMismatchCauseNetwork}})
		Expect(err).NotTo(HaveOccurred())
		refused := st.Err()
		e.failPower.Store(&refused)
		before := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		expectNetworkReason(ctx, key, k8s.ReasonNetworkHostCannotEnforce)
		Expect(networkCondition(ctx, Default, key).Message).To(ContainSubstring("refused the VM's network authorisation"))
		// One delivery, then none: not every reconcile, not every backoff.
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName) - before).To(BeNumerically("==", 1))
		}, "20s", "250ms").Should(Succeed())
		vm := getIdentityVM(ctx, Default, key)
		Expect(findAttempt(vm, contracts.OperationKindPowerOn).Outcome).To(Equal(infravirtrigaudiov1beta1.OperationAttemptOutcomeSuperseded))
		Expect(e.eventsOf(k8s.ReasonNetworkHostCannotEnforce)).To(Equal(1), e.allEvents)
	})

	It("sends a refused power-on again once the host reports its entries again, never while it does not", func() {
		e := newNetEnv(ctx, true)
		e.startManager(ctx, nil)
		key := startedThenOff(e, "agent-refused-wake")
		st, err := status.New(codes.FailedPrecondition, "NIC 0 asks for what this agent does not realise").WithDetails(
			&errdetails.ErrorInfo{Reason: contracts.GrantMismatchReason, Domain: contracts.ErrorInfoDomain,
				Metadata: map[string]string{contracts.GrantMismatchCauseKey: contracts.GrantMismatchCauseNetwork}})
		Expect(err).NotTo(HaveOccurred())
		refused := st.Err()
		e.failPower.Store(&refused)
		before := e.delivered(providerv1.Provider_Power_FullMethodName)
		e.patchVM(ctx, key, func(vm *infravirtrigaudiov1beta1.VirtualMachine) {
			vm.Spec.PowerState = infravirtrigaudiov1beta1.PowerStateOn
		})
		expectNetworkReason(ctx, key, k8s.ReasonNetworkHostCannotEnforce)
		Eventually(func(g Gomega) {
			ready := meta.FindStatusCondition(getIdentityVM(ctx, g, key).Status.Conditions, k8s.ConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Message).To(ContainSubstring("until the host's verified network report changes"), "a truthful hold")
			g.Expect(ready.Message).NotTo(ContainSubstring("is sent in"))
		}, "20s", "100ms").Should(Succeed())
		Expect(e.delivered(providerv1.Provider_Power_FullMethodName) - before).To(BeNumerically("==", 1))

		// The host's agent can enforce again; its report first drops the
		// entry: nothing is sent while it does not report it.
		e.failPower.Store(nil)
		e.setReportedEntry(ctx, false)
		Eventually(func(g Gomega) {
			g.Expect(networkCondition(ctx, g, key).Message).To(ContainSubstring(netcatalog.EntryLabel(netEnvEntry)))
		}, "20s", "100ms").Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(e.delivered(providerv1.Provider_Power_FullMethodName)-before).To(BeNumerically("==", 1), "nothing is sent")
		}, "3s", "200ms").Should(Succeed())

		// The report covers the entry again: the power-on is sent at once,
		// long before the refusal's hold would end.
		e.setReportedEntry(ctx, true)
		e.waitPowerState(ctx, key, infravirtrigaudiov1beta1.ObservedPowerStateOn)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkAuthorized)
	})

	It("keeps a HostCannotEnforce hold without rewriting the VM or repeating its event", func() {
		// The host's agent is of an API version that does not take network
		// authorisations: the Create is placed, then held.
		e := newNetEnvWith(ctx, true, false)
		e.startManager(ctx, nil)
		key := e.createTenantVM(ctx, "cannot-enforce", infravirtrigaudiov1beta1.PowerStateOff)
		expectNetworkReason(ctx, key, k8s.ReasonNetworkHostCannotEnforce)
		Eventually(func() int { return e.eventsOf(k8s.ReasonNetworkHostCannotEnforce) }, "10s", "100ms").Should(Equal(1), e.allEvents)
		// Once the hold has settled (no write for a second), re-drive the VM
		// several times (a HostPool spec change maps to every VM of its
		// Provider).
		var rv string
		Eventually(func(g Gomega) {
			now := getIdentityVM(ctx, g, key).ResourceVersion
			g.Consistently(func(g Gomega) {
				g.Expect(getIdentityVM(ctx, g, key).ResourceVersion).To(Equal(now))
			}, "1s", "100ms").Should(Succeed())
			rv = now
		}, "20s", "100ms").Should(Succeed())
		ltt := networkCondition(ctx, Default, key).LastTransitionTime
		for i := range 5 {
			e.setCatalogue(ctx, catalogueEntry(120), infravirtrigaudiov1beta1.PoolNetworkRef{Name: fmt.Sprintf("descriptive-%d", i)})
		}
		Consistently(func(g Gomega) {
			vm := getIdentityVM(ctx, g, key)
			g.Expect(vm.ResourceVersion).To(Equal(rv), "a repeated hold writes nothing")
			g.Expect(networkCondition(ctx, g, key).LastTransitionTime).To(Equal(ltt))
		}, "3s", "200ms").Should(Succeed())
		Expect(e.eventsOf(k8s.ReasonNetworkHostCannotEnforce)).To(Equal(1), "one event for the one transition")
		Expect(e.called(providerv1.Provider_Create_FullMethodName)).To(BeZero(), "nothing is sent")
	})
})
