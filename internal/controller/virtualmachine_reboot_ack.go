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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
)

// The reboot record of a VM (status.lastRebootRequestedAt and
// status.rebootInProgress) is also kept as an annotation
// (VirtualMachineLastRebootRequestedAtAnnotation): the later of the two
// requests (RebootRecordOf), the latest request the operator has taken up. A
// manager that does not know those fields (an older release after a rollback)
// replaces the whole status when it writes it, so they are lost, while
// spec.rebootRequestedAt stays. Such a manager keeps the annotations: it
// changes a VirtualMachine's metadata only through Update calls that carry the
// annotations it read, and merge patches of its own annotations.
//
// The annotation is an intent record. The status subresource ignores
// metadata, so it is a separate write: an optimistic-lock metadata patch made
// after the status write that records the reboot (status.rebootInProgress) and
// before the reboot is sent (recordRebootIntent). A patch that fails sends
// nothing. So every reboot ever sent is covered by the annotation, whatever
// happens to the status afterwards.
//
// Every reconcile first reconciles the two records (syncRebootAck):
//
//   - the status holds a record: it is authoritative, and the annotation is
//     rewritten from it whenever it differs (noteRebootAck). This backfills
//     VMs handled by a release that wrote no annotation and follows an
//     administrator who moves the status record back;
//   - the status holds no record and the annotation names a request
//     (UsableRebootRecordAnnotation): status.lastRebootRequestedAt is restored
//     from it before anything is decided, so the request is never acted on
//     again. Unless the surviving RebootRequested condition shows the request
//     recorded with a final reason, whether its reboot was performed is not
//     known: it is recorded as RebootOutcomeUnknown;
//   - an annotation that is not a time, or a far-future value other than the
//     request, is ignored and removed, with a Warning event.

// syncRebootAck reconciles vm's two records of its reboot requests, as
// described above. An error means the status could not be restored: the
// reconcile stops there, so no reboot request is decided from a status that
// lost its record.
func (r *VirtualMachineReconciler) syncRebootAck(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	if infravirtrigaudiov1beta1.RebootRecordInStatus(vm) {
		r.noteRebootAck(ctx, vm)
		return nil
	}
	raw, ok := vm.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation]
	if !ok {
		return nil
	}
	ann := infravirtrigaudiov1beta1.UsableRebootRecordAnnotation(vm, r.now())
	if ann == nil {
		r.ignoreRebootRecordAnnotation(ctx, vm, raw)
		return nil
	}
	base := vm.DeepCopy()
	restored := *ann
	vm.Status.LastRebootRequestedAt = &restored
	cond := meta.FindStatusCondition(vm.Status.Conditions, k8s.ConditionRebootRequested)
	// A final reason (one that records a request) says the request was
	// decided; anything else (in progress, waiting, no condition) leaves
	// the outcome of a reboot that may have been sent unknown.
	unknown := cond == nil || rebootEventTypes[cond.Reason] == ""
	if unknown {
		setRebootCondition(vm, metav1.ConditionFalse, k8s.ReasonRebootOutcomeUnknown)
	}
	// Optimistic lock: only the status this reconcile read is amended.
	if err := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		vm.Status = base.Status
		return fmt.Errorf("restore the reboot record of VirtualMachine %s/%s from annotation %s: %w",
			vm.Namespace, vm.Name, infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation, err)
	}
	value := infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(restored)
	log.FromContext(ctx).Info("Restored the reboot record from its annotation (the status had lost it)",
		"requestedAt", value, "outcomeUnknown", unknown)
	r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonRebootRecordRestored, fmt.Sprintf(
		"The status had lost its reboot record; status.lastRebootRequestedAt was restored to %s from annotation %s, "+
			"and that request is not acted on again", value, infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation))
	if unknown {
		r.rebootEvent(vm, k8s.ReasonRebootOutcomeUnknown)
	}
	return nil
}

