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

// The net role's TAP filters (anti-spoofing, development networking).
//
// A TAP is filtered when TAP_ENSURE asks for a filter (netfilter.Spec in a
// mode, MACOnly or Strict): the helper owns one nftables table (netdev vrtg)
// and gives the TAP a netdev ingress chain there. It never lists, changes or
// flushes any other table. Every change is one nft transaction, so a filter
// is replaced whole or not at all. The helper validates every filter itself:
// the mode, the guest MAC (which must be the one the TAP's host-side MAC was
// derived from, so the agent cannot authorise another VM's MAC on a TAP),
// the addresses (global unicast, bounded, Strict only).
//
// Fail closed, at every step:
//
//   - TAP_ENSURE installs the filter deny-all right after a new TAP is made
//     and before it is enslaved (a netdev chain needs its device): a TAP
//     whose filter cannot be installed is never enslaved, and an existing
//     enslaved one is set down. An intact active filter of the same mode
//     and MAC is kept (a reconcile does not cut a running VM).
//   - TAP_SET_STATE up installs the active filter, reads the table back
//     and sets the TAP up only when the filter read back is intact and is
//     the one asked for; otherwise the TAP is set down. A filtered TAP is
//     never set up without its filter.
//   - TAP_SET_STATE down sets the TAP down, then its filter deny-all.
//   - TAP_DELETE deletes the TAP, then its filter's objects (the kernel
//     deletes the base chain with the TAP; the sets and the fragment chain
//     stay until then).
//   - TAP_LIST reads the table once and reports each TAP's filter as read
//     back; a TAP the helper filtered that is up while its filter is gone or
//     not the one it installed (an external nft delete, a flush of the
//     ruleset) has that filter installed again at once, or, when that
//     fails, is set down. The agent lists the TAPs at every network report
//     (every 30 seconds), which bounds how long a TAP stays unfiltered after
//     somebody else deletes its filter. The helper keeps the filter it last
//     installed on each TAP in memory and rebuilds that from the table when
//     it starts (a table flushed while the helper is down is not known: the
//     agent's reconcile at its start activates every running NIC again).
//
// A helper without a configured nft binary, or whose nft failed the start
// check (every expression a Strict filter uses, in check mode), filters
// nothing: it refuses a filter (UNSUPPORTED_HOST filter) and TAP_LIST says
// filtering is false, so the agent reports no anti-spoofing capability.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/hostsuppb"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/netfilter"
	"github.com/projectbeskar/virtrigaud/internal/agent/netlife"
)

// nftOps are the net role's nft calls; tests replace them.
type nftOps interface {
	// run applies script as one transaction; check runs it in check mode
	// (nothing is committed).
	run(script string, check bool) error
	// list lists the helper's table as JSON.
	list() ([]byte, error)
}

// Bounds of one nft run.
const (
	// nftTimeout bounds one nft run.
	nftTimeout = 10 * time.Second
	// maxNftOutput bounds what an nft run may print.
	maxNftOutput = 8 << 20
	// maxNftError bounds the error text kept from an nft run.
	maxNftError = 512
)

// realNft runs the configured nft binary.
type realNft struct {
	// path is the binary's clean absolute path.
	path string
	// owner is the uid that must own the binary and every directory above
	// it (0; tests use their own).
	owner uint32
	// chainRoot is the first directory checked (default "/"; tests start
	// below their temporary directory).
	chainRoot string
}

// nftExecPath is what the child executes: its descriptor 3, the first of
// its extra files, which is the binary that was checked (never a path looked
// up again).
const nftExecPath = "/proc/self/fd/3"

// errNftUnverified: the nft binary is not installed as it must be.
var errNftUnverified = errors.New("the nft binary is not verified")

