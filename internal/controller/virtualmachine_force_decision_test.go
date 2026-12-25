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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/k8s"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

const (
	attemptCreate   = infravirtrigaudiov1beta1.OperationAttemptKindCreate
	attemptDelete   = infravirtrigaudiov1beta1.OperationAttemptKindDelete
	attemptPowerOff = infravirtrigaudiov1beta1.OperationAttemptKindPowerOff
	attemptReconfig = infravirtrigaudiov1beta1.OperationAttemptKindReconfigure
)

// What decideForceDelete says, row by row. Times are from the attempt's
// delivery (or from when only the Delete was left).
func TestDecideForceDelete(t *testing.T) {
	sent := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return sent.Add(d) }
	const never = time.Duration(-1)
	flight := func(kind infravirtrigaudiov1beta1.OperationAttemptKind, edit func(f *forceFacts)) forceFacts {
		f := forceFacts{kind: kind, inFlight: true, since: sent, watchedSince: at(-time.Hour)}
		if edit != nil {
			edit(&f)
		}
		return f
	}
	for _, tc := range []struct {
		name   string
		facts  forceFacts
		action forceAction // at once; forceWait: until after
		after  time.Duration
		sooner bool
	}{
		// The base bounds.
		{"delete", flight(attemptDelete, nil), forceWait, ForceReleaseDeleteAfter, false},
		{"delete, host unhealthy", flight(attemptDelete, func(f *forceFacts) { f.unhealthySince = at(0) }), forceWait, ForceReleaseDeleteAfter, false},
		{"delete, not sent yet", forceFacts{kind: attemptDelete, since: sent, watchedSince: sent}, forceWait, ForceReleaseDeleteAfter, false},
		{"create", flight(attemptCreate, nil), forceWait, ForceReleaseCap, true},
		{"create, running", flight(attemptCreate, func(f *forceFacts) { f.running = true }), forceWait, ForceReleaseCap, true},
		{"power-off", flight(attemptPowerOff, nil), forceWait, sentAttemptDeadline, true},
		{"reconfigure", flight(attemptReconfig, nil), forceWait, sentAttemptDeadline, true},
		// The Host's unhealthy component.
		{"create, unhealthy before the delivery", flight(attemptCreate, func(f *forceFacts) { f.unhealthySince = at(-time.Hour) }),
			forceWait, ForceReleaseHostDownAfter, false},
		{"create, unhealthy later", flight(attemptCreate, func(f *forceFacts) { f.unhealthySince = at(time.Hour) }),
			forceWait, time.Hour + ForceReleaseHostDownAfter, false},
		{"create, unhealthy just before the cap", flight(attemptCreate, func(f *forceFacts) { f.unhealthySince = at(ForceReleaseCap - time.Minute) }),
			forceWait, ForceReleaseCap, false},
		{"power-off, unhealthy", flight(attemptPowerOff, func(f *forceFacts) { f.unhealthySince = at(0) }), forceWait, ForceReleaseHostDownAfter, false},
		// The host holds nothing of a Create, and nothing is delivered.
		{"create, no record", flight(attemptCreate, func(f *forceFacts) { f.noRecordSince = at(time.Hour) }),
			forceWait, time.Hour + ForceReleaseDeleteAfter, true},
		// A silent host.
		{"create, silent", flight(attemptCreate, func(f *forceFacts) { f.silentSince = at(time.Hour) }),
			forceWait, time.Hour + ForceReleaseHostGoneAfter, false},
		{"create, silent before the delivery", flight(attemptCreate, func(f *forceFacts) { f.silentSince = at(-time.Hour) }),
			forceWait, ForceReleaseHostGoneAfter, false},
		{"create, silent but just answered", flight(attemptCreate, func(f *forceFacts) { f.silentSince, f.running = at(0), true }),
			forceWait, ForceReleaseCap, true},
		{"delete, silent late", flight(attemptDelete, func(f *forceFacts) { f.silentSince = at(15 * time.Minute) }),
			forceWait, ForceReleaseDeleteAfter, false},
		// Fencing.
		{"delete, term does not cover it", flight(attemptDelete, func(f *forceFacts) { f.term = "x" }), forceWait, never, false},
		{"delete, term does not cover it, running", flight(attemptDelete, func(f *forceFacts) { f.term, f.running = "x", true }), forceWait, never, false},
		{"delete, term does not cover it, silent", flight(attemptDelete, func(f *forceFacts) { f.term, f.silentSince = "x", at(2*time.Hour) }),
			forceWait, 2*time.Hour + ForceReleaseHostGoneAfter, false},
		{"create, term does not cover it, no Host object",
			flight(attemptCreate, func(f *forceFacts) { f.term, f.silentSince, f.hostMissing = "x", at(0), true }), forceWait, ForceReleaseHostGoneAfter, false},
		{"power-off, term does not cover it, unhealthy", flight(attemptPowerOff, func(f *forceFacts) { f.term, f.unhealthySince = "x", at(0) }),
			forceWait, never, false},
		// A process that just started.
		{"delete not sent, new process", forceFacts{kind: attemptDelete, since: sent, watchedSince: at(40 * time.Minute)},
			forceWait, 40*time.Minute + forceWatch, false},
		{"create, unhealthy, new process", flight(attemptCreate, func(f *forceFacts) { f.unhealthySince, f.watchedSince = at(0), at(40*time.Minute) }),
			forceWait, 40*time.Minute + forceWatch, false},
		{"create, silent, new process", flight(attemptCreate, func(f *forceFacts) { f.silentSince, f.watchedSince = at(0), at(40*time.Minute) }),
			forceWait, 40*time.Minute + forceWatch, false},
		// Holds.
		{"create, definite", flight(attemptCreate, func(f *forceFacts) { f.hold = holdDefinite }), forceRelease, 0, false},
		{"power-off, definite", flight(attemptPowerOff, func(f *forceFacts) { f.hold = holdDefinite }), forceRelease, 0, false},
		{"create, outcome unknown", flight(attemptCreate, func(f *forceFacts) { f.hold = holdUnknown }), forceRelease, 0, false},
		{"delete, outcome unknown", flight(attemptDelete, func(f *forceFacts) { f.hold = holdUnknown }), forceRelease, 0, false},
		{"power-off, outcome unknown, term does not cover it", flight(attemptPowerOff, func(f *forceFacts) { f.hold, f.term = holdUnknown, "x" }),
			forceWait, never, false},
		// Attempts that ended.
		{"create not performed", forceFacts{kind: attemptCreate, notPerformed: true, since: sent, watchedSince: sent}, forceRelease, 0, false},
		{"delete not performed", forceFacts{kind: attemptDelete, notPerformed: true, since: sent, watchedSince: sent}, forceWait, ForceReleaseDeleteAfter, false},
		{"power-off not performed", forceFacts{kind: attemptPowerOff, notPerformed: true, since: sent, watchedSince: sent}, forceSendDelete, 0, false},
		{"power-off dirty", forceFacts{kind: attemptPowerOff, hold: holdDefinite, since: sent, watchedSince: sent}, forceSendDelete, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.facts
			f.now = sent
			if tc.action != forceWait {
				assert.Equal(t, tc.action, decideForceDelete(f).action)
				return
			}
			v := decideForceDelete(f)
			require.Equal(t, forceWait, v.action)
			assert.Equal(t, tc.after == never, v.never != "", "never")
			if tc.after == never {
				f.now = at(1000 * time.Hour)
				assert.Equal(t, forceWait, decideForceDelete(f).action)
				return
			}
			assert.Equal(t, at(tc.after), v.at.UTC())
			assert.Equal(t, tc.sooner, v.sooner, "sooner")
			f.now = at(tc.after - time.Second)
			assert.Equal(t, forceWait, decideForceDelete(f).action)
			f.now = at(tc.after)
			v = decideForceDelete(f)
			assert.Equal(t, forceRelease, v.action)
			assert.Equal(t, f.running, v.why == vmLeftOperationExecuting)
		})
	}
}

