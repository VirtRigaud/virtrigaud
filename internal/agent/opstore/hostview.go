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
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	pb "github.com/projectbeskar/virtrigaud/internal/agent/journal/journalpb"
)

// ActiveEnrolment is the active enrolment as the store records it.
type ActiveEnrolment struct {
	// ID is the 16-byte enrolment identifier.
	ID []byte
	// ProviderUID is the Provider metadata.uid.
	ProviderUID string
	// HostID is the identity of the host.
	HostID string
	// InstallID is the installation identifier.
	InstallID []byte
	// StartEpoch is the epoch counter the enrolment started at.
	StartEpoch uint64
}

// HostView is what a host answer about the host itself is made from, read in
// one read transaction so that every part reflects the same store state.
type HostView struct {
	// Enrolment is the active enrolment; nil when none is active.
	Enrolment *ActiveEnrolment
	// Position is the committed chain position the view belongs to.
	Position journal.Position
	// CheckpointSeq is the newest checkpoint at or below Position.Seq; 0 when
	// the store has none.
	CheckpointSeq uint64
	// CheckpointHead is the head at CheckpointSeq.
	CheckpointHead [32]byte
	// ContinuityHead is the head at the continuity sequence number asked
	// for; nil when none was asked for, it is above Position.Seq, or the
	// store holds no head for it.
	ContinuityHead []byte
	// LastStartEpoch is the highest start epoch of any enrolment so far; 0
	// for a store that was never enrolled.
	LastStartEpoch uint64
	// OriginEnrolmentID is the enrolment under which the store was first
	// enrolled; nil for a store that records none (it was enrolled before
	// origin evidence existed, or was never enrolled).
	OriginEnrolmentID []byte
	// EnrolmentActivations is how many enrolments were activated in the
	// store; 0 when it records no origin.
	EnrolmentActivations uint32
	// Attested is the store's attestation record: whether it was ever
	// attested, and the first attestation's facts.
	Attested journal.StoreAttestation
	// Fencing is the fencing state of the active enrolment; nil when it is
	// not in fencing mode (or none is active).
	Fencing *FencingState
	// Lost is set when the store can no longer be read and the view is what
	// it remembers of its last acknowledged commit (AnswerHostView): the
	// reason it was lost. An answer made from such a view says QUARANTINED
	// with this reason, whatever state was read before.
	Lost journal.LostReason
}

// ErrHeadNotRemembered is returned by AnswerHostView for a lost store that
// does not remember the chain head the caller asks for. An answer without the
// head would say that the store holds none, which a manager may read as a
// fork.
var ErrHeadNotRemembered = errors.New("the lost store does not remember the chain head asked for")

// HostView reads the active enrolment, the committed chain position, the
// newest checkpoint at or below it and, when continuitySeq is not 0, the
// head at continuitySeq, in one read transaction. It is served in every
// state in which the journal could be opened.
func (s *Store) HostView(ctx context.Context, continuitySeq uint64) (HostView, error) {
	var v HostView
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		var err error
		v, err = fullHostViewTx(tx, continuitySeq, s.opts.Fencing)
		return err
	})
	if err != nil {
		return HostView{}, fmt.Errorf("read host view: %w", err)
	}
	return v, nil
}

// AnswerHostView is HostView for a signed answer about the host itself. When the
// store was lost while it was open and its database is closed (a failed write
// closes it: nothing is read through it again), it returns the view the store
// remembers of its last acknowledged commit, with Lost set: the enrolment, the
// position and its checkpoint, the origin and attestation evidence and the
// fencing state. Nothing of a commit that failed is in it, and it says nothing
// about any operation or VM. It fails with ErrHeadNotRemembered when the store
// does not remember the head at continuitySeq. The caller must not change the
// view.
func (s *Store) AnswerHostView(ctx context.Context, continuitySeq uint64) (HostView, error) {
	v, err := s.HostView(ctx, continuitySeq)
	if err == nil || !errors.Is(err, journal.ErrLost) {
		return v, err
	}
	r, ok := s.j.AfterLoss()
	if !ok {
		return HostView{}, err
	}
	last, ok := r.Summary.(HostView)
	if !ok {
		return HostView{}, err
	}
	last.Lost = r.Reason
	if continuitySeq != 0 && continuitySeq <= last.Position.Seq {
		h, ok := r.HeadAt(continuitySeq)
		switch {
		case ok:
			last.ContinuityHead = append([]byte(nil), h[:]...)
		case !guard.Off(guard.LostViewHeadKnown):
			return HostView{}, fmt.Errorf("host view of a lost store at %d: %w", continuitySeq, ErrHeadNotRemembered)
		}
	}
	return last, nil
}