// open opens the binary for one run and checks it through its descriptors:
// every directory from the root down is opened in turn below the previous
// one (O_PATH, never following a symbolic link) and must be a directory
// owned by root and writable by root only; the binary is opened the same way
// and must be a regular file owned by root, writable by root only, without
// set-id bits. The descriptor returned is what the child executes, so no
// path is resolved twice.
func (n realNft) open() (*os.File, error) {
	if !filepath.IsAbs(n.path) || filepath.Clean(n.path) != n.path {
		return nil, fmt.Errorf("%w: %q is not a clean absolute path", errNftUnverified, n.path)
	}
	root := n.chainRoot
	if root == "" {
		root = "/"
	}
	rel, err := filepath.Rel(root, n.path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, fmt.Errorf("%w: %s is not below %s", errNftUnverified, n.path, root)
	}
	const flags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
	dir, err := unix.Open(root, flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: open %s: %w", errNftUnverified, root, err)
	}
	parts := strings.Split(rel, "/")
	for i, name := range parts {
		if err := n.checkFD(dir, root, true); err != nil {
			_ = unix.Close(dir)
			return nil, err
		}
		fl := flags
		if i < len(parts)-1 {
			fl |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(dir, name, fl, 0)
		_ = unix.Close(dir)
		if err != nil {
			return nil, fmt.Errorf("%w: open %s below its directory (a symbolic link is refused): %w", errNftUnverified, name, err)
		}
		dir = next
		root = filepath.Join(root, name)
	}
	if err := n.checkFD(dir, n.path, false); err != nil {
		_ = unix.Close(dir)
		return nil, err
	}
	return os.NewFile(uintptr(dir), n.path), nil
}

// checkFD checks one open directory (isDir) or the binary.
func (n realNft) checkFD(fd int, what string, isDir bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("%w: stat %s: %w", errNftUnverified, what, err)
	}
	kind := uint32(unix.S_IFREG)
	if isDir {
		kind = unix.S_IFDIR
	}
	switch {
	case st.Mode&unix.S_IFMT != kind:
		return fmt.Errorf("%w: %s is not a regular file or directory as expected", errNftUnverified, what)
	case st.Uid != n.owner || st.Mode&0o022 != 0:
		return fmt.Errorf("%w: %s is not owned and writable by uid %d only", errNftUnverified, what, n.owner)
	case !isDir && st.Mode&(unix.S_ISUID|unix.S_ISGID) != 0:
		return fmt.Errorf("%w: %s has a set-id bit", errNftUnverified, what)
	}
	return nil
}

// limited is a buffer that keeps at most max bytes and reports overflow.
type limited struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.max {
		l.over = true
		l.buf.Write(p[:max(0, l.max-l.buf.Len())])
		return len(p), nil
	}
	return l.buf.Write(p)
}

func (n realNft) exec(stdin string, args ...string) ([]byte, error) {
	bin, err := n.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = bin.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), nftTimeout)
	defer cancel()
	// #nosec G204 -- the verified nft binary's descriptor, with fixed arguments; the script is rendered from validated input
	cmd := exec.CommandContext(ctx, nftExecPath, args...)
	cmd.Args[0] = "nft"
	cmd.ExtraFiles = []*os.File{bin}
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader(stdin)
	out, errOut := &limited{max: maxNftOutput}, &limited{max: maxNftError}
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("nft %s: %w: %s", args[0], err, strings.TrimSpace(errOut.buf.String()))
	}
	if out.over {
		return nil, errors.New("nft printed more than the bound")
	}
	return out.buf.Bytes(), nil
}

func (n realNft) run(script string, check bool) error {
	args := []string{"-f", "-"}
	if check {
		args = []string{"-c", "-f", "-"}
	}
	_, err := n.exec(script, args...)
	return err
}

func (n realNft) list() ([]byte, error) {
	return n.exec("", "-j", "list", "table", netfilter.Family, netfilter.Table)
}

// filters is the net role's filter state.
type filters struct {
	// nft runs nft; nil: no nft configured.
	nft nftOps
	// ok: the start check passed.
	ok bool
	// filtered are the TAPs the helper gave a filter (by name), with the
	// last filter it installed.
	filtered map[string]netfilter.Spec
}

