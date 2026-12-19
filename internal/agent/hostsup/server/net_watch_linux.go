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

// The net role's bridge watch (development networking).
//
// A bridge that stops filtering VLANs (or changes its VLAN protocol) puts
// every port and the uplink on one segment. The agent notices it at its next
// network report, up to one report period later; the watch closes that gap
// from the helper's side, which already speaks rtnetlink:
//
//   - it subscribes to the kernel's link notifications (RTNLGRP_LINK, and
//     RTNLGRP_BRVLAN where the kernel has it) and, on any message that
//     concerns a bridge or a bridge port, reads every link and every port's
//     VLANs once and sets down every up TAP the helper would not set up now
//     (the very check TAP_SET_STATE makes, refuseForwarding, less the MTU);
//   - a notification carries no decision: it only says "look again", so a
//     message that cannot be decoded, and an overflow of the socket (events
//     lost), are looks too, and the look reads everything;
//   - it looks once when it starts and each time its socket is opened again
//     (a helper restart re-asserts what the bridges are now);
//   - looks are coalesced (at most one runs and one waits) and spaced by a
//     minimum gap, so a storm of notifications costs bounded work, and the
//     socket's receive buffer and the one datagram being decoded are all the
//     memory the events take;
//   - a look that cannot read the links or the VLANs is tried again with a
//     backoff until it can; nothing is guessed from a failed read.
//
// It sets a TAP down only by the rule every verb of the role has: a link of
// the agent's shape whose stamp names it. The agent's periodic network
// reconcile stays the backstop, and handles recovery (it sets the TAP up
// again only when the bridge is enforcing again).

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// Bridge watch timing.
const (
	// watchMinGap is the shortest time between the starts of two looks.
	watchMinGap = 50 * time.Millisecond
	// watchRetryMin and watchRetryMax bound the backoff of a look that
	// failed, or of a socket that could not be opened.
	watchRetryMin = 200 * time.Millisecond
	watchRetryMax = 10 * time.Second
	// eventRecvTimeout is how long one read of the event socket waits, which
	// is also how long the watch takes to notice that its context ended.
	eventRecvTimeout = time.Second
	// eventRecvBuf is the receive buffer asked of the kernel for the event
	// socket (it is capped by the host's net.core.rmem_max); a burst past it
	// is an overflow (ENOBUFS), which the watch answers with a full look.
	eventRecvBuf = 1 << 20
	// eventReadBuf is the buffer one datagram is read into.
	eventReadBuf = 1 << 16
)

// rtnlgrpBrVLAN is RTNLGRP_BRVLAN, the group of bridge VLAN notifications
// (group 33, beyond the 32 a bind mask names, so joined with
// NETLINK_ADD_MEMBERSHIP).
const rtnlgrpBrVLAN = 33

// RTM_NEWVLAN and RTM_DELVLAN are the bridge VLAN notifications of the
// RTNLGRP_BRVLAN group.
const (
	rtmNewVLAN = 112
	rtmDelVLAN = 113
)

// errEventOverflow is an overflow of the event socket: notifications were
// lost.
var errEventOverflow = errors.New("rtnetlink: the event socket overflowed")

// linkEvent is what the watch reads of one link notification.
type linkEvent struct {
	// typ is the message type (RTM_NEWLINK, RTM_DELLINK, RTM_NEWVLAN,
	// RTM_DELVLAN).
	typ uint16
	// family is the message's address family (AF_BRIDGE for a bridge port
	// message).
	family uint8
	// index is the interface index.
	index int32
	// kind is the link kind the message names ("" for none).
	kind string
	// hasMaster marks a message that carries IFLA_MASTER (the link is
	// enslaved to something).
	hasMaster bool
	// malformed marks a message that did not decode; it is a reason to look.
	malformed bool
}

