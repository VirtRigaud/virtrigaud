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
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestResidueView: the store's VM records with their owner and busy
// operation, and the VM tombstones of recorded VMs and of the VMs asked
// about, read in one transaction; a quarantined store answers nothing.
func TestResidueView(t *testing.T) {
	h := newHarness(t)
	h.fresh()
	web := h.ownedCreate("uid-web", "team-a", "web")
	h.mustAccept(web)
	gone := h.ownedCreate("uid-gone", "team-a", "gone")
	h.mustAccept(gone)
	h.run(gone)
	h.do(h.req("uid-gone", gone.BindingID, kDelete, 1))

	called := false
	v, err := h.s.ResidueView(context.Background(), []string{"uid-never"}, func(*journal.Tx) ([]string, error) {
		called = true
		return []string{"uid-gone"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("the extra read was not called")
	}
	if len(v.VMs) != 1 {
		t.Fatalf("VMs = %+v, want only uid-web", v.VMs)
	}
	got := v.VMs[0]
	if got.VMUID != "uid-web" || !bytes.Equal(got.Binding, web.BindingID) || !got.Creating || got.ProviderUID != h.provider ||
		got.OwnerNamespace != "team-a" || got.OwnerName != "web" {
		t.Errorf("record = %+v", got)
	}
	if !bytes.Equal(got.BusyOpID, web.OpID) || got.BusyState != opstore.StateAccepted {
		t.Errorf("busy = %x %s, want the accepted Create", got.BusyOpID, got.BusyState)
	}
	if tb := v.Tombstones["uid-gone"]; len(tb) != 1 || !bytes.Equal(tb[0], gone.BindingID) {
		t.Errorf("tombstones of uid-gone = %x", tb)
	}
	if len(v.Tombstones["uid-web"]) != 0 || len(v.Tombstones["uid-never"]) != 0 {
		t.Errorf("tombstones = %v", v.Tombstones)
	}

	h.s.Journal().Quarantine(journal.LostLedgerAhead, "test")
	if _, err := h.s.ResidueView(context.Background(), nil, nil); !errors.Is(err, opstore.ErrStoreQuarantined) {
		t.Fatalf("%v, want ErrStoreQuarantined", err)
	}
}
