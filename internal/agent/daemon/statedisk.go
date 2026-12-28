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

package daemon

import (
	"log/slog"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// stateDiskChanged logs a change of what the store makes of its filesystem's
// free space. The store calls it once per change, not at every refusal, with
// its lock held.
func (d *daemon) stateDiskChanged(st opstore.StateDiskState) {
	kv := []any{"directory", d.o.Config.StateDir, "freeBytes", st.Space.FreeBytes, "freeInodes", st.Space.FreeInodes,
		"totalInodes", st.Space.TotalInodes, "reserveBytes", st.ReserveBytes, "reserveInodes", st.ReserveInodes}
	switch st.Level {
	case opstore.StateDiskLow:
		d.log.Error(nil, "the state directory's filesystem is low on free space or inodes; new operations are refused until twice "+
			"the reserve is free, and those already accepted go on; free or add space on it", kv...)
	case opstore.StateDiskUnmeasured:
		d.log.Error(st.Err, "the free space of the state directory's filesystem cannot be measured; new operations are refused "+
			"until it can", "directory", d.o.Config.StateDir)
	default:
		d.log.Info("the state directory's filesystem has enough free space; new operations are not refused for it", kv...)
	}
}

// checkStateDiskSize warns at start of a state filesystem that is too small
// for the store: smaller than the store's size threshold plus twice the
// reserve, or with fewer inodes than twice the reserve. Such a host refuses
// new operations before its store is full, or always.
func (d *daemon) checkStateDiskSize(st opstore.StateDiskState, maxStoreBytes int64) {
	if st.Err != nil {
		return
	}
	needBytes, needInodes := uint64(max(maxStoreBytes, 0))+2*st.ReserveBytes, 2*st.ReserveInodes
	if st.Space.TotalBytes >= needBytes && (st.Space.TotalInodes == 0 || st.Space.TotalInodes >= needInodes) {
		return
	}
	slog.New(logr.ToSlogHandler(d.log)).Warn("the state directory's filesystem is smaller than the operation store may need",
		"directory", d.o.Config.StateDir, "totalBytes", st.Space.TotalBytes, "wantBytes", needBytes,
		"totalInodes", st.Space.TotalInodes, "wantInodes", needInodes)
}
