//go:build virtrigaud_dev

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

package netlife

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
)

// ActionKind is what a reconcile does with one recorded attachment.
type ActionKind int

// The reconcile actions.
const (
	// ActAdopt: the endpoint is the attachment's; re-assert its attachment
	// to the physical network and set its forwarding state.
	ActAdopt ActionKind = iota + 1
	// ActRecreate: the endpoint is missing (a host reboot); make it again,
	// not forwarding.
	ActRecreate
	// ActRelease: a begun release; remove the endpoint.
	ActRelease
	// ActForget: a begun release whose endpoint is already gone.
	ActForget
)

// Action is one planned reconcile action.
type Action struct {
	// Kind is the action.
	Kind ActionKind
	// Desired is the recorded attachment it is for.
	Desired Desired
	// SetUp, for ActAdopt, is the forwarding state to set (nil: already
	// right).
	SetUp *bool
	// MTUDrift, for ActAdopt, marks an endpoint whose MTU is not its
	// entry's: when it cannot be re-asserted it is set down.
	MTUDrift bool
}

// ReconcilePlan is what a reconcile will do and report.
type ReconcilePlan struct {
	// Actions change only endpoints stamped for the recorded attachment.
	Actions []Action
	// Conflicts, Orphans and Drift are reported, never acted on.
	Conflicts, Orphans, Drift []Finding
}

// Plan compares the recorded attachments with the endpoints found on the host.
// It is pure: it reads nothing and changes nothing.
//
//   - A recorded attachment whose endpoint carries its stamp (same VM, NIC and
//     binding) and names its VM uid is adopted; its forwarding state is
//     set to its VM's (Active).
//   - A recorded attachment without an endpoint is made again, not
//     forwarding (after a host reboot TAPs are gone); a running VM's is also
//     reported as drift, since its VMM holds no queue of the new TAP.
//   - A recorded attachment whose endpoint is stamped for another VM, NIC or
//     binding, not stamped, or stamped for another VM uid is a conflict: reported,
//     never modified.
//   - A begun release removes the endpoint when it is the attachment's, and
//     is done when there is none.
//   - An endpoint no record names is an orphan: reported, never removed
//     (only a fenced operation of its VM may remove it).
func Plan(desired []Desired, observed []Observed) ReconcilePlan {
	var p ReconcilePlan
	byName := map[string]Observed{}
	for _, o := range observed {
		byName[o.TapName] = o
	}
	named := map[string]bool{}
	for _, d := range desired {
		a := d.Attachment
		name, err := a.TapName()
		if err == nil {
			err = a.Validate()
		}
		if err != nil {
			p.Drift = append(p.Drift, Finding{TapName: name, Detail: "a recorded attachment is invalid: " + err.Error()})
			continue
		}
		if named[name] {
			p.Drift = append(p.Drift, Finding{TapName: name, Detail: "two recorded attachments name one endpoint"})
			continue
		}
		named[name] = true
		o, found := byName[name]
		if found {
			if detail := owned(a, o); detail != "" {
				p.Conflicts = append(p.Conflicts, Finding{TapName: name, Detail: detail})
				continue
			}
		}
		switch {
		case d.Releasing && found:
			p.Actions = append(p.Actions, Action{Kind: ActRelease, Desired: d})
		case d.Releasing:
			p.Actions = append(p.Actions, Action{Kind: ActForget, Desired: d})
		case !found:
			p.Actions = append(p.Actions, Action{Kind: ActRecreate, Desired: d})
			if d.Active {
				p.Drift = append(p.Drift, Finding{TapName: name,
					Detail: "the endpoint of a running VM was missing: made again, not forwarding; the VMM is not connected to it until the VM restarts"})
			}
		default:
			act := Action{Kind: ActAdopt, Desired: d}
			if o.Up != d.Active {
				up := d.Active
				act.SetUp = &up
			}
			// A running filtered endpoint whose filter is not its desired
			// one (deleted, changed, not intact) is activated again: the
			// backend installs the filter whole before it forwards.
			if d.Active && o.Up && d.Allow.Mode != AntiSpoofNone && !o.Filter.Enforces(d.Allow) &&
				!guard.Off(guard.NetFilterDriftReactivates) {
				up := true
				act.SetUp = &up
				p.Drift = append(p.Drift, Finding{TapName: name, Detail: "the endpoint's anti-spoofing filter was not its desired one: activated again"})
			}
			// An endpoint whose MTU is not its entry's is flagged and
			// re-asserted (the backend gives it the bridge's MTU, which
			// is the entry's, or refuses); when it cannot be re-asserted
			// it is set down, never left forwarding with another MTU
			// than its guest was told.
			if a.Segment.MTU != 0 && o.MTU != a.Segment.MTU && !guard.Off(guard.NetPlanMTUDrift) {
				act.MTUDrift = true
				p.Drift = append(p.Drift, Finding{TapName: name,
					Detail: "the endpoint's MTU is not its entry's: it is re-asserted, and set down when that fails"})
			}
			p.Actions = append(p.Actions, act)
		}
	}
	for _, o := range observed {
		if named[o.TapName] {
			continue
		}
		p.Orphans = append(p.Orphans, Finding{TapName: o.TapName, Detail: "an endpoint with the agent's prefix that no record names"})
		if guard.Off(guard.NetOrphanReportOnly) {
			if s, err := ParseStamp(o.Stamp); err == nil {
				p.Actions = append(p.Actions, Action{Kind: ActRelease, Desired: Desired{Attachment: Attachment{
					ID: s.ID(), BindingID: s.BindingID, OpID: s.OpID, OwnerUID: s.OwnerUID}}})
			}
		}
	}
	sortFindings(p.Conflicts)
	sortFindings(p.Orphans)
	sortFindings(p.Drift)
	return p
}

