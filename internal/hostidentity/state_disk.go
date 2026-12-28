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

package hostidentity

import (
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// StateDiskCapacityVersion is the content version of StoreCapacity that
// brought the free space of the agent's state filesystem
// (StoreCapacity.state_disk).
const StateDiskCapacityVersion uint32 = 2

// StateDiskAgentAPIVersion is the agent API version from which an agent
// answers a request for StoreCapacity version 2 or later with at least
// version 2.
const StateDiskAgentAPIVersion uint32 = 13

// The bounds of a state filesystem report, as multiples of its reserve: once
// refused, new operations are accepted again from StateDiskResume times the
// reserve, and the level is NEARLY_LOW below StateDiskWarning times it.
const (
	StateDiskResume  = 2
	StateDiskWarning = 4
)

// MaxStateDiskReserve is the largest reserve a report may name, so that its
// multiples never overflow.
const MaxStateDiskReserve = 1 << 50

// StateDiskBelow reports whether d has less than times its reserve free, in
// bytes, or in inodes where the filesystem has a fixed number of them.
func StateDiskBelow(d *providerv1.StateDisk, times uint64) bool {
	return d.GetFreeBytes() < times*d.GetReserveBytes() ||
		d.GetTotalInodes() != 0 && d.GetFreeInodes() < times*d.GetReserveInodes()
}

// StateDiskLevelOf is the level of the measurement d, by the rule of the
// contract's StateDiskLevel: LOW while the agent refuses new operations for it
// (refusing), otherwise NEARLY_LOW below StateDiskWarning times a reserve,
// otherwise OK.
func StateDiskLevelOf(d *providerv1.StateDisk, refusing bool) providerv1.StateDiskLevel {
	switch {
	case refusing:
		return providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW
	case StateDiskBelow(d, StateDiskWarning):
		return providerv1.StateDiskLevel_STATE_DISK_LEVEL_NEARLY_LOW
	}
	return providerv1.StateDiskLevel_STATE_DISK_LEVEL_OK
}

// VerifyStateDisk checks the rules the contract sets for a StateDisk: one
// that is not measured holds nothing else; a measured one holds no number out
// of its range, and a level that fits its numbers. Between the reserve and
// StateDiskResume times it, only the agent knows whether it still refuses, so
// both LOW and NEARLY_LOW are taken there.
func VerifyStateDisk(d *providerv1.StateDisk) error {
	low := d.GetLevel() == providerv1.StateDiskLevel_STATE_DISK_LEVEL_LOW
	switch {
	case d == nil:
		return refuse("no state filesystem report")
	case mutationOff(guardAnswerStateDiskRules):
		return nil
	case d.GetLevel() == providerv1.StateDiskLevel_STATE_DISK_LEVEL_NOT_MEASURED:
		if d.GetFreeBytes() != 0 || d.GetTotalBytes() != 0 || d.GetReserveBytes() != 0 ||
			d.GetFreeInodes() != 0 || d.GetTotalInodes() != 0 || d.GetReserveInodes() != 0 {
			return refuse("a state filesystem that is not measured carries numbers")
		}
		return nil
	case d.GetTotalBytes() == 0:
		return refuse("a state filesystem of 0 bytes")
	case d.GetFreeBytes() > d.GetTotalBytes() || d.GetFreeInodes() > d.GetTotalInodes():
		return refuse("a state filesystem with more free than it holds")
	case d.GetReserveBytes() == 0 || d.GetReserveBytes() > MaxStateDiskReserve ||
		d.GetReserveInodes() == 0 || d.GetReserveInodes() > MaxStateDiskReserve:
		return refuse("a state filesystem reserve that is not between 1 and %d", uint64(MaxStateDiskReserve))
	case low && !StateDiskBelow(d, StateDiskResume), !low && StateDiskBelow(d, 1), d.GetLevel() != StateDiskLevelOf(d, low):
		return refuse("the state filesystem level %s does not match its numbers", d.GetLevel())
	}
	return nil
}

// verifyStateDiskOf checks the state filesystem report of the store capacity
// c, whose versions are checked: there is one exactly from content version
// StateDiskCapacityVersion, and an agent of StateDiskAgentAPIVersion or later
// that was asked for that version uses it.
func verifyStateDiskOf(c *providerv1.StoreCapacity, requested, agentAPI uint32) error {
	if c.GetVersion() < StateDiskCapacityVersion {
		if c.GetStateDisk() != nil {
			return refuse("a state filesystem report in a store capacity of version %d", c.GetVersion())
		}
		if requested >= StateDiskCapacityVersion && agentAPI >= StateDiskAgentAPIVersion && !mutationOff(guardAnswerStateDiskWhenAsked) {
			return refuse("the request asked for store capacity version %d and an agent of API version %d answered version %d, "+
				"without the state filesystem", requested, agentAPI, c.GetVersion())
		}
		return nil
	}
	return VerifyStateDisk(c.GetStateDisk())
}
