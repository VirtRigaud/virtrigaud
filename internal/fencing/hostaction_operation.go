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

package fencing

// Operation actions (operation_reinspect, operation_release): host actions
// that name one VM operation attempt held with its outcome unknown. The
// request names the VirtualMachine (namespace, name, uid) and the attempt's
// op_id; the manager takes the attempt's kind, attempt number and binding
// from the VM's attempt marker, and the host matches all of them, the VM UID
// and the op_id against its own record under its active enrolment, so a
// marker edited in the status can only make the host refuse. Before the
// request is consumed the VM must exist with that uid, use the request's
// Provider, and hold that attempt in flight on the request's one host. A
// request that names the placement of a gone VirtualMachine instead
// (parameters.operation.bindingID) takes the identity from the host's own
// signed answers (hostaction_operation_gone.go).

import (
	"context"
	"encoding/hex"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// Host actions of the operation actions, as a host action record names them.
const (
	// HostActionOperationReinspect inspects one held operation again.
	HostActionOperationReinspect = "operation_reinspect"
	// HostActionOperationRelease releases one held operation for a Delete.
	HostActionOperationRelease = "operation_release"
)

// operationHostAction reports whether action names one VM operation.
func operationHostAction(action string) bool {
	return action == HostActionOperationReinspect || action == HostActionOperationRelease
}

// HostActionOperation is the identity of the operation an operation action's
// grant names.
type HostActionOperation struct {
	// OpID and BindingID are 16 bytes each.
	OpID      []byte
	BindingID []byte
	// VMUID is the VirtualMachine's metadata.uid.
	VMUID string
	// Kind and Attempt are the attempt's kind and number.
	Kind    providerv1.OperationKind
	Attempt uint64
}

// maxOperationVMUID bounds an operation's VM UID (a Kubernetes uid).
const maxOperationVMUID = 128

// valid reports whether o names an operation completely: 16-byte op_id and
// binding, a VM UID, a specified kind and an attempt of at least 1.
func (o *HostActionOperation) valid() bool {
	return len(o.OpID) == recordIDLen && len(o.BindingID) == recordIDLen && o.VMUID != "" && len(o.VMUID) <= maxOperationVMUID &&
		o.Kind != providerv1.OperationKind_OPERATION_KIND_UNSPECIFIED && o.Attempt > 0
}

// attemptKinds maps an attempt marker's kind to the wire kind.
var attemptKinds = map[infrav1beta1.OperationAttemptKind]providerv1.OperationKind{
	infrav1beta1.OperationAttemptKindCreate:           providerv1.OperationKind_OPERATION_KIND_CREATE,
	infrav1beta1.OperationAttemptKindDelete:           providerv1.OperationKind_OPERATION_KIND_DELETE,
	infrav1beta1.OperationAttemptKindPowerOn:          providerv1.OperationKind_OPERATION_KIND_POWER_ON,
	infrav1beta1.OperationAttemptKindPowerOff:         providerv1.OperationKind_OPERATION_KIND_POWER_OFF,
	infrav1beta1.OperationAttemptKindReboot:           providerv1.OperationKind_OPERATION_KIND_REBOOT,
	infrav1beta1.OperationAttemptKindShutdownGraceful: providerv1.OperationKind_OPERATION_KIND_SHUTDOWN_GRACEFUL,
	infrav1beta1.OperationAttemptKindReconfigure:      providerv1.OperationKind_OPERATION_KIND_RECONFIGURE,
}

// attemptInFlight reports whether p is the phase of an attempt in flight.
func attemptInFlight(p infrav1beta1.OperationAttemptPhase) bool {
	return p == infrav1beta1.OperationAttemptPhasePrepared || p == infrav1beta1.OperationAttemptPhaseSent ||
		p == infrav1beta1.OperationAttemptPhaseAccepted
}

// supersededHold reports whether a is an attempt the VM's Delete superseded
// (Terminal/Superseded): the manager stopped asking about it, but its host
// may still hold it OutcomeUnknown and refuse the Delete VM_BUSY, so a
// release must reach it. The host acts only if it holds the operation
// OutcomeUnknown.
func supersededHold(a *infrav1beta1.OperationAttempt) bool {
	return a.Phase == infrav1beta1.OperationAttemptPhaseTerminal && a.Outcome == infrav1beta1.OperationAttemptOutcomeSuperseded
}

// operationTarget reads the attempt an operation action names: the VM must
// exist with the request's uid and use the request's Provider, and carry an
// attempt with the request's op_id on host. inFlight additionally requires
// the attempt to be in flight or superseded by the VM's Delete (before
// consumption). It returns the
// operation, or why not and whether that is final.
func operationTarget(ctx context.Context, c client.Reader, fr *infrav1alpha1.FencingRecoveryRequest, host string,
	inFlight bool) (*HostActionOperation, string, bool) {
	p := fr.Spec.Parameters
	if p == nil || p.Operation == nil {
		return nil, "an operation action names its VM and op_id in parameters.operation", true
	}
	ref := p.Operation.VM
	vm := &infrav1beta1.VirtualMachine{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, vm); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return nil, fmt.Sprintf("read VirtualMachine %s/%s: %v", ref.Namespace, ref.Name, err), false
		}
		return nil, fmt.Sprintf("VirtualMachine %s/%s does not exist", ref.Namespace, ref.Name), true
	}
	ns := vm.Spec.ProviderRef.Namespace
	if ns == "" {
		ns = vm.Namespace
	}
	switch {
	case string(vm.UID) != ref.UID:
		return nil, fmt.Sprintf("VirtualMachine %s/%s has another uid", ref.Namespace, ref.Name), true
	case ns != fr.Namespace || vm.Spec.ProviderRef.Name != fr.Spec.ProviderRef.Name:
		return nil, fmt.Sprintf("VirtualMachine %s/%s uses another Provider", ref.Namespace, ref.Name), true
	}
	for i := range vm.Status.OperationAttempts {
		a := &vm.Status.OperationAttempts[i]
		if a.OpID != p.Operation.OpID {
			continue
		}
		kind, okKind := attemptKinds[a.Kind]
		op, errOp := hex.DecodeString(a.OpID)
		binding, errBinding := hex.DecodeString(a.BindingID)
		switch {
		case a.HostID != host:
			return nil, fmt.Sprintf("the attempt %s was sent to another host than %s", a.OpID, host), true
		case inFlight && !attemptInFlight(a.Phase) && !supersededHold(a):
			return nil, fmt.Sprintf("the attempt %s is neither in flight nor superseded by the VM's Delete (%s %s)", a.OpID, a.Phase,
				a.Outcome), true
		case !okKind || errOp != nil || errBinding != nil || len(op) != recordIDLen || len(binding) != recordIDLen || a.Attempt <= 0:
			return nil, fmt.Sprintf("the attempt %s does not name a kind, binding and attempt number", a.OpID), true
		}
		return &HostActionOperation{OpID: op, BindingID: binding, VMUID: string(vm.UID), Kind: kind,
			Attempt: uint64(a.Attempt)}, "", false // #nosec G115 -- checked positive
	}
	return nil, fmt.Sprintf("VirtualMachine %s/%s has no attempt %s", ref.Namespace, ref.Name, p.Operation.OpID), true
}
