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
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// fakeEvent is one thing a fake event source delivers.
type fakeEvent struct {
	ev  linkEvent
	err error
}

// fakeEvents is a deterministic event source: it delivers exactly what a
// test sends, and ends with the context.
type fakeEvents struct {
	ch     chan fakeEvent
	closed atomic.Bool
}

func newFakeEvents() *fakeEvents { return &fakeEvents{ch: make(chan fakeEvent, 4096)} }

func (f *fakeEvents) next(ctx context.Context) (linkEvent, error) {
	select {
	case <-ctx.Done():
		return linkEvent{}, ctx.Err()
	case e := <-f.ch:
		return e.ev, e.err
	}
}

func (f *fakeEvents) close() { f.closed.Store(true) }

func (f *fakeEvents) send(ev linkEvent) { f.ch <- fakeEvent{ev: ev} }

// bridgeChanged is the notification of a change of a bridge's attributes.
var bridgeChanged = linkEvent{typ: unix.RTM_NEWLINK, kind: iflaInfoKindBridge, index: 2}

// watchNet is the fake host of the watch tests: it counts the link dumps and
// tells when a TAP is set down.
type watchNet struct {
	*fakeNet
	dumps atomic.Int64
	// reads counts the looks' reads that are complete: a look reads the
	// links, then the VLANs, and decides on what it read.
	reads atomic.Int64
	downs chan string
}

func (w *watchNet) portVLANs() (map[int32][]bridgeVLAN, error) {
	m, err := w.fakeNet.portVLANs()
	w.reads.Add(1)
	return m, err
}

func newWatchNet(f *fakeNet) *watchNet { return &watchNet{fakeNet: f, downs: make(chan string, 64)} }

func (w *watchNet) links() ([]link, error) {
	w.dumps.Add(1)
	return w.fakeNet.links()
}

func (w *watchNet) setUp(index int32, up bool) error {
	name := ""
	w.mu.Lock()
	if l := w.byIndex(index); l != nil {
		name = l.Name
	}
	w.mu.Unlock()
	if err := w.fakeNet.setUp(index, up); err != nil {
		return err
	}
	if !up {
		w.downs <- name
	}
	return nil
}

// fastWatch are the watch's timings in the tests.
var fastWatch = watchOptions{minGap: time.Millisecond, retryMin: time.Millisecond, retryMax: 10 * time.Millisecond}

// runWatch starts the bridge watch of b on src and returns a stop function
// that cancels it and waits for it to end.
func runWatch(t *testing.T, b *netBackend, src *fakeEvents) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.watch(ctx, func() (linkEventSource, error) { return src, nil }, fastWatch)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the bridge watch did not end with its context")
		}
	}
}

// upVLANTap makes the test attachment's TAP an access port of netTestVLAN
// and sets it up, on a filtering bridge.
func upVLANTap(t *testing.T, b *netBackend, f *fakeNet) *pb.TapEnsure {
	t.Helper()
	r := vlanReq(b.cfg)
	if o := b.ensure(r); o.status != pb.Status_OK {
		t.Fatalf("ensure: %v %v", o.status, o.err)
	}
	if o := b.setState(upReq(r)); o.status != pb.Status_OK || !f.ls[r.Name].Up {
		t.Fatalf("up: %v %v", o.status, o.err)
	}
	// What the verbs read does not count as a look's.
	if w, ok := b.ops.(*watchNet); ok {
		w.dumps.Store(0)
		w.reads.Store(0)
	}
	return r
}

