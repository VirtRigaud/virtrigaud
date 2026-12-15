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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netcatalog"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// applyReportedLabels sets Host.status.reportedLabels from the network state
// nw of a verified signed host answer and the catalogue of the Host's
// HostPool (netcatalog.ReportedLabels), with the labels that follow from the
// answer's agent API version (netcatalog.WithAgentLabels). syncHostStatus clears the labels at
// the start of every pass, so they hold only while each heartbeat verifies a
// fresh answer: a missing, stale or unverified answer, an unreachable
// Provider, a revoked or expired host all leave the Host with none. When the
// HostPool cannot be read, only the physical network labels are set (no
// catalogue entry is claimed realisable).
func (r *HostReconciler) applyReportedLabels(ctx context.Context, host *infravirtrigaudiov1beta1.Host, nw *providerv1.HostNetwork,
	agentAPI uint32) {
	if nw == nil {
		host.Status.ReportedLabels = nil
		return
	}
	var networks []infravirtrigaudiov1beta1.PoolNetworkRef
	if name := host.Spec.PoolRef.Name; name != "" {
		pool := &infravirtrigaudiov1beta1.HostPool{}
		switch err := r.Get(ctx, types.NamespacedName{Namespace: host.Namespace, Name: name}, pool); {
		case err == nil:
			networks = pool.Spec.Networks
		case apierrors.IsNotFound(err):
		default:
			log.FromContext(ctx).Info("The Host's HostPool could not be read; no catalogue entry label is set",
				"host", host.Name, "pool", name, "error", err.Error())
		}
	}
	host.Status.ReportedLabels = netcatalog.WithAgentLabels(netcatalog.ReportedLabels(nw, networks), agentAPI)
}

// hostsOfPool maps a HostPool to the Hosts of its namespace whose
// spec.poolRef names it, so a catalogue change recomputes their entry labels.
func (r *HostReconciler) hostsOfPool(ctx context.Context, obj client.Object) []reconcile.Request {
	var hosts infravirtrigaudiov1beta1.HostList
	if err := r.List(ctx, &hosts, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Info("Hosts of a changed HostPool could not be listed; their labels follow at the next heartbeat",
			"pool", obj.GetName(), "error", err.Error())
		return nil
	}
	var out []reconcile.Request
	for i := range hosts.Items {
		if hosts.Items[i].Spec.PoolRef.Name == obj.GetName() {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&hosts.Items[i])})
		}
	}
	return out
}

// hostPoolWatch is the HostPool event handler of the Host controller.
func (r *HostReconciler) hostPoolWatch() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(r.hostsOfPool)
}