// initFilters checks nft (every expression of a Strict filter in check
// mode, then the table made) and rebuilds the filtered TAPs from the
// table.
func (b *netBackend) initFilters(ops nftOps) {
	b.f = filters{nft: ops, filtered: map[string]netfilter.Spec{}}
	if ops == nil {
		return
	}
	if err := ops.run(netfilter.Probe(), true); err != nil {
		b.log.Info("nft cannot load the anti-spoofing filters: TAPs are not filtered", "role", role.Net.String(), "error", err.Error())
		return
	}
	if err := ops.run(fmt.Sprintf("add table %s %s\n", netfilter.Family, netfilter.Table), false); err != nil {
		b.log.Info("cannot make the filter table: TAPs are not filtered", "role", role.Net.String(), "error", err.Error())
		return
	}
	b.f.ok = true
	in, orphans, err := b.readFilters()
	if err != nil {
		b.log.Info("cannot read the filter table", "role", role.Net.String(), "error", err.Error())
		return
	}
	for dev, i := range in {
		b.f.filtered[dev] = i.Spec
	}
	for _, dev := range orphans {
		b.f.filtered[dev] = netfilter.Spec{Device: dev}
	}
}

// readFilters reads the table back.
func (b *netBackend) readFilters() (map[string]netfilter.Installed, []string, error) {
	l, err := b.f.nft.list()
	if err != nil {
		return nil, nil, err
	}
	return netfilter.ReadBack(l)
}

// filtering reports a helper that enforces filters.
func (b *netBackend) filtering() bool { return b.f.nft != nil && b.f.ok }

// filterOutcome refuses with the filter reason.
func filterOutcome(s pb.Status, err error) *netOutcome {
	o := netRefuse(s, role.ReasonFilter, err)
	return &o
}

// specOf turns a request's filter into a valid Spec for device, active or
// deny-all.
func specOf(f *pb.TapFilter, device string, active bool) (netfilter.Spec, *netOutcome) {
	s := netfilter.Spec{Device: device, Active: active, MAC: net.HardwareAddr(bytes.Clone(f.GetGuestMac()))}
	switch f.GetMode() {
	case pb.FilterMode_FILTER_MODE_MAC_ONLY:
		s.Mode = netfilter.ModeMACOnly
	case pb.FilterMode_FILTER_MODE_STRICT:
		s.Mode = netfilter.ModeStrict
	default:
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, errors.New("the filter's mode is unspecified"))
	}
	var addrs []netip.Addr
	for i, raw := range f.GetAddresses() {
		a, ok := netip.AddrFromSlice(raw)
		if !ok || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
			return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, fmt.Errorf("filter address %d is not 4 or 16 bytes", i))
		}
		if len(raw) == net.IPv4len {
			a = a.Unmap()
		}
		addrs = append(addrs, a)
	}
	v4, v6 := netfilter.SortAddrs(addrs)
	if len(v4)+len(v6) != len(addrs) {
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, errors.New("a filter address is repeated"))
	}
	if active {
		s.IPv4, s.IPv6 = v4, v6
	} else if s.Mode == netfilter.ModeMACOnly && len(addrs) != 0 {
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, errors.New("addresses in mode MACOnly"))
	}
	if err := s.Validate(); err != nil {
		return netfilter.Spec{}, filterOutcome(pb.Status_BAD_REQUEST, err)
	}
	return s, nil
}

// install applies s and reads it back: nil only when the table now holds
// exactly s, intact.
func (b *netBackend) install(s netfilter.Spec) error {
	script, err := netfilter.Apply(s)
	if err != nil {
		return err
	}
	b.f.filtered[s.Device] = s
	if err := b.f.nft.run(script, false); err != nil {
		return fmt.Errorf("install the TAP's filter: %w", err)
	}
	if guard.Off(guard.HelperNetFilterReadBack) {
		return nil
	}
	in, _, err := b.readFilters()
	if err != nil {
		return fmt.Errorf("read the TAP's filter back: %w", err)
	}
	if got := in[s.Device]; !got.Intact || !got.Spec.Equal(s) {
		return errors.New("the TAP's filter read back is not the one installed")
	}
	return nil
}

