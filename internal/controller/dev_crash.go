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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// The development crash hook makes a development manager exit at an exact
// point of an operation attempt's lifecycle (the crash points tests stop a
// reconcile at, operationCrashPoint), so a lab can test what a new leader
// does with the attempt a dead one left there. It exists only in
// development builds (the virtrigaud_dev build tag): a release build refuses
// to start when --dev-crash-at is set.

const (
	// DevCrashAtFlagName is the manager flag that arms the hook:
	// --dev-crash-at=<point>[:<n>] exits the manager the n-th time (1 when
	// omitted) a reconcile reaches point.
	DevCrashAtFlagName = "dev-crash-at"
	// DevCrashExitCode is the exit code of a manager the hook stopped. It is
	// distinct from the manager's other exits (1 for a startup refusal or a
	// failed start, 2 for a flag parse error).
	DevCrashExitCode = 86
	// devCrashMaxHits bounds <n>.
	devCrashMaxHits = 1_000_000
)

// devCrashPoints are the points --dev-crash-at accepts, in lifecycle order.
var devCrashPoints = []operationCrashPoint{crashAfterPrepared, crashAfterClaimsAcquired, crashAfterClaimsInUse,
	crashAfterSend, crashAfterReply, crashBeforeRetireCover, crashAfterTerminal}

// errDevCrashNotCompiled is ParseDevCrash's refusal in a release build.
var errDevCrashNotCompiled = errors.New("the development crash hook is not compiled into this build (it needs the " +
	devgate.BuildTag + " build tag); --" + DevCrashAtFlagName + " cannot be used with a release build")

// DevCrash is an armed development crash hook: the manager exits with
// DevCrashExitCode the hits-th time a reconcile reaches point.
type DevCrash struct {
	point operationCrashPoint
	hits  int64
	seen  atomic.Int64
}

// String is the hook as the flag names it.
func (c *DevCrash) String() string {
	return fmt.Sprintf("%s:%d", c.point, c.hits)
}

// DevCrashPointNames returns the point names --dev-crash-at accepts: the
// operation attempt's lifecycle points, then the fencing term-start points
// (fencing.DevCrashTermPoints).
func DevCrashPointNames() []string {
	names := make([]string, 0, len(devCrashPoints)+len(fencing.DevCrashTermPoints))
	for _, p := range devCrashPoints {
		names = append(names, string(p))
	}
	return append(names, fencing.DevCrashTermPoints...)
}

// IsTermStart reports whether the armed point is a fencing term-start point,
// which the manager arms on the fencing authority (ArmFencing) and not on the
// VirtualMachine reconciler.
func (c *DevCrash) IsTermStart() bool {
	return fencing.IsDevCrashTermPoint(string(c.point))
}

// ArmFencing arms a term-start point on authority: the c.hits-th time a term
// start reaches it the hook logs it and calls exit with DevCrashExitCode. It
// refuses a point that is not a term-start point, a nil authority or exit,
// and a release build.
func (c *DevCrash) ArmFencing(authority *fencing.Authority, exit func(code int)) error {
	if c == nil || authority == nil || exit == nil || !c.IsTermStart() {
		return fmt.Errorf("--%s: not a term-start crash point, or there is no fencing authority to arm", DevCrashAtFlagName)
	}
	return authority.ArmDevCrash(string(c.point), c.hits, func(point string) {
		ctrl.Log.WithName("dev-crash").Info("DEVELOPMENT: exiting at an armed crash point", "flag", "--"+DevCrashAtFlagName,
			"point", point, "hit", c.hits, "exitCode", DevCrashExitCode)
		exit(DevCrashExitCode)
	})
}

// ParseDevCrash parses a --dev-crash-at value, <point>[:<n>]: point one of
// DevCrashPointNames, n a decimal count from 1 (default 1). An empty value
// arms nothing (nil, nil). A release build refuses any non-empty value.
func ParseDevCrash(value string) (*DevCrash, error) {
	if value == "" {
		return nil, nil
	}
	if !devgate.Compiled {
		return nil, errDevCrashNotCompiled
	}
	name, count, hasCount := strings.Cut(value, ":")
	point := operationCrashPoint(name)
	if !slices.Contains(devCrashPoints, point) && !fencing.IsDevCrashTermPoint(name) {
		return nil, fmt.Errorf("--%s: unknown crash point %q (one of %s)", DevCrashAtFlagName, name,
			strings.Join(DevCrashPointNames(), ", "))
	}
	hits := int64(1)
	if hasCount {
		n, err := strconv.ParseInt(count, 10, 64)
		if err != nil || n < 1 || n > devCrashMaxHits || strconv.FormatInt(n, 10) != count {
			return nil, fmt.Errorf("--%s: the count %q is not a whole number from 1 to %d", DevCrashAtFlagName, count, devCrashMaxHits)
		}
		hits = n
	}
	return &DevCrash{point: point, hits: hits}, nil
}

// hit records that a reconcile reached p, and reports whether it is the
// armed hit.
func (c *DevCrash) hit(p operationCrashPoint) bool {
	return p == c.point && c.seen.Add(1) == c.hits
}

// ArmDevCrash arms c on r: the c.hits-th time a reconcile reaches c's point,
// the hook logs it and calls exit with DevCrashExitCode (the manager passes
// os.Exit). A nil c arms nothing; a release build never arms (ParseDevCrash
// refuses there, and this checks again).
func (r *VirtualMachineReconciler) ArmDevCrash(c *DevCrash, exit func(code int)) {
	if c == nil || !devgate.Compiled || exit == nil {
		return
	}
	r.operationCrashHook = func(ctx context.Context, p operationCrashPoint) bool {
		if !c.hit(p) {
			return false
		}
		log.FromContext(ctx).Info("DEVELOPMENT: exiting at an armed crash point", "flag", "--"+DevCrashAtFlagName,
			"point", string(p), "hit", c.hits, "exitCode", DevCrashExitCode)
		exit(DevCrashExitCode)
		// exit does not return in a manager; a test's exit does, and the
		// reconcile then stops as if the manager died here.
		return true
	}
}
