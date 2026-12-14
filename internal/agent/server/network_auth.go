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


package server

import (
	"errors"
	"fmt"

	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// The network authorisation a Create, power-on or reboot carries
// (NetworkAuthorization, inside the signed request) is checked before the
// operation is admitted: a request that asks for a protection or a segment
// this agent cannot realise exactly is refused definitely (GRANT_MISMATCH:
// the request does not fit this host), so it is never accepted and never run
// with a weaker setting, not even when it is resumed without its request
// bytes after a restart.
//
// This agent realises a NIC on the untagged segment of its physical network
// with no anti-spoofing (mode NONE). It refuses:
//   - a version other than 1, more than maxAuthorizedNICs NICs, an unnamed
//     NIC, a name used twice;
//   - an access VLAN (VLAN access ports are not realised by this agent);
//   - anti-spoofing MAC_ONLY or STRICT (not enforced by this agent) and an
//     unspecified mode;
//   - a MAC (only the derived MAC is used) and claimed addresses (no address
//     is authorised by this agent);
//   - an MTU outside the catalogue bounds or a guest MTU above it.
//
// The physical network and the MTU are checked by the executor against the
// host's own configuration when it creates or starts the VM.

// Bounds of a network authorisation.
const (
	// networkAuthorizationVersion is the only version this agent reads.
	networkAuthorizationVersion = 1
	// maxAuthorizedNICs is the most NICs one authorisation may name.
	maxAuthorizedNICs = 10
	// minAuthorizedMTU and maxAuthorizedMTU bound a NIC's MTU.
	minAuthorizedMTU = 1280
	maxAuthorizedMTU = 9216
)

// errNetworkNotRealisable is the cause of every refusal of a network
// authorisation.
var errNetworkNotRealisable = errors.New("the request's network authorisation cannot be realised exactly on this host")

// checkNetworkAuthorization checks the network authorisation of a decoded
// request of kind (none: nil). Only a Create, power-on or reboot may carry
// one.
func checkNetworkAuthorization(kind providerv1.OperationKind, req any) error {
	r, ok := req.(interface {
		GetNetworkAuthorization() *providerv1.NetworkAuthorization
	})
	if !ok || r.GetNetworkAuthorization() == nil {
		return nil
	}
	switch kind {
	case providerv1.OperationKind_OPERATION_KIND_CREATE, providerv1.OperationKind_OPERATION_KIND_POWER_ON,
		providerv1.OperationKind_OPERATION_KIND_REBOOT:
	default:
		return fmt.Errorf("%w: a %s carries no network authorisation", errNetworkNotRealisable, kind)
	}
	return checkAuthorization(r.GetNetworkAuthorization())
}

func checkAuthorization(a *providerv1.NetworkAuthorization) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", errNetworkNotRealisable, fmt.Sprintf(format, args...))
	}
	if a.GetVersion() != networkAuthorizationVersion {
		return bad("version %d is not supported", a.GetVersion())
	}
	if n := len(a.GetNics()); n == 0 || n > maxAuthorizedNICs {
		return bad("%d NICs", n)
	}
	names := map[string]bool{}
	for i, n := range a.GetNics() {
		switch {
		case n.GetName() == "" || names[n.GetName()]:
			return bad("NIC %d has no name or a name used twice", i)
		case n.GetPhysicalNetwork() == "":
			return bad("NIC %d names no physical network", i)
		case n.GetAccessVlan() != 0:
			return bad("NIC %d asks for an access VLAN, which this agent does not realise", i)
		case n.GetAntiSpoof() != providerv1.AntiSpoofMode_ANTI_SPOOF_MODE_NONE:
			return bad("NIC %d asks for anti-spoofing mode %s, which this agent does not enforce", i, n.GetAntiSpoof())
		case len(n.GetMac()) != 0:
			return bad("NIC %d names a MAC; this agent uses the derived MAC only", i)
		case len(n.GetAddresses()) != 0:
			return bad("NIC %d names claimed addresses, which this agent does not authorise", i)
		case n.GetMtu() < minAuthorizedMTU || n.GetMtu() > maxAuthorizedMTU:
			return bad("NIC %d has MTU %d", i, n.GetMtu())
		case n.GetGuestMtu() < minAuthorizedMTU || n.GetGuestMtu() > n.GetMtu():
			return bad("NIC %d has guest MTU %d (entry MTU %d)", i, n.GetGuestMtu(), n.GetMtu())
		}
		names[n.GetName()] = true
	}
	return nil
}