// ensureFilter gives the TAP l (down or not yet enslaved, or a running
// VM's being re-asserted) its filter for request f with guest MAC mac:
// deny-all in f's mode, unless an intact active filter of that mode and MAC
// is installed already.
func (b *netBackend) ensureFilter(l link, f *pb.TapFilter, mac []byte) *netOutcome {
	if !b.filtering() {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, errors.New("the helper enforces no TAP filter (no working nft)"))
	}
	if !bytes.Equal(f.GetGuestMac(), mac) {
		return filterOutcome(pb.Status_BAD_REQUEST, errors.New("the filter's guest MAC is not the TAP's"))
	}
	deny, bad := specOf(&pb.TapFilter{Mode: f.GetMode(), GuestMac: f.GetGuestMac()}, l.Name, false)
	if bad != nil {
		return bad
	}
	in, _, err := b.readFilters()
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, fmt.Errorf("read the filter table: %w", err))
	}
	if cur, ok := in[l.Name]; ok && cur.Intact && cur.Spec.Active && cur.Spec.Mode == deny.Mode && slices.Equal(cur.Spec.MAC, deny.MAC) {
		b.f.filtered[l.Name] = cur.Spec
		return nil
	}
	if err := b.install(deny); err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, err)
	}
	return nil
}

// activateFilter makes the filter f of the TAP l active before it is set
// up: refused when the helper does not filter, when f does not fit the TAP
// (another guest MAC than the one its host-side MAC derives from) or when
// the TAP has no filter (it was not ensured as a filtered one).
func (b *netBackend) activateFilter(l link, f *pb.TapFilter) *netOutcome {
	if !b.filtering() {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, errors.New("the helper enforces no TAP filter (no working nft)"))
	}
	s, bad := specOf(f, l.Name, true)
	if bad != nil {
		return bad
	}
	made, ok := b.f.filtered[l.Name]
	if !ok {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the TAP was not made as a filtered one"))
	}
	in, _, err := b.readFilters()
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, fmt.Errorf("read the filter table: %w", err))
	}
	// The guest MAC is the one the TAP was made for: its host-side MAC
	// derives from it, and its filter was made with it (TAP_ENSURE).
	if len(made.MAC) == 0 {
		made.MAC = in[l.Name].Spec.MAC
	}
	if !guard.Off(guard.HelperNetFilterMACOfTap) && (!bytes.Equal(netlife.HostMAC(s.MAC), l.MAC) || !bytes.Equal(made.MAC, s.MAC)) {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the filter's guest MAC is not the one the TAP was made for"))
	}
	if cur, ok := in[l.Name]; ok && cur.Intact && cur.Spec.Equal(s) {
		return nil
	}
	if err := b.install(s); err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, err)
	}
	return nil
}

// unfilteredUp checks that a TAP set up without a filter has none: a
// filtered TAP is never set up without its filter. Without nft nothing is
// filtered; with it, a table that cannot be read refuses (the TAP may be a
// filtered one).
func (b *netBackend) unfilteredUp(l link) *netOutcome {
	if b.f.nft == nil {
		return nil
	}
	if _, ok := b.f.filtered[l.Name]; ok {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the TAP is filtered and is set up only with its filter"))
	}
	if !b.f.ok {
		return nil
	}
	l2, err := b.f.nft.list()
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, fmt.Errorf("read the filter table: %w", err))
	}
	p, err := netfilter.Objects(l2)
	if err != nil {
		return filterOutcome(pb.Status_UNSUPPORTED_HOST, err)
	}
	if p[l.Name].Any() {
		return filterOutcome(pb.Status_TARGET_MISMATCH, errors.New("the TAP is filtered and is set up only with its filter"))
	}
	return nil
}

