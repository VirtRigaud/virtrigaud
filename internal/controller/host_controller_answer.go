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
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/operation"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// Host conditions of signed host answers (development builds).
const (
	// HostConditionAgentAnswer is True while the host's last answer to the
	// heartbeat was a verified signed host answer no older than
	// hostAnswerTTL, the window in which the manager signs new operations
	// for the host. It is False when an answer was missing, failed
	// verification or cannot be checked, and Unknown (reason AnswerStale)
	// when no answer has verified for longer than that window: the host may
	// be fine or gone, and the message keeps when the last answer verified
	// and what it showed. A stale answer never changes the host's VMs.
	HostConditionAgentAnswer = "AgentAnswerVerified"
	// HostConditionAgentStoreRegressed is True while the host is held because
	// its operation store was replaced, rolled back or forked: nothing is
	// concluded from it and nothing new is signed for it until it is
	// re-enrolled.
	HostConditionAgentStoreRegressed = "AgentStoreRegressed"
)

// Reasons of the signed host answer conditions.
const (
	reasonHostAnswerVerified = "Verified"
	reasonHostAnswerMissing  = "NoVerifiedAnswer"
	reasonHostAnswerNoTrust  = "NoTrust"
	// reasonHostAnswerStale is AgentAnswerVerified=Unknown: the last
	// verified signed host answer is older than hostAnswerTTL, so the host's
	// current state is not known and nothing new is signed for it.
	reasonHostAnswerStale       = "AnswerStale"
	reasonHostStoreRegressed    = "StoreRegressed"
	reasonHostStoreNotRegressed = "NotRegressed"
)

