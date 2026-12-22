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

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// The request a reboot was last recorded for (status.lastRebootRequestedAt) is
// also kept as an annotation (VirtualMachineLastRebootRequestedAtAnnotation).
// A manager that does not know status.lastRebootRequestedAt (an older release
// after a rollback) replaces the whole status when it writes it, so the field
// is lost, while spec.rebootRequestedAt stays; without another record the
// re-upgraded manager would take the already handled request for a new one
// and reboot the VM again. Such a manager keeps the annotations: it changes a
// VirtualMachine's metadata only through Update calls that carry the
// annotations it read, and merge patches of its own annotations.
//
// The status subresource ignores metadata, so the annotation cannot be
// written in the status update itself. It is written right after the status
// write that records the request (recordRebootAckAnnotation, best effort),
// and every reconcile first reconciles the two records (syncRebootAck):
//
//   - the annotation later than the status (the status was dropped): the
//     status is restored from it before anything is decided, so the request
//     is not acted on again;
//   - the status later than the annotation (the annotation write failed, or
//     the VM was handled by a release that wrote no annotation): the
//     annotation is written from the status.

// syncRebootAck reconciles vm's two records of the request last acted on, as
// described above. An error means the status could not be restored: the
// reconcile stops there, so no reboot request is decided from a status that
// lost its record.
func (r *VirtualMachineReconciler) syncRebootAck(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	ann := infravirtrigaudiov1beta1.LastRebootRequestedAtAnnotation(vm)
	done := vm.Status.LastRebootRequestedAt
	switch {
	case laterTime(ann, done):
		base := vm.DeepCopy()
		restored := *ann
		vm.Status.LastRebootRequestedAt = &restored
		// Optimistic lock: only the status this reconcile read is amended.
		if err := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			vm.Status.LastRebootRequestedAt = base.Status.LastRebootRequestedAt
			return fmt.Errorf("restore status.lastRebootRequestedAt of VirtualMachine %s/%s from annotation %s: %w",
				vm.Namespace, vm.Name, infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation, err)
		}
		log.FromContext(ctx).Info("Restored the reboot request last acted on from its annotation (the status had lost it)",
			"requestedAt", restored.UTC())
	case laterTime(done, ann):
		if err := r.recordRebootAckAnnotation(ctx, vm); err != nil {
			// Not fatal: the status still holds the record; the annotation is
			// written again by the next reconcile.
			log.FromContext(ctx).Info("Could not record the reboot request last acted on as an annotation; retried later",
				"error", err.Error())
		}
	}
	return nil
}

// noteRebootAck writes vm's annotation copy of status.lastRebootRequestedAt
// once a status write stored a later value (writeRebootStatus). Best effort:
// a failure is logged and the next reconcile writes it (syncRebootAck).
func (r *VirtualMachineReconciler) noteRebootAck(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) {
	if !laterTime(vm.Status.LastRebootRequestedAt, infravirtrigaudiov1beta1.LastRebootRequestedAtAnnotation(vm)) {
		return
	}
	if err := r.recordRebootAckAnnotation(ctx, vm); err != nil {
		log.FromContext(ctx).Info("Could not record the reboot request last acted on as an annotation; retried later",
			"error", err.Error())
	}
}

// recordRebootAckAnnotation sets vm's VirtualMachineLastRebootRequestedAtAnnotation
// to status.lastRebootRequestedAt through a metadata merge patch, made only
// while the VirtualMachine is still at vm's resourceVersion. Only vm's
// annotation and resourceVersion change: its spec and status stay the ones
// this reconcile works from.
func (r *VirtualMachineReconciler) recordRebootAckAnnotation(ctx context.Context, vm *infravirtrigaudiov1beta1.VirtualMachine) error {
	done := vm.Status.LastRebootRequestedAt
	if done == nil {
		return nil
	}
	meta := &infravirtrigaudiov1beta1.VirtualMachine{ObjectMeta: *vm.ObjectMeta.DeepCopy()}
	base := meta.DeepCopy()
	if meta.Annotations == nil {
		meta.Annotations = map[string]string{}
	}
	value := infravirtrigaudiov1beta1.FormatLastRebootRequestedAt(*done)
	meta.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation] = value
	if err := r.Patch(ctx, meta, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("set annotation %s on VirtualMachine %s/%s: %w",
			infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation, vm.Namespace, vm.Name, err)
	}
	if vm.Annotations == nil {
		vm.Annotations = map[string]string{}
	}
	vm.Annotations[infravirtrigaudiov1beta1.VirtualMachineLastRebootRequestedAtAnnotation] = value
	vm.ResourceVersion = meta.ResourceVersion
	return nil
}
