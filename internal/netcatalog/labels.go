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

package netcatalog

import (
	"slices"

	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host.status.reportedLabels keys and value.
const (
	// LabelPrefixPhysnet prefixes the label of a ready physical network.
	LabelPrefixPhysnet = "physnet.net.virtrigaud.io/"
	// LabelPrefixCapability prefixes the label of a protection a host
	// enforces on a physical network (<physnet>.<capability>).
	LabelPrefixCapability = "cap.net.virtrigaud.io/"
	// LabelPrefixEntry prefixes the label of a catalogue entry the host can
	// realise.
	LabelPrefixEntry = "entry.net.virtrigaud.io/"
	// LabelValueTrue is the value of every reported label.
	LabelValueTrue = "true"
	// LabelMultiNIC is the label of a host whose agent realises a VM with
	// more than one NIC (agent API hostidentity.MultiNICAgentAPIVersion or
	// later, in a verified answer).
	LabelMultiNIC = "agent.net.virtrigaud.io/multi-nic"
)

// WithAgentLabels returns labels (ReportedLabels of the same verified
// answer) with the labels that follow from the answer's agent API version
// agentAPI: LabelMultiNIC from hostidentity.MultiNICAgentAPIVersion. It
// returns nil when there is no label.
func WithAgentLabels(labels map[string]string, agentAPI uint32) map[string]string {
	if agentAPI < hostidentity.MultiNICAgentAPIVersion {
		return labels
	}
	if labels == nil {
		labels = map[string]string{}
	}
	labels[LabelMultiNIC] = LabelValueTrue
	return labels
}

// RequiredNICLabels are the reportedLabels a host needs for a VM with nics
// NICs beyond its entries' labels: LabelMultiNIC for more than one.
func RequiredNICLabels(nics int) []string {
	if nics > 1 {
		return []string{LabelMultiNIC}
	}
	return nil
}

// EntryLabel is the Host.status.reportedLabels key that says a host can
// realise the catalogue entry named entry, as its own HostPool defines it.
// The key is not qualified by pool (two HostPools may define an entry of
// the same name differently): a consumer matches it only on a Host of the
// HostPool whose entry it resolved (spec.poolRef), that is not being
// deleted and whose answer is verified (the scheduler does).
func EntryLabel(entry string) string { return LabelPrefixEntry + entry }

// ReportedLabels derives a host's scheduling labels from the network state
// its agent reported in a verified signed answer (nil: none, so no label)
// and the catalogue entries of its HostPool's spec.networks (descriptive
// items are ignored). A label is set only for what the report shows:
//   - a ready physical network gets its physnet label and one label per
//     capability it reports;
//   - an entry that passes ValidateEntry gets its entry label when its
//     physical network is reported ready, its segment is available there
//     (an Access VLAN in the host's allow-list on a VLAN-filtering bridge,
//     or Untagged on a bridge that does not filter), the host's MTU equals
//     the entry's, and the host reports every protection the entry's
//     antiSpoof mode needs (MACOnly: antispoof-mac; Strict: antispoof-mac
//     plus antispoof-ipv4 when the entry has IPv4 prefixes and
//     antispoof-ipv6 when it has IPv6 prefixes; None: none).
//
// It returns nil when there is no label.
func ReportedLabels(nw *providerv1.HostNetwork, networks []infrav1beta1.PoolNetworkRef) map[string]string {
	if nw == nil {
		return nil
	}
	ready := make(map[string]*providerv1.PhysnetState, len(nw.GetPhysnets()))
	labels := map[string]string{}
	for _, p := range nw.GetPhysnets() {
		if !p.GetReady() {
			continue
		}
		ready[p.GetName()] = p
		labels[LabelPrefixPhysnet+p.GetName()] = LabelValueTrue
		for _, c := range p.GetCapabilities() {
			labels[LabelPrefixCapability+p.GetName()+"."+c] = LabelValueTrue
		}
	}
	for i := range networks {
		e := &networks[i]
		if !e.IsNetworkCatalogEntry() || len(ValidateEntry(nil, e)) != 0 {
			continue
		}
		if p := ready[e.PhysicalNetwork]; p != nil && canRealise(p, e) {
			labels[EntryLabel(e.Name)] = LabelValueTrue
		}
	}
	if len(labels) == 0 {
		return nil
	}
	return labels
}

// canRealise reports whether a ready physical network p can carry entry e
// exactly as defined.
func canRealise(p *providerv1.PhysnetState, e *infrav1beta1.PoolNetworkRef) bool {
	switch e.Segmentation.Mode {
	case infrav1beta1.NetworkSegmentationAccess:
		if e.Segmentation.VLANID == nil || *e.Segmentation.VLANID < 1 {
			return false
		}
		if p.GetUntagged() || !hostidentity.PhysnetAllowsVLAN(p, uint32(*e.Segmentation.VLANID)) {
			return false
		}
	case infrav1beta1.NetworkSegmentationUntagged:
		if !p.GetUntagged() {
			return false
		}
	default:
		return false
	}
	if e.MTU == nil || *e.MTU < 1 || p.GetMtu() != uint32(*e.MTU) {
		return false
	}
	for _, c := range requiredCapabilities(e) {
		if !slices.Contains(p.GetCapabilities(), c) {
			return false
		}
	}
	return true
}

// requiredCapabilities are the protections the host must report for entry
// e's antiSpoof mode.
func requiredCapabilities(e *infrav1beta1.PoolNetworkRef) []string {
	switch e.AntiSpoof {
	case infrav1beta1.NetworkAntiSpoofNone:
		return nil
	case infrav1beta1.NetworkAntiSpoofMACOnly:
		return []string{hostidentity.PhysnetCapAntiSpoofMAC}
	case infrav1beta1.NetworkAntiSpoofStrict:
		caps := []string{hostidentity.PhysnetCapAntiSpoofMAC}
		if e.IPv4 != nil && len(e.IPv4.Prefixes) > 0 {
			caps = append(caps, hostidentity.PhysnetCapAntiSpoofIPv4)
		}
		if e.IPv6 != nil && len(e.IPv6.Prefixes) > 0 {
			caps = append(caps, hostidentity.PhysnetCapAntiSpoofIPv6)
		}
		return caps
	}
	// An unknown mode is never realisable.
	return []string{"unknown"}
}