// denyFilter makes the TAP's filter deny-all again after it was set down
// (best effort: the TAP is down, which already stops it forwarding).
func (b *netBackend) denyFilter(name string) {
	cur, ok := b.f.filtered[name]
	if !ok || !b.filtering() || cur.Mode == netfilter.ModeUnknown {
		return
	}
	deny := netfilter.Spec{Device: name, Mode: cur.Mode, MAC: cur.MAC}
	if err := b.install(deny); err != nil {
		b.log.Info("cannot make a stopped TAP's filter deny-all", "role", role.Net.String(), "target", name, "error", err.Error())
	}
}

// removeFilter deletes the filter objects of the TAP name (after the TAP).
func (b *netBackend) removeFilter(name string) error {
	if b.f.nft == nil {
		return nil
	}
	l, err := b.f.nft.list()
	if err != nil {
		if !b.f.ok {
			return nil
		}
		return fmt.Errorf("read the filter table: %w", err)
	}
	p, err := netfilter.Objects(l)
	if err != nil {
		return err
	}
	if script := netfilter.Remove(name, p[name]); script != "" {
		if err := b.f.nft.run(script, false); err != nil {
			return fmt.Errorf("delete the TAP's filter: %w", err)
		}
	}
	delete(b.f.filtered, name)
	return nil
}

// stateOf is the TapFilterState of an installed filter.
func stateOf(in netfilter.Installed) *pb.TapFilterState {
	st := &pb.TapFilterState{Active: in.Spec.Active, Intact: in.Intact, GuestMac: bytes.Clone(in.Spec.MAC)}
	switch in.Spec.Mode {
	case netfilter.ModeMACOnly:
		st.Mode = pb.FilterMode_FILTER_MODE_MAC_ONLY
	case netfilter.ModeStrict:
		st.Mode = pb.FilterMode_FILTER_MODE_STRICT
	}
	for _, a := range in.Spec.Addresses() {
		st.Addresses = append(st.Addresses, a.AsSlice())
	}
	return st
}

// listFilters reads the table for TAP_LIST: each TAP's filter state,
// whether filters are enforced now, and the TAPs it set down. A filtered TAP
// that is up while its filter is not the one last installed has it
// installed again, or is set down.
func (b *netBackend) listFilters(ls []link) (states map[string]*pb.TapFilterState, filtering bool, downed map[string]bool) {
	if !b.filtering() {
		return nil, false, nil
	}
	in, _, err := b.readFilters()
	if err != nil {
		b.log.Info("cannot read the filter table", "role", role.Net.String(), "error", err.Error())
		in = nil
	}
	out, downed := map[string]*pb.TapFilterState{}, map[string]bool{}
	for dev, i := range in {
		out[dev] = stateOf(i)
	}
	for _, l := range ls {
		if _, filtered := b.f.filtered[l.Name]; !filtered || !l.Up || !isAgentTap(l) {
			continue
		}
		want := b.f.filtered[l.Name]
		if cur, ok := in[l.Name]; ok && cur.Intact && cur.Spec.Active && (!want.Active || cur.Spec.Equal(want)) {
			continue
		}
		if guard.Off(guard.HelperNetFilterLostSetsDown) {
			continue
		}
		if want.Active && err == nil {
			if ierr := b.install(want); ierr == nil {
				b.log.Info("a filtered TAP's filter was changed by somebody else: installed again", "role", role.Net.String(), "target", l.Name)
				if again, _, rerr := b.readFilters(); rerr == nil {
					out[l.Name] = stateOf(again[l.Name])
				}
				continue
			}
		}
		b.log.Info("a filtered TAP lost its filter: set down", "role", role.Net.String(), "target", l.Name)
		if err := b.ops.setUp(l.Index, false); err != nil {
			b.log.Info("cannot set down a TAP that lost its filter", "role", role.Net.String(), "target", l.Name, "error", err.Error())
			continue
		}
		downed[l.Name] = true
	}
	return out, err == nil, downed
}
