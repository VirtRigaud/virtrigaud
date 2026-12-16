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

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// PutVMRecordForTest writes a VM record of vm for binding, as no admission
// would (tests of states the store never writes).
func (s *Store) PutVMRecordForTest(ctx context.Context, vm string, binding []byte) error {
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		return put(tx, bucketVMs, []byte(vm), &pb.VMRecord{VmUid: vm, BindingId: binding})
	})
	return err
}
