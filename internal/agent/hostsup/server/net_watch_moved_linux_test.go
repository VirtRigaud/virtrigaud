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

package server

import (
	"testing"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// movedTapEvent is the notification of a TAP enslaved to something.
var movedTapEvent = linkEvent{typ: unix.RTM_NEWLINK, kind: iflaInfoKindTun, hasMaster: true, index: 12}

// TestTapMovedToAnotherBridge: a TAP moved onto a bridge the configuration
// does not name (one that may not filter VLANs) is refused at set-up and set
// down at once by the watch, woken by the TAP's own notification.
func TestTapMovedToAnotherBridge(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	r := upVLANTap(t, b, f)
	f.ls["br-other"] = &link{Index: 40, Name: "br-other", Kind: iflaInfoKindBridge, MTU: 1450, Up: true}
	if o := b.setState(upReq(r)); o.status != pb.Status_OK {
		t.Fatalf("up on its own bridge: %v", o.status)
	}
	f.mu.Lock()
	f.ls[r.Name].Master = 40
	f.mu.Unlock()
	if o := b.setState(upReq(r)); o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonBridge {
		t.Fatalf("up on an unconfigured bridge: %v/%s", o.status, o.reason)
	}
	f.mu.Lock()
	f.ls[r.Name].Up = true
	f.mu.Unlock()
	src := newFakeEvents()
	stop := runWatch(t, b, src)
	defer stop()
	waitDown(t, w, r.Name)
}

// TestWatchWakesOnATapMove: a notification of a TAP that carries a master
// wakes the watch, one without does not.
func TestWatchWakesOnATapMove(t *testing.T) {
	if !movedTapEvent.relevant() {
		t.Fatal("an enslaved TAP's notification is not a look")
	}
	plain := movedTapEvent
	plain.hasMaster = false
	if plain.relevant() {
		t.Fatal("a TAP's notification with no master is a look")
	}
	// Decoded from a message.
	body := append(ifinfoFamily(unix.AF_UNSPEC, 12, 0, 0), attr(unix.IFLA_MASTER, u32(40))...)
	body = append(body, attr(unix.IFLA_LINKINFO, attr(unix.IFLA_INFO_KIND, []byte("tun\x00")))...)
	got := parseEvents(nlmsg(unix.RTM_NEWLINK, 0, 0, body), nil)
	if len(got) != 1 || !got[0].relevant() || !got[0].hasMaster {
		t.Fatalf("decoded %+v", got)
	}
}