// relevant reports a notification that makes the watch look: it concerns a
// bridge (its own attributes), a bridge port (a message of the bridge
// family, which carries a port's VLANs) or a bridge VLAN, or it could not
// be decoded.
func (e linkEvent) relevant() bool {
	// A TAP (a tun device) that carries a master was enslaved or moved: to
	// another bridge, a bond, a VRF or Open vSwitch. That is a look too.
	return e.malformed || e.family == unix.AF_BRIDGE || e.kind == iflaInfoKindBridge ||
		(e.typ == unix.RTM_NEWLINK && e.kind == iflaInfoKindTun && e.hasMaster) ||
		e.typ == rtmNewVLAN || e.typ == rtmDelVLAN
}

// linkEventSource delivers link notifications.
type linkEventSource interface {
	// next returns the next notification, waiting for one. It returns
	// ctx's error when ctx ends, errEventOverflow when notifications were
	// lost, and another error when the source is broken (the watch then
	// opens a new one).
	next(ctx context.Context) (linkEvent, error)
	// close releases the source.
	close()
}

// parseEvents decodes the notifications of one datagram into dst (reset).
func parseEvents(b []byte, dst []linkEvent) []linkEvent {
	dst = dst[:0]
	msgs, err := parseMsgs(b)
	if err != nil {
		return append(dst, linkEvent{malformed: true})
	}
	for _, m := range msgs {
		switch m.typ {
		case unix.RTM_NEWLINK, unix.RTM_DELLINK:
			dst = append(dst, parseLinkEvent(m))
		case rtmNewVLAN, rtmDelVLAN:
			dst = append(dst, linkEvent{typ: m.typ})
		case unix.NLMSG_OVERRUN:
			// The kernel says it dropped messages.
			dst = append(dst, linkEvent{malformed: true})
		}
	}
	return dst
}

// parseLinkEvent decodes an RTM_NEWLINK or RTM_DELLINK notification.
func parseLinkEvent(m rawMsg) linkEvent {
	ev := linkEvent{typ: m.typ}
	if len(m.body) < unix.SizeofIfInfomsg {
		ev.malformed = true
		return ev
	}
	ev.family = m.body[0]
	ev.index = int32(binary.NativeEndian.Uint32(m.body[4:8])) // #nosec G115 -- an interface index
	as, err := parseAttrs(m.body[unix.SizeofIfInfomsg:])
	if err != nil {
		ev.malformed = true
		return ev
	}
	_, ev.hasMaster = as[unix.IFLA_MASTER]
	if li, ok := as[unix.IFLA_LINKINFO]; ok {
		info, err := parseAttrs(li)
		if err != nil {
			ev.malformed = true
			return ev
		}
		ev.kind = cstring(info[unix.IFLA_INFO_KIND])
	}
	return ev
}

// rtnlEvents is the kernel's link notifications over one netlink socket.
type rtnlEvents struct {
	fd      int
	buf     []byte
	pending []linkEvent
}

// openRtnlEvents opens a NETLINK_ROUTE socket subscribed to the link group
// (and the bridge VLAN group where the kernel has it). The socket's receive
// buffer is fixed, and so is the buffer one datagram is read into.
func openRtnlEvents() (linkEventSource, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("rtnetlink event socket: %w", err)
	}
	fail := func(what string, err error) (linkEventSource, error) {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("rtnetlink event socket: %s: %w", what, err)
	}
	tv := unix.NsecToTimeval(eventRecvTimeout.Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return fail("receive timeout", err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, eventRecvBuf); err != nil {
		return fail("receive buffer", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: 1 << (unix.RTNLGRP_LINK - 1)}); err != nil {
		return fail("bind", err)
	}
	// Not every kernel has the bridge VLAN group; a port's VLAN changes
	// are also notified as bridge family link messages of the link group.
	_ = unix.SetsockoptInt(fd, unix.SOL_NETLINK, unix.NETLINK_ADD_MEMBERSHIP, rtnlgrpBrVLAN)
	return &rtnlEvents{fd: fd, buf: make([]byte, eventReadBuf)}, nil
}

