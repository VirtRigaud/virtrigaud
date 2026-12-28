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
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// EnrolmentHistory is every enrolment a store ever had.
type EnrolmentHistory struct {
	// IDs are the enrolment ids the store holds a record of (active or
	// frozen) and those it retired.
	IDs [][]byte
	// LastStartEpoch is the highest start epoch the store has used, 0 for
	// one that was never enrolled.
	LastStartEpoch uint64
}

// InspectOffline is journal.Inspect on the operation store in dir, with the
// store's enrolment history when its file can be read (OfflineState.
// StoreRead). It changes nothing in dir, and no agent may run the store: the
// file of a running one is reported journal.ErrLocked in StoreErr.
func InspectOffline(dir string) (journal.OfflineState, EnrolmentHistory, error) {
	var h EnrolmentHistory
	st, err := journal.Inspect(dir, func(tx *journal.Tx) error {
		m, err := readAgentMeta(tx)
		if err != nil {
			return err
		}
		h.LastStartEpoch = m.GetLastStartEpoch()
		h.IDs = append(h.IDs, m.GetRetiredEnrolmentIds()...)
		if id := m.GetCurrentEnrolmentId(); len(id) != 0 {
			h.IDs = append(h.IDs, id)
		}
		return tx.ForEach(bucketEnrolments, nil, func(k, raw []byte) error {
			rec := &pb.Enrolment{}
			if err := unmarshalRecord(raw, rec); err != nil {
				return err
			}
			if !containsID(h.IDs, k) {
				h.IDs = append(h.IDs, append([]byte(nil), k...))
			}
			h.LastStartEpoch = max(h.LastStartEpoch, rec.GetStartEpoch())
			return nil
		})
	})
	if err != nil {
		return st, EnrolmentHistory{}, fmt.Errorf("inspect the operation store: %w", err)
	}
	if !st.StoreRead {
		h = EnrolmentHistory{}
	}
	return st, h, nil
}
