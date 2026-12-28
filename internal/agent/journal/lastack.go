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

package journal

import (
	"errors"
	"math"

	bolt "go.etcd.io/bbolt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// rememberedHeads is how many chain heads, up to the last acknowledged
// position, the store keeps in memory (see lastAck).
const rememberedHeads = 4 * DefaultCheckpointEvery

// errUnacknowledgedRead is returned by a read that saw a commit the store
// never acknowledged.
var errUnacknowledgedRead = errors.New("journal: the read saw a commit that was not acknowledged")

// lastAck is what the store remembers, in memory, of its last acknowledged
// commit: the only facts about the store that can still be told once its
// database is closed after a loss (AfterLoss). It is replaced only when a
// commit is acknowledged (database and anchor log both durable), and never
// from a database whose commit failed. Guarded by Store.mu.
type lastAck struct {
	// valid is set once there is something to remember: at an open that found
	// no loss, or at the next acknowledged commit.
	valid bool
	// pos is the last acknowledged position.
	pos Position
	// heads are the chain heads at firstHead, firstHead+1, ..., pos.Seq.
	heads     [][32]byte
	firstHead uint64
	// summary is Options.Summary's result at pos; nil when it failed.
	summary any
}

// push records the head of the next acknowledged commit, pos, and forgets
// heads beyond rememberedHeads (in blocks, so that a commit rarely copies).
func (l *lastAck) push(pos Position, summary any) {
	l.valid, l.pos, l.summary = true, pos, summary
	if len(l.heads) == 0 {
		l.firstHead = pos.Seq
	}
	l.heads = append(l.heads, pos.Head)
	if len(l.heads) >= 2*rememberedHeads {
		drop := len(l.heads) - rememberedHeads
		l.heads = append([][32]byte(nil), l.heads[drop:]...)
		l.firstHead += uint64(drop) // #nosec G115 -- positive
	}
}

// summarise runs Options.Summary in btx; nil without one, or when it fails
// (nothing is then remembered to answer from; the commit is not affected).
func (s *Store) summarise(btx *bolt.Tx) any {
	if s.opts.Summary == nil {
		return nil
	}
	v, err := s.opts.Summary(&Tx{btx: btx, storeID: s.storeID})
	if err != nil {
		return nil
	}
	return v
}

// rememberNothing leaves nothing to remember, and lets every read through: a
// store lost at open commits nothing that a read could see too early.
func (s *Store) rememberNothing() {
	s.acked.Store(math.MaxUint64)
	s.last = lastAck{}
}

// rememberOpened starts what the store remembers from the position Open
// verified, with the newest heads the chain still holds. A store that open
// found lost remembers nothing. Nor does one whose heads cannot be read now: it
// is used as it is, and remembers from its next acknowledged commit on. A panic
// in bbolt is Open's to handle.
func (s *Store) rememberOpened() {
	if s.state == StateLost || s.db == nil {
		s.rememberNothing()
		return
	}
	s.acked.Store(s.seq)
	l := lastAck{valid: true, pos: Position{StoreID: s.storeID, Seq: s.seq, Head: s.head}, firstHead: s.seq}
	if err := s.dbView(s.db, func(btx *bolt.Tx) error {
		l.summary = s.summarise(btx)
		var newestFirst [][32]byte
		for seq := s.seq; seq > 0 && len(newestFirst) < rememberedHeads; seq-- {
			h, ok := headAt(btx, seq)
			if !ok {
				break
			}
			newestFirst = append(newestFirst, h)
			l.firstHead = seq
		}
		for i := len(newestFirst) - 1; i >= 0; i-- {
			l.heads = append(l.heads, newestFirst[i])
		}
		return nil
	}); err != nil {
		return
	}
	s.last = l
}

// settleRead returns once every commit up to seq, the position a read saw,
// is acknowledged. bbolt shows a commit to readers before its anchor record
// is written, and may show one whose fsync failed: a read of either would
// report a position that a loss then takes back. It waits only for a commit
// in progress, and fails when that commit failed.
func (s *Store) settleRead(seq uint64) error {
	if seq <= s.acked.Load() || guard.Off(guard.ReadOnlyAcknowledged) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case seq <= s.acked.Load():
		return nil
	case s.crashed, s.closed:
		return ErrClosed
	case s.state == StateLost:
		return &LostError{Reason: s.lost}
	}
	return errUnacknowledgedRead
}

// Remembered is what a store that can no longer be read still knows of
// itself, from memory (AfterLoss).
type Remembered struct {
	// Reason is why the store was lost.
	Reason LostReason
	// Position is the last position the store acknowledged. A commit that
	// failed, or whose anchor record did, is not in it.
	Position Position
	// Summary is what Options.Summary returned at Position; nil when there
	// is none. It is shared: the caller must not change it.
	Summary any

	heads     [][32]byte
	firstHead uint64
}

// HeadAt returns the chain head at seq. ok is false when the store does not
// remember it, which never means that the store held none.
func (r Remembered) HeadAt(seq uint64) (head [32]byte, ok bool) {
	if seq < r.firstHead || seq-r.firstHead >= uint64(len(r.heads)) {
		return head, false
	}
	return r.heads[seq-r.firstHead], true
}

// AfterLoss returns what the store remembers of its last acknowledged commit,
// for a store that lost its persistence guarantee while it was open and
// whose database is closed, so that every View fails. It reads nothing. ok is
// false for any other store: one that is not lost, one whose reads are still
// served, and one that Open already found lost.
func (s *Store) AfterLoss() (r Remembered, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyPendingFaultLocked()
	if s.state != StateLost || s.db != nil || s.closed || s.crashed || !s.last.valid {
		return Remembered{}, false
	}
	return Remembered{Reason: s.lost, Position: s.last.pos, Summary: s.last.summary,
		heads: s.last.heads, firstHead: s.last.firstHead}, true
}