// next implements linkEventSource.
func (e *rtnlEvents) next(ctx context.Context) (linkEvent, error) {
	for {
		if len(e.pending) > 0 {
			ev := e.pending[0]
			e.pending = e.pending[1:]
			return ev, nil
		}
		if err := ctx.Err(); err != nil {
			return linkEvent{}, err
		}
		n, from, err := unix.Recvfrom(e.fd, e.buf, 0)
		switch {
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ENOBUFS):
			return linkEvent{}, errEventOverflow
		case err != nil:
			return linkEvent{}, fmt.Errorf("rtnetlink event receive: %w", err)
		}
		// Only the kernel speaks here.
		if nl, ok := from.(*unix.SockaddrNetlink); !ok || nl.Pid != 0 {
			continue
		}
		e.pending = parseEvents(e.buf[:n], e.pending)
	}
}

// close implements linkEventSource.
func (e *rtnlEvents) close() { _ = unix.Close(e.fd) }

// watchOptions are the bridge watch's timings (tests set their own).
type watchOptions struct {
	// minGap is the shortest time between the starts of two looks.
	minGap time.Duration
	// retryMin and retryMax bound the backoff after a failure.
	retryMin, retryMax time.Duration
}

// defaultWatchOptions are the production timings.
func defaultWatchOptions() watchOptions {
	return watchOptions{minGap: watchMinGap, retryMin: watchRetryMin, retryMax: watchRetryMax}
}

// watch runs the bridge watch until ctx ends: it opens a source with open,
// looks (a full read, see enforceForwarding) at the start and on every
// relevant notification or overflow, and opens a new source, with a backoff,
// when one breaks. It owns one goroutine for reading notifications and
// returns after it has ended and the source is closed.
func (b *netBackend) watch(ctx context.Context, open func() (linkEventSource, error), wo watchOptions) {
	backoff := wo.retryMin
	for ctx.Err() == nil {
		src, err := open()
		if err != nil {
			b.log.Error(err, "the net helper cannot watch bridge changes; the agent's network report is the only check until it can", "role", role.Net.String())
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(2*backoff, wo.retryMax)
			continue
		}
		backoff = wo.retryMin
		err = b.watchSource(ctx, src, wo)
		src.close()
		if ctx.Err() != nil {
			return
		}
		b.log.Error(err, "the net helper's bridge watch stopped; it opens its event socket again", "role", role.Net.String())
		if !sleepCtx(ctx, wo.retryMin) {
			return
		}
	}
}

// watchSource serves one source until ctx ends or the source breaks (its
// error is returned).
func (b *netBackend) watchSource(ctx context.Context, src linkEventSource, wo watchOptions) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// look wakes the looking loop; one wake-up waits at most, so a storm
	// of notifications is one look more.
	look := make(chan struct{}, 1)
	wake := func() {
		select {
		case look <- struct{}{}:
		default:
		}
	}
	var wg sync.WaitGroup
	readErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		readErr <- b.readEvents(ctx, src, wake)
	}()
	defer wg.Wait()
	// The source is subscribed before the first look, so a change between
	// the two is seen by one of them.
	if !guard.Off(guard.HelperNetWatchStartSync) {
		wake()
	}
	backoff := wo.retryMin
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-readErr:
			return err
		case <-look:
		}
		if wait := wo.minGap - time.Since(last); wait > 0 && !last.IsZero() {
			if !sleepCtx(ctx, wait) {
				return ctx.Err()
			}
		}
		last = time.Now()
		if err := b.lookAtBridges(); err != nil {
			b.log.Error(err, "the net helper's bridge watch could not read the links; it tries again", "role", role.Net.String(), "backoff", backoff.String())
			if !sleepCtx(ctx, backoff) {
				return ctx.Err()
			}
			backoff = min(2*backoff, wo.retryMax)
			wake()
			continue
		}
		backoff = wo.retryMin
	}
}

