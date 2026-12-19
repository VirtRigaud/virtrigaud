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

package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
)

// errBridgeReplaced is a bridge whose interface index is not the one the
// agent recorded for its name.
var errBridgeReplaced = errors.New("the bridge is not the one the agent attached to (another interface index under its name)")

// bridgeIdentities records, by bridge name, the interface index of each
// bridge of the agent's physical networks as the agent first saw it (at its
// attach, else the first time it can be read), and compares it with the
// bridge's index now. The index is the kernel's identity of an interface:
// a bridge deleted and made again under the same name has, in the ordinary
// case, another one (the kernel hands indexes out in increasing order), and
// so has any other interface that took the name. The name alone is not an
// identity; this is. It defends against an accidental replacement, not a
// deliberate one: a holder of CAP_NET_ADMIN can make a bridge with an
// explicit free index. That residual is documented, and the segment
// enforcement (VLAN filtering, the TAPs' VLANs) is checked independently.
//
// A bridge that was already replaced when the agent first saw it cannot be
// told from the right one (the agent's baseline is the bridge it found); the
// net helper keeps its own baseline too, and the physical networks are
// reported through both.
type bridgeIdentities struct {
	// sysfs is the interface directory (sysClassNet; tests use a temporary
	// directory).
	sysfs string
	mu    sync.Mutex
	ids   map[string]uint64
}

// newBridgeIdentities returns an empty record over the interface directory
// sysfs.
func newBridgeIdentities(sysfs string) *bridgeIdentities {
	return &bridgeIdentities{sysfs: sysfs, ids: map[string]uint64{}}
}

// check compares bridge's interface index now with the recorded one,
// recording it when there is none. It returns nil when it is the recorded
// one (or the first seen), an error wrapping fs.ErrNotExist when the bridge
// does not exist (nothing to compare: the callers say it is missing),
// errBridgeReplaced when the index is another, and another error when the
// index cannot be read or does not parse (fail closed).
func (b *bridgeIdentities) check(bridge string) error {
	idx, err := readSysUint(filepath.Join(b.sysfs, bridge, "ifindex"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("bridge %q: %w", bridge, err)
		}
		return fmt.Errorf("read the interface index of bridge %q: %w", bridge, err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	have, ok := b.ids[bridge]
	if !ok {
		b.ids[bridge] = idx
		return nil
	}
	if have != idx {
		return fmt.Errorf("bridge %q (index %d, attached to %d): %w", bridge, idx, have, errBridgeReplaced)
	}
	return nil
}

// verify is the check as the backend's BridgeVerifier: a bridge that does not
// exist passes (the net helper refuses to enslave to it), a replaced or
// unreadable one does not.
func (b *bridgeIdentities) verify(bridge string) error {
	if err := b.check(bridge); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
