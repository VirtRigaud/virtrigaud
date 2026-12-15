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
	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	obsmetrics "github.com/projectbeskar/virtrigaud/internal/obs/metrics"
	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// fencingEnrolledHost is a host whose enrolment the manager read in fencing
// mode: the Provider it belongs to, for the activation check and the metric
// label.
type fencingEnrolledHost struct {
	// providerUID keys the host's fencing state and the manager's term.
	providerUID string
	// provider is the Provider's "namespace/name", the metric label.
	provider string
	// hostID is the host's id (its Host's name).
	hostID string
}

// noteFencingEnrolment records, at each read of the host's trust, whether the
// host is enrolled in fencing mode (fencing) or not. A host the manager never
// manages to drive is listed too (its first trust read registers it, before
// any answer verified), so "all hosts activated" can be told from "the hosts
// the manager drives are activated". The first call also sets this HostAnswers
// as the scrape source of virtrigaud_fencing_hosts_enrolled and
// virtrigaud_fencing_hosts_not_activated.
func (h *HostAnswers) noteFencingEnrolment(provider *infravirtrigaudiov1beta1.Provider, hostID string, fencing bool) {
	h.enrolledSource.Do(func() { obsmetrics.SetFencingHostsSource(h.fencingHostCounts) })
	key := provider.Namespace + "/" + hostID
	h.fmu.Lock()
	defer h.fmu.Unlock()
	if !fencing {
		delete(h.fencingEnrolled, key)
		return
	}
	if h.fencingEnrolled == nil {
		h.fencingEnrolled = map[string]fencingEnrolledHost{}
	}
	h.fencingEnrolled[key] = fencingEnrolledHost{providerUID: string(provider.UID),
		provider: provider.Namespace + "/" + provider.Name, hostID: hostID}
}

// forgetFencingEnrolled drops the Host namespace/hostID (it is gone).
func (h *HostAnswers) forgetFencingEnrolled(namespace, hostID string) {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	delete(h.fencingEnrolled, namespace+"/"+hostID)
}

// fencingHostCounts counts, per Provider, the hosts enrolled in fencing mode
// and those that have not completed their activation of the manager term's
// epoch: a host with no activation state (never driven), one whose run is
// incomplete or at an older epoch, and every host while the manager holds no
// epoch for its Provider.
func (h *HostAnswers) fencingHostCounts() map[string]obsmetrics.FencingHostCount {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	out := map[string]obsmetrics.FencingHostCount{}
	for _, eh := range h.fencingEnrolled {
		c := out[eh.provider]
		c.Enrolled++
		var e operation.Epoch
		ok := false
		if h.Fencing != nil {
			e, _, ok = h.Fencing.TermEpoch(eh.providerUID)
		}
		st := h.fencingHosts[eh.providerUID+"/"+eh.hostID]
		if st == nil || !completeAtTerm(st, e, ok) {
			c.NotActivated++
		}
		out[eh.provider] = c
	}
	return out
}