func waitDown(t *testing.T, w *watchNet, name string) time.Duration {
	t.Helper()
	start := time.Now()
	select {
	case got := <-w.downs:
		if got != name {
			t.Fatalf("TAP %s set down, want %s", got, name)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("TAP %s was not set down", name)
	}
	return time.Since(start)
}

func upNow(f *fakeNet, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ls[name].Up
}

// TestNetWatchSetsDownOnFilteringLoss: a bridge that stops filtering VLANs
// (or changes its VLAN protocol) is noticed from its link notification: the
// TAP on it is set down by the helper with no report period and no agent
// call in between (the fake event source is the only clock).
func TestNetWatchSetsDownOnFilteringLoss(t *testing.T) {
	for name, lose := range map[string]func(f *fakeNet){
		"filtering off": func(f *fakeNet) { f.ls[netTestBridge].Bridge.VLANFiltering = false },
		"802.1ad":       func(f *fakeNet) { f.ls[netTestBridge].Bridge.VLANProtocol = unix.ETH_P_8021AD },
	} {
		t.Run(name, func(t *testing.T) {
			c, f := vlanCfg(t), filteringNet()
			w := newWatchNet(f)
			b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
			r := upVLANTap(t, b, f)
			src := newFakeEvents()
			stop := runWatch(t, b, src)
			defer stop()
			// The start's look finds nothing to do.
			waitDumps(t, w, 1)
			if !upNow(f, r.Name) {
				t.Fatal("the start's look set a healthy TAP down")
			}
			f.mu.Lock()
			lose(f)
			f.mu.Unlock()
			src.send(bridgeChanged)
			d := waitDown(t, w, r.Name)
			t.Logf("event to set-down: %v", d)
			if upNow(f, r.Name) {
				t.Fatal("the TAP is up")
			}
		})
	}
}

// waitDumps waits until n looks have read the links and the VLANs (what a
// look decides on is what it read by then).
func waitDumps(t *testing.T, w *watchNet, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for w.dumps.Load() < n || w.reads.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %d link dumps and %d VLAN reads, want %d", w.dumps.Load(), w.reads.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestNetWatchLatency measures the time from a notification to the TAP being
// down on the fake host: the path is one dump of the links, one of the VLANs
// and one set-down (milliseconds), against a report period of seconds.
func TestNetWatchLatency(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	src := newFakeEvents()
	stop := runWatch(t, b, src)
	defer stop()
	var got []time.Duration
	for i := 0; i < 20; i++ {
		f.mu.Lock()
		f.ls[netTestBridge].Bridge.VLANFiltering = true
		f.mu.Unlock()
		r := upVLANTap(t, b, f)
		f.mu.Lock()
		f.ls[netTestBridge].Bridge.VLANFiltering = false
		f.mu.Unlock()
		start := time.Now()
		src.send(bridgeChanged)
		waitDown(t, w, r.Name)
		got = append(got, time.Since(start))
		// Make it ready for the next round: remove the TAP.
		if o := b.remove(&pb.TapDelete{Name: r.Name, Stamp: r.Stamp}); o.status != pb.Status_OK {
			t.Fatal(o.err)
		}
	}
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	t.Logf("notification to set-down on a fake host: min %v median %v max %v (a report period is %v)",
		got[0], got[len(got)/2], got[len(got)-1], 30*time.Second)
	if got[len(got)-1] > time.Second {
		t.Fatalf("the slowest set-down took %v", got[len(got)-1])
	}
}

// TestNetWatchStartLooks: a helper that starts (or restarts) with a bridge
// that has stopped filtering since sets the TAP down from its first look,
// with no notification at all; it keeps healthy TAPs up.
func TestNetWatchStartLooks(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	first := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	r := upVLANTap(t, first, f)
	// The helper stops; the bridge stops filtering meanwhile; a new helper
	// process (a new backend over the same host) starts.
	f.ls[netTestBridge].Bridge.VLANFiltering = false
	restarted := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	stop := runWatch(t, restarted, newFakeEvents())
	defer stop()
	waitDown(t, w, r.Name)
	if upNow(f, r.Name) {
		t.Fatal("the TAP is up")
	}
}

// TestNetWatchOverflowResyncs: an overflow of the event socket (notifications
// lost) makes the helper read everything again, and a change whose
// notification was lost is found.
func TestNetWatchOverflowResyncs(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	r := upVLANTap(t, b, f)
	src := newFakeEvents()
	stop := runWatch(t, b, src)
	defer stop()
	waitDumps(t, w, 1)
	f.mu.Lock()
	f.ls[netTestBridge].Bridge.VLANFiltering = false
	f.mu.Unlock()
	src.ch <- fakeEvent{err: errEventOverflow}
	waitDown(t, w, r.Name)
}

// TestNetWatchIgnoresUnrelatedEvents: a notification that concerns no bridge
// and no bridge port makes no look (the work of the watch is bounded by what
// changes on bridges), and a flood of relevant ones is coalesced into a few.
func TestNetWatchIgnoresUnrelatedEvents(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	src := newFakeEvents()
	stop := runWatch(t, b, src)
	defer stop()
	waitDumps(t, w, 1)
	// An ordinary link's change, then a marker the watch must react to.
	for i := 0; i < 100; i++ {
		src.send(linkEvent{typ: unix.RTM_NEWLINK, kind: iflaInfoKindTun, index: int32(10 + i)})
	}
	src.send(bridgeChanged)
	waitDumps(t, w, 2)
	time.Sleep(50 * time.Millisecond)
	if n := w.dumps.Load(); n != 2 {
		t.Fatalf("%d link dumps after 100 unrelated notifications and one relevant, want 2", n)
	}
	// A flood of relevant notifications is a handful of looks, not 1000.
	for i := 0; i < 1000; i++ {
		src.send(bridgeChanged)
	}
	time.Sleep(200 * time.Millisecond)
	if n := w.dumps.Load(); n > 200 {
		t.Fatalf("%d link dumps for 1000 notifications", n)
	}
}

// TestNetWatchOnlyStampedTaps: the watch sets down a TAP of the helper's
// shape whose stamp names it; a TAP without a stamp and a link that is no
// TAP are left alone.
func TestNetWatchOnlyStampedTaps(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	r := upVLANTap(t, b, f)
	// An unstamped TAP of the helper's shape on the bridge, up.
	if err := f.createTap("vrunstampedaaaa"); err != nil {
		t.Fatal(err)
	}
	un := f.ls["vrunstampedaaaa"]
	un.Master, un.Up = 2, true
	// A foreign link up on the bridge (the uplink).
	f.ls["eth0"].Up = true
	src := newFakeEvents()
	stop := runWatch(t, b, src)
	defer stop()
	waitDumps(t, w, 1)
	f.mu.Lock()
	f.ls[netTestBridge].Bridge.VLANFiltering = false
	f.mu.Unlock()
	src.send(bridgeChanged)
	waitDown(t, w, r.Name)
	time.Sleep(20 * time.Millisecond)
	if !upNow(f, "vrunstampedaaaa") || !upNow(f, "eth0") {
		t.Fatal("the watch set down a link that is not a stamped TAP of the helper's")
	}
}

// TestNetWatchRetriesAFailedLook: a look that cannot read the VLANs is tried
// again with a backoff, and finds the change once it can.
func TestNetWatchRetriesAFailedLook(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	r := upVLANTap(t, b, f)
	src := newFakeEvents()
	stop := runWatch(t, b, src)
	defer stop()
	waitDumps(t, w, 1)
	f.mu.Lock()
	f.ls[netTestBridge].Bridge.VLANFiltering = false
	f.fail["portvlans"] = errors.New("dump failed")
	f.mu.Unlock()
	src.send(bridgeChanged)
	waitDumps(t, w, 3)
	if !upNow(f, r.Name) {
		t.Fatal("a look that read nothing set a TAP down")
	}
	f.mu.Lock()
	delete(f.fail, "portvlans")
	f.mu.Unlock()
	waitDown(t, w, r.Name)
}

// brokenEvents is a source that fails at once.
type brokenEvents struct{ closed atomic.Bool }

func (b *brokenEvents) next(context.Context) (linkEvent, error) {
	return linkEvent{}, errors.New("socket broken")
}
func (b *brokenEvents) close() { b.closed.Store(true) }

// TestNetWatchReopensABrokenSource: a source that breaks is closed and a new
// one opened (and looked at, from its start); the watch ends with its context
// and closes the source it holds.
func TestNetWatchReopensABrokenSource(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	r := upVLANTap(t, b, f)
	broken := &brokenEvents{}
	good := newFakeEvents()
	var mu sync.Mutex
	opened := 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.watch(ctx, func() (linkEventSource, error) {
			mu.Lock()
			defer mu.Unlock()
			opened++
			switch opened {
			case 1:
				return nil, errors.New("cannot open")
			case 2:
				return broken, nil
			}
			return good, nil
		}, fastWatch)
	}()
	// The bridge stops filtering while the sockets fail: the third source's
	// start look finds it.
	f.mu.Lock()
	f.ls[netTestBridge].Bridge.VLANFiltering = false
	f.mu.Unlock()
	waitDown(t, w, r.Name)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := opened
		mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the watch did not open a new source after one broke")
		}
		time.Sleep(time.Millisecond)
	}
	if !broken.closed.Load() {
		t.Fatal("a broken source was not closed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the watch did not end")
	}
	if !good.closed.Load() {
		t.Fatal("the source in use was not closed when the watch ended")
	}
}

