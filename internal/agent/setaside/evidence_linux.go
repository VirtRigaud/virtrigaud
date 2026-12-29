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
	// used holds every enrolment id and the highest start epoch found, in the
	// form the record keeps them, from a damaged store too.
	used Record
	// epochKnown is set when a source that is never behind the store's last
	// start epoch was read: the verified store, or the file the agent writes
	// before the store starts an epoch. idsKnown is set when the verified
	// store or the store's marker named the enrolment it had last.
	epochKnown, idsKnown bool
	// installed is set when the staged certificate is installed already.
	installed bool
	// notes say what could not be read.
	notes []string
}

// raise raises the highest start epoch found.
func (e *evidence) raise(epoch uint64) { e.used.LastStartEpoch = max(e.used.LastStartEpoch, epoch) }

// note adds a note for the operator.
func (e *evidence) note(format string, args ...any) {
	e.notes = append(e.notes, fmt.Sprintf(format, args...))
}

// gather collects the enrolments this host has used from every source that is
// still readable: the old store and its marker, the start epoch the agent
// recorded, the installed certificate (unless it is the staged one) and the
// record of an earlier set-aside. Everything found is refused later, but only
// a source that is complete makes an epoch or the ids known: a store that
// still opens may have lost records, so it counts only once it passed the
// checks the agent makes when it opens it. No id, and epoch 0, is unknown.
func gather(o Options, st journal.OfflineState, h opstore.EnrolmentHistory, earlier *Record) (evidence, error) {
	var e evidence
	if earlier != nil {
		e.used.Enrolments = append(e.used.Enrolments, earlier.Enrolments...)
		e.raise(earlier.LastStartEpoch)
		if earlier.Phase == phaseMoving {
			// The run that wrote it had shown both, for this store: what is
			// left of the store adds nothing.
			e.epochKnown, e.idsKnown = earlier.LastStartEpoch != 0, len(earlier.Enrolments) != 0
		}
	}
	for _, id := range h.IDs {
		e.used.add(id)
	}
	e.raise(h.LastStartEpoch)
	switch {
	case st.Verified || guard.Off(guard.SetAsideStoreVerified) && st.StoreRead:
		// All the store had is found. Nothing at all, from it or from the store
		// set aside before it, still proves nothing.
		e.epochKnown, e.idsKnown = e.used.LastStartEpoch != 0, len(e.used.Enrolments) != 0
		if !e.idsKnown {
			e.note("the old store names no enrolment")
		}
	case st.StoreErr != nil:
		e.note("the old store's enrolments cannot be read from it (%v)", st.StoreErr)
	default:
		e.note("the old store is damaged and does not prove which enrolments it had (%v)", st.VerifyErr)
	}
	if st.MarkerRead {
		e.used.add(st.Marker.EnrolmentID)
		e.used.add(st.Marker.PendingEnrolmentID)
		if len(st.Marker.EnrolmentID)+len(st.Marker.PendingEnrolmentID) != 0 {
			e.idsKnown = true
		}
	}
	epoch, found, err := enrol.ReadStartEpoch(o.PKIDir, trust.KeyFileReader(o.UID))
	switch {
	case err != nil:
		e.note("the recorded start epoch cannot be read (%v)", err)
	case found && epoch != 0:
		e.raise(epoch)
		e.epochKnown = true
	}
	rec, present, readable, err := enrol.InstalledRecord(o.PKIDir, o.UID, o.HostURI)
	switch {
	case err != nil:
		return e, err
	case !present:
	case !readable:
		e.note("the installed host certificate cannot be read")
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
	unknown := func(what string) error {
		return fmt.Errorf("it cannot be shown that the new certificate is later than the old store: %s. No certificate can change that; see \"When nothing proves the host's enrolments\" in %s", what, Guide)
	}
	switch {
	case e.used.has(staged.EnrolmentID) && !guard.Off(guard.SetAsideNewEnrolment):
		return fmt.Errorf("the new certificate names enrolment %x, which this host has used before; re-key the Host and use the certificate issued for it", staged.EnrolmentID)
	case !e.epochKnown && !guard.Off(guard.SetAsideEpochKnown):
		return unknown("the store does not prove its last start epoch, and pki/" + enrol.FileStartEpoch + " does not say it")
	case !e.idsKnown && !guard.Off(guard.SetAsideIDsKnown):
		return unknown("the store does not prove which enrolments it had, and its marker names none")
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