// ignoreRebootRecordAnnotation records that vm's annotation value raw is not
// used as its reboot record (not a time, or a far-future value other than the
// request), with a Warning event, and removes it (best effort) while the
// status holds no record.
func (r *VirtualMachineReconciler) ignoreRebootRecordAnnotation(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine,
	raw string) {
	log.FromContext(ctx).Info("Ignoring the reboot record annotation", "value", raw)
	r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonRebootRecordIgnored, fmt.Sprintf(
		"Annotation %s=%q is not used as the reboot record: it is not an RFC 3339 time, or it is more than %s in the "+
			"future and is not spec.rebootRequestedAt; it is removed", infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation,
		raw, infravirtrigaudiov1beta1.RebootRequestMaxFutureSkew))
	if err := r.writeRebootRecordAnnotation(ctx, vm); err != nil {
		log.FromContext(ctx).Info("Could not remove the reboot record annotation; retried later", "error", err.Error())
	}
}

// rebootAnnotationCurrent reports whether vm's annotation already holds the
// value the operator keeps for vm's status (ExpectedRebootRecordAnnotation).
func rebootAnnotationCurrent(vm *infravirtrigaudiov1beta1.VirtualMachine) bool {
	want, wantSet := infravirtrigaudiov1beta1.ExpectedRebootRecordAnnotation(&vm.Status)
	got, set := vm.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation]
	return set == wantSet && got == want
}

// noteRebootAck rewrites vm's annotation from its status record when it does
// not hold the value the status calls for (after a status write of this
// manager, and in syncRebootAck). Best effort: a failure is logged and the
// next reconcile writes it. An unparseable value it replaces is reported
// (RebootRecordIgnored).
func (r *VirtualMachineReconciler) noteRebootAck(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) {
	if rebootAnnotationCurrent(vm) {
		return
	}
	if raw, ok := vm.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation]; ok &&
		infravirtrigaudiov1beta1.LastRebootRequestedAtAnnotation(vm) == nil {
		r.recordEvent(vm, corev1.EventTypeWarning, k8s.ReasonRebootRecordIgnored, fmt.Sprintf(
			"Annotation %s=%q is not an RFC 3339 time; it is rewritten from the status",
			infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation, raw))
	}
	if err := r.writeRebootRecordAnnotation(ctx, vm); err != nil {
		log.FromContext(ctx).Info("Could not record the reboot record as an annotation; retried later", "error", err.Error())
	}
}

// recordRebootIntent makes vm's annotation cover its recorded reboot (its
// status, already stored, holds status.rebootInProgress) before the reboot is
// sent. An error means the annotation may not cover it: the caller must not
// send.
func (r *VirtualMachineReconciler) recordRebootIntent(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	if rebootAnnotationCurrent(vm) {
		return nil
	}
	return r.writeRebootRecordAnnotation(ctx, vm)
}

// writeRebootRecordAnnotation sets vm's VirtualMachineLastRebootRequestedAtAnnotation
// to the value its status calls for (ExpectedRebootRecordAnnotation; removed
// when the status holds no record) through a metadata merge patch, made only
// while the VirtualMachine is still at vm's resourceVersion, so the stored
// status is the one the value is derived from. Only vm's annotation and
// resourceVersion change: its spec and status stay the ones this reconcile
// works from.
func (r *VirtualMachineReconciler) writeRebootRecordAnnotation(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	want, wantSet := infravirtrigaudiov1beta1.ExpectedRebootRecordAnnotation(&vm.Status)
	obj := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: *vm.ObjectMeta.DeepCopy()}
	base := obj.DeepCopy()
	if wantSet {
		if obj.Annotations == nil {
			obj.Annotations = map[string]string{}
		}
		obj.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation] = want
	} else {
		delete(obj.Annotations, infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation)
	}
	if err := r.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("write annotation %s of VirtualMachine %s/%s: %w",
			infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation, vm.Namespace, vm.Name, err)
	}
	if wantSet {
		if vm.Annotations == nil {
			vm.Annotations = map[string]string{}
		}
		vm.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation] = want
	} else {
		delete(vm.Annotations, infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation)
	}
	vm.ResourceVersion = obj.ResourceVersion
	return nil
}