// TestNetWatchBridgeReplaced: a bridge deleted and made again under its name
// (another interface index) is not the one the helper's TAPs belong to: TAP_ENSURE
// refuses it (and sets the TAP down), a TAP that ends up on it is not set up,
// and one that is up on it is set down by the watch.
func TestNetWatchBridgeReplaced(t *testing.T) {
	c, f := vlanCfg(t), filteringNet()
	w := newWatchNet(f)
	b := &netBackend{cfg: c, ops: w, log: logr.Discard()}
	r := upVLANTap(t, b, f)
	tap := f.ls[r.Name]
	// The bridge is replaced: same name, index 30; the TAP is enslaved to it
	// by someone else (the old bridge's ports are released when it goes).
	f.ls[netTestBridge].Index = 30
	tap.Master = 30
	if o := b.ensure(r); o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonBridge {
		t.Fatalf("ensure on a replaced bridge: %v/%s", o.status, o.reason)
	}
	if upNow(f, r.Name) {
		t.Fatal("a refused ensure left the TAP up")
	}
	tap.Up = true
	if o := b.setState(upReq(r)); o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonBridge {
		t.Fatalf("up on a replaced bridge: %v/%s", o.status, o.reason)
	}
	// The watch sets down a TAP that is up on the replaced bridge.
	tap.Up = true
	src := newFakeEvents()
	stop := runWatch(t, b, src)
	defer stop()
	waitDown(t, w, r.Name)
}