// Over every combination of the inputs, a force-delete releases a VM only
// where it may, and always does in the end.
func TestDecideForceDelete_Invariants(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time {
		if d == 0 {
			return time.Time{}
		}
		return now.Add(-d)
	}
	ages := []time.Duration{0, time.Second, 19 * time.Minute, 21 * time.Minute, 25 * time.Hour}
	bools := []bool{false, true}
	n, released := 0, 0
	check := func(f forceFacts) {
		n++
		v := decideForceDelete(f)
		power := repeatableKind(contracts.OperationKind(f.kind))
		name := fmt.Sprintf("%+v: %+v", f, v)
		if power && !f.inFlight {
			require.Equal(t, forceSendDelete, v.action, name)
			return
		}
		require.NotEqual(t, forceSendDelete, v.action, name)
		if f.hold == holdDefinite || f.hold == holdUnknown && !power || f.kind == attemptCreate && f.notPerformed {
			require.Equal(t, forceRelease, v.action, name)
			return
		}
		silent := !f.running && !f.silentSince.IsZero()
		for20 := func(since time.Time) bool { return !since.IsZero() && now.Sub(since) >= 20*time.Minute }
		if v.action == forceRelease {
			released++
			// (a) Never before this process could refresh the evidence.
			require.GreaterOrEqual(t, now.Sub(f.watchedSince), forceWatch, name)
			// Never in the first 20 minutes of what is waited for.
			require.True(t, for20(f.since), name)
			// (b) An operation the Delete comes after is given up only on
			// lasting evidence, or at its cap.
			if f.inFlight && f.kind != attemptDelete {
				limit := ForceReleaseCap
				if power {
					limit = sentAttemptDeadline
				}
				require.True(t, now.Sub(f.since) >= limit || silent && for20(f.silentSince) || for20(f.unhealthySince) ||
					!power && for20(f.noRecordSince), name)
			}
			// (c) Under fencing never before the term covers the operation,
			// unless the host is silent.
			if f.inFlight && f.term != "" {
				require.True(t, silent && for20(f.silentSince), name)
			}
			return
		}
		// It always ends, unless only the term is waited for.
		if v.never != "" {
			require.True(t, f.inFlight && f.term != "" && !silent, name)
			return
		}
		late := f
		late.now = v.at
		require.Equal(t, forceRelease, decideForceDelete(late).action, name)
		require.LessOrEqual(t, v.at.Sub(now), ForceReleaseCap, name)
	}
	for _, kind := range []infravirtrigaudiov1beta1.OperationAttemptKind{attemptCreate, attemptDelete, attemptPowerOff, attemptReconfig} {
		for _, since := range ages[1:] {
			for _, watched := range []time.Duration{time.Second, forceWatch - time.Second, forceWatch, 25 * time.Hour} {
				for _, hold := range []holdClass{holdTransient, holdUnknown, holdDefinite} {
					for _, silent := range ages {
						for _, unhealthy := range ages {
							for _, missing := range bools {
								f := forceFacts{now: now, kind: kind, since: ago(since), watchedSince: ago(watched), hold: hold,
									silentSince: ago(silent), unhealthySince: ago(unhealthy), hostMissing: missing && silent != 0}
								for _, np := range bools {
									f.notPerformed = np
									check(f)
								}
								f.notPerformed, f.inFlight = false, true
								for _, running := range bools {
									for _, noRecord := range ages {
										for _, term := range []string{"", "x"} {
											f.running, f.noRecordSince, f.term = running, ago(noRecord), term
											check(f)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d combinations, %d released after a wait", n, released)
	require.Positive(t, released)
}

// Every Ready reason that does not wait is listed on purpose; one that is not,
// a new one included, waits.
func TestForceHold_UnclassifiedReasonsWait(t *testing.T) {
	f := &forceHold{}
	for _, reason := range []string{"", "SomethingNew", k8s.ReasonOperationAnswerUnverified, k8s.ReasonOperationHostAnswerUnavailable,
		k8s.ReasonOperationEnrolmentUnavailable, k8s.ReasonOperationStillExecuting, k8s.ReasonOperationInProgress,
		k8s.ReasonOperationRetryBackoff, k8s.ReasonWaitingForHostReady, k8s.ReasonWaitingForHostReport, k8s.ReasonProviderError,
		k8s.ReasonProviderUnavailable, k8s.ReasonNetworkClaimStoreUnavailable} {
		assert.Equal(t, holdTransient, f.class(reason), "%q", reason)
	}
	assert.Equal(t, holdUnknown, f.class(k8s.ReasonOperationOutcomeUnknown))
	assert.Equal(t, holdDefinite, f.class(k8s.ReasonOperationIntentLost))
	assert.Equal(t, holdTransient, (&forceHold{transient: true}).class(k8s.ReasonOperationIntentLost))
	assert.Equal(t, holdDefinite, (&forceHold{definite: true}).class("SomethingNew"))
}

// A NO_RECORD counts from the first one after the last delivery.
func TestAttemptAnswers(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var a attemptAnswers
	assert.Zero(t, a.of("op"))
	a.delivered("op")
	assert.Zero(t, a.of("op"))
	a.answered("op", t0, true)
	a.answered("op", t0.Add(time.Minute), true)
	assert.Equal(t, attemptAnswer{at: t0.Add(time.Minute), noRecordSince: t0}, a.of("op"))
	a.delivered("op")
	assert.Zero(t, a.of("op").noRecordSince, "delivered again")
	a.answered("op", t0.Add(2*time.Minute), true)
	assert.Equal(t, t0.Add(2*time.Minute), a.of("op").noRecordSince)
	a.answered("op", t0.Add(3*time.Minute), false)
	assert.Zero(t, a.of("op").noRecordSince, "the host holds it")
	a.answered("other", t0.Add(3*time.Minute+attemptAnswersKept+time.Second), false)
	assert.Len(t, a.byOp, 1, "old records are dropped")
}