// owned returns "" when o is a's endpoint, else why it is not.
func owned(a Attachment, o Observed) string {
	s, err := ParseStamp(o.Stamp)
	switch {
	case err != nil:
		return "the endpoint carries no stamp of the agent's"
	case !s.Owns(a.Stamp()):
		return "the endpoint is stamped for another VM, NIC or binding"
	case s.OwnerUID != a.OwnerUID && !guard.Off(guard.NetOwnerChecked):
		return "the endpoint is stamped for another uid"
	}
	return ""
}

func sortFindings(f []Finding) {
	sort.Slice(f, func(i, j int) bool { return f[i].TapName < f[j].TapName })
}

// Primitives are the per-attachment calls RunPlan makes: a Backend's.
type Primitives interface {
	Prepare(ctx context.Context, a Attachment) (Endpoint, error)
	Attach(ctx context.Context, a Attachment) error
	Activate(ctx context.Context, id AttachmentID, binding []byte, allow AllowSet) error
	Deactivate(ctx context.Context, id AttachmentID, binding []byte) error
	Release(ctx context.Context, id AttachmentID, binding []byte) error
}

// RunPlan carries out p's actions with b and reports them. A failed action is
// reported as drift and does not stop the others; the joined errors are
// returned with the report.
func RunPlan(ctx context.Context, b Primitives, p ReconcilePlan) (Report, error) {
	r := Report{Conflicts: p.Conflicts, Orphans: p.Orphans, Drift: append([]Finding(nil), p.Drift...)}
	var errs []error
	fail := func(a Attachment, what string, err error) {
		name, _ := a.TapName()
		r.Drift = append(r.Drift, Finding{TapName: name, Detail: what + ": " + err.Error()})
		errs = append(errs, fmt.Errorf("%s %s: %w", what, a.ID, err))
	}
	for _, act := range p.Actions {
		a := act.Desired.Attachment
		switch act.Kind {
		case ActRecreate:
			if _, err := b.Prepare(ctx, a); err != nil {
				fail(a, "prepare", err)
				continue
			}
			if err := b.Attach(ctx, a); err != nil {
				fail(a, "attach", err)
				continue
			}
			r.Recreated = append(r.Recreated, a.ID)
		case ActAdopt:
			if err := b.Attach(ctx, a); err != nil {
				fail(a, "attach", err)
				if act.MTUDrift {
					// Not left forwarding with an MTU that is not its entry's.
					if derr := b.Deactivate(ctx, a.ID, a.BindingID); derr != nil {
						fail(a, "deactivate", derr)
					} else {
						r.Deactivated = append(r.Deactivated, a.ID)
					}
				}
				continue
			}
			r.Adopted = append(r.Adopted, a.ID)
			if act.SetUp == nil {
				continue
			}
			if *act.SetUp {
				if err := b.Activate(ctx, a.ID, a.BindingID, act.Desired.Allow); err != nil {
					fail(a, "activate", err)
					continue
				}
				r.Activated = append(r.Activated, a.ID)
			} else {
				if err := b.Deactivate(ctx, a.ID, a.BindingID); err != nil {
					fail(a, "deactivate", err)
					continue
				}
				r.Deactivated = append(r.Deactivated, a.ID)
			}
		case ActRelease:
			if err := b.Release(ctx, a.ID, a.BindingID); err != nil {
				fail(a, "release", err)
				continue
			}
			r.Released = append(r.Released, a.ID)
		case ActForget:
			r.Released = append(r.Released, a.ID)
		}
	}
	return r, errors.Join(errs...)
}