// readEvents reads notifications from src until ctx ends (nil) or src
// breaks (its error), waking the looking loop for each relevant one and for
// each overflow.
func (b *netBackend) readEvents(ctx context.Context, src linkEventSource, wake func()) error {
	for {
		ev, err := src.next(ctx)
		switch {
		case errors.Is(err, errEventOverflow):
			b.log.Info("the net helper's event socket overflowed; it reads the links again in full", "role", role.Net.String())
			if !guard.Off(guard.HelperNetWatchResyncOnOverflow) {
				wake()
			}
			continue
		case err != nil:
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if ev.relevant() && !guard.Off(guard.HelperNetWatchBridgeEvents) {
			wake()
		}
	}
}

// sleepCtx waits d, or until ctx ends (false).
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// lookAtBridges is one look of the bridge watch: it records the bridges it
// sees (their identity) and sets down the TAPs that must not forward.
func (b *netBackend) lookAtBridges() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	downed, err := b.enforceForwarding()
	for _, name := range downed {
		b.log.Info("TAP set down: its bridge no longer enforces its segment", "role", role.Net.String(), "target", name)
	}
	return err
}

// stampedAgentTap reports a link the helper made: a tun device in TAP mode
// of the helper's shape whose stamp names it (its name is the one derived
// from the stamp). Only such a link is ever set down by the watch.
func stampedAgentTap(l link) bool {
	if !isAgentTap(l) || !hasAgentShape(l) {
		return false
	}
	if guard.Off(guard.HelperNetWatchOwnedOnly) {
		return true
	}
	raw, _ := splitAlias(l.Alias)
	s, err := netlife.ParseStamp(raw)
	if err != nil {
		return false
	}
	want, err := netlife.TapName(s.ID())
	return err == nil && want == l.Name
}

// enforceForwarding reads every link and every bridge port's VLANs once and
// sets down every up TAP of the helper's whose bridge no longer enforces
// what TAP_SET_STATE checked when it was set up (refuseForwarding, without
// the MTU: a bridge's MTU is the agent's to reconcile, never a reason to
// cut a running VM). The bridges of the configuration it sees are recorded,
// or compared with what was recorded. It returns the names of the TAPs it set
// down; an error leaves the rest unchecked (the caller tries again). b.mu is
// held.
func (b *netBackend) enforceForwarding() ([]string, error) {
	ls, err := b.ops.links()
	if err != nil {
		return nil, fmt.Errorf("read the links: %w", err)
	}
	all, err := b.ops.portVLANs()
	if err != nil {
		return nil, fmt.Errorf("read the bridge VLANs: %w", err)
	}
	byIndex := make(map[int32]link, len(ls))
	for _, l := range ls {
		byIndex[l.Index] = l
		if l.Kind == iflaInfoKindBridge && b.cfg.Network.HasBridge(l.Name) && !b.noteBridge(l) {
			b.log.Info("a configured bridge is not the one the helper first saw under its name", "role", role.Net.String(), "target", l.Name)
		}
	}
	vlans := func() (map[int32][]bridgeVLAN, error) { return all, nil }
	var downed []string
	var errs []error
	for _, l := range ls {
		if !l.Up || l.Master == 0 || !stampedAgentTap(l) {
			continue
		}
		br, ok := byIndex[l.Master]
		if !ok {
			continue
		}
		if bad := b.refuseForwarding(l, br, vlans, false); bad == nil {
			continue
		}
		if guard.Off(guard.HelperNetWatchSetsDown) {
			continue
		}
		if err := b.ops.setUp(l.Index, false); err != nil {
			errs = append(errs, fmt.Errorf("set TAP %s down: %w", l.Name, err))
			continue
		}
		b.denyFilter(l.Name)
		downed = append(downed, l.Name)
	}
	return downed, errors.Join(errs...)
}

// bridgeWatchSource is the source opener of the net role's bridge watch: the
// test's, else the kernel's when the role runs on the host's own rtnetlink
// (nil: no watch, as for a role other than net, one without a network
// section, or a test with fake host calls).
func (s *Server) bridgeWatchSource() func() (linkEventSource, error) {
	if s.net == nil || s.o.Config.Network == nil {
		return nil
	}
	if s.o.netEvents != nil {
		return s.o.netEvents
	}
	if s.o.netOps != nil {
		return nil
	}
	return openRtnlEvents
}
