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

package opstore

import (
	"context"
	"errors"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// EditVMRecord rewrites the busy op_id and the binding of vmUID's VM record
// in one commit (test only: a store whose VM record disagrees with an
// operation's record).
func EditVMRecord(ctx context.Context, s *Store, vmUID string, busyOpID, binding []byte) error {
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		vm := &pb.VMRecord{}
		ok, err := get(tx, bucketVMs, []byte(vmUID), vm)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no VM record")
		}
		if busyOpID != nil {
			vm.BusyOpId = busyOpID
		}
		if binding != nil {
			vm.BindingId = binding
		}
		return put(tx, bucketVMs, []byte(vmUID), vm)
	})
	return err
}