// getHostInfo is the heartbeat's host read. For a Provider whose type
// requires operation identity, with signed host answers configured, it is a
// GetHostInfo that asks the host for a signed host answer with its host
// inventory, which is verified and recorded (the VirtualMachine controller
// signs nothing for a host without a recent one); every other Provider is
// read as before. The inventory observation says what the heartbeat learnt
// of the host's inventory (applyHostInventory).
func (r *HostReconciler) getHostInfo(ctx context.Context, host *infravirtrigaudiov1beta1.Host,
	provider *infravirtrigaudiov1beta1.Provider, instance contracts.Provider) (contracts.HostInfo, inventoryObservation, error) {
	if !identityRequired(provider) {
		if meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentAnswer) != nil {
			// A condition left from when the Host's Provider required
			// operation identity (spec.providerRef repointed, or the
			// Provider recreated under the same name as another type): the
			// heartbeat below stays fresh, so a True would never expire.
			setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing,
				"the Host's Provider does not require operation identity, so no signed host answer is asked for")
		}
		info, err := instance.GetHostInfo(ctx, host.Name)
		return info, inventoryObservation{}, err
	}
	obs := inventoryObservation{inScope: true}
	if r.HostAnswers == nil {
		clearAgentAnswerStatus(host)
		obs.noAnswer = "per-host agent enrolment is not configured on this manager, so the host's answers cannot be verified"
		if meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentAnswer) != nil {
			// A condition left by a manager that had enrolment configured:
			// the heartbeat below stays fresh, so it would never expire.
			setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing, obs.noAnswer)
		}
		info, err := instance.GetHostInfo(ctx, host.Name)
		return info, obs, err
	}
	reader, ok := instance.(contracts.HostAnswerReader)
	if !ok {
		clearAgentAnswerStatus(host)
		setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing,
			"the Provider's client cannot ask for signed host answers")
		obs.noAnswer = "the Provider's client cannot ask for signed host answers"
		info, err := instance.GetHostInfo(ctx, host.Name)
		return info, obs, err
	}
	refresh, err := r.HostAnswers.refreshHost(ctx, provider, reader, host.Name)
	switch {
	case err != nil && errors.Is(err, errHostTrust):
		log.FromContext(ctx).Info("No signed host answer can be verified for the host", "host", host.Name, "error", err.Error())
		if errors.Is(err, operation.ErrNoEnrolment) {
			// The trust state is absent (no Host, no current enrolment):
			// nothing can check the host. The store pressure is removed; the
			// storage verdict is only made stale (a False one is kept), since
			// the enrolment state also moves with what the Provider relays
			// (a re-enrolment in progress), and a False must never be lifted
			// by anything but a verified answer or the Host's own spec.
			clearStorePressure(host)
			if host.Spec.Revoked || mutationOff(guardStorageWireSignalStale) {
				clearAgentStorage(host)
			} else {
				markStorageStale(host)
			}
			// The residue verdict is never left as current: removed for a
			// revoked host, made stale otherwise.
			if host.Spec.Revoked {
				clearAgentResidue(host)
			} else {
				markResidueStale(host)
			}
		} else {
			// The trust state could not be read (a Secret read failed, say):
			// the host is still checked once it can be.
			markAgentAnswerStale(host)
		}
		setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerNoTrust,
			"the manager holds no enrolment, pins or CA for this host, so its answers cannot be verified; nothing new is signed for it")
		obs.noAnswer = "the manager holds no enrolment, pins or CA for this host, so its answers cannot be verified"
		info, gerr := instance.GetHostInfo(ctx, host.Name)
		return info, obs, gerr
	case err != nil:
		markAgentAnswerStale(host)
		return refresh.info, obs, err
	}
	obs.refresh = &refresh
	v := refresh.answer
	switch refresh.verdict {
	case answerRegressed:
		// The host is held: its store pressure is removed, its storage
		// verdict made stale (a False is kept until a verified report of the
		// re-enrolled host lifts it).
		clearStorePressure(host)
		markStorageStale(host)
		markResidueStale(host)
		setHostCondition(host, HostConditionAgentStoreRegressed, metav1.ConditionTrue, reasonHostStoreRegressed,
			"the host's operation store was replaced, rolled back or forked since the manager last verified it; "+
				"its VMs are held and nothing new is signed for it until it is re-enrolled")
		setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostStoreRegressed, "the host is held")
	case answerVerified:
		setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionTrue, reasonHostAnswerVerified,
			fmt.Sprintf("signed host answer verified (agent state %s, store position %d)", v.Context.GetAgentState(), v.Position.Seq))
		if c := meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentStoreRegressed); c != nil {
			setHostCondition(host, HostConditionAgentStoreRegressed, metav1.ConditionFalse, reasonHostStoreNotRegressed, "")
		}
		r.applyStoreCapacity(host, v.Host.GetStoreCapacity())
		r.applyStateDisk(host, v.Host.GetStoreCapacity().GetStateDisk(), v.Context.GetAgentState())
		r.applyStorage(host, v.Host.GetStorage())
		r.applyResidue(host, residueProviderKey(host), v.Host.GetResidue(),
			r.hostLeftovers(ctx, provider, host, v.Context.GetEnrolmentId(), v.Host.GetResidue())...)
		r.applyReportedLabels(ctx, host, v.Host.GetNetwork(), v.Host.GetAgentApiVersion())
		// Display mirrors of the store position and the host ledger,
		// refreshed at most every 30 s; nothing reads them back.
		r.HostAnswers.mirrorLedger(ctx, provider, host)
		// A renewal advances on a verified answer of this manager's own
		// request: recorded, the new key pinned, the old key unpinned.
		for _, ev := range r.HostAnswers.checkRenewal(ctx, provider, host.Name, v) {
			if r.Recorder != nil {
				r.Recorder.Event(host, ev.typ, ev.reason, ev.message)
			}
		}
		// A predecessor whose freeze was confirmed is removed once the host
		// shows, signed, that it discarded it.
		for _, id := range r.HostAnswers.checkFreezeDiscards(ctx, provider, reader, host.Name) {
			if r.Recorder != nil {
				r.Recorder.Event(host, corev1.EventTypeNormal, eventReasonAgentPredecessorDiscarded,
					"the host discarded the records of predecessor enrolment "+id+" (signed answer); it is no longer listed")
			}
		}
	default:
		markAgentAnswerStale(host)
		setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionFalse, reasonHostAnswerMissing,
			"the host's answer was missing or failed verification; nothing new is signed for it")
	}
	return refresh.info, obs, nil
}

