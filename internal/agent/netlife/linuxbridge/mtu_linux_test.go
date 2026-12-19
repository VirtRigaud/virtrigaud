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

package linuxbridge

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// TestActivateRefusesAnMTUThatIsNotTheEntrys: a TAP read back, once set up,
// with an MTU that is not its entry's is set down again and refused
// (ErrSegment), with or without an anti-spoofing filter; one with the entry's
// MTU, or an entry with none recorded, is left up.
func TestActivateRefusesAnMTUThatIsNotTheEntrys(t *testing.T) {
	for _, mode := range []netlife.AntiSpoof{netlife.AntiSpoofNone, netlife.AntiSpoofMACOnly} {
		f := newFakeHelper()
		seg := netlife.Segment{MTU: 9000}
		b, err := New(f, map[string]Physnet{"dev": {Bridge: "vrtgbr0", Segment: seg}})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		a := att(vm1, 1)
		a.Segment, a.AntiSpoof = seg, mode
		name, _ := a.TapName()
		if _, err := b.Prepare(ctx, a); err != nil {
			t.Fatal(err)
		}
		allow := netlife.AllowSet{ExpectMTU: 9000}
		if mode != netlife.AntiSpoofNone {
			allow = netlife.AllowSet{Mode: mode, MACs: []net.HardwareAddr{a.MAC}, ExpectMTU: 9000}
		}
		// The TAP's MTU is not the entry's.
		f.taps[name].MTU = 1500
		if err := b.Activate(ctx, a.ID, a.BindingID, allow); !errors.Is(err, netlife.ErrSegment) || f.taps[name].Up {
			t.Fatalf("mode %v: activate a TAP with another MTU: %v up=%v", mode, err, f.taps[name].Up)
		}
		// Its MTU is the entry's.
		f.taps[name].MTU = 9000
		if err := b.Activate(ctx, a.ID, a.BindingID, allow); err != nil || !f.taps[name].Up {
			t.Fatalf("mode %v: activate: %v", mode, err)
		}
		if err := b.Deactivate(ctx, a.ID, a.BindingID); err != nil {
			t.Fatal(err)
		}
		// An entry that records no MTU expects none.
		f.taps[name].MTU = 1500
		allow.ExpectMTU = 0
		if err := b.Activate(ctx, a.ID, a.BindingID, allow); err != nil {
			t.Fatalf("mode %v: no expected MTU: %v", mode, err)
		}
	}
}
