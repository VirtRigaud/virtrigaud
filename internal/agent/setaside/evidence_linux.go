//go:build virtrigaud_dev && linux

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

package setaside

import (
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/projectbeskar/virtrigaud/internal/agent/enrol"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/trust"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// evidence is what the host still knows of its enrolments so far.
type evidence struct {
	// used holds the enrolment ids and the highest start epoch found, in the
	// form the record keeps them.
	used Record
	// epochKnown is set when a source that follows the store's own last start
	// epoch was read: the store itself, or the file the agent keeps beside
	// the certificate. idsKnown is set when the store or its marker named
	// its enrolments.
	epochKnown, idsKnown bool
	// installed is set when the staged certificate is installed already.
	installed bool
	// notes say what could not be read.
	notes []string
}

// raise raises the highest start epoch found.
func (e *evidence) raise(epoch uint64) { e.used.LastStartEpoch = max(e.used.LastStartEpoch, epoch) }

// gather collects the enrolments this host has used from every source that is
// still readable: the old store and its marker, the start epoch the agent
// recorded, the installed certificate (unless it is the staged one) and the
// record of an earlier set-aside. A damaged store does not stop it: the other
// sources then have to do.
func gather(o Options, st journal.OfflineState, h opstore.EnrolmentHistory, earlier *Record) (evidence, error) {
	var e evidence
	if earlier != nil {
		e.used.Enrolments = append(e.used.Enrolments, earlier.Enrolments...)
		e.raise(earlier.LastStartEpoch)
		if earlier.Phase == phaseMoving {
			// The store this record was written for: what is left of it adds
			// nothing.
			e.epochKnown, e.idsKnown = true, true
		}
	}
	switch {
	case st.StoreRead:
		for _, id := range h.IDs {
			e.used.add(id)
		}
		e.raise(h.LastStartEpoch)
		e.epochKnown, e.idsKnown = true, true
	case st.StoreErr != nil:
		e.notes = append(e.notes, fmt.Sprintf("the old store's enrolments cannot be read from it (%v)", st.StoreErr))
	}
	if st.MarkerRead {
		e.used.add(st.Marker.EnrolmentID)
		e.used.add(st.Marker.PendingEnrolmentID)
		e.idsKnown = true
	}
	epoch, found, err := enrol.ReadStartEpoch(o.PKIDir, trust.KeyFileReader(o.UID))
	if err != nil {
		return e, err
	}
	if found {
		e.raise(epoch)
		e.epochKnown = true
	}
	rec, present, readable, err := enrol.InstalledRecord(o.PKIDir, o.UID, o.HostURI)
	switch {
	case err != nil:
		return e, err
	case !present:
	case !readable:
		e.notes = append(e.notes, "the installed host certificate cannot be read")
	case rec.Equal(o.Staged):
		e.installed = true
	default:
		e.used.add(rec.EnrolmentID)
		e.raise(rec.Epoch())
	}
	return e, nil
}

// checkStaged refuses a staged certificate whose enrolment the old store had,
// or whose start epoch is not later, or for which neither can be shown.
func (e evidence) checkStaged(staged hostidentity.Record) error {
	switch {
	case e.used.has(staged.EnrolmentID) && !guard.Off(guard.SetAsideNewEnrolment):
		return fmt.Errorf("the new certificate names enrolment %x, which this host has used before; re-key the Host and use the certificate issued for it", staged.EnrolmentID)
	case !e.epochKnown && !guard.Off(guard.SetAsideEpochKnown):
		return errors.New("it cannot be shown that the new certificate is later than the old store: neither the store nor pki/" +
			enrol.FileStartEpoch + " says at which start epoch the host was last enrolled")
	case e.installed && !e.idsKnown && !guard.Off(guard.SetAsideEpochKnown):
		return errors.New("the new certificate is installed already, and neither the old store nor its marker can be read to show that the store never used it; re-key the Host again")
	case staged.Epoch() <= e.used.LastStartEpoch && !guard.Off(guard.SetAsideEpochAhead):
		return fmt.Errorf("the new certificate starts at epoch %d and this host's last start epoch is %d; re-key the Host (see the Host annotation %s if the manager draws an earlier epoch)",
			staged.Epoch(), e.used.LastStartEpoch, hostidentity.AnnotationStartEpochFloor)
	}
	return nil
}

// add adds an enrolment id once.
func (r *Record) add(id []byte) {
	if len(id) != 0 && !r.has(id) {
		r.Enrolments = append(r.Enrolments, hex.EncodeToString(id))
	}
}