// ledgerConfirmWait is the longest wait before the next poll of host after a
// poll that reached it (obs): the heartbeat, or less while the start of the
// host's ledger is held because the host has not confirmed, in a signed
// answer, the last position the manager holds of its store
// (ledger_unconfirmed).
//
// An agent awaiting its first attestation commits its clock floor to the
// store about once a minute, the period of the heartbeat. Each heartbeat
// names the position of the one before it, and its answer, which confirms
// that position, also shows a newer one; the newer one is persisted and is
// then the position to confirm. At the heartbeat's cadence this can repeat
// without end. A poll answered within storePersistInterval of that write
// names the position just persisted, and a newer one its answer shows is not
// persisted yet, so the answer confirms the position the ledger starts from,
// whether or not the store moved again.
//
// So a refused start is followed by ledgerConfirmPolls, both inside that
// window, then by a heartbeat, after which the next verified answer that is
// refused begins them again. An answer that does not verify opens no window
// and begins nothing; it only uses up a poll. What confirms a position does
// not change: this only decides when the host is asked.
//
// Two bounds follow, beside the time the calls themselves take. From any
// earlier sequence of answers, a host whose answers verify from now on, each
// within a few seconds, confirms within 80 seconds, and one of whose answers
// every second verifies, within three minutes. A host that never confirms is
// polled three times in 75 seconds instead of once in 60, and one whose
// answers stop verifying at the heartbeat, once ledgerConfirmPolls are used
// up. One pattern has no bound: when exactly two of every three answers fail
// to verify, in step with ledgerConfirmPolls, each verified one lands after
// the heartbeat and none confirms, until two consecutive answers verify.
func (r *HostReconciler) ledgerConfirmWait(host *infravirtrigaudiov1beta1.Host, provider *infravirtrigaudiov1beta1.Provider,
	obs inventoryObservation) time.Duration {
	key := client.ObjectKeyFromObject(host)
	if r.HostAnswers == nil || r.HostAnswers.Ledger == nil ||
		r.HostAnswers.Ledger.HeldReason(provider, host.Name) != LedgerReasonUnconfirmed {
		r.ledgerUnconfirmed.Delete(key)
		return hostHeartbeatInterval
	}
	v, _ := r.ledgerUnconfirmed.Load(key)
	n, _ := v.(int)
	if n > len(ledgerConfirmPolls) && obs.refresh != nil && obs.refresh.verdict == answerVerified {
		n = 0 // refused again after a heartbeat: a new window is open
	}
	r.ledgerUnconfirmed.Store(key, min(n, len(ledgerConfirmPolls))+1)
	if n < len(ledgerConfirmPolls) {
		return ledgerConfirmPolls[n]
	}
	return hostHeartbeatInterval
}

// setHostCondition upserts a Host condition with ObservedGeneration.
func setHostCondition(host *infravirtrigaudiov1beta1.Host, typ string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&host.Status.Conditions, metav1.Condition{Type: typ, Status: status, Reason: reason, Message: msg,
		ObservedGeneration: host.Generation})
}

// agentAnswerExpiry is when a True AgentAnswerVerified expires: hostAnswerTTL
// after the last verified signed host answer. Every heartbeat that reaches a
// polled agent host either verifies its answer (the condition is set True)
// or sets the condition False, and status.lastHeartbeatTime is stamped in the
// same write, so while the condition is True the last heartbeat is within a
// second of the last verified answer (it is taken just after the in-memory
// answer time grantReady reads, and the status keeps whole seconds, so the
// difference can go either way). Unlike that in-memory time, it survives a
// manager restart. ok is false unless the condition is True.
func agentAnswerExpiry(host *infravirtrigaudiov1beta1.Host) (expiry time.Time, ok bool) {
	c := meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentAnswer)
	if c == nil || c.Status != metav1.ConditionTrue {
		return time.Time{}, false
	}
	if host.Status.LastHeartbeatTime == nil {
		return time.Time{}, true // no evidence time at all: already expired
	}
	return host.Status.LastHeartbeatTime.Add(hostAnswerTTL), true
}

// expireAgentAnswer turns a True AgentAnswerVerified whose last verified
// answer is older than hostAnswerTTL at now into Unknown (AnswerStale),
// keeping when that answer verified and what it showed in the message. It
// changes the condition only on that transition: an Unknown is left as it
// is (its message names a fixed past time, never an age), so heartbeats
// that keep failing write nothing, and a verified answer sets it True again.
// It changes nothing else: the host's VMs are never touched for a stale
// answer, and the operation gate (grantReady) refuses on its own clock.
func expireAgentAnswer(host *infravirtrigaudiov1beta1.Host, now time.Time) {
	expiry, ok := agentAnswerExpiry(host)
	if !ok || now.Before(expiry) {
		return
	}
	prev := meta.FindStatusCondition(host.Status.Conditions, HostConditionAgentAnswer)
	last := "at an unknown time"
	if t := host.Status.LastHeartbeatTime; t != nil {
		last = "at " + t.UTC().Format(time.RFC3339)
	}
	setHostCondition(host, HostConditionAgentAnswer, metav1.ConditionUnknown, reasonHostAnswerStale, fmt.Sprintf(
		"no signed host answer has verified for longer than %s, so the host's current state is unknown and nothing new is "+
			"signed for it until a fresh answer verifies; its VMs are not changed. The last answer verified %s: %s",
		hostAnswerTTL, last, prev.Message))
}

// untilAgentAnswerExpiry caps requeueAfter so that a Host whose
// AgentAnswerVerified is True is reconciled again just after it would
// expire (a second later), not up to a backoff after.
func untilAgentAnswerExpiry(host *infravirtrigaudiov1beta1.Host, now time.Time, requeueAfter time.Duration) time.Duration {
	expiry, ok := agentAnswerExpiry(host)
	if !ok {
		return requeueAfter
	}
	if d := expiry.Sub(now) + time.Second; d > 0 && d < requeueAfter {
		return d
	}
	return requeueAfter
}