// TestNetBridgeIdentityAfterAHelperRestart: a helper that restarts keeps no
// memory of the bridge it first saw: it records the bridge as it is then (the
// agent's own record of the index is the other half), and refuses a replaced
// one only for as long as it runs.
func TestNetBridgeIdentityAfterAHelperRestart(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	r := ensureReq(c, testAttachment(1))
	first := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	if o := first.ensure(r); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	f.ls[netTestBridge].Index = 31
	f.ls[r.Name].Master = 31
	if o := first.ensure(r); o.status != pb.Status_UNSUPPORTED_HOST {
		t.Fatalf("the running helper accepted a replaced bridge: %v", o.status)
	}
	restarted := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	if o := restarted.ensure(r); o.status != pb.Status_OK {
		t.Fatalf("the restarted helper: %v %v", o.status, o.err)
	}
}

// TestNetEnsureRefusesAnAlternativeName: the kernel resolves an alternative
// name of an interface to that interface; one that is not the bridge by its
// primary name is not the configured bridge.
func TestNetEnsureRefusesAnAlternativeName(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	f.ls["br-other"] = &link{Index: 4, Name: "br-other", Kind: iflaInfoKindBridge, MTU: 1450}
	// "vrtgbr0" now resolves to br-other as an alternative name would.
	delete(f.ls, netTestBridge)
	f.alt = map[string]string{netTestBridge: "br-other"}
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	o := b.ensure(ensureReq(c, testAttachment(1)))
	if o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonBridge || len(f.writes) != 0 {
		t.Fatalf("%v/%s writes %v", o.status, o.reason, f.writes)
	}
}

