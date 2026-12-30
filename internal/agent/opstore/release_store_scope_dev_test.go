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

package opstore_test

import (
	"reflect"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/scopewatch"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// scopeRecords says whether this build has the VM scope records, and with
// them the newest journal schema.
const scopeRecords = true

// releaseScope is the scope record of storeFull.
var releaseScope = scopewatch.Record{BootID: [16]byte{1, 2, 3}, CgroupID: 4242, CreatedUnix: 1_700_000_000, HelperVersion: "test"}

// scopeOptions adds the scope records to a store's options.
func scopeOptions(o journal.Options) journal.Options { return scopewatch.JournalOptions(o) }

// putScope records releaseScope.
func putScope(t *testing.T, j *journal.Store) {
	t.Helper()
	if err := (scopewatch.JournalStore{J: j}).Put(t.Context(), releaseScope); err != nil {
		t.Fatal(err)
	}
}

// checkScope reads releaseScope back.
func checkScope(t *testing.T, j *journal.Store) {
	t.Helper()
	r, err := scopewatch.JournalStore{J: j}.Latest(t.Context())
	if err != nil || r == nil || !reflect.DeepEqual(*r, releaseScope) {
		t.Fatalf("scope record %+v %v, want %+v", r, err, releaseScope)
	}
}