// fullHostViewTx is hostViewTx with the fencing state, when fencing is set.
func fullHostViewTx(tx *journal.Tx, continuitySeq uint64, fencing bool) (HostView, error) {
	v, err := hostViewTx(tx, continuitySeq)
	if err != nil {
		return HostView{}, err
	}
	if v.Enrolment == nil || !fencing {
		return v, nil
	}
	f, err := readFencingTx(tx, v.Enrolment.ID)
	if err != nil {
		return HostView{}, err
	}
	if f != nil {
		st := fencingStateOf(f)
		v.Fencing = &st
	}
	return v, nil
}

// hostViewTx reads a HostView in tx.
func hostViewTx(tx *journal.Tx, continuitySeq uint64) (HostView, error) {
	var v HostView
	pos, ok := tx.CommittedPosition()
	if !ok {
		return HostView{}, fmt.Errorf("store position unreadable")
	}
	v.Position = pos
	if cp, head, ok := tx.LastCheckpoint(pos.Seq); ok {
		v.CheckpointSeq, v.CheckpointHead = cp, head
	}
	if continuitySeq != 0 && continuitySeq <= pos.Seq {
		if h, ok := tx.HeadAt(continuitySeq); ok {
			v.ContinuityHead = append([]byte(nil), h[:]...)
		}
	}
	m, err := readAgentMeta(tx)
	if err != nil {
		return HostView{}, err
	}
	v.LastStartEpoch = m.GetLastStartEpoch()
	if v.OriginEnrolmentID, v.EnrolmentActivations, err = tx.StoreOrigin(); err != nil {
		return HostView{}, err
	}
	if v.Attested, err = tx.StoreAttestation(); err != nil {
		return HostView{}, err
	}
	e, err := activeEnrolment(tx)
	if err != nil {
		return HostView{}, err
	}
	if e != nil {
		v.Enrolment = &ActiveEnrolment{
			ID:          append([]byte(nil), e.GetEnrolmentId()...),
			ProviderUID: e.GetProviderUid(),
			HostID:      e.GetHostId(),
			InstallID:   append([]byte(nil), e.GetInstallId()...),
			StartEpoch:  e.GetStartEpoch(),
		}
	}
	return v, nil
}

// Recovered reports whether recovery has run, so that the store accepts
// operations while its journal is ready. It does not wait for a recovery in
// progress.
func (s *Store) Recovered() bool { return s.recovered.Load() }

// LatestEnrolmentHostID returns the host identity of the enrolment record with
// the highest start epoch among those the store still holds (the active one,
// or a frozen predecessor), or "" when it holds none (never enrolled, or every
// record was discarded after a confirmed freeze). It scans the enrolment
// records, so it is for enrolment decisions at start and reload, not for
// answering calls.
func (s *Store) LatestEnrolmentHostID(ctx context.Context) (string, error) {
	var host string
	var latest uint64
	err := s.j.View(ctx, func(tx *journal.Tx) error {
		return tx.ForEach(bucketEnrolments, nil, func(_, raw []byte) error {
			rec := &pb.Enrolment{}
			if err := unmarshalRecord(raw, rec); err != nil {
				return err
			}
			if rec.GetStartEpoch() >= latest {
				latest, host = rec.GetStartEpoch(), rec.GetHostId()
			}
			return nil
		})
	})
	if err != nil {
		return "", fmt.Errorf("read the enrolment records: %w", err)
	}
	return host, nil
}
