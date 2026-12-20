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

package fencing

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
)

// The development crash points of a term start. A manager that becomes the
// leader acquires, for each fencing Provider, an epoch: it reserves a counter
// in the authority log, raises the floor record, commits the epoch on the
// Lease (the leader record) and only then hands the epoch to the code that
// activates hosts. These two points stop a development manager between those
// writes, so a lab can test what the next leader does with the half-finished
// term. They exist only in development builds.
const (
	// DevCrashTermAfterFloor: the floor record is raised to the new counter;
	// the Lease does not carry the epoch yet and no host was told of it.
	DevCrashTermAfterFloor = "term-after-floor"
	// DevCrashTermAfterLeaderRecord: the Lease carries the new epoch (the
	// leader record is committed); the epoch was not yet returned to the
	// callers that activate hosts, so no host has activated it.
	DevCrashTermAfterLeaderRecord = "term-after-leader-record"
)

// DevCrashTermPoints are the term-start crash points, in term-start order.
var DevCrashTermPoints = []string{DevCrashTermAfterFloor, DevCrashTermAfterLeaderRecord}

// IsDevCrashTermPoint reports whether name is a term-start crash point.
func IsDevCrashTermPoint(name string) bool {
	return slices.Contains(DevCrashTermPoints, name)
}

// termPointName maps an acquisition hook point to its crash point name, or ""
// when it has none.
func termPointName(p hookPoint) string {
	switch p {
	case hookAfterFloor:
		return DevCrashTermAfterFloor
	case hookAfterCommit:
		return DevCrashTermAfterLeaderRecord
	default:
		return ""
	}
}

// ArmDevCrash arms the term-start crash point name: the hits-th time an
// acquisition (of any Provider) reaches it, the authority calls onCrash and
// stops the acquisition there, as a dying process would. The manager passes a
// function that logs and exits the process. It must be called before the
// authority serves, and it refuses a release build, an unknown point, a count
// below 1, a nil onCrash and an authority that already has a test hook.
func (a *Authority) ArmDevCrash(name string, hits int64, onCrash func(point string)) error {
	if !devgate.Compiled {
		return devgate.ErrNotCompiled
	}
	if !IsDevCrashTermPoint(name) {
		return fmt.Errorf("arm development crash: %q is not a term-start crash point", name)
	}
	if hits < 1 || onCrash == nil {
		return errors.New("arm development crash: a count of at least 1 and a crash function are required")
	}
	if a.hook != nil {
		return errors.New("arm development crash: the authority already has an acquisition hook")
	}
	var seen atomic.Int64
	a.hook = func(p hookPoint) error {
		if termPointName(p) != name || seen.Add(1) != hits {
			return nil
		}
		onCrash(name)
		// onCrash does not return in a manager; a test's does, and the
		// acquisition then stops as if the process died here.
		return errHookAbort
	}
	return nil
}
