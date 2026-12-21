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

// ForceOpState writes ref's record with state and reason, as another writer
// that moved the operation on would (test only).
func ForceOpState(ctx context.Context, s *Store, ref OpRef, state OpState, reason string) error {
	_, err := s.j.Update(ctx, func(tx *journal.Tx) error {
		rec := &pb.OpRecord{}
		if _, err := get(tx, bucketOps, opKey(ref.EnrolmentID, ref.OpID), rec); err != nil {
			return err
		}
		rec.State, rec.Reason = state, reason
		return put(tx, bucketOps, opKey(ref.EnrolmentID, ref.OpID), rec)
	})
	return err
}