// TestNetUpRefusesAnMTUThatIsNotTheBridges: a TAP is set up only while its
// MTU is its bridge's, whatever changed one of them since the ensure.
func TestNetUpRefusesAnMTUThatIsNotTheBridges(t *testing.T) {
	c, f := netCfg(t), newFakeNet()
	b := &netBackend{cfg: c, ops: f, log: logr.Discard()}
	r := ensureReq(c, testAttachment(1))
	if o := b.ensure(r); o.status != pb.Status_OK {
		t.Fatal(o.err)
	}
	f.ls[r.Name].MTU = 1400
	o := b.setState(upReq(r))
	if o.status != pb.Status_UNSUPPORTED_HOST || o.reason != role.ReasonMTU || f.ls[r.Name].Up {
		t.Fatalf("up with another MTU: %v/%s up=%v", o.status, o.reason, f.ls[r.Name].Up)
	}
	f.ls[r.Name].MTU = 1450
	if o := b.setState(upReq(r)); o.status != pb.Status_OK {
		t.Fatalf("up with the bridge's MTU: %v %v", o.status, o.err)
	}
}

// TestParseEvents: the decoding of notifications: a bridge's own message, a
// bridge family message and a bridge VLAN message are relevant; another
// link's is not; a message that does not decode is (look again).
func TestParseEvents(t *testing.T) {
	linkMsg := func(typ uint16, family uint8, idx int32, kind string) []byte {
		body := ifinfoFamily(family, idx, 0, 0)
		if kind != "" {
			body = append(body, attr(unix.IFLA_LINKINFO, attr(unix.IFLA_INFO_KIND, append([]byte(kind), 0)))...)
		}
		return nlmsg(typ, 0, 0, body)
	}
	for _, tc := range []struct {
		name     string
		in       []byte
		relevant bool
		n        int
	}{
		{"bridge", linkMsg(unix.RTM_NEWLINK, unix.AF_UNSPEC, 2, "bridge"), true, 1},
		{"bridge deleted", linkMsg(unix.RTM_DELLINK, unix.AF_UNSPEC, 2, "bridge"), true, 1},
		{"bridge family port", linkMsg(unix.RTM_NEWLINK, unix.AF_BRIDGE, 12, ""), true, 1},
		{"a tun device", linkMsg(unix.RTM_NEWLINK, unix.AF_UNSPEC, 12, "tun"), false, 1},
		{"a plain link", linkMsg(unix.RTM_NEWLINK, unix.AF_UNSPEC, 3, ""), false, 1},
		{"a bridge VLAN message", nlmsg(rtmNewVLAN, 0, 0, make([]byte, 8)), true, 1},
		{"a short link message", nlmsg(unix.RTM_NEWLINK, 0, 0, []byte{1, 2}), true, 1},
		{"a truncated datagram", linkMsg(unix.RTM_NEWLINK, 0, 2, "bridge")[:20], true, 1},
		{"an overrun", nlmsg(unix.NLMSG_OVERRUN, 0, 0, nil), true, 1},
		{"an address message", nlmsg(unix.RTM_NEWADDR, 0, 0, make([]byte, 8)), false, 0},
	} {
		got := parseEvents(tc.in, nil)
		if len(got) != tc.n {
			t.Errorf("%s: %d events, want %d", tc.name, len(got), tc.n)
			continue
		}
		if tc.n == 1 && got[0].relevant() != tc.relevant {
			t.Errorf("%s: relevant=%v, want %v", tc.name, got[0].relevant(), tc.relevant)
		}
	}
	// Two messages in one datagram, and a reused slice is reset.
	both := append(linkMsg(unix.RTM_NEWLINK, 0, 3, ""), linkMsg(unix.RTM_NEWLINK, 0, 2, "bridge")...)
	got := parseEvents(both, make([]linkEvent, 5))
	if len(got) != 2 || got[0].relevant() || !got[1].relevant() || got[1].index != 2 {
		t.Fatalf("two messages: %+v", got)
	}
}

// TestRealEventSocketBounds: the real source opens with a fixed buffer and
// closes (no host change: it only listens). It is skipped where netlink
// sockets cannot be made.
func TestRealEventSocketBounds(t *testing.T) {
	src, err := openRtnlEvents()
	if err != nil {
		t.Skipf("no netlink socket here: %v", err)
	}
	defer src.close()
	e, ok := src.(*rtnlEvents)
	if !ok {
		t.Fatalf("source %T", src)
	}
	if len(e.buf) != eventReadBuf {
		t.Fatalf("read buffer %d", len(e.buf))
	}
	// next returns with the context, within the receive timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		for {
			if _, err := src.next(ctx); err != nil {
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("next: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("next did not return with its context")
	}
}
